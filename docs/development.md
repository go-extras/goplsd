# Development

This is the canonical inventory of implemented behavior and developer commands.
The [architecture](architecture.md) describes the intended service; the
[roadmap](roadmap.md) and linked issues define its acceptance criteria.

## Implemented scope

The foreground service implements `serve`, project registration/discovery,
context inspection and retirement, qualified backend restart/upgrade, an MCP
stdio bridge, status, read-only doctor and redacted support export. `help`, `-h`,
`--help`, `version` and `--version` remain available, and `--help` after a
command lists its flags. Invalid invocation returns
exit 2; operational failure returns 1. MCP stdout contains protocol data only.
`lsp` forwards independent editor sessions; `editor list` exposes expiring
attachment handles and `mcp --editor-session` explicitly selects their unsaved
state. `daemon` provides optional per-user install/start/stop/update/rollback/
uninstall operations; `shutdown` drains a foreground broker. The [runtime guide](runtime.md)
documents command examples, configuration, routing, freshness and policy limits.
`dashboard` serves a read-only [live view](dashboard.md) of the status on a
loopback port. It is a separate process. `internal/dashboard` turns each status
reply into a view without absolute paths, derives rates and changes from
consecutive samples and holds a bounded history while a page is open.
`internal/hostusage` reads process and system counters without starting a
process. The page is plain JavaScript without a build step. Its tests in
`internal/dashboard/testdata` need Node and are skipped without it.
Foreground start and daemon install/update query the selected Go SDK once for
the documented cache paths, then freeze the safe allowlist for offline runtime
use. `doctor` runs the same read-only package preflight used by keeper readiness.
The preflight collects packages with load errors (`internal/supervisor/gaps.go`).
An engine session accepts them and the bridge [notes them in
answers](runtime.md#work-with-a-project-that-has-missing-dependencies). The
process backend and the semantic index still refuse such a project.
An opt-in [resilient multi-context MCP session](runtime.md#keep-the-connection-open-during-a-load-failure)
answers `initialize` before its project is loaded. The connection owns one
load at a time, publishes the binding after it and joins it at shutdown. Go
tool calls wait for the load for a bounded time. Explicit dispatch does not
depend on it. Until the first load, the tool list comes from
`internal/bridge/native_tools.json`. `TestNativeToolsMatchTheEngine` compares
that file with the pinned engine and rewrites it with
`GOPLSD_UPDATE_CATALOG=1`. During the load, four tools have a
[partial answer](runtime.md#keep-the-connection-open-during-a-load-failure)
from `internal/sourceview`. It lists the Go files with `watch.ListGoFiles` and
parses them without types. The service resolves the build configuration first,
but it starts no engine and creates no context. The same package lists the
declarations of a file or a package for `go_symbol_source` without `symbols`.
The engine does not know this form of the call: `internal/bridge` answers it, and
adds it to the description and the schema of the tool.
It also answers a call with [a place such as
`cli.go:133`](ai-clients.md#read-code-by-line). For the tools of the engine, the
bridge replaces the place by the name of the declaration
(`internal/bridge/gocall.go`).
[`go_query`](ai-clients.md#ask-several-questions-in-one-call) is a tool of the
bridge (`internal/bridge/query.go`). It calls the single tools and checks each
answer like that of a separate call, so two parts can come from different
generations, as two calls can. It does not keep the first parts pinned until the
last one is ready: a refresh would wait for the pins, and a part for the refresh.
On one connection, up to four parts wait for the loaded project at a time. Parts
that the source files can answer have four places of their own, so that a load does
not hold them back.
The same package looks at the files that the build of a loaded context
[leaves out](runtime.md#files-that-the-build-leaves-out). `View.LeftOut`
classifies the Go files of the checked inventory and finds a setting that
selects each other one. The service keeps this per context and reads only
changed files again. The bridge adds the text after the native answer has been
checked, and only for `--resilient`, so that comparisons with stock gopls see
native answers.
A call of such a session for a file of [another
checkout](ai-clients.md#other-projects-and-worktrees) runs in a nested
connection with its own load and lease (`internal/bridge/visit.go`). If the launcher
runs with `--auto-project`, `Service.Enroll` registers a module that no project
contains. The path
selects the checkout with the same lookup as `goplsd_contexts`, once for each
module or checkout directory.
The launcher of such a session runs `internal/mcprelay`. It
[outlives the service](runtime.md#keep-the-connection-open-during-a-restart)
and repeats unanswered requests on the next connection. A tool that changes
files must not be added to MCP without an exception there.
The status tool and `doctor` share recovery advice keyed by public error code.
`internal/access` finds a directory whose `open` does not return. The service
checks the project root and the Go caches with it when a load is slow. Tests use
a named pipe without a writer, which blocks a reader in the same way.
`goplsd lsp --auto-project` runs `internal/lsprouter` in the launcher. It
[serves several checkouts](editors.md#serve-several-checkouts-to-one-client)
to one language client, with an ordinary editor connection for each. It connects
again after a restart too and may send a request twice, so it must not route
requests that change files.
The plugin in `integrations/claude-code/goplsd` starts it for Claude Code, and
`.claude-plugin/marketplace.json` offers the plugin to `claude plugin install`
and `codex plugin add`. Raise the version in its `plugin.json` with each change,
because clients keep the files of an installed version.
The plugin also has the MCP entry and a hook that runs `goplsd remind`.
`internal/reminder` recognizes a search in Go files in a shell command and names
the MCP call for it. Its parser knows only the usual forms. An unknown one must
give no reminder, never a wrong one. The hook command ends with `|| true`,
because Claude Code blocks a tool call if a hook exits with 2. In Codex the hook
gets the shell commands inside of `exec` as calls of `Bash`, with the directory
of the command in `cwd`. The hook also sends `project.load` to the service for the
modules of the Go files in a command (`Service.LoadAhead`). It must stay fast:
the command of the agent waits for it.
The local [automatic project launcher](runtime.md#automatic-project-selection)
can register the checkout containing its startup directory. Its optional
public module preparation runs in a temporary module before the project is
loaded.
The broker, `doctor` and MCP tool calls retain the offline policy.
The shared engine keeps Go's garbage collection target on Linux and macOS.
This leaves room for syntax trees and type information while worktrees
attach. The broker that supervises native backends sets its target to 50
unless `GOGC` is set. Both honor `GOGC`, and child processes keep their own
defaults.
On Linux and macOS, the server does not sample heap allocations for
profiles. Each sampled call stack keeps a bucket for the life of the
process, so the buckets grew with every load cycle while nothing read them.
Set `GODEBUG=memprofilerate=524288` to select Go's usual 512 KiB rate.
The server honors any explicit `memprofilerate` setting.

An indexed session owns its retirement until any in-flight reconciliation
finishes and the engine releases the final generation. A caller can stop
waiting at its deadline. The session stays charged to the pool until its
cleanup signals completion. The manager joins that signal on eviction.

Once every disk context and editor session has retired, the embedded
broker releases recent package results, decoded files and module indexes
held in memory for future sessions. It then asks Go to return unused heap
pages to the system. Cached files on disk, pending writes, and results
already held by concurrent readers remain available. On a later request
the broker can reload an index from disk. Two idle samples
15 seconds apart must see the same generations. The broker does this once
per idle period, outside the admission locks. Status polls alone never arm
another collection. On Linux and macOS the broker runs one collection
before asking Go to return pages. The next collection can then discard
buffers cached in `sync.Pool` during the previous cycle.
Before that release, and once a minute in any case, the broker forgets
removed worktrees: the resolution record of each context whose root is gone,
unless a client pins it or the manager still holds it, and the resolver's
worktree bindings for those roots. Records otherwise stayed until 4096
accumulated. Agents that replace worktrees left about 25 KiB per removed
worktree behind, and the scattered survivors kept whole heap spans in use
(#256). For the same reason the fork's gopls server keeps one telemetry
counter per name: x/telemetry links every new counter into a list that lasts
for the life of the process, and stock gopls created one per session, folder
and settings change (#464).
Standalone gopls allocates a 100 MB heap ballast when it creates its first
cache. The ballast is never written, but it counts as live heap, so after an
idle release Go could keep up to that many more freed pages resident. The
embedded engine releases it before creating its cache. In the fork, package
initialization no longer allocates it, so the `goplsd lsp` and `goplsd mcp`
relays and CLI commands, which link the same packages, do not carry it
either; with an allocation at init, about one such process in ten held it
resident (#440).
Stock gopls also starts a full build of the module cache index for every new
view, and views of the same cache do not share the work. With many worktrees
of one module cache, those builds ran concurrently and kept running after
their view closed. In the fork, a view builds the index when it first needs
it, for unimported completion or the imports source, and builds of one cache
run one at a time. On a machine where no index exists yet, the first such
completion has no unimported packages until that build finishes; the index
is kept on disk for later processes.

On macOS, the broker and embedded engine start SDK queries with
`posix_spawn` when the required system functions are present and the
command has ordinary streams and process settings. This avoids forking
the analysis heap, which can prevent the OS from reclaiming released
pages. Only one launch at a time may create its pipes and enter the
system call. This keeps another launch from holding a copy of the write
end until it has closed its inherited descriptors. The child processes
can run concurrently. The embedded runner still owns group cancellation.
Other commands use the usual Go launcher.

On macOS arm64, the shared engine limits the broker to ten
simultaneously executing Go threads unless `GOMAXPROCS` is set. This bounds
parallel work during garbage collection and checkout scans when another
worktree joins a busy broker. It leaves smaller limits and the environment
of child processes alone. The shared core can reuse a relocated file set
within a type-checking batch after the source batch finishes. The source
file set and both workspace roots must match.
The [workspace resolution guide](workspace-resolution.md) specifies registration
schema, path/incarnation rules, offline profiles and read/edit authority.
A native session reuses verified Git and Go command inputs across admission
checks. This matters most for `goplsd query`, which connects for each command
(`internal/cli/query.go`): six resolutions would run `go env` twelve times. For the
same reason, a new connection lists the tools with `Lease.Catalog`, which does not
look at the files of the project. Run
`go test ./internal/workspace -run '^$' -bench '^BenchmarkSessionAdmission$' -benchtime=1x`
on Linux or macOS to compare the command counts for a new resolver. This
times admission checks only. The A11 workload measures the first answer.
On Windows, `go test ./internal/service -run '^TestLinkedGoSDK$'` exercises
indexed attachment through a directory symlink and a junction, a switch to
another SDK with the same executable bytes and a missing target. The test
requires permission to create symlinks. CI uses the SDK path from setup-go
directly so that a linked tool cache also exercises the normal launcher.
`TestLinkedSDKOnSessionPath` checks that the embedded engine accepts the
same launcher through a junction on either side of the session PATH check
and refuses a different SDK. Index fixtures that bypass the resolver supply
the physical GOROOT so that the package graph and source inventory agree.

Indexed definition and reference queries can opt in to `//line` directive
targets with `lineDirectives`; the default stays physical like native gopls.
`go test ./internal/service -run 'LineDirective'` covers the mapping, its
`go/token` oracle and the MCP path without a native backend.

The shared engine of #341 uses the gopls core from the fork
[go-extras/golang-tools](https://github.com/go-extras/golang-tools), branch
`goplsd/v0.25.0`. The branch starts at upstream `gopls/v0.25.0` and keeps
the upstream history, module paths and tests. Each goplsd change is a
separate commit: the private backend patch, the `goplsdengine` entry point,
then the engine changes. In x/tools, `internal/gocommand` runs the Go
command on the profile's `PATH` and `internal/exportdata` relocates source
paths when importing a shared package into another worktree. Each release
uses two tags on one commit, `gopls/v0.25.0-goplsd.N` for the gopls module and
`v0.53.1-goplsd.N` for the root x/tools module. `go.mod` replaces
`golang.org/x/tools/gopls` with the first, from
`github.com/go-extras/golang-tools/gopls`, and `golang.org/x/tools` with
the second, from `github.com/go-extras/golang-tools`. The root module's
`go.mod` must equal that of the x/tools version the gopls tag requires.
For gopls v0.25.0 that is `v0.53.1-0.20261204192905-8cc1ff0a71e0`.
Use the same revision in the broker's direct x/tools requirement.
Each replacement must apply to every version of the upstream module.
The fork check and release build both reject duplicate and version-specific
rules, which could select a different source for the version being built.
The private backend used for comparisons stays on its qualified v0.24.0
patch. Embedded sessions apply watched file changes before serving the
next request, even when the editor configures a debounce interval.
With package sharing enabled, successive 64-bit type checks on one snapshot
can borrow the last successful import graph through a weak reference.
Each check keeps its own syntax positions. Unfiltered symbol searches
on a single view have a 256 KiB result cache per snapshot. A metadata
load detaches that cache. Neither cache follows edits into a new snapshot.
The fork tests `TestSnapshotImports`, `TestSnapshotImportsRetryAfterFailure`
and `TestSnapshotSymbolSearches` cover these boundaries.

When a hybrid native context joins an indexed context on the same pinned
checkout scope, the manager uses the indexed inventory as a seed and proves
it current under the native scope. A different root, filter or configuration
scope gets its own scan. `nativeInventorySeeds` reports successful seeded
observations; it does not count bytes saved or include unsaved editor buffers.
The first watch registration can borrow a full scan plan until the keeper
opens. It checks the files again before acknowledging the registration and
keeps its own baseline for subsequent notifications. The session factory
releases an unused plan on both success and failure.
Periodic keeper maintenance takes one retained observation for the
registered patterns and the inventory check. When it sends notifications,
it checks the inventory again after delivery. A change during delivery
stays pending for the next poll.

For a workspace that excludes everything first and then includes only
literal paths, the scanner sorts the paths once per filter set. An exact
match on a path or its ancestor selects the subtree. A directory can also
be on the way to a selection, so the scanner checks for a descendant
before pruning it. Globs, later exclusions and paths with newlines or
invalid UTF-8 use the existing matcher. To exercise the 688-rule shape
from the Ptah mixed-project workload, run
`go test -run '^TestLiteralDirectory' -bench '^BenchmarkLiteralDirectoryFilters$' ./internal/watch`.
The benchmark measures path selection only. The mixed-project check
includes scan costs, diagnostics on both sides of each repair, and
editor traffic.

The embedded hybrid catalog carries v0.25's read-only annotations.
Edit proposals still pass through the edit guard. The editor contract
accounts for the removal of the excluded Move Type action. Its settings
tests send both boolean values of `moveType` and `moveDeclaration` through
`workspace/configuration`. The private backend accepts each value and the
embedded core must identify the obsolete setting by name. The differential
test compares semantic tokens in order and ignores their per-response ID.
`make fork-check`, which CI runs, verifies both tags, their origin and
commit, and that `go.mod`. To change the core, commit to the fork branch,
run the fork's tests with an isolated module cache, push both tags and
update both replacements.
[internal/engine](../internal/engine) runs the core in the broker process
through `goplsdengine`; `go test ./internal/engine` serves an LSP session
without a backend executable. With `Options.Sharing`, a session binds a
package that another session already type-checked when both worktrees
hold it identically, and reads that package's analyzer results instead of
running the analyzers again; the measurements are in the
[architecture page](shared-engine-architecture.md#shared-analysis).

With sharing enabled and the diagnostics delay set to zero, the embedded
server first checks the narrowest workspace package containing a single
edited Go file. Completion can use that result while diagnostics continue
across the workspace. This check shares the diagnostics concurrency limit.
Only the regular diagnostics pass publishes results. A nonzero delay
already gives open files priority. Type checking can also read a completed
parse directly, leaving only outstanding parses for the worker pool.

The embedded saved-file keeper adds a private checksum overlay to its Go
environment before starting a `go.work` load. The overlay lasts as long as
the keeper. A change to workspace configuration replaces the keeper and
its overlay. The independent package check uses its own copy. With
`GOWORK=off` neither path creates an overlay.

An in-source line directive can change the name or position reported by
the Go parser. Files that might contain one stay local to their checkout.
A double-slash directive must start at the beginning of a line, so a
mention in a quoted message or after a comment prefix no longer prevents
the package and its importers from sharing. A block directive can start
inside a line and still requires the local path.

The engine keeps the package lists of clean loads, so a new worktree and a
project that was closed in between start without `go list`. This works for a
single module with `-mod=readonly` and `GOWORK=off` on Go 1.27.4 and 1.27.5, if
the service shares packages (`--share-packages`, the default). It does not work on
Windows, because the engine declines a path with a colon.
The key of a list is a digest of what decides it, not its directory:

- `watch.PackageListInputs` describes the module from the inventory that the
  manager or the editor has taken before the session starts. A Go file counts
  with its package clause, build constraints, imports and embed patterns. For a
  test file, it also matters whether it has a `TestMain` function and whether
  the go command can make a test binary from it. If that is not clear, the whole
  file counts, like `go.mod`, `go.sum` and the other build inputs. The digest
  has the names of embedded files from the disk, because the inventory can leave
  them out.
- `packageLists` in `internal/engine` adds the standard library of the Go SDK
  by name, size and time. It keeps that digest for up to ten minutes, but checks
  each time that the SDK has not been replaced.
- The engine itself adds the target, the build flags and the other variables of
  the go command, and compares the directories of the dependencies in the module
  cache. Like the go command, it takes the files in the module cache for immutable:
an edit there does not change the list.

The engine runs the go command if a package has an error or needs cgo, for a
module with a local `replace` directive, for a root reached through a link, and
if the inventory cannot decide the list. A package in a directory whose name
begins with a period, or that the directory filters exclude, is not described.
The list of a module that imports one stays with its session.

`SettleLoad` ends the use of the lists after the second look at the files, which
has to begin after the load. An editor session loads in the background, so it
asks `EndLoads` before each look. If nothing was written since the first
inventory, and the directories with embedded files are the same as for the
digest, other sessions get the list. If
the files differ, the list is dropped, and a session that reused one loads the
packages of each changed file again with its first change event, even if it has
read only the new content. If only names of embedded files in a directory without
a watch have changed, the list does not reach other sessions, but the session
itself does not learn about it. A load with the go command has the same limit.
Sessions that start in the meantime with the same
content wait for the list. The engine keeps up to 16 lists and 32,768 packages,
about 90 MB. The list of a module with 3,676 packages takes 10 MB.
`Stats.ReusedLists` counts the loads without a go command.

After a load without errors, the barrier does not run goplsd's own `go list`
check for a single module without a `go.work` file in which no package needs cgo.
For any other load it does, as before, and reports the packages that are missing.
Resolution writes `GOWORK=off` to the environment of such a module, also if the
profile does not mention it. The connection of the manager then uses `ServeKeeper`:
the engine diagnoses the packages when a tool asks, neither after the load nor
after a saved edit. An edit that affects at most 64 packages is an exception: the
engine checks them at once, so that a small module stays prepared. An editor
session gets its diagnostics as from gopls.

With cgo enabled on macOS, the engine first tries the list without the build
cache, because `net` and `os/user` need no cgo there. If a package does need
it, the go command runs again, and that directory does not try it a second time.
On Linux, `net` uses cgo, so a profile with cgo enabled always runs the complete
list.

An explicit vendored workspace on Linux has its own check, because its list
depends on several modules. It needs a complete inventory even
when two sessions use the same root. The root's `go.work` must select
physical modules inside the checkout. Every local replacement must point
to one of those modules. The verifier checks each declaration against
the bytes it saw in the walk. It records a relative link only if it can
identify the target directly in the inventory, without following a link
or leaving the link's parent tree. Go sources, module declarations and
vendor metadata cannot be links. The limits are 65,536 entries,
384 MiB total and 8 MiB per file. A mismatch or a limit sends the load
through the ordinary package driver. Only a fresh, successful load can
supply a list to another worktree, and only while its session is open.
In that worktree, up to eight ordinary, non-test Go files may differ after
the package clause and imports if their build directives also match.
The server reads both versions again and checks their digests before
comparing their headers. The header comparison accepts changed files up
to 1 MiB.

The workspace verifier divides sibling directories among up to three readers per
tree. A worker never assigns its own children to more readers. The checkout, SDK
and module cache have independent walks. Within a walk the readers share the
entry limit and, for the checkout, the inventory limits above. The parent stays
open until all readers finish. Their digests enter the result in directory
order before the final check of the descriptor and its name. It checks the
source tree a second time while the engine builds snapshot metadata. No other
session can reuse the package list until both checks agree.

The embedded engine uses the broker's verified executable digest to
initialize the gopls file cache. A conflicting identity limits saved index
reuse to this process.

When a second worktree opens, background preparation of dependency facts
checks one package at a time. Foreground analysis keeps its usual worker
limit. A request can reuse the facts as soon as they are available.

With an explicit `-mod=readonly` profile and `GOWORK=off`, the shared loader
uses `work` for the whole-module and `builtin` query without overlays. This
avoids a second serial import of each directory. The Go
command can omit a directory whose only source has a malformed build
constraint. The loader checks uncovered source directories with the
original filesystem patterns and `go list -find`. An error or an extra
package discards the shortcut and repeats the original load.

`engine.Factory` implements `manager.Factory` on the engine: each session is
a keeper on an in-process `net.Pipe`, initialized without a backend
adapter, and its native MCP tools come from the core's MCP server over an
in-memory transport. The core runs the `go` command on the `PATH` of the
session's environment, which the profile starts with its Go executable's
directory; the factory refuses a profile whose Go executable is not the
`go` command that this `PATH` finds first (`invalid_configuration`).
`TestFactoryRunsTheProfileGoCommand` checks that package loads go through
the profile's executable. The factory is also an `editor.Backend`: an
editor session forwards its frames to an engine session over `net.Pipe`
after the broker reads the session ID with `gopls/handshake`.
`TestDifferentialSharedEngineBaseline`, which `make private-service` runs,
records every result of the contract harness on the private backend and on
the engine with sharing and compares them case by case. It normalizes only
the fixture root, view IDs, the order of results that gopls leaves
unspecified, and process statistics.
`TestEngineSharedEngineBaseline` and
`TestEngineSharedEngineBaselineWithSharing` run the whole contract harness
on the engine in ordinary `go test`, without a backend executable, and
`TestEngineEditorIsolation`, `TestEngineEditorAndIndexedMCPIsolation` and
`TestEngineCLIStdio` cover editor isolation, restart and the CLI.
`TestEngineEditorsOnSharedState` runs two editors with different buffers
of one file, an agent attached to one of them, saved-file agents and an
editor of an identical sibling worktree on one engine with sharing. It
checks that each sees only its own state, that an invalid buffer blocks no
other client, that completion follows the document version, and that
closing a document or saving from outside reaches only the affected
clients. `TestEngineCrossProjectSearch` runs the cross-project `search`
operation on engine sessions, and `TestEngineEditorSignatureRefactorings`
and `TestEngineEditorExtractToNewFile` run the guarded refactorings of #126
and #127. `TestMixedOperationsReuseOneAnalysis` runs MCP
tools and LSP requests on one session after a diagnostics pass: with
sharing they check nothing from syntax and run no analyzers, binding the
shared results instead; without sharing the same mix checks 16 packages
again. `TestEngineErrorStatesAndFreshness` and its native twin check that a
package with a type error still answers for its valid declarations and
reports the error, that results after a save come only from the new
snapshot with a new revision, and that a workspace whose `go.mod` cannot
be parsed fails with `workspace_load_failed`.
Every engine fixture clears `GOPLSD_TEST_PRIVATE_GOPLS` and, outside
Windows, puts a `gopls` that records its arguments first on `PATH`; closing
the fixture fails the test if it ran. `TestEngineWorkloadsRunWithoutNativeBackend`
runs the MCP tools, cross-project search and editor LSP requests on one
fixture and checks the engine's session counts.
`TestEngineWorkspaceTransitions` and its native twin run a `go.work`
workspace of two modules: references cross modules and include test
variants, two profiles see the files of their build tags, and an import
error and a dependency change are reported and recover.
`TestEngineCgoInputsInvalidateGeneratedFiles` checks that C-family input
changes reach the engine's generated cgo files.
`TestEngineInlineCgoRevalidatesTheCompiler` verifies compiler replacement for
Go files that use cgo without separate C-family files.
`TestEngineCgoRevalidatesExternalHeaderSearch` checks transitive includes and
earlier search candidates, and `TestEngineCgoPkgConfigRevalidatesSelectedFiles`
checks headers and libraries when the observed flags remain unchanged.
`TestEngineCgoEditorRefreshesAnExternalHeader` exercises both editor LSP and
editor-bound MCP, with a saved C input change and an unsaved `import "C"`.
The compiler journal can retain up to 1,024 distinct observations per
compiler, with a 1 MiB record limit and a 128 MiB aggregate limit. Verification
rechecks the aggregate after concurrent appends. A failed append leaves the
journal incomplete and prevents reuse of a partial observation. The separate
`pkg-config` journal retains up to 128 records of at most 64 KiB each.
The Go tool identifies the compiler by invoking the first word of the
compiler command. The private adapter forwards that exact probe without
opening a compilation record. On Linux, an initial shared cgo load can
overlap up to two build actions per processor, capped at twelve. This is
limited to the private compiler adapter on hosts with three to eleven
available processors. An explicit parallelism setting takes precedence.

For native GNU C on Linux, a compiler action can use GCC's dependency
listing and an object observation in place of another expanded translation
unit. The broker binds literal include and existence checks to their
candidate names, and requires the actual dependency file from compilation.
`TestCompilerInlineAssemblyReport` covers the separate GNU assembler
report. An ambiguous report or another assembler input requires object
replay. `TestCompilerSearchProof` covers changed search results before the
first request and after reuse, including a header seen by `__has_include`
without an actual include. If the compiler cannot produce a complete search
record for one command, the verifier reruns that command on every check and
checks the other commands' retained inputs before and after the replay.
The test includes a failing preamble whose diagnostic changes while its
output, exit code and dependency list stay the same. A new or changed
journal entry requires fresh verification. Repeated checks run at most four
workers per compiler and join them before returning.

On macOS, the first verification runs the original Clang checks. For a
direct Apple Clang driver, the verifier can record an ordinary C action's
search candidates, including missing files, while that replay runs.
It probes the driver's default search paths again on each use. It also
rechecks the journal, compiler, SDK settings, headers and the names
reserved for private generated inputs. Unsupported actions in the same
journal still run. The verifier checks the retained inputs again after
those actions finish. It releases source text after constructing the
file and lookup checks.

An SDK header link such as `pthread.h` must resolve inside the SDK
include tree. If a quoted lookup could depend on the parent directory
of a link, the verifier replays the action. Frameworks, unknown flags,
indirect header expressions and unrecognized token pastes also require
replay. `TestAppleClangSelection`, `TestAppleClangSDKAlias` and
`TestAppleClangMixedJournal` exercise these paths with the system compiler.

The verifier can run up to four independent Clang checks at once. Each
worker takes the next action without waiting for a slow peer. A queue holds at most 32
records representing up to 4 MiB of journal data. It accepts link plans
that use separate placeholders and successful preprocessing actions with
a single Clang frontend. Those actions read a named input, standard input
or a distinct cgo preamble in the private directory.

Only one action at a time can restore a generated Go build directory.
For a successful single-frontend Clang C action, the driver can print
its plan while the preprocessor reads those same inputs. The verifier
waits for both checks before it rechecks and removes the restored files.
Object comparisons and failed probes still run serially. The verifier
joins the workers on failure or cancellation and checks the observed
files again before accepting the journal.

See [cgo inputs](shared-engine-architecture.md#cgo-inputs) for the observation
and cache rules.

On Apple Clang, `TestClangAssemblyProbe` checks each split of a plain
message containing `asm`. The probe remembers whether it has seen the
start of a simple argument or initializer string. The closing quote and
delimiter must fit in the 256-byte lookahead. `TestClangMessageAcrossWrites`
feeds one byte at a time. `TestCompilerAssemblyReplaysBinaryIncludes`
checks that changing a binary input still invalidates the C object when
a message appears before the assembly directive.

`TestEngineNativeDiagnosticsFollowEmbeddedFiles` (#395) starts a keeper while
a `go:embed` pattern matches nothing, then requires native diagnostics to
drop and restore `no matching files found` as the file is created and
deleted, and an unselected file in the same directory to keep the keeper.
`TestEmbeddedInputChangeRebuildsNativeKeeper` in `internal/manager` checks the
same split between rebuild and source-only reconciliation. `serve` starts
the [shared engine](runtime.md#embedded-engine) by default. A backend restart
drains the shard and starts a new epoch with a fresh engine.
`TestEmbeddedBuildIdentity` and `TestEmbeddedCacheMigration` check the
[cache boundary](shared-engine-architecture.md#cache-compatibility-across-updates)
for the embedded engine. The MCP store tests use the same factory identity
as the production service.
To build and extract a standalone candidate, follow the
[engine package checks](releases.md#standalone-engine-candidates).

Use the [mixed development schedule](shared-engine-qualification.md#mixed-development-schedule)
to compare that candidate with the same broker serving a private gopls.
`scripts/scale_steady_mix.py` freezes answers and a seeded workload before
timing. It separately exercises attachment, concurrent agent and editor
requests, edits, an eleventh worktree and recovery. Each run records the
client operations and the resources of the whole process tree.
If a client fails at shutdown or a guard interrupts the mix, the failed or
blocked report retains the operations recorded so far. Use these rows to
diagnose the run. Only a complete run can qualify.
`scripts/scale_steady_mix_report.py` checks five alternating pairs for
one workload and host. Keep every failure and the original freeze. A
source build can establish performance for that revision. Package checks
also require the archive and its expected SHA-256.

`daemon install` and `daemon update` stage just the broker by default.
Passing a backend and manifest selects the private backend explicitly.
`TestNativeInstalledEngineWithoutBackend` covers the installed engine's MCP
path and checks that update and rollback restore the selected sharing mode. Release
bundles accept exactly the module-version replacements in `go.mod`, never a
local directory.

The [shared engine contract](shared-engine-contract.md) freezes what a shared
semantic engine must provide before it replaces native gopls (#341). It lists
every MCP tool, LSP method, command, fix, code action kind, code lens, inlay
hint and setting of the qualified backend in `internal/parity/contract.json`,
with its owner, status and conformance tests. `go test ./internal/parity`
checks the contract against the captured baseline without a backend;
`TestNativeSharedEngineBaseline` exercises every entry through goplsd when
`GOPLSD_TEST_PRIVATE_GOPLS` selects the private backend. Native gopls still
serves every entry that the contract marks missing.

The opt-in `mcp --hybrid` route shares the indexed navigation implementation
and borrows a native keeper only for an eligible fallback or native tool call.
If an operator closes the context while the keeper is starting, requests
and attachments already waiting for that keeper get `stale_generation`.
A new attachment can recreate the context. A canceled caller that leaves
a startup without waiters still allows the next caller to retry.
If closing the request's client times out, the bridge retains the first
cleanup timeout for shutdown. Later calls can still use the connection
and acquire their own leases. Other release failures remain terminal.
Run the [unified MCP](unified-mcp-contract.md) integration tests with
`GOPLSD_TEST_PRIVATE_GOPLS` set to the qualified backend and
`go test ./internal/service -run '^TestNative(Hybrid|SavedNavigation)'`.
The catalog test also checks the embedded schemas against the pinned backend.
When intentionally updating the backend, run
`GOPLSD_PRINT_HYBRID_CATALOG=1 go test -v ./internal/service -run '^TestNativeHybridCatalogMatchesBackend$'`
with the qualified backend selected and review the emitted descriptors against
the tool audit. `internal/service/engine_catalog.json` has the tools that only
the embedded engine offers, and `internal/service/engine_overrides.json` those
that it offers with other arguments. After a fork update that changes them, run
`TestEngineHybridCatalogMatchesBackend` with the same variable and copy the
descriptors of these tools.

`mcp --indexed` selects single and batched saved-file definitions and references
for the scoped profiles described in the
[runtime guide](runtime.md#indexed-saved-file-queries). The service uses
`internal/semanticindex` for package artifacts and immutable snapshots. The
`TestNativeIndexedTargetsMatchNative` test selects every indexed target and
compares exact definitions and references with qualified native gopls. It
also exercises architecture feature tags, concurrent profiles, source edits,
and a profile change. Run it with `GOPLSD_TEST_PRIVATE_GOPLS` set to the
qualified backend. The `TestEngineUsesTargetTypeSizesAndCompilerExports`
regression exercises 32-bit type sizes through the engine and compiler exports.
The [dependency definition report](indexed-dependency-definitions.md) records
the native comparisons, pinned-source checks, and lookup benchmark for SDK
sources, downloaded modules, and local replacements.
`internal/semanticindex/artifact_format.go` encodes one package artifact in
the versioned [semantic artifact format](semantic-artifact-format.md) for the
#122 prototype. Its tests pin a golden payload, refuse damaged payloads and
other versions, round-trip the artifacts of an attached module, and fuzz the
parser with signed bodies. `internal/semanticindex/persist.go` lets an engine
restore payloads by key after a memory miss and save the packages it checks in
the background; the service configures a persister only with the
experimental artifact store. Its tests restart an engine over one store and
compare answers after a restore, a damaged payload, a failing store, and an
edit between lifetimes. A store with a byte quota covers the bounded chunks
of a save, the retry of refused artifacts after a later successful commit,
and their release when their engine is dropped.

`TestMemoryOnlyBranchSwitches` changes the API of one package with eight
importers. It checks lookup positions and type-check counts after each
switch and after the last checkout closes.
`TestIndexedMCPReusesRecentPackageAfterReconcile` exercises the same
memory-only reuse through a live indexed MCP session.

`scripts/scale_editor_index_lookup.py` measures the floor of an editor fast
path for #125. It attaches one editor through goplsd and times definition and
references on the open corpus, then times the same probes through an indexed
MCP session on the same checkout. It reduces the raw cells to the criteria in
the [editor fast-path report](editor-index-fast-path.md). Run it with
`GOPLSD_QUALIFICATION_MANIFEST=research/qualification/open-corpus.json`:

```sh
python3 scripts/scale_editor_index_lookup.py measure x-tools --prepared "$fixture" \
  --oracle "$oracle" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --go "$go" --rounds 6 --output "$raw"
python3 scripts/scale_editor_index_lookup.py report "$raw"
```

`scripts/scale_index_restart_floor.py` measures the upper bound on what a
persistent semantic store could save after a daemon restart, for #122. Each
round warms the Go build cache with one unmeasured service run, then times a
fresh service's first indexed attach to `w01` and an attach to the identical
`w02`, which reuses every artifact from memory. It reduces the rounds to the
criteria in the [restart floor report](persistent-index-restart.md):

```sh
python3 scripts/scale_index_restart_floor.py measure ptah --prepared "$fixture" \
  --oracle "$oracle" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --go "$go" --rounds 5 --output "$raw"
python3 scripts/scale_index_restart_floor.py report "$raw"
```

`scripts/scale_index_restart_store.py` measures the #122 end-to-end decision
with the same fixture, oracle, and binaries. Every pair runs a restart with
the experimental artifact store disabled and enabled, in alternating order.
Each arm warms its own build cache copy, and with the store fills the store,
in one unmeasured service run. A fresh service in the same runtime directory
then times its start and first indexed attach to `w01` and samples steady
memory. While the store is filled, the harness samples the size of its files
every 50 ms and records the largest database, WAL, and total, because the WAL
is reset after the saves commit; `scale_indexed_mcp.py --after-restart`
records the same for its previous life. The harness stops if it cannot read
the product tree's memory; in a
Linux container that usually needs `--security-opt apparmor=unconfined`. The
`report` command reduces the pairs to the criteria in the
[restart report](persistent-index-restart.md):

```sh
python3 scripts/scale_index_restart_store.py measure ptah --prepared "$fixture" \
  --oracle "$oracle" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --go "$go" --pairs 5 --output "$raw"
python3 scripts/scale_index_restart_store.py report "$raw"
```

`--store-state` changes the filled store before the measured restart:
`evicted` removes about half of the payloads with their use rows,
`corrupt` flips one byte in that half so their checksums fail, and
`unrelated` renames every key, as a store filled by another project. The
half is chosen by key digest. Keys include the profile, and with it the
arm's own build cache path, so every restart loses a different
pseudo-random half of the packages. Such a run reports the savings with the
verdict `SUPPLEMENTAL`; only the default `full` decides the criteria.
`stale-graph` keeps every artifact but renames one compiler export in the
stored package graph, so the restart pays for a stored graph that go list
contradicts. Each row's `storeState` reports how many graphs the store held.

On macOS, set `TMPDIR=/private/tmp` for short, private socket paths.
Use `--cache-parent "$cache_volume"` to place the per-arm Go build cache
copies on a separate volume. Both service lifetimes use the same copy.
The runtime directory and SQLite database stay under `TMPDIR`. Raw files
record whether the build cache and runtime share a filesystem, label
the memory metric (physical footprint on macOS, PSS on Linux), record
the 1-, 5-, and 15-minute load averages around each arm, and keep an
incomplete pair if an arm fails.

The service tests exercise the selected wire tools over local IPC, including
divergent worktrees, ordinary saved-file changes, and dependency changes that
force a new binding. Run them with
`go test ./internal/service -run '^TestIndexedMCP'`. With the qualified backend
selected through `GOPLSD_TEST_PRIVATE_GOPLS`, the
`TestNativeEditorAndIndexedMCPIsolation` test compares exact definition and
reference locations against native LSP and exercises an unsaved editor buffer
alongside the saved-file index. `TestNativeSharedWorktrees` also requires an
ordinary source-only save to retain the same native keeper while advancing its
published generation, and requires a subsequent dependency-configuration
change to take the full keeper rebuild path.

The [indexed MCP service pilot](indexed-mcp-pilot.md) records matched native
controls, product process-tree measurements, and request-stage attribution.

On Linux, use `scripts/scale_indexed_mcp.py` with a prepared [shared-index fixture](shared-index-experiment.md),
its native oracle, and the matched broker, Go SDK, and backend. It runs independent
gopls, retained shared gopls, and the indexed MCP CLI over the same query pairs.
Select `--arms indexed-mcp indexed-batch independent-gopls` to compare two
MCP calls with one batch and the same native query pair.
For the [independent reference](shared-engine-qualification.md#independent-gopls-control),
select `--arms independent-gopls` alone with `--max-reference-load1` on
Linux or macOS. This checks cache isolation and records the load just
before the first client starts. Keep the same limit on resume.
If the Linux cgroup's OOM kill count changes during an observation,
`scale_indexed_mcp.py` saves the failed observation and stops before
starting another arm or repetition. The count covers the whole cgroup.
Check memory pressure and use a new output file for the next run.
`--resume` preserves the failed record and exits unsuccessfully.
For long runs on either host, keep the prepared repository, oracle and
output outside directories subject to periodic cleanup. If Git cannot
remove a diverged checkout, the driver tries the remaining checkouts and
names the ones it could not remove. A setup or measurement failure stays
the primary error. A cleanup failure alone also fails the command.

For a separate target comparison, pass the same `--analysis-target`, such as
`darwin/arm64`, to `shared_index_oracle.py prepare`,
`shared_index_oracle.py oracle`, and `scale_indexed_mcp.py`. The fixture and
oracle record the target, and the benchmark checks the reported scope of each
indexed response. The default commands retain the frozen Linux-amd64 profile.
The [analysis target measurements](indexed-target-measurements.md) document a
matched-scope small fixture run for all five targets.
Indexed MCP also supports explicit and discovered `go.work` selections with
multiple main modules. For workspace-specific reproduction, set
`GOPLSD_QUALIFICATION_MANIFEST=research/qualification/go-work-corpus.json`
for the fixture, independent oracle, and replay commands. Select
`--variant membership` to replace the last identical worktree with one that
selects an extra module. The frozen single-module qualification uses its original
manifest. See the [indexed workspace measurements](indexed-go-work-results.md).
`TestNativeIndexedVendorMatchesNative` compares both single-module and workspace
vendor mode with native gopls under the same profile. It covers directory
filters, a saved vendor edit, and diverged linked worktrees. Run the three
`TestIndexedMCP` vendor and profile settings tests for checkout protection,
symlinked vendor trees, and explicit profile refusals. The
[vendor profile report](indexed-vendor-results.md) includes the measured
workspace comparison and reproduction commands.
Add `--index-tests` to register a test-inclusive indexed profile. Direct gopls
arms keep their ordinary unfiltered test scope, so attach, memory, and edit
costs are comparable to the expanded indexed graph. Omit the flag for the
frozen non-test workload used by the existing acceptance tables.
The [test-variant report](indexed-test-variants.md) records correctness,
resource, and observable-edit evidence for that profile.
Add `indexed-snapshot` to measure explicitly versioned reads. Its first
batch verifies the current inputs and obtains the token. The warm burst reads
that version. The save workload discards the token after writing and measures
the verified answer from a new version.
The mixed workload adds one live editor with an unsaved buffer to each arm. The
measurement covers the product processes and their descendants, including the
MCP and editor launchers. Raw samples, topology checks, and failed runs are
preserved in JSON. Use `--extended` for 10 active worktrees under raised service
limits. Record the default-limit run separately.

```sh
python3 scripts/scale_indexed_mcp.py ptah --prepared "$fixture" --oracle "$oracle" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" --go "$go" \
  --contexts 1 5 10 --extended --output "$output"
python3 scripts/scale_indexed_report.py "$output" --summary "$summary" --figure "$chart"
```

The second public qualification corpus is `golang/tools` at the revision in
`research/qualification/open-corpus.json`. The overlay manifest fixes its
license, query, edit variants, Go version, and private-backend revision without
changing the original Ptah manifest. Prepare it and its independent gopls oracle
with:

```sh
export GOPLSD_QUALIFICATION_MANIFEST=research/qualification/open-corpus.json
python3 scripts/shared_index_oracle.py prepare x-tools --prepared "$fixture" --go "$go"
python3 scripts/shared_index_oracle.py oracle x-tools --prepared "$fixture" \
  --backend "$backend" --go "$go" --output "$oracle"
```

The [campaign source pins](../research/qualification/acceptance-sources.json)
are separate from the historical Ptah and x/tools inputs. To fetch a source
pin into a disposable directory and record its checked Git blobs and tracked
file counts, run:

```sh
python3 scripts/shared_index_oracle.py prepare-source ptah-current \
  --prepared "$fixture" --go "$go"
```

`--source` can point at a local Git repository containing the pinned commit.
`source.json` records the [campaign query catalog](../research/qualification/acceptance-queries.json)
digest and resolved positions. Preparation requires at least twelve unique
queries across four package directories at each pin. It verifies tracked files,
module roots, and unique token anchors before computing byte and UTF-16 offsets.
Profile setup, dependency caches, and the native oracle are separate stages.

Acceptance records bind the shared manifests per corpus, not per file.
`sourceManifestSHA256`, `queryCatalogSHA256`, and `profileManifestSHA256`
hold the SHA-256 of one corpus's effective configuration in
[acceptance-sources.json](../research/qualification/acceptance-sources.json),
the query catalog, and
[acceptance-profiles.json](../research/qualification/acceptance-profiles.json).
That configuration is the manifest reduced to the corpus's own entry. It
keeps every other top-level setting, such as `format` and the profile
`defaults`, because those apply to every corpus. The digest covers canonical
JSON with sorted keys, so whitespace and key order do not count. In the same
way, `controlsManifestSHA256` binds one entry of
[acceptance-controls.json](../research/qualification/acceptance-controls.json)
and its shared settings. A control also records the source, query, and
profile digests of its corpus. Records that cover several corpora keep a map
from each covered corpus to its digest. Suite, calibration, and native host
reports use `sourceManifestSHA256ByCorpus`, `queryCatalogSHA256ByCorpus`, and
`profileManifestSHA256ByCorpus`. The plan reducer behind `campaign-report`
records `sourceManifestSHA256ByCorpus` for the corpora of its applicable
cells. A performance replay checks only the corpora that its plan cells and
recovery controls use.

An edit to one corpus's entry therefore invalidates only that corpus's
prepared sources, profile specs, oracles, plan cells, and reports. An edit to
a shared setting invalidates every corpus, and an edit to one control
invalidates only that control's evidence. Adding a corpus or a control leaves
the existing records valid. Records prepared before this binding carry
whole-file digests and are refused as `BLOCKED`, so prepare each corpus again
once. Bind new records with `scale.manifest_entry_digest`. A repository test
fails if a script digests one of these manifests whole.

Before a new test-excluded probe uses a native oracle mirror, verify that
removing the selected `_test.go` files preserves the production package and
replacement graphs, source bytes, and embedded or other non-Go inputs. This
requires two owned trees and a scope JSON with `original` and `mirror`
sections. Each section supplies `roots` keyed by `checkout` and any declared
replacement names, `patterns` for its `go list`, and `workspace` as an
absolute `go.work` path or `off`. The shared settings are `target`, `tags`,
`cgo`, `moduleMode`, and an absolute prepared `moduleCache`.

```sh
python3 scripts/shared_index_oracle.py verify-mirror --scope "$scope_json" \
  --go "$go" --output "$mirror_proof"
```

The comparison uses offline Go download settings. A graph change yields
`BLOCKED`, including when the removal changes a production `go:embed` input.
A `PASS` records the removal manifest and establishes only that the mirror
represents the declared scope. Product answers still need independent native
LSP comparison.

`campaign-oracle` records the independent private-gopls answers for the
explicit `--query` identifiers in a profile. It takes the scope JSON, the
`--prepared` source directory, the declared `--backend` and `--backend-manifest`,
and the selected `--go` and `--output`. Set `indexTests` explicitly. A
test-excluded run verifies the mirror before opening LSP. Test-inclusive runs
read the unmodified fixture. Oracle output contains exact UTF-16 ranges
relative to the declared source, dependency, and SDK roots. Missing answers or
locations outside `go list`'s selected files block the oracle. The output is
the expected navigation input for the broker comparison.

`campaign-replay` takes the same source, scope, backend, and SDK inputs, plus
`--broker`, `--oracle`, and `--frontend`. It starts an owned broker and checks
the observed MCP catalog for `indexed`, `hybrid`, and `native`. The `indexed`,
`hybrid`, and `lsp` lanes also compare exact navigation ranges against the
oracle. The LSP lane requires a test-inclusive oracle profile. An oracle or
fixture preflight error blocks the cell. An unexpected refusal or semantic
difference fails the cell. Each lane verifies the checkout contents before
and after the request sequence.

Set `captureNativeCatalog` to true in a default native profile to collect
the independent MCP schema reference. The hybrid lane uses the repo's
admitted catalog. Native MCP catalog validation reports a `tool-catalog`
check. Definition and reference results come from the navigation lanes.

Run the short pinned controls on Ptah and Tailscale with:

```sh
python3 scripts/shared_index_oracle.py campaign-smoke --go "$go" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --timeout 180 --output "$smoke_report"
```

The smoke driver prepares source and dependency caches before opening
either offline connection, then removes its owned temporary directories.
It checks the released Ptah SQL parser and the target-specific Tailscale
definition. Its results cover those two probes.

After `prepare-source`, select a profile from
[acceptance-profiles.json](../research/qualification/acceptance-profiles.json).

```sh
python3 scripts/shared_index_oracle.py prepare-profile --prepared "$source" \
  --profile tools --go "$go" --directory "$profile" --timeout 600
```

New campaign profiles pin the analysis SDK to Go 1.27.5. Prepare fresh
scopes and capture their oracles with that SDK before calibration. The
profile digest includes this pin. Older results retain their original
SDK, profile, and oracle digests. Source manifests still describe the
toolchain declarations in the pinned repositories.

The command requires the profile's pinned SDK and creates a module cache in
the new profile directory. It records the selected main module directories,
Go package counts, selected source file counts and bytes by root, exact query
IDs, and checkout proof in `preparation.json`. On success, use the generated
`scope.json` and recorded query IDs with `campaign-oracle`. The workspace-vendor profile lists all
selected main modules. Profiles labeled `anchor-packages` list the anchor
packages and their local dependencies with the corresponding directory
filters. Use the same frozen scope for replay. A profile that cannot produce
its selected graph offline or include its frozen anchors is blocked during
preparation. Profiles with pinned definition files also require the oracle to
resolve to the declared root and file. This checks released Ptah dependencies
and the etcd workspace module against their respective source roots, and binds
Prometheus and Tailscale definitions to the source file selected by the profile.
The Tailscale profiles use the stock Go SDK and distinguish both the atomic
rename implementation and the build-tag-selected `buildfeatures.HasSSH`
declaration. Preparation, the independent oracle, and replay also record
whether the selected `feature/condregister` package includes `maybe_ssh.go`
and imports the SSH feature. Both are excluded on Windows and under
`ts_omit_ssh`. The Windows profile uses the Windows atomic-file test anchor,
and the Linux and macOS profiles use the Unix test anchor. The source fixture applies a pinned patch to the tsnet SSH
example and test before read-only preparation. It excludes those two files
with the same tag that excludes the feature they import, so the complete
module can load under `ts_omit_ssh` with tests enabled.
The Prometheus profiles use the committed five-module `go.work` and a pinned
checksum file generated by the selected SDK. Source preparation installs that
file before the read-only checkout checks begin. Profile preparation checks the
whole workspace graph offline, including packages outside the query catalog.
Modules with only inactive tool files remain in the workspace. The profiles pin
both `labels.Labels` and `labels.ImplementationName` to the implementation
selected by the tags and verify navigation into the generated PromQL parser.
The test-excluded string-labels profile queries a verified mirror and requires
an explicit indexed and hybrid refusal for the original test-file probe.
The Kubernetes profiles use the committed 36-module `go.work` in vendor
mode. The archive verifier checks the main-module count reported by both
navigation frontends against the pinned workspace. Scheduler definitions
resolve to staging API, apimachinery, and
client-go files, including the generated `Pod.DeepCopy` declaration. One
scheduler probe resolves to the vendored klog source. A query originating
in that vendor file must return `unsupported_index_query` through the
indexed frontend. The test-excluded profile keeps the full main-module
scope, verifies the production graph in a test-free mirror, and requires
both indexed and hybrid to refuse the original test-origin probe. The
separate staging API profile selects `core/v1` in the `k8s.io/api` module
with `GOWORK=off`. It keeps the local apimachinery replacement and checks
that a generated method resolves `runtime.Object` in that sibling module.
For an explicitly disabled workspace, the native keeper ignores gopls's
literal subscription to an out-of-scope ancestor `go.work`. The watcher
continues to enforce the resolved checkout and configuration scope.
Hybrid refuses test-file origins in the test-excluded indexed profile before
opening a native keeper.
The Cilium profile uses the upstream `osusergo` tag with the Linux target and
cgo disabled. Its probes pin generated Kubernetes and Swagger definitions and
the vendored Kubernetes `runtime.Object` declaration. Both indexed operations
must return `unsupported_index_query` from that same vendored declaration even
though the selected Go graph includes it.
Grafana's two workspace profiles load all 44 declared main modules and pin the
workspace logger and generated server definition files. The filtered profile
excludes `public/app/features` only. It blocks during preparation if the
exclusion intersects a main module, selected package, or SDK-selected build
input. Both workspace profiles declare a 768 MiB broker inventory budget. The
replay checks the daemon's effective limit before attaching. The logger-module
profile selects `pkg/infra/log` with `GOWORK=off` and the default budget.
The Hugo profiles resolve the same command call to `commands/deploy_off.go`
and `commands/deploy.go`. Each records the checkout-relative paths and bytes
of the production WASM files selected by the SDK's literal embed patterns in
`internal/warpc`. The oracle and replay must agree on those inputs before the
navigation cell can pass.
A selected Go file may be a symlink, as in the etcd examples. Navigation
normalizes its location only when the package graph listed the same link to
the same physical file within one declared root. For local replacements and
test-excluded mirrors in module mode, preparation also verifies that the complete
module metadata graph is available offline. A workspace checksum overlay keeps
that check read-only.

Use `--native-preflight` when you also intend to replay the native MCP catalog
or the broker's LSP connection. Those frontends verify whole-module package
metadata during attach. The profile report records their offline preflight
separately so unavailable native inputs do not erase indexed probe coverage.

For `x-tools-current/tools-without-tests`, preparation also constructs an
owned mirror and verifies that removing the selected tests preserves its
production graph. The proof records any removed packages made up entirely of
test files. Direct gopls answers the positive probes from that mirror.
The indexed broker reads the original checkout and must refuse the pinned
test-file probe with `unsupported_index_query`. The hybrid route must return
that same refusal for both definition and references. The report lists the
refusals separately. Native-workspace LSP uses its test-inclusive graph, so
its cell is explicitly inapplicable to this profile.

The go-ethereum profiles select the root module. Each profile separately
records the module path and declaration digest of `cmd/keeper`,
`cmd/keeper/mocks/bloomfilter` and `cmd/keeper/mocks/fastssz`. The driver
checks the pinned Git tree's module list and rejects any root selection
that includes Go files from those nested modules. Their own builds are
outside this comparison. The pure-Go and native cgo profiles
pin the definition files for `Ecrecover`, `SigToPub`, and `VerifySignature`.
The cgo profiles also verify navigation into `crypto/secp256k1/secp256.go`.
The host-native `ckzg` profile selects `kzg4844_ckzg_cgo.go`, and the default
profiles select `kzg4844_ckzg_nocgo.go`. All three verify the selected
`trusted_setup.json` embedded bytes.

The cgo profiles record the resolved C compiler's hash, version, and flags.
On macOS they set the Xcode SDK sysroot explicitly after resolving the Clang
shim. Before collecting navigation, they compile the crypto and KZG test
packages offline in a separate Go build cache. A compiler or header error
blocks preparation. Their strict indexed cells expect
`unsupported_index_profile` at initialization.

On Linux and macOS, an embedded hybrid connection for a cgo-only
route prepares its saved-file session during initial attachment. The
temporary lease ends before the catalog is available. The editor uses
the remaining startup time for the `initialized` notification and its
session identity check. Ordinary calls retain their request deadlines.
`TestEngineHybridCgoPreparesKeeperAtStartup` checks both the initial
context and the leases after navigation. The `TestEditorInitialized`
tests cover a slow initial load and exhaustion of the original budget.

The cold semantic checks of both cgo profiles on Linux amd64 and macOS
arm64 give hybrid, LSP and native MCP requests up to the client's existing timeout,
capped at 120 seconds. Building KZG from source in an empty private
cache can take longer than the 30-second service default, even with
the separate private gopls process. The replay records this override
in `serviceRequestTimeoutSeconds`. The normal service, measured warm
rounds, load-controlled comparisons and performance budgets are unchanged.
Hybrid navigation requires the native-workspace route and matches in-scope
ranges with the direct oracle. The standard-library dependency probe expects
`permission_denied` after the oracle confirms its target is outside the
profile's read roots.

Use `campaign-cell` to replay a packaged candidate for one cell in a frozen
plan. It takes the replay inputs plus `--plan`, `--cell`, `--archive`, and
`--raw`. It verifies the archive digest, source revision, target, and both
executables, then writes the cell record to `--output`. Record the scope
digest, frontend, host, analysis target, cache states, and seed in the plan.
Keep the raw command and cell artifacts private until publication review.

Reduce the recorded cell files against their preregistered plan with
`shared_index_oracle.py campaign-report --plan "$plan" --cell "$raw" --output "$report"`.
Only a complete `PASS` returns zero. The plan binds each applicable cell to
its candidate and fixture digests, profile, target, cache states, and expected
probes. Evidence with a different plan digest, an unexpected refusal or
fallback, or a missing required observation cannot pass.

Run the pinned semantic profile matrix against a native package. Give the
Linux campaign 16,384 file descriptors per process with `ulimit -n 16384`
in the campaign shell. The full Grafana dependency inventory can exceed
4,096 descriptors during attach.

```sh
python3 scripts/shared_index_oracle.py campaign-host-run --archive "$archive" \
  --sha256 "$archive_sha256" --revision "$revision" --go "$go" --output "$results"
```

The host run verifies the archive for the current host and runs each corpus in a
separate suite process. Each corpus leaves its `report.json`, plan, and
per-profile evidence under the new results directory. Its owned source,
cache, and runtime directories are removed before the next corpus starts.
The host summary is `host-run.json`. Pass `--stop-file "$stop"` to allow a
graceful stop between corpora. Creating the file marks the remaining
corpora `BLOCKED` after the active corpus finishes.
The report retains cells blocked in preparation or oracle collection. A
closed oracle protocol stream yields `BLOCKED`, and a closed candidate
protocol stream during replay yields `FAIL`.
The semantic campaign allows 120 seconds per preparation or protocol
operation. On macOS arm64, Grafana's committed and filtered workspaces
allow 360 seconds for cold graph construction, the offline native package
check, the independent gopls handshake and replay operations. An explicit
`--timeout` takes precedence. The native MCP and LSP semantic checks for
these workspaces set the service's initialization and request timeouts to
the operation budget, capped at 360 seconds, when the default would end
sooner. A replay checks the running broker's initialization limit through
`status` and records both overrides. The service defaults, calibration
runs and frozen performance budgets are unchanged.

Use `campaign-suite --corpus x-tools-current` with the same archive, digest,
Go, and output arguments for one complete corpus. Use `campaign-suite
--profile x-tools-current/tools --frontend indexed` for a partial selection.
These commands cover semantic agreement on the running host. Performance
budgets and native multi-host qualification require separate evidence.

For a standalone archive, add the same three options to
`campaign-host-run`, `campaign-suite`, the calibration and the frozen replay.
The private gopls supplies the independent answers. The candidate runs from
a directory containing only the broker. The verifier checks the digest
reported by the service and looks for a gopls process below it on both
accepted and refused sessions.

```sh
python3 scripts/shared_index_oracle.py campaign-host-run \
  --archive "$engine_archive" --sha256 "$engine_sha256" --revision "$revision" \
  --engine --oracle-backend "$gopls" --oracle-backend-manifest "$gopls.manifest.json" \
  --go "$go" --output "$results"
```

For a single `campaign-cell` or `campaign-replay`, keep the existing
`--backend` and `--backend-manifest` arguments for the independent oracle
and add `--engine`. Use `campaign-host-report --engine` to combine the host
records. It checks the arm on both hosts and requires all corpora on each
host to agree on the archive, broker, oracle and SDK. Each platform has
its own executables. The reports record `arm: shared-engine` and use
`backendSHA256` for the separate oracle. Omitting `--engine` selects the
native campaign throughout.

The Linux acceptance smoke job builds an unsigned standalone archive and
exercises all four frontends, repair, an unexpected admission and frozen
performance replay on a small local module. To run just these checks, set
`GOPLSD_TEST_ENGINE_ARCHIVE` to the ZIP and `GOPLSD_TEST_PRIVATE_GOPLS`
to a qualified backend beside its manifest. Set
`GOPLSD_TEST_RELEASE_ARCHIVE` to the matching native ZIP to exercise the
release package selection and the isolated oracle as well. Run
`python3 -m unittest discover -v -s scripts -p test_campaign_engine_package.py`.
The fixture's deliberately high and zero limits test the verdict logic.
Only the pinned corpus runs count toward the release measurements.

The raw records include request durations and samples of the owned process
tree. Use `--calibrate` to run only the independent private gopls oracle with
five additional identical navigation rounds. Its report records baseline
digests and timing and resource metrics. `--warm-repeats` sets the number of
additional rounds. The suite also calibrates the pinned recovery controls
with direct gopls. To retain its prepared profiles for later performance
cells, give the calibration a new private workspace outside the evidence
directory.

```sh
python3 scripts/shared_index_oracle.py campaign-suite --calibrate \
  --archive "$archive" --sha256 "$archive_sha256" --go "$go" \
  --max-reference-load1 "$reference_load_limit" \
  --keep-prepared "$workspace" --output "$calibration"
```

On success, `report.json` names the workspace and each baseline's prepared
source directory, scope, and oracle under `replayInputs`. Resolve `prepared`
and `scope` from `preparedWorkspace` and `oracle` from the evidence directory.
Keep the workspace at its original path, because the frozen scope names its
checkout and module cache. A calibration that returns `BLOCKED` removes the
workspace it created. Delete a successful workspace after completing replay.
The calibration also writes `performance-plan.template.json` for the
indexed profiles that accept navigation and the calibrated recovery
controls. Select the applicable cells and controls. Fill each
`budget.max` with limits for the recorded navigation metrics and each
`recoveryControls` entry's `maxFirstCorrectAfterRestoreMs` with its recovery
limit. Set `maxReferenceLoad1Before` in each navigation budget and recovery
control to the admissible starting one-minute load average for the reference
host. Add the plan's time-zone-qualified `frozenAt` after reviewing the
calibration and before starting candidate replay. Use the same native
package and reference host to replay that plan.

```sh
python3 scripts/shared_index_oracle.py campaign-suite --archive "$archive" \
  --sha256 "$archive_sha256" --go "$go" --performance-plan "$frozen_plan" \
  --calibration "$calibration/report.json" --output "$performance_results"
```

The report covers the selected navigation cells and recovery controls.
It keeps the frozen plan, calibration, and candidate traces alongside
their verdicts. A missing limit blocks the corresponding replay. Recovery
evidence includes the individual control plan and the measured time to
its first correct answer. To replay a recovery scenario independently of
the suite, use the standalone command below.

For standalone calibration, use `prepare-profile` and run `campaign-oracle
--calibrate` with every positive query planned for the cell. Freeze the plan
before timing the candidate. Use the same raw result as both
`campaign-cell --oracle` and `--baseline`. The cell checks its digest,
workload, toolchain, cache states, host configuration, and capture time. Both
arms record host load around the observation and start with separate empty
Go build caches after preflight. Calibration can use `--max-reference-load1`
to wait for host load to settle after preparation. Candidate navigation waits
at the same point using the frozen `maxReferenceLoad1Before` limit. Each wait
is bounded by `--timeout` and occurs before the navigation timer starts. The
frozen plan checks the starting load of both arms. The final load is diagnostic and
includes the workload itself. A missing load limit blocks the performance
measurement. Recovery controls wait for the same load ceiling before the
scenario starts, apart from the recorded interval from repair to a correct
answer. Both navigation traces must contain one timed response per positive probe
operation in the first round and in every frozen warm round. Missing or
repeated measurements block the result. Resource sampling continues after the
raw series reaches its storage limit. The report retains the CPU and memory
peak sample rows for the full trace. A clipped series cannot establish a
steady-state memory median. The semantic sweep carries no default
performance or recovery limits.

[Acceptance campaign](../.github/workflows/acceptance-campaign.yml) runs
the complete pinned semantic matrix on Linux amd64 and macOS arm64 on a
schedule or by manual dispatch. By default it runs the native package.
To check the embedded engine before signing, choose **Run workflow** on
the desired branch and select **Test an unsigned standalone ZIP with
private gopls as the oracle**. Each host builds the standalone ZIP at the
chosen revision, runs `campaign-host-run --engine`, and uploads its evidence
under `acceptance-engine-*`. The combined verdict is
`acceptance-engine-report/engine-campaign-report.json`. Release qualification
requires the retained lifecycle archives from its own run.

Both paths use the sequential driver shown above. The aggregate requires
every corpus on both hosts and checks that all reports on a host use the same
archive, executables, SDK, and fixture manifests. Each corpus retains its
prepared `source.json` with the checked Git blobs, file counts, fixture inputs,
and resolved query anchors. For each passing cell, the reducer checks that
record against the source pins and the cell's fixture digest. It checks the
prepared workspace roots, main module directories, Go package patterns, and
required offline native preflight against the pinned profile before recomputing
the probe results from the saved replay and oracle.
Test-excluded profiles must retain matching production-graph and removal
proofs from preparation and oracle capture, plus an unchanged mirror checkout. Refusal evidence must include the expected error and
fallback disposition for each pinned operation. Saved MCP navigation
evidence must report the expected scope, engine, profile key, and generation.
The host reducer also checks the captured MCP tool catalogs and schemas for
native, indexed, and hybrid cells against the same rules as live replay.
A passing release report requires the native matrix job to finish
successfully, even when both host artifacts are present. When a suite stops
before it writes a plan, its report retains the failure reason and marks the
applicable cells as `BLOCKED`. Missing host and corpus reports also produce
explicit `BLOCKED` cells. Pinned exclusions remain `NOT APPLICABLE`.
Release candidate qualification reuses this workflow with the archives
from the native package jobs. The release inventory records the semantic
matrix report's digest after matching both archive hashes. When standalone
distribution is selected, a second pair of jobs runs
`scripts/acceptance_release.py` on the retained packages and reduces the
results with `campaign-host-report --engine`. Keep the native
`campaign-report.json` and the separate `engine-campaign-report.json`.
Both are required for `release.py collect --include-standalone` via
`--campaign` and `--engine-campaign`. Collection and staging bind each report
to the manifests at the qualified revision. See the [release
procedure](releases.md) for the corresponding workflow inputs.

The native
qualification jobs also replay
short Ptah, Tailscale, and x/tools probes from each of the five extracted
packages and run the existing sustained workload. The release inventory
records the per-target smoke digests, including Tailscale's Windows-analysis
report. Collection and staging require the raw reports and check the archive
and executable digests, source pins, selected target, indexed tool catalog,
and oracle agreement.
The report includes expected and observed probe counts by corpus and profile.

The [mutation controls](../research/qualification/acceptance-controls.json)
run alongside the relevant indexed profiles. The x/tools control adds a
declared type error in an owned checkout and requires a direct gopls
diagnostic and an indexed admission error. The Kubernetes control checks the
pinned vendored definition on an open indexed session, then removes only the
`explicit` marker for the frozen klog version in `vendor/modules.txt`. The Go
SDK and private `gopls check` must report that exact vendor inconsistency.
Both a latest query on the open session and a new indexed attach must return
`workspace_load_failed`. The control restores the original file byte for byte
and requires the same definition through a new connection. Both controls
record the patch digest, restoration proof, and time to the repaired answer.
Run them individually with `campaign-control --control
x-tools-analysis-type-error` or `campaign-control --control
kubernetes-vendor-manifest-error` and the same SDK, broker, backend manifest,
and output arguments used by the smoke driver.

The `kubernetes-staging-live-edits` control uses separate linked worktrees
for the independent oracle and the indexed broker. It replaces a leaf
implementation, renames a public API and its frozen callers, and atomically
replaces a selected generated file. The native oracle is prepared before the
broker starts. Each edited and restored state must publish a new generation
of the same indexed context and return the oracle's exact ranges for the
entire positive profile and the added public API probe. The client splits
queries at the advertised batch limit and checks that every batch uses the
same generation. The control records type-check count changes, retries,
elapsed time, and owned process samples. Use `--warm-repeats 20` to record
warm p50 and p95 before the first edit and after the cache-preserving
restart. Each indexed warm sample is the sum of the batch wire times for the
complete positive query set. Steady memory is the median of whole-process-tree
samples in the warm interval. Peak memory and sampled CPU cover the lifetime.
The report names the memory measure and records missing or clipped samples. A verified checkout hint may finish publication within the
initialization budget while individual requests retain their request deadline.
The control waits for the observed successor after a request timeout, within
the scenario deadline. After the last restore it drains the artifact writer,
restarts the broker with the same store, and requires cache hits and the
original answers. The recovery budget for this control covers the slowest
first correct answer across its three restores.

For a recovery budget, first run the control with `--calibrate` and omit
`--broker`. The baseline repairs the same fixture and records the first
correct answer from an independent private gopls connection. Then freeze a JSON
plan with `format` set to `1`, the SHA-256 of the raw calibration JSON under
`baselineSHA256`, the broker's `candidateSHA256`, a time-zone-qualified
`frozenAt`, `maxFirstCorrectAfterRestoreMs`, and `maxReferenceLoad1Before`.
The runner checks the starting load of both arms and the recorded host
configuration, profile, SDK, backend, and fixture before timing the candidate. A semantic control without a frozen budget reports a blocked recovery
verdict alongside its semantic result.

```sh
python3 scripts/shared_index_oracle.py campaign-control \
  --control x-tools-analysis-type-error --go "$go" --backend "$backend" \
  --backend-manifest "$backend_manifest" --calibrate --output "$baseline"
python3 scripts/shared_index_oracle.py campaign-control \
  --control x-tools-analysis-type-error --go "$go" --backend "$backend" \
  --backend-manifest "$backend_manifest" --broker "$broker" \
  --baseline "$baseline" --recovery-plan "$recovery_plan" --output "$result"
```

`scripts/acceptance_restart.py` (#254) checks artifact-store restarts and
startup policy on one prepared profile with its independent oracle, the
inputs `campaign-replay` takes. Each scenario has its own verdict and runs
the broker in owned runtime directories. For every daemon lifetime it
records the store and type-check counters, the first correct answer, the
store's database and WAL bytes, and owned process samples:
- One lifetime fills an explicit store and drains its writer. Each restart
  then uses a copy of that store: full, half evicted, half corrupted, filed
  under unrelated keys, or with a stale package graph. Every restart must
  return the oracle's answers, and its `storeHits`, `storeMisses`,
  `storeErrors`, and stored-graph counters must show that it saw that state.
  A stale graph names an obsolete compiler export or omits a Go file from
  a source-only package. The current package listing must reject that graph.
  The service keeps a package graph only for a profile without settings, so
  a profile with `directoryFilters` reports the stale graph as not
  applicable.
- A non-private default store gives memory-only analysis with
  `artifactStoreUnavailable`. The next start uses the repaired store.
- An explicit store that is not private, or that another service owns,
  stops startup before the socket exists. The owning service keeps
  answering.
- A dependency from the resolved package graph is hidden in a copy of the
  module cache. The missing dependency fails offline with
  `workspace_load_failed` and leaves the cache unchanged. After the external
  repair, the same profile answers again. A profile without a module-cache
  dependency reports this scenario as not applicable.

- On macOS and Linux, the daemon is killed with SIGKILL while the driver's
  read is outstanding and a request is active, while a successor generation
  is validated but held before manager publication, while the store has
  queued saves held by a write transaction on the disposable artifact
  database, or after
  shutdown has withdrawn the listener of the still running daemon while
  queued saves drain. The queued-save and shutdown scenarios keep that
  transaction through SIGKILL and release it before restarting. The
  active-read result is blocked if the read completed before the signal;
  the queued-save result is blocked unless saves were pending immediately
  before it.
  The driver computes the edited checkout's digest
  before writing the edit. The successor crash enables a one-shot barrier
  only in that daemon's private runtime. Its marker identifies the validated
  new generation while `goplsd status` still reports the loading predecessor;
  the driver kills the daemon before releasing the barrier. A busy build slot
  alone does not prove that publication was interrupted. Each crash records
  the daemon's own exit code and requires SIGKILL termination.
  The interrupted client may give up but must not
  return a wrong answer. The daemon's own child processes must exit within
  30 seconds; cleanup kills only a process whose start time still matches
  the one recorded before the kill. A new daemon over the same runtime
  directory and store must open the store, restore no damaged payload,
  return the oracle's answers, and report a new backend epoch. A point that
  the run never reaches is blocked. Before attaching, the restart reads
  the original project registration and configuration through
  `goplsd project get`.
- The snapshot replay scenario first exercises a published snapshot token in
  its original generation. It then kills the publisher after its store drains,
  restarts with the saved registration and replays the old token. The broker
  must return `stale_generation` and still answer a fresh request from the
  restarted epoch.
- Between lifetimes, an added build tag that no source selects re-keys
  every package, so the restart must restore nothing. Adding an exported
  declaration or changing one embedded file in a disposable checkout makes
  affected packages miss where the unchanged restart hit. For the API edit,
  independent private gopls must see the added declaration and use as well as
  every original answer. A restart after the revert restores the original
  artifacts. A profile without an embedded input reports the asset case as
  not applicable.

- An explicit store on a full, dedicated small file system must leave
  memory-only analysis with an `artifactStoreUnavailable` reason. When the
  file system fills after the store opened, saves must fail and roll back
  while answers stay correct. The driver fills it before a client attaches,
  because the first load saves chunks while it runs. After space is freed, a restart must open the
  store, read no damaged payload, and save at least one artifact of its
  first load. A small file system cannot hold the first-load batch of a
  real corpus, but the persister commits a batch in chunks, so the chunks
  that fit are saved. If the first load failed some artifacts, the driver
  appends a comment to one query file in a disposable clone. The comment
  re-keys only the packages that compile that file. The driver records
  their batch, and whether the saves after the edit exceed the edit's own
  artifacts, which shows that the persister saved refused artifacts after
  a later successful commit. This evidence does not decide the verdict. On
  macOS the driver creates and detaches its own 48 MiB disk image.
  Elsewhere, pass an empty mount of at most 256 MiB with
  `--small-filesystem`, such as a container tmpfs; without one the scenario
  is blocked.

The pinned etcd workspace case removes `./api` from `go.work`. The independent
oracle verifies the remaining main modules and all saved navigation probes
with the removed module reachable as a replacement. The broker restarts over
the filled store with the saved registration and must report the reduced
workspace and the oracle's answers. Reverting the edit restores the original
workspace and artifact hits. With `--alternate-go`, a second supported
analysis SDK selects its own offline graph and supplies a fresh independent
oracle. The broker restarts with that SDK over the same store and registered
project. The alternate SDK must restore no primary-SDK package or graph,
and returning to the primary SDK must restore its original entries.

```sh
python3 scripts/acceptance_restart.py --prepared "$prepared" --scope "$scope" \
  --oracle "$oracle" --main-modules 1 --broker "$broker" --backend "$backend" \
  --backend-manifest "$backend_manifest" --go "$go" --output "$result"
```

To compare restart costs, use the same prepared scope and independent oracle
with a verified standalone archive:

```sh
python3 scripts/acceptance_restart.py --engine --archive "$archive" --sha256 "$archive_sha256" \
  --oracle-backend "$backend" --oracle-backend-manifest "$backend_manifest" \
  --prepared "$prepared" --scope "$scope" --oracle "$oracle" --main-modules 1 \
  --go "$go" --store-pairs --max-reference-load1 "$frozen_limit" --output "$paired_result"
```

Each of the five pairs alternates the order of the default store and
`--no-artifact-store`. Each arm starts from a separate empty build cache,
primes it in an unmeasured lifetime, and restarts in the same runtime with
the saved project. The timing covers startup through the validated first
attach and all its frozen queries. The report also records time to the first
correct batch, steady physical memory, peak DB and WAL sizes, and the index
restore and type-check counters. It applies the original 30% wall and CPU
savings and 110% steady-memory limit. Omitting `--max-reference-load1`
records diagnostic pairs with an explicit blocked reference verdict.
Use `--reference-wait-seconds` to allow more time for the fixed load gate
before each arm without changing its request timeout or timing window.
The [standalone restart evidence](../research/qualification/results/restart-engine-24e331a/README.md)
retains the recorded results and their input digests.

For a standalone-engine restart, replace `--broker`, `--backend`, and
`--backend-manifest` with `--engine --archive "$archive" --sha256 "$archive_sha256"`
plus `--oracle-backend` and `--oracle-backend-manifest` for the independent oracle. The driver
checks the running executable for each service lifetime and for an expected
startup refusal.

`scripts/acceptance_capacity.py` (#255) checks bounded overload with one
owned daemon per scenario. A prepared profile, bound to its oracle in the same way,
must answer correctly at the start, during and after each scenario. Each
answer must arrive within the default 30-second request budget without a
transient retry. Small owned Git fixtures fill the configured capacity.
They all use the same module path, so every answer must stay inside its
own fixture and every context identity must be distinct. A request counts
as released when the manager reports no pending request and no delivery
pin.
- With the default eight contexts, and again with `--raised-contexts`, the
  next attach after every context is leased must return `overloaded`.
  After one client disconnects, the attach must be admitted with the
  documented 250 ms retry spacing. The result records registered and
  resident counts and the time admission took to resume.
- One client first sends a seeded mix of definition and reference reads
  with one and then eight in flight. Every reply must be correct. It then
  pipelines 32 large reads past its pending budget. The excess must be
  refused as `overloaded`, every other reply must be complete, and every
  request must be released.
- `cancel-early` cancels reads as soon as they are sent. Each must get no
  reply, or a complete success that was delivered first, and never a
  `cancelled` error. A reply that arrives before the next read's reply
  counts too. The cancellation may arrive before admission. A run in which
  every reply wins the race is blocked.
- `cancel-held` uses an owned `go` wrapper whose GOROOT links to the real
  SDK and that holds `go list -deps` calls until the driver releases
  them. After a saved file is added, one read waits for the held rebuild
  and a second read queues behind it. Both are canceled. Neither may get a
  reply, both must be released while the rebuild is still held, and a
  later read must be correct. If the manager never admitted the held
  reads, the scenario is blocked.
- `disconnect-initializing` kills a client's frontend while the wrapper
  holds its first build. Until the build is ready the attach is a pending
  admission, not a client of the context, so the manager must report it
  pending while the build is held. After the kill, and before the build is
  released, that admission must be released with no client on the
  context. Nothing may stay pending or pinned, and a new client must then
  get a correct answer with at most one new package graph load.
- `hybrid-keeper` attaches `goplsd mcp --hybrid` with the wrapper holding
  only `go list -deps=true`, the package loader a native gopls keeper
  uses. With `--request-timeout 10s`, a held `go_search` must fail with
  `timeout` within that one deadline and be released. A second held call
  is canceled and must get no reply and be released while the load is
  still held. After the release, `go_search` must succeed, and the
  canceled call must still get no reply before that answer.
- A client that stops reading large results must not delay the responsive
  profile. Its requests must be released within twice the five-second
  slow-writer budget. Its stream must stay decodable: a result that misses
  the slow-writer deadline must end the connection, not run into the next
  frame.
- Malformed JSON must get a JSON-RPC parse error, as docs/contracts.md
  states, and the session must continue. A frame above 1 MiB must not be
  served, and the daemon must keep accepting new clients.
- For cold start, the same wrapper holds the first build. With
  `--request-timeout 10s`, the first attach must fail with `timeout` after
  the two-minute initialization deadline, not after the request deadline,
  and the daemon must stay up. After the release, two new `goplsd mcp
  --indexed` clients, the retry path docs/runtime.md documents, must each
  reach a correct answer within two minutes, in one context, with at most
  one new package graph load. The result labels this timing as injected,
  and the scenario needs `--timeout` of at least 180 seconds.
- `multi-project-search` registers three same-module fixtures, lists them
  with `goplsd_contexts` under `goplsd mcp --multi`, and removes the third
  checkout. `goplsd_search` must report the contexts in the supplied
  order, with each entry's own project and root. The two remaining entries
  must be completed with provenance, the removed one unsuccessful with a
  failure code, and `complete` must be false. A strict indexed batch that
  mixes a valid and an invalid query must fail as a whole.

A disconnect while a response is written is covered only through the
client that stops reading.

```sh
python3 scripts/acceptance_capacity.py --prepared "$prepared" --scope "$scope" \
  --oracle "$oracle" --main-modules 1 --broker "$broker" --backend "$backend" \
  --backend-manifest "$backend_manifest" --go "$go" --output "$result"
```

To check the standalone archive, use the same prepared profile and oracle.
The oracle's private gopls and manifest identify the reference answers.
Only the extracted broker serves the workload. For every selected scenario,
`engineChecks` records the service name, phase and broker digest before
the first client connects and after the last client disconnects. Both
checks require the embedded engine and zero gopls descendants. The
runner rechecks the ZIP, broker, reference tools and Go SDK before
reporting a pass. These checks cover overload behavior, separate from
the paired latency and memory measurements.

```sh
python3 scripts/acceptance_capacity.py --prepared "$prepared" --scope "$scope" \
  --oracle "$oracle" --main-modules 1 --engine --archive "$archive" --sha256 "$expected" \
  --oracle-backend "$backend" --oracle-backend-manifest "$backend_manifest" \
  --go "$go" --output "$result"
```

`scripts/acceptance_freshness.py` (#253) checks latest-answer freshness on
small owned Git modules with one owned daemon and an in-memory store. The
files on disk are the oracle: every use site asks for its definition, and
the declaration of `Aaa` asks for its references. After each mutation the
driver asks at once. A successful answer that differs from the files fails
the scenario. Transient errors are tolerated for the 30-second recovery
budget, and the correct answer must also arrive within it. Generations
must not go back within a context. A closed stream or a missing reply is
not a typed error.
- `source-mutations` covers these changes in order:
  - an ordinary write;
  - a same-size write dated five times the two-second window in the past,
    which only its new modification time reveals;
  - a same-size write that restores the size and modification time of a
    version younger than two seconds, which only the re-read of young
    files reveals (the step retries when the service answers too slowly
    to keep the file young, and is BLOCKED after five tries);
  - an atomic replacement;
  - file creation, rename and deletion, including a deleted reference;
  - a package directory move;
  - replacement of a generated file.
- `branch-switch` checks out and resets between two commits. One commit
  deletes a file with a reference and a declaration, and the other adds a
  declaration.
- `snapshot-token` keeps the token of a verified answer and edits the
  file. A read with that token must return its own answers with `fresh:
  false`, or fail with `stale_generation`, the refusal for a token that no
  longer names an available version. Any other error fails the scenario.
  It must never return the latest answers. The next latest read must
  publish a newer generation.
- `batch-generation` atomically replaces one file with one of two versions
  every 150 ms while asking 16-entry and one-entry batches. Each successful
  batch must hold exactly the requested number of results and equal one
  version in full. The scenario is BLOCKED if the writer made fewer than
  ten changes or no 16-entry batch succeeded.
- `worktree-reuse` removes a linked worktree and recreates the same path
  at another revision. The previous incarnation's handle must not answer
  and must fail with a retired-binding error, such as `stale_generation`.
  A new client must reach the recreated checkout under a new context
  identity.
- `local-replacement` edits a source file inside a local `replace`
  directory, then points the `replace` directive at another directory
  with the same module path. The same client must follow the source edit.
  The retarget changes the context, so the old client must not answer
  with the previous replacement and may only fail with a retired-binding
  error; a new client must follow it.
- `nested-checkout` adds a linked worktree of the same repository inside
  the checkout, on a branch whose only file imports the parent and has no
  `go.mod`. Go alone would load it as a package of the parent module. The
  parent's references must exclude it, an edit inside it must not change
  them, and a client attached to the nested worktree must not answer from
  the parent's module. Independent nested repositories are not discovered
  as exclusions and are not part of this scenario.

The real-corpus profiles, `go.work` membership changes, checksum repair,
symlink aliases, and the Linux journal lanes are not covered yet.

For a standalone build, the driver verifies the ZIP and extracts the broker
into its own directory. The fixtures supply the expected answers, so this
run needs no external gopls. Each of the seven scenarios checks the running
engine digest and its process tree before attaching clients and after they
disconnect. The report binds the archive, broker, revision and SDK.
Persistence stays off in both modes.

```sh
python3 scripts/acceptance_freshness.py --engine --archive "$archive" \
  --sha256 "$sha256" --go "$go" --output "$engine_result"
```

For the native control, supply both private backend files.

```sh
python3 scripts/acceptance_freshness.py --broker "$broker" --backend "$backend" \
  --backend-manifest "$backend_manifest" --go "$go" --output "$result"
```

`scripts/acceptance_overlays.py` (#252) checks editor overlays, guarded edit
proposals and hybrid fallback on small owned Git modules, with one owned
daemon per scenario or interruption case. Scripted LSP editors connect
through `goplsd lsp --client-name`. MCP clients attach with
`--editor-session`, and
saved-file agents use `--indexed` or `--hybrid`. Expected answers follow
from the files and from the unsaved text the harness sends. A successful
answer that differs fails at once. Transient errors are tolerated for the
30-second recovery budget.
- `overlay-isolation` gives editors A and B conflicting unsaved versions of
  one file. A sibling worktree C has a different saved patch. Each editor and
  its attached agent see their own version, saved-file agents see the disk,
  and C sees its own checkout. The checks repeat after A saves while B stays
  unsaved. B then discards and reopens its document and must converge to the
  disk. An overlay that B creates, renames and deletes stays in B.
- `edit-proposals` requests a rename and an extract-to-new-file proposal from
  editor A, plus a rename through A's attached agent. Open documents must
  carry the editor's version, closed files a null version, and every URI,
  including both ends of a file rename, must stay in the checkout. Only text
  edits and file creation are expected. Requesting a proposal must not change
  any file. The harness applies each proposal, checks that the source builds
  and that the editor follows it, then restores the fixture. The stale
  control asks for the extract command and at once inserts a line above the
  declaration. gopls computes the proposal from the earlier version. The
  callback must carry that earlier version, which lets the editor reject it,
  or the broker must refuse it. A callback labeled with the current version
  whose edit still targets the old position fails the scenario. Then up to
  ten attached `go_rename_symbol` calls are each raced by a buffer change
  after a growing delay. goplsd must refuse at least one with `not_ready`,
  every other call must return its proposal, and nothing may be written.
  Any other ending, even in another attempt, fails the scenario. The
  scenario is BLOCKED if no attempt produces a stale proposal or no race
  reaches the refusal.
- `edit-scope` renames a symbol of a replaced dependency outside the
  checkout through the editor and through its attached agent. The editor's
  rename must fail as a whole with the guard's -32603 workspace/version
  validation error. The agent renames a field of a checkout type that embeds
  the dependency's type, whose proposal reaches the dependency, and asks to
  rename inside a dependency file. goplsd must refuse both with its own
  `permission_denied`, and nothing may be written. gopls v0.24.0 renames a
  qualified imported symbol at the wrong position, so the control does not
  use one. If gopls fails the embedded-field rename itself, the guard was not
  exercised and the scenario is BLOCKED.
- `reconnect` closes editor A. Its attached agent must fail with
  `stale_generation`, and its expired handle must not attach, while B's agent
  is unaffected. A reconnected A gets a new handle. After `goplsd backend
  restart`, the old agent and handle fail, the editor is disconnected, and a
  new connection gets a new backend epoch.
- `hybrid-fallback` compares a supported definition, which must stay
  indexed, with references from a constraint method, which the index refuses.
  With tests included, the fallback must agree with the same service's LSP
  session, with and without the declaration. It must report the profile's
  test scope, target, and expected engine (`goplsd-engine` or `native-gopls`).
  With tests excluded and test files present, the explicit
  `unsupported_index_query` must remain.
- `hybrid-interruptions` holds the fallback keeper's package load with the
  Go barrier. Both modes test cancellation and an eight-second service
  deadline that must report `timeout`. The native mode also kills the owned
  backend process under the same deadline. The barrier holds the replacement
  backend's load again. A kill must return `backend_failure` or `timeout`.
  The embedded engine has no separate process to kill, so the third case
  closes the loading context. The held request and the old client's next
  call must return `stale_generation`. A fresh client must recover. In every
  case the pending work must be released, no success may arrive after the
  barrier opens, and a later fallback must return the two expected references.
- `strict-batch` sends a strict batch that mixes a supported and an
  unsupported query through hybrid and through `--indexed`. Each batch must
  fail as a whole with a typed error. A hybrid client that only uses the
  index must hold no native context.

For a standalone build, the driver verifies the archive, starts the isolated
broker with package sharing, and checks its executable digest and process
tree before and after each of the nine service lifetimes. The saved files
and scripted editor buffers supply the expected answers. These fixtures
do not qualify a real repository or measure fallback residency.

```sh
python3 scripts/acceptance_overlays.py --engine --archive "$archive" \
  --sha256 "$sha256" --go "$go" --output "$engine_result"
```

For the native control, supply both private backend files.

```sh
python3 scripts/acceptance_overlays.py --broker "$broker" --backend "$backend" \
  --backend-manifest "$backend_manifest" --go "$go" --output "$result"
```

`scripts/acceptance_soak.py` (#256) runs the two-hour mixed-project soak on
the prepared Kubernetes, Ptah, etcd and Tailscale profiles in one owned
service. Each profile must be rooted at its repository; a committed `go.work`
is found per worktree. The frozen plan has ten agents: three indexed on
Kubernetes; indexed, hybrid and native on Ptah; and indexed plus hybrid on
etcd and on Tailscale. A live editor shares the Ptah indexed agent's
worktree. Every agent owns a disposable worktree of its repository. The
worktrees start from a commit of the prepared checkout's exact bytes, so a
staged profile patch or an added `go.work.sum` is included, and the first
worktree of each project must match the oracle's checkout digest. The seed,
distribution, event schedule, derived service limits and the corpus
revisions, profiles, oracles and base commits are digested into
`plan.workloadSHA256`. The limits allow every planned context plus two
replaced worktrees with headroom, so normal load never evicts for capacity.
Setup attaches every client and checks the topology before the measured
window: nine indexed contexts and one editor. It then detaches everything,
idles like the final idle phase to record a baseline, and attaches and checks
again.
- Indexed agents send single queries and strict batches. Hybrid agents send
  index queries and native `go_diagnostics`. The native agent sends
  diagnostics. Every answer must equal the frozen oracle inside the agent's
  own worktree. Indexed answers must be fresh, and generations never go back.
- A saved edit only appends a comment, or every fifth time an exported
  function, so no oracle location moves. The next answer must carry a
  successor generation. A diagnostics event saves an undefined name, which
  must be reported, and then removes it again. A branch event switches to a
  committed variant and back.
- Every half hour each agent in turn reattaches, replaces its worktree with
  a new one, or detaches for the idle TTL plus two minutes. After the idle
  wait its context must be gone from `goplsd status`, and a removed
  worktree's context must be gone within the same time. The editor's agent
  only reattaches. An attached agent's context never changes outside these
  events.
- Every 30 seconds the editor inserts an unsaved line into the Ptah agent's
  churn file. Its definition must follow the overlay while the agent's saved
  answers stay on the oracle, and it must follow the disk after the document
  closes.
- Only `not_ready` is retried, for 60 seconds on any request and for five
  minutes after a lifecycle event; every retry is counted. Any other refusal,
  a timeout, a closed stream or a capacity eviction fails the run. Hybrid
  navigation that never falls back exercises native work only through
  `go_diagnostics`.
- If recovery cannot reattach an agent, the ledger records the original
  refusal. A tool call with no attached client fails as unsent and triggers
  recovery for later events. A closed stream still counts as a crash.
- A worker that falls behind may finish its events up to 15 minutes after the
  window. A planned event that never ran, or a client thread that died, fails
  the schedule gate.

Samples every minute record owned footprint or PSS, CPU, processes,
descriptors where readable, contexts, clients, backends, queues, index
snapshots and store files, and from `status` the broker's goroutines and Go
runtime memory classes. Samples distinguish live artifacts, recent artifacts
and hits from recent history when the broker reports those counters. Recent
artifacts cannot exceed live entries. They add no memory allowance.
After the window all clients detach and the
service idles for at least ten minutes and the TTL plus two minutes. Contexts,
editors and requests must be gone; backend processes are only recorded. Six
equivalent steady cycles follow (`--steady-cycles`, default 6). Each one
reattaches every client, replays the same frozen 30-minute plan (the
window's schedule generator over one cycle with the same seed, so an idle
eviction appears only where it ends inside the cycle), and idles in the same
way. The cycles have their own ledger and samples, so the window's
counts, throughput and resource series stay those of the two hours; a wrong
answer, a refusal or a dropped event in a cycle still fails the run. A
final sequence reattaches every client and is sampled once more. The
shutdown must leave no owned process (matched by start time, plus anything in
the broker's process group), no socket, and no file other than the
configuration, the store and the unlocked `broker.lock` and `backends.lock`.
`--store default` keeps the store under the runtime directory; `--store
memory` disables it. These are separate cells. `--runtime-parent` (default
`/tmp`) and `--work-parent` place the runtime directory and the worktrees;
keep both on a local disk, since tmpfs counts as memory. SIGTERM and SIGHUP
stop the clients and remove the worktrees and their branches; an interrupted
run is BLOCKED. The result records the host's memory and filesystem.

To run the soak on an embedded build, supply `--engine --archive FILE
--sha256 DIGEST --oracle-backend GOPLS --oracle-backend-manifest MANIFEST`
in place of the three executable options in the native example below.
The driver extracts the standalone broker into its own directory. Each
sample checks the active binary against the archive and looks for unexpected
gopls processes. A missing observation blocks qualification. A different
binary or any native delegation fails it. Each store mode needs a separate
reference for the same archive, SDK, oracle, and workload. The package smoke
test covers startup, sampling, and shutdown in both modes. Only the complete
two-hour run and its idle period provide evidence of sustained operation.

Memory, process and snapshot series are judged per 30-minute cycle against an
envelope frozen by `--write-envelope` from a reference run of the same plan
and the same release candidate. A reference can publish its envelope only
after cleanup, when every gate except resources has passed. All ten agents
and the editor must account for their work in the main window and each
steady cycle. A successful freeze leaves the resource verdict BLOCKED because
the reference cannot judge itself. The driver publishes the entire file
atomically and refuses to replace an existing envelope. Use separate paths
for the envelope, result and the result's `.pending` file.

Each limit adds an absolute floor of 64 MiB,
two processes or four snapshots, so ordinary variance between runs is not
growth. The envelope records its reference run: start time, store mode,
workload digest, memory metric, host facts, the broker's `version` output, the
broker, backend and manifest digests, and the corpus revisions. A judged run
must state the same workload digest, store mode, memory metric and host class
(target, processor, logical CPUs, filesystem, and memory in whole GiB); the
resource gate reports the reference it used. An envelope must limit exactly
memory, processes and snapshots, each with a finite, nonnegative slope,
plateau and idle maximum, and a run needs three cycle medians and an idle
value for each series. Anything less is BLOCKED; such a run freezes no
envelope, and its other gates still decide its status. The envelope's limits
are recorded with the verdict as the detection limits: with three cycle
medians, a drift below roughly 2% of the plateau per hour passes. Slow leaks
in the daemon are caught by the steady retention gate instead. After each
steady cycle the broker process's own memory may exceed its memory after the
window's idle by at most 32 MiB plus the growth of the index's reported
retained bytes, so growth that accumulates across cycles fails. The backends
are not part of it. Each idle point is the median of the idle's last three
samples that hold no context, editor or request and attribute the broker's own
memory. The samples are a minute apart; the settled sample at the end of the
idle is among them when it qualifies; otherwise the last three qualifying
samples before it are used.
Where fewer than three samples qualify, or fewer than six cycles reach their
idle, that gate is BLOCKED, even when `--steady-cycles` asked for fewer. A measured cycle above the
allowance fails the gate even when a later cycle was not measured. A cycle
that cannot attach its clients or measure its idle ends the cycles and
records a protocol failure under its error's category (a crash when the error
has none); the window's gates are still judged. Attach and warm-up traffic of
a cycle, and the final sequence, count only their failures. A broker that
died in a cycle also fails the final sample and detaches; these are recorded
and the cleanup and verdict still run.

The first run of this gate, on candidate 5293e1f2, judged one settled sample
per idle and three cycles (#256). The Linux broker failed on its third cycle,
40.6 MiB above the window's idle. Two of its four judged samples fell on
periodic work with no client attached: they showed eight or nine more
collections, twice the live heap and 15–24 MiB more PSS than the samples a
minute before. The pattern matches the gopls file cache collector, which walks
the whole cache every five minutes while the process is active. Without those samples the idle still
rose by about 7 MiB per cycle, in heap spans, profile buckets, unreturned free
pages and stacks. A median of three quiet samples removes the collector's
transient without lowering the allowance or subtracting any runtime class,
and six cycles show whether the remaining growth levels off. The cold-to-idle
growth below still compares single settled samples, so its results stay
comparable with earlier runs.

The reference is the idle after the window, not the idle after the warm-up.
The Go runtime keeps most of its metadata, such as span structures and
heap arena metadata, sized for the largest heap the process has reached; only
parts such as the collector's work buffers shrink again. A window whose peak
exceeds the warm-up's therefore leaves the idle broker larger without a
leak. In the first official runs of candidate c10e7266 the idle broker grew
53 MiB (Linux) and 87 MiB (macOS) from the warm-up to the window, while its
live heap stayed near 5 MB (#256). The result
therefore reports beside the gate, under `brokerMemory`, the cold-to-idle
growth (warm-up idle to window idle, with whether it stays within the same
allowance), the highest sampled broker memory of the warm-up (its two
topology checks and its idle), the window and each cycle,
and the live heap, goroutines, metadata and released bytes at every idle
point. These are reported, not judged; nothing is subtracted from the
measured memory. `--idle-probe COMMAND` runs a diagnostic command on the
broker at each settled idle, after the sample, with `{pid}` replaced by its
process ID, and stores the output in the log directory, for example
`vmmap -summary {pid}` on macOS. The command runs in its own process group,
which is stopped when the command exits, times out or is interrupted. A run without `--envelope`, a run shorter
than two hours, or one that never verified an overlay check and an idle
eviction is BLOCKED, not PASS.

```sh
python3 scripts/acceptance_soak.py --store default \
  --project kubernetes="$k8s_prepared,$k8s_scope,$k8s_oracle" \
  --project ptah-current="$ptah_prepared,$ptah_scope,$ptah_oracle" \
  --project etcd="$etcd_prepared,$etcd_scope,$etcd_oracle" \
  --project tailscale="$tailscale_prepared,$tailscale_scope,$tailscale_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --envelope "$envelope" --log-dir "$logs" --output "$result"
```

**Standalone candidates for the ten prepared scenarios.** Ptah, etcd,
x/tools, Kubernetes, Tailscale, Prometheus, Hugo, go-ethereum, Cilium,
and Grafana all accept the same candidate options. In the examples below,
replace the `--broker`, `--backend`, and `--backend-manifest` arguments in
the product command and any corresponding `--calibrate` command with
these arguments.

```sh
  --engine --archive "$archive" --sha256 "$sha256" \
  --oracle-backend "$backend" --oracle-backend-manifest "$backend_manifest" \
```

Use a clean standalone ZIP for the host and a separate private gopls for
the oracle. Keep the scope files, preregistered refusals, and independent
answers. Where the driver supports calibration, it verifies the package
and measures the oracle without starting the product. Freeze new budgets
for this broker before timing it. For Kubernetes, use navigation and
recovery plans bound to the extracted broker digest and give each
run a fresh log directory. The driver starts the isolated broker with
`serve --engine --share-packages`. At the start and end of each service
lifetime, `engineChecks` records the running binary digest and checks
for gopls descendants. Kubernetes includes the live edit and restart
checks. Grafana also checks during its process samples.
The driver rechecks the ZIP, broker, SDK, oracle, and oracle manifest
before reporting success or publishing a budget. In a `shared-engine`
record, `backendSHA256` identifies the oracle.

The packaged smoke test exercises startup and restart on all ten paths.
A full verdict still needs each project's prepared sources, independent
answers, frozen limits, and complete scenario results.

`scripts/acceptance_ptah.py` (#241) checks Ptah's released and local
nested-module workspaces. It takes the prepared Ptah source, the `released`
profile's scope and oracle, and the prepared scopes of the `provider-sdk`
and `sqlsyntax` profiles (`--provider-sdk-scope`, `--sqlsyntax-scope`). It
reads the frozen edits, queries, and expected definition files from
`research/qualification/acceptance-ptah-workspace.json`. Each nested scope
needs a passing `preparation.json` beside it that names the fixture's
profile, the prepared source's corpus and revision, and the scope's digest.
The scope itself must name the same profile, read the same prepared
checkout, use the released profile's target, and carry the current
catalog's per-corpus `profileManifestSHA256`. Any mismatch is BLOCKED before
an oracle runs, and the result records each nested scope's digest. It also
records the tools: under `tools`, the private gopls digest, its manifest's
digest and variant, and the Go executable's digest and `go version` output,
the same identity the oracle record is bound to; and the driver file's
digest as `driverSHA256`. `--output` must resolve, after symbolic links,
outside the prepared checkout and outside the driver's temporary directory
that holds both disposable worktrees, and its directory must exist and be
writable. Otherwise the driver exits with status 2 before it starts and
writes no result. The result is written to a new file in that directory
and then renamed over `--output`, so an existing file there is replaced,
never written through; a hard link to it keeps its bytes. If that late
write fails, the driver prints the status, the reason, and the error, and
exits with status 1.

Worktree A's workspace uses the checkout's `provider-sdk` and `sqlsyntax`
modules. Their `go.mod` files can require newer modules than the released
ones, and only their own profiles' caches hold those. The driver therefore
merges the three prepared module caches into one union cache in its
temporary directory. Extracted module files and zips are hard-linked, or
copied where a hard link fails; Go never writes them in place. The other
download metadata (version lists, `.info`, `.mod`, zip hashes and lock
files) is always copied, because Go edits version lists in place, rewrites
a missing or damaged zip hash in place, and opens lock files for writing.
A file that two caches hold with different bytes, a symbolic link, or an
interrupted extraction is BLOCKED. Version lists are merged. VCS mirrors
and the checksum database cache are left out because GOPROXY and GOSUMDB
are off. Any Go command that loads a module's packages can rewrite that
module's zip hash in place, so no step reads a prepared cache directly:
the released, workspace-removed, and nested-module selections, their
oracles, and the nested-module daemons read private copies of their own
profiles' caches, made in the same way as the union and recorded in
`moduleCacheCopies`. The driver checks that every prepared cache keeps the
same files with the same sizes, file identities, and modification times,
once before the product runs, where a change is BLOCKED, and again at the
end, where it is FAIL. Put the
temporary directory on the file system that holds the prepared profiles,
or the union and each copy is a full copy.

The driver adds two disposable worktrees at the pinned revision and runs
`go work init` offline in worktree A; the generated `go.work` must match the
recorded bytes, and Go must discover it in A only. Git runs without the
caller's `GIT_` variables, so a `GIT_DIR` exported during a bisect cannot
point it at another repository. Cleanup removes A and B by their exact
paths. A registration that a failed remove or add leaves behind is removed
by its path once the directory is deleted. The driver finds it in
`git worktree list --porcelain -z` by comparing resolved paths, so a path
with a newline or one that Git prints with forward slashes on Windows still
matches; the prepared repository's other worktree registrations, stale or
not, are left alone. Cleanup problems are recorded in `worktreeCleanup`.

The prepared caches still miss modules that A's workspace needs. In
workspace mode the local modules pull further root-module packages into
A's selection, and their tests can import modules that no catalog profile
selects. `prepare-profile` cannot prepare this ahead of time: it prepares
catalog profiles over the prepared checkout, while the workspace exists
only in the driver's disposable worktree, and its selection follows from
minimal version selection across all three modules. So after the
worktrees exist, and before any oracle reads A, the driver fills the union
cache online. It runs prepare-profile's dependency closure over A: the
directories of the local queries and of B's selection, with tests and the
profile's tags, using the online environment that `prepare-profile` uses.
That means Go's default proxy and checksum database, `GOFLAGS=-mod=readonly`,
and the union as `GOMODCACHE`. Go downloads exactly what those packages and
their tests need, and verifies it against `go.sum`, `go.work.sum`, or the
checksum database. Only `go.work.sum` may change in A; a change to any
`go.mod` or `go.sum` is BLOCKED. Go writes a zip under a temporary name and
renames it, which replaces the union's link and leaves the prepared file
alone; the metadata it may rewrite in place is already the union's own
copy, so a damaged zip hash that Go repairs changes only the union. A
linked file that still changes is BLOCKED. A network or verification
failure is BLOCKED and names the Go command. The result records that the
step ran online, Go's proxy and checksum settings, the commands, the
selected patterns, the modules added with the sizes of their `go.mod` and
zip files, and a digest of the final union inventory. The run needs network
access for this step only.

Everything after the fill runs offline. A whole-workspace
`go list -deps -test -e` writes any `go.work.sum` entries before the
baseline. Because it tolerates package errors, the fill's patterns must
then load with `go list -deps -test -pgo=off` and the profile's tags,
without `-e`. Those patterns cover every package the oracles and the daemon
load in A, so a missing module is BLOCKED here rather than in an oracle.
For local replacements the resolver queries the SDK's selected graph.
In workspace mode it usually requests metadata only for the declared
module prefixes. The fixture driver keeps the broader
`go list -m -json -e=false -mod=readonly all` preflight whenever `go.work`
or a member `go.mod` declares a local replacement. The result records those files, whether the listing
ran, the digest of `go.work.sum`, and the step that wrote it.

The workspace oracles and edit oracles for A read the filled union cache.
The nested-module oracles and their daemons read private copies of their
own profiles' caches, and B's oracles read a private copy of the released
profile's cache. One Git-discovered project with an empty `gowork` profile
serves both worktrees through one daemon, so the registration stays fixed
while A's workspace changes. That daemon has a single GOMODCACHE, the
union, which B reads as well. B's `go.mod` and `go.sum` still select the
released versions, a module version has the same bytes in every cache, and
B's answers are compared with its released-cache oracle, which must match
the qualified released oracle.
Private gopls answers every valid source state before the daemon starts:
- The root queries resolve to the released `provider-sdk` and `sqlsyntax`
  modules in B and to the local modules in A. Both lifetimes compare A and B
  with their oracles and report the module count.
- A body-only edit in `provider-sdk` must publish a successor generation
  with the edited oracle's answers while B keeps its context and answers.
  The goplsd rename proposal must equal private gopls's proposal, edit only
  the expected files, and give the renamed oracle's answers. A rename in B
  of a symbol declared in the module cache must not produce a proposal or
  change any file.
- An exported-API edit that breaks a consumer must give a typed
  `workspace_load_failed` refusal on the existing indexed connection and on
  new indexed and hybrid connections, without native fallback. After the
  repair a new connection must answer within `maxRecoveryMs`, measured
  from the repair to the arrival of the correct answer. Every recorded
  `elapsedMs` ends when the answer arrives, so it leaves out the client's
  shutdown and the trace's. Every MCP client the driver attaches must exit
  with status 0 within 2 seconds after its input closes; one that has to
  be terminated, or exits with another status, is FAIL after its answers
  are judged. The old connection may answer from the repaired state or end
  with a retired-binding error. The repaired bytes equal the pre-edit
  ones, so its answer must come from a later generation of the pre-edit
  context, or from the context that served the new connection; the result
  keeps the identity of each reply and the pre-edit identity as
  `residentBefore`. After the first retired-binding error it is watched
  for 10 seconds, even past the step's deadline, and no request runs past
  the end of the watch. It is asked again until then and at least once
  more, and every reply must be another retired-binding error or the
  current answer. A follow-up that gets no reply within the watch is FAIL;
  a later request still open when the watch ends is recorded as
  `unanswered` and ends the watch.
- Removing A's workspace returns it to the released answers, with the same
  rule for the old connection. The generated inputs must be removed, not
  rewritten: right after the removal and at the end of the run, a
  `go.work` or `go.work.sum` with other bytes is FAIL, and so is any entry
  left at either path, such as a directory or a dangling link. The result
  records the change kind of each path in A and, at the end, the generated
  paths that still exist as `remaining`. Before the restart, the first
  daemon's artifact saves must drain. A daemon that reports no store
  counters runs without its store writer, as when the store is unavailable,
  and is BLOCKED, as is a writer that was given no artifacts. A write that
  the writer failed or dropped is FAIL, even when no write succeeded. The
  result keeps the store counters in each case. A restart over the same
  store must report store hits and no store errors, and recreating and
  removing the workspace again repeats both switches.
- `provider-sdk` and `sqlsyntax` are opened as their own contexts with one
  main module. With tests, the answers must match the nested profiles'
  oracles; without tests, the test query must be refused with
  `unsupported_index_query` by indexed and hybrid navigation.

Errors after the oracles are captured are FAIL, including a guarded
checkout that changes. Before that point, such an error, a private gopls
proposal that differs from the fixture, or a toolchain or workspace the
driver cannot exercise is BLOCKED. Every error leaves a result file.
Diagnostics come from
private gopls, not `go_diagnostics`. Coverage and steady-memory medians and
a calibrated recovery budget are not covered yet.

Prepare the two nested profiles from the same prepared source with
`--native-preflight`. A's whole-workspace load reads every package of both
modules, not only the anchor packages of their queries. The nested contexts
also attach hybrid navigation with preregistered refusals, which the
campaign prepares with that preflight too.

```sh
python3 scripts/shared_index_oracle.py prepare-profile --prepared "$prepared" \
  --profile provider-sdk --go "$go" --directory "$sdk_profile" --native-preflight
python3 scripts/shared_index_oracle.py prepare-profile --prepared "$prepared" \
  --profile sqlsyntax --go "$go" --directory "$sqlsyntax_profile" --native-preflight
python3 scripts/acceptance_ptah.py --prepared "$prepared" --scope "$scope" \
  --oracle "$oracle" --provider-sdk-scope "$sdk_profile/scope.json" \
  --sqlsyntax-scope "$sqlsyntax_profile/scope.json" --broker "$broker" \
  --backend "$backend" --backend-manifest "$backend_manifest" --go "$go" \
  --output "$result"
```

`scripts/acceptance_etcd.py` (#243) checks etcd's nested roots, go.work
membership and local replacements. It takes the prepared etcd source with the
`committed-workspace` scope and its qualified oracle, plus the driver fixture
`research/qualification/acceptance-etcd-workspace.json`. The fixture freezes
seed probes on `client/v3/kv.go`, `server/etcdserver/api/v3rpc/key.go`,
`api/etcdserverpb/rpc.pb.go` and `client/v3/config.go`, the external API
sentinel, and the preregistered refusal codes. The seeds stay out of
`acceptance-queries.json`: a catalog change would invalidate every prepared
source. A seed whose anchor does not occur once at the pinned revision blocks
the run.

One Git-discovered registration has two profiles. `default` discovers each
worktree's own go.work and carries the scope's directory filters as a profile
setting, because filters are relative to the selected root. `client-off`
serves `client/v3` with `GOWORK=off`. Before the daemon starts, private gopls
answers every valid state with the same profile: the root workspace (the
catalog subset must equal the qualified oracle), the client lane, the lane
with its `go.etcd.io/etcd/api/v3` replacement pointed at an API copy outside
every worktree, and the workspace without its `./api` use entry. In that last
state the API module stays reachable through the nested modules' own
replacements, with 13 main modules. The SDK must also fail to load the
workspace with a hidden `tools/rw-heatmaps` module or with an empty
go.work.sum, and must select a sibling worktree's API module through go.work.

The scope's module cache holds the versions that MVS selects across the 14
workspace modules. `client/v3` with `GOWORK=off` selects its own, often
older, versions, so the driver prepares a module cache first. It builds a
union in its work directory under `TMPDIR`: extracted module files and zips
are hard links to the prepared cache, or copies where links fail, so keep
`TMPDIR` on the prepared cache's file system. Every other file under
`cache/download` is copied, because Go rewrites version lists, zip hashes
and lock files in place. VCS mirrors and the checksum database cache are
left out. The union is then filled online for the client lane only. In
`client/v3`, with `GOWORK=off`, `GOPROXY=https://proxy.golang.org`,
`GOSUMDB=sum.golang.org`, `GOFLAGS=-mod=readonly`, `GOTOOLCHAIN=local`,
`GOVCS=*:off` and no `GONOSUMDB`, `GOPRIVATE` or `GONOPROXY`, the driver
runs the gate's own `go list -m -json all` and whole-module
`go list -deps -test -e=false`, so Go downloads what the gate reads and writes
neither go.mod nor go.sum. This step needs network access to
proxy.golang.org and sum.golang.org; a failed fill blocks the run with the
failing command. The prepared checkout must be byte-identical afterward.
Every later step uses the union as `GOMODCACHE`: the offline gate, the
oracles, the calibration, the daemon and both registration profiles. Until
the union is deleted at the end of the run, every prepared file must keep
its path, size, mode, inode and modification time, and the download
metadata its bytes; a change is BLOCKED before the daemon starts and FAIL
after. The change time must hold too while the union is in use, so a file
overwritten with its old modification time is noticed. Another run that
links the same prepared cache moves it, so run one at a time. The result's
`moduleCache` records the prepared cache's inventory before and after (file
count, bytes, and a digest over paths, sizes and the `.mod`, `.info` and
`.ziphash` bytes) and the union's linked, copied and
metadata counts. Under `fill` it records the effective Go settings, each
command with its exit code and stderr excerpt, the module versions added
with their `.mod` and zip sizes, the union's inventory after the fill and
the checkout digest. `cleanup` names a union that could not be deleted.

Before an oracle reads a state, `go list -m all` and a whole-module
`go list -deps -test -e=false` must succeed offline for the root workspace,
the client lane, the removed-use state and the external replacement. An
unavailable test import blocks the run even outside the selected probes.
An overlay pins `go.work.sum` as in the product's guard, so a missing
checksum fails instead of being written. The external state must also pass goplsd's
whole-module native preflight, which its hybrid attach runs. Where a state
cannot be captured, its scenario is BLOCKED; for the prepared checkout the
whole run is.

The daemon then runs these scenarios. The prepared checkout stays read-only
throughout; every mutation happens in linked worktrees or in the external
copy.
- Root workspace: a kept session with warm rounds measures the first correct
  answer, warm p50/p95 and steady memory, and reports 14 main modules.
- Nested lanes: a separate client-lane session answers from its own context
  with one main module, and its `../../api` and `../pkg` replacements resolve
  inside the checkout. The root session answers the server probes; the driver
  opens no separate nested server root, because the frozen filters belong to
  the repository root.
- External replacement: after the retarget, the existing connection follows
  the new state before `--timeout` or fails with a retired-binding error.
  After the first such error it is asked again for up to 10 seconds, and at
  least once; any later answer from the previous configuration fails. A new
  connection answers from the external root. A one-line source edit in the external copy
  must publish a successor generation on the same connection. Hybrid
  `go_diagnostics` must show no sentinel error, and `go_rename_symbol` on the
  external file must be refused by goplsd with `permission_denied` and write
  nothing. With the replacement restored and the probe still present, native
  diagnostics report the missing sentinel and a new attach is refused with
  `workspace_load_failed`. After the probe is removed, the lane answers as
  before.
- Workspace membership: removing and re-adding the `./api` use entry follows
  the reconnect path. A hidden module gives `workspace_load_failed`, an empty
  go.work.sum `workspace_checksum_missing`, and both recover after repair.
- Sibling module: a go.work entry that selects the sibling worktree's API
  module is refused with `unsupported_index_profile`.
- Restart: with the replacement and the removed use entry still on disk, a
  second daemon over the same runtime, registration and store must answer
  every lane, report store hits and no store errors, and answer again after
  the states are restored.

The root and client-lane sessions on the prepared checkout are queried after
every mutation and must keep their contexts and answers. An attach refused
with the initialization `timeout` or `not_ready` is retried through a new
`goplsd mcp` process until `--timeout`, and the retries are recorded. An
attach, a read or native diagnostics that succeeds only after that deadline
fails. Each acceptance criterion of #243 is reduced from named scenario
verdicts; a criterion without passing evidence is BLOCKED.

Input checks, oracles and worktree setup run before the daemon starts; an
error there is BLOCKED. After that, only an explicit fixture or harness
precondition blocks; an unexplained error, a malformed reply or a change to
the prepared checkout is FAIL. Every outcome writes the result file. It
replaces an earlier file only once it is complete; if the file system refuses
it, the driver says so on standard error, exits with 1 and freezes no budget.
`--output`, `--budget-output` and `--log-dir` must be outside the prepared
checkout. Input digests and the host and toolchain are recorded first, and
`worktreeCleanup` lists linked worktrees and Git entries that could not be
removed. Entries of other worktrees stay, also when their directory is
missing. Performance needs
`--budget`, a JSON document with `format` 1, a time-zone-qualified
`frozenAt` earlier than the run's `startedAt`, the broker's
`candidateSHA256` and limits on `firstCorrectAnswerMs`,
`warmDefinitionP95Ms`, `warmReferencesP95Ms`, `peakSampledMemoryBytes`,
`steadySampledMemoryBytes` or `recoveryMs`. Without a valid budget, the
performance verdict, and with it the run, is BLOCKED; `semanticStatus` still
records the scenario verdicts. With one, a measured value over its limit
fails even when other metrics are missing, and one recovery or one daemon
lifetime's peak is enough. The driver starts no etcd cluster. On a host
with umask 002, set `umask 077` before the run.

The budget comes from an oracle-only calibration on the same host, run
before any candidate timing, as #240 requires. `--calibrate` runs the same
input checks, module cache preparation, oracles and worktree setup, then
times only the independent private gopls over the same filled union, with
the same profile, settings and warm rounds and with the candidate's metric
definitions: the first correct answer from process
start, the warm p95 of each operation, steady memory as the median
owned-process sample during the warm rounds, and peak memory as the highest
sample of every timed oracle process. Recovery is measured as for the
candidate: each of the three frozen invalid edits is applied and restored,
and the time runs from the restore to the complete correct answer of a new
private gopls; the slowest of the three counts. The timed runs share one
fresh build cache, as the daemon's sessions do. The daemon also starts with
an empty store and an empty gopls cache, so the root workspace oracle and the
recoveries after it share a fresh gopls cache instead of the one the
preflight oracles filled. The candidate also asks for native diagnostics of
the external probe, where its native backend loads the client lane beside
goplsd's indexes; the calibration times the same work with a private gopls
that starts with an empty gopls cache, opens the probe and waits for the
`diagnosing opened files` progress and every later diagnosis to end. Its
peak counts toward the memory budget. `--broker` is only digested and goplsd
never starts; `--budget` and `--log-dir` are refused.

The owner's rule freezes the budget automatically: time limits are twice
the oracle's value, memory limits 1.5 times, and the recovery limit twice
the calibrated oracle recovery, each rounded up to a whole millisecond or
byte. `--output` receives the raw calibration record: the tool, scope,
oracle and fixture digests, host facts, and every operation and memory
sample. `--budget-output`, which must not exist yet, receives the budget
with `baselineSHA256` (the SHA-256 of the raw record), `rule`, the oracle
values under `oracle`, the limits, `candidateSHA256` and `frozenAt` in UTC.
A calibration that cannot measure every metric is BLOCKED, exits non-zero
and writes no budget. Calibrate first, then run the candidate with that
budget:

```sh
python3 scripts/acceptance_etcd.py --calibrate --prepared "$etcd_prepared" \
  --scope "$etcd_scope" --oracle "$etcd_oracle" --broker "$broker" \
  --backend "$backend" --backend-manifest "$backend_manifest" --go "$go" \
  --output "$etcd_calibration" --budget-output "$etcd_budget"
python3 scripts/acceptance_etcd.py --prepared "$etcd_prepared" \
  --scope "$etcd_scope" --oracle "$etcd_oracle" --broker "$broker" \
  --backend "$backend" --backend-manifest "$backend_manifest" --go "$go" \
  --budget "$etcd_budget" --log-dir "$logs" --output "$result"
```

`scripts/acceptance_x_tools.py` (#245) qualifies the pinned
`x-tools-current` source: the root `tools` module, its test-excluded
`tools-without-tests` profile, and the nested `gopls-source` module, whose
`go.mod` replaces `golang.org/x/tools` with the parent directory. The
[fixture](../research/qualification/acceptance-x-tools.json) freezes the
added probes (a field, a method, an interface method, a nested import of the
parent module and a generic function), the UTF-8/CRLF and `//line` patches,
the parent edits, the mixed batch and the generated workspace. Before any
oracle or agent starts, the driver checks the prepared source, each
profile's `preparation.json` and scope digest, the native preflight of all
three profiles, the test-free mirror, the SDK, the backend manifest and
`git`, and reports a missing or stale input as BLOCKED with the command that
prepares it. It then captures every private-gopls oracle and resolves the
preregistered test-file refusals and the mixed batch, and only after that
starts one owned daemon per lane, each with its own log in the new
`--log-dir`. Edits happen in three disposable worktrees of the prepared
checkout; the prepared checkout and the mirror must stay byte-identical.
The worktrees are removed with their Git entries, and entries of other
worktrees stay, also when their directory is missing. `--output` and
`--log-dir` must lie outside the prepared checkout.
A client that gets the documented initialization timeout (`-32803` with
`timeout` or `not_ready`) is retried through a new `goplsd` process until
the deadline. An attach, a first read, an expected answer or a refusal that
arrives only after its deadline fails. Only the two-folder LSP client, which
must be refused at `initialize`, is started once.
- `root` answers the catalog and fixture probes through one indexed client
  with five warm rounds, then through 1- and 16-query batches. The driver
  checks each answer between the timed requests and keeps the files it has
  read, because goplsd revalidates every checkout file opened since the last
  request before it answers. The first pass
  waits out `not_ready` and `timeout`; the timings of a refused pass are
  recorded under `attach` and left out of the warm-round trace. The oracle
  must reach both a same-package and an external `_test` package file.
- `rootPositions` patches clone A while the prepared checkout's client stays
  attached: a CRLF file with non-ASCII text before a declaration, an
  identifier `passé𝔸`, and a `//line` directive before another declaration.
  Answers must equal the patched oracle with both `includeDeclaration`
  values and keep the physical location of the directive's declaration. On
  the indexed and hybrid tools, the identifier's first byte must answer a
  definition, and a byte offset inside its four-byte letter must be refused
  with a typed code and no fallback. The prepared checkout's context must
  keep its generation and answers. After the restore, `restart` stops the
  daemon once its artifact store drains and requires a new lifetime to
  answer from stored artifacts.
- `withoutTests` compares against the mirror oracle; a test file in those
  answers is BLOCKED. Each test-file probe must be refused with the code its
  profile preregisters on each of the indexed and hybrid tools, a strict
  batch mixing a supported and a test-file query must fail as a whole, and
  the next batch must return the latest answers.
- `nested` answers from `gopls/`; the oracle's nested import of
  `packages.Load` must resolve to the root context's declaration under the
  `repository` root, or the check is BLOCKED. A `goplsd lsp` client must
  match the oracle, and one that sends two workspace folders must get
  `ambiguous_context`.
- `parentEdits` edits `go/packages` in clone B while the nested client is
  attached. A body edit needs a successor generation with the edited
  oracle's answers. A renamed public API must give the frozen consumer
  diagnostic in private gopls and `workspace_load_failed`, without a
  fallback, on the resident, a new indexed, and a new hybrid client. After
  the repair the driver records the time to the first correct answer on a
  new client, and then judges the resident client as an existing client,
  where `workspace_load_failed` may also precede the answer.
- `workspace` writes a `go.work` for the root and `gopls` into clone C. Its
  module graph needs modules that neither profile's cache holds, so every
  step of this cell, its oracles and its daemon read a union cache in the
  driver's work directory. The union hard-links both prepared caches, except
  that every file under `cache/download` other than a zip is copied, because
  Go rewrites zip hashes, version lists and lock files in place. The driver
  then runs `go list -m -json all` and `go list -deps -test -e` over both
  modules once online, with `GOPROXY=https://proxy.golang.org`,
  `GOSUMDB=sum.golang.org`, `GOFLAGS=-mod=readonly` and
  `GOTOOLCHAIN=local`, which writes only the union and `go.work.sum`. The
  result records those commands, their exit codes, the module versions they
  added and the union's inventory digest. This fill is the driver's only
  online step, so the host needs access to the proxy and checksum database.
  gopls imports packages of the root module that the `tools` profile filters
  out, and goplsd refuses a selected package that needs an excluded
  directory. The driver therefore adds every checkout directory that the
  joined selection imports to the filters and patterns of both products and
  records them as `importedDirectories`.
  Before any oracle reads the workspace, the same two commands run again
  with `GOPROXY=off`; a failure or a package error is BLOCKED and names the
  command. The module caches of all three profiles are digested before the
  union is built and again after the last cell; a difference blocks the
  evidence criterion.
  The oracles must leave `go.work` and
  `go.work.sum` byte-identical to the bytes the product later receives. A
  new client must answer from two main modules before the existing
  root-only client is judged. After the files are removed, a new client must
  answer the root-only oracle before the existing workspace client is
  judged.
- `methodBoundary` loads the
  [method reference corpus](../research/qualification/method-reference-corpus.json):
  supported cases must match, the constraint-interface, function-local and
  anonymous-interface cases must be refused with `unsupported_index_query`,
  and hybrid singles may use only the native-workspace fallback.

An existing client passes when it answers the current state, possibly after
`not_ready` or `timeout`, or when it reports a retired binding
(`stale_generation`, `unknown_context` or `unavailable_root`). The first
such reply must arrive before the deadline. After the first retired code the
driver keeps asking for up to 10 seconds and at least once more; every later
reply must be a retired code or the current answer. An answer from the old
state fails.

The result maps each acceptance criterion of the issue to named cell checks.
A missing check is BLOCKED, never PASS. An error that ends a cell counts
against every criterion that reads the cell, also when it follows the cell's
last check. An error before the first product cell starts, including an
oracle that disagrees with the fixture and a guarded checkout that changes,
is BLOCKED; after that, an unexplained error is FAIL. A failure that a cell
confirmed stays FAIL when a later step loses its evidence. Every exit writes
the result file, which carries the input digests and host facts recorded at
the start of preflight and replaces an earlier file only once it is
complete. A worktree or an entry that cannot be removed is listed under
`cleanup` and blocks the evidence criterion. The first correct answer, warm
p50 and p95, CPU and memory samples, store counters, recovery time, and
coverage, refusal and fallback counts are recorded per cell. The performance
criterion is BLOCKED until `--budget` names limits frozen for this candidate
before the run: a JSON object with `format` 1, `corpus`, the broker's
`candidateSHA256`, a `baselineSHA256`, a `frozenAt` time earlier than the
run, and `max` values for `firstCorrectAnswerMs`, `warmDefinitionP95Ms`,
`warmReferencesP95Ms`, `peakSampledMemoryBytes`,
`restartFirstCorrectAnswerMs` and `recoveryMs`. A measured value over its
limit fails even when another limit or metric is missing. Every fixture and
catalog anchor occurs once in its file at the pinned revision; an anchor
that does not resolve blocks the cells that use it. Prepare the three
profiles with `prepare-profile --native-preflight`, and create the
`--output` directory first.

`--calibrate` freezes that budget from the independent private gopls before
any candidate timing, as #240 requires. It starts no `goplsd` and reads
`--broker` only for its digest. After the same preflight it selects the
`root` and `nested` lanes from the same profiles, scopes and initialization
settings as the oracles, and measures each metric the way the candidate
cells define it:
- one private gopls lifetime on `root` gives the first correct answer from
  process start, the warm p95 of each operation over the fixture's warm
  rounds, and the peak owned process-tree memory sample of that lifetime;
- after that process exits, a fresh private gopls on the same tree is timed
  from its start to the end of its first pass that equals the first
  lifetime. Private gopls has no artifact store, so only its own file cache
  in the lane's environment carries over, and the raw record says so;
- in a disposable clone, a resident private gopls on the nested lane answers
  the valid state and then the frozen invalid API edit; recovery runs from
  the restore to the end of its first pass that equals the valid state. The
  driver reports each file change through `workspace/didChangeWatchedFiles`
  and asks again every 0.2 seconds, like the candidate's repair probe.

The raw record (`--output`) holds the driver digest, the scope of each lane,
the input digests, host facts and every operation and process sample. The
budget (`--budget`) follows the owner's rule: time limits are twice the
oracle's measurement, the memory limit 1.5 times, and the recovery limit
twice the calibrated recovery, each rounded up to an integer. It records
`rule`, the `oracle` values, `max`, the broker's `candidateSHA256`, the raw
file's SHA-256 as `baselineSHA256` and `frozenAt`, and is the file the
candidate run reads with `--budget`. Both files must be new and lie outside
the prepared checkout. A calibration that cannot measure every metric writes
its raw record as BLOCKED with the reason, writes no budget and exits 1.
Calibrate on the host that runs the candidate, with the same broker binary,
then run the candidate.

```sh
python3 scripts/acceptance_x_tools.py --calibrate --prepared "$source" \
  --scope tools="$tools/scope.json" \
  --scope tools-without-tests="$tools_without_tests/scope.json" \
  --scope gopls-source="$gopls_source/scope.json" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --output "$calibration" --budget "$budget"

python3 scripts/acceptance_x_tools.py --prepared "$source" \
  --scope tools="$tools/scope.json" \
  --scope tools-without-tests="$tools_without_tests/scope.json" \
  --scope gopls-source="$gopls_source/scope.json" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --budget "$budget" --log-dir "$logs" --output "$result"
```

`scripts/acceptance_kubernetes.py` (#242) qualifies the Kubernetes staging
workspace from a `prepare-source` checkout at the pinned revision. It binds up
to three prepared profiles, each with its `campaign-oracle` result:
`staging-vendor` (the complete 36-module vendored workspace with tests,
required), `staging-vendor-without-tests` and `staging-api` (one staging
module with `GOWORK=off`). Before it starts, it checks that the pinned
profiles and the `kubernetes-vendor-manifest-error` and
`kubernetes-staging-live-edits` controls still have the shape it relies on.
A lane that is not supplied is BLOCKED, as is every criterion that needs it.
The prepared checkout must stay byte-identical. Every mutation happens in one
of two disposable detached worktrees at the pinned revision, outside the
checkout under the temporary directory. Each worktree must match the prepared
snapshot at start, and both are removed with their Git entries on exit.
Entries of other worktrees stay, also when their directory is missing. Each
scope must carry the refusals of its catalog profile, and `--output` and
`--log-dir` must lie outside the prepared checkout. Four daemon lifetimes
cover the story:

- The root daemon serves the product worktree and registers both vendored
  profiles. Every attach, including the test-excluded and hybrid ones, is
  retried through a new `goplsd mcp` process while initialize returns the
  retryable `timeout` or `not_ready`. The first read waits out the same two
  codes; a failed read is kept with its code and left out of the timing
  trace. One `--timeout` bounds all attempts of an attach, and another one the
  first read; a success after it fails. The full lane checks the catalog and asks every positive query,
  followed by `--warm-repeats` warm rounds. The preregistered
  vendor-origin query must be refused with `unsupported_index_query` and no
  fallback. Answers must equal the oracle and must not leave the vendor tree
  for the module cache. The context must report all 36 main modules, which
  `go list -m` confirms independently. The test-excluded indexed lane must
  get its own context. The hybrid lane runs only after an offline
  whole-module `go list` check. When inputs are missing it is BLOCKED with the
  remedy `prepare-profile --native-preflight`.
- While the full client stays attached, the frozen `## explicit` marker in
  `vendor/modules.txt` is removed. The SDK and the private gopls must report
  the frozen diagnostic, or the scenario is BLOCKED. The attached client may
  report `not_ready`, but its first other reply must be
  `workspace_load_failed`. It is then asked again for up to ten seconds, and
  at least once more. A later reply must confirm the refusal; `not_ready`
  alone does not. It may repeat the refusal or retire its binding
  (`stale_generation`, `unknown_context` or `unavailable_root`); any answer
  is one from the previous graph and fails. A new client must be refused with
  `workspace_load_failed`. After the file is restored, the worktree must
  match its baseline and the module cache must be unchanged, judged by the
  type, size, inode and times of every entry. A new client must
  match the oracle again and report all 36 main modules. The attached client
  is watched the same way. It may answer from the repaired graph, keep the
  load failure or retire its binding, and after a retired-binding error it may
  only stay retired or answer correctly. An answer from another graph, a reply
  outside the selected sources, an untyped error or a client still not ready
  at the deadline fails.
- The narrowed daemon serves `staging/src/k8s.io/api` in the prepared
  checkout as its own context. A narrowed scope whose roots lie outside the
  prepared checkout is BLOCKED. The context must report one main module and
  carry the narrowed label.
- The live-edits control captures its oracle on the second worktree. That
  oracle must agree with the supplied full-workspace oracle and with the
  frozen anchors of the control; a disagreement is BLOCKED before the replay.
  The control then replays the leaf, public API and atomic generated-file
  edits, and the restart with store hits, on the product worktree in two
  daemon lifetimes. The shared replay initializes each lifetime once, so a
  retryable `timeout` or `not_ready` from that initialize is BLOCKED rather
  than retried.

The result judges `mainModuleScope`, `crossModuleProbes`, `initialization`,
`vendorRefusals`, `oracleAgreement`, `pathContainment` and `lifecycleMetrics`
from the recorded sections, plus the prepared checkout guard, stage problems
and worktree cleanup. Cross-module
evidence comes from the oracle answers themselves: definitions that leave the
module of their query and references that span modules. The pinned
`zz_generated` definition must be among them. An attach that fails with a
code other than `timeout` or `not_ready`, or without a typed code, fails. So
does a timeout well before the 120-second budget, an attempt that waited more
than a minute past it, or a success well past it. Metrics are BLOCKED until the full lane's
first answer, warm p50/p95, CPU, peak and steady memory are recorded, along
with per-lane coverage and the edits' warm metrics. The recovery budget
applies only through `--recovery-plan` and `--baseline` from
`campaign-control`; without them the criterion is BLOCKED. `--navigation-plan`
limits the full lane's first answer, warm p95 of definitions and references,
and the peak memory. The peak is the highest of that lane and both lifetimes
of the edits. Prepare the full profile with `prepare-profile --warm-repeats`
equal to `--warm-repeats` and record its oracle with `campaign-oracle
--calibrate`: the same file is then `--oracle` and the baseline of the plan.
The plan names that file under `baselineSHA256`, the broker under
`candidateSHA256`, its `rule`, `frozenAt`, `maxReferenceLoad1Before`, and the
four limits under `max`. A plan that is missing, or was frozen for other bytes,
another host, other warm rounds, or after the run started, leaves the
criterion BLOCKED. A measured value over either budget fails even when other
metrics are missing. A wrong answer, a
missing refusal or a checkout changed while a daemon served is FAIL. A missing
profile, an oracle that disagrees with the worktree selection or the control,
or a host problem is BLOCKED.

The verdict follows the phase. Before a daemon starts, every error is
BLOCKED, including a guarded checkout that changed and an exception of an
unexpected type. Once a daemon serves, every error is charged to the
candidate and fails. A section that passed does not stay PASS when later
evidence in it fails. An error raised after every section of a stage
finished is kept under `problems`. One example is daemon descendants still
running ten seconds after shutdown: they are killed and fail the lifetime.
When the descendants cannot be listed, `orphanProcesses` is null and the
result is BLOCKED. A worktree or an entry that cannot be removed is recorded
under `worktreeCleanup` and is BLOCKED. Corpus, candidate, tool, manifest and input
digests and the host are recorded before the run starts. A result is written
in every case; when it cannot be judged or serialized, it is BLOCKED unless it
already failed. It replaces an earlier file only once it is complete. If the
file system refuses it, the driver says so on standard error and exits with 1. `--timeout` must leave room to observe the initialization budget.
Keep the temporary directory on a local disk with room for two Kubernetes
worktrees.

```sh
python3 scripts/acceptance_kubernetes.py --prepared "$prepared" \
  --scope "$vendor_scope" --oracle "$vendor_oracle" \
  --test-excluded-scope "$without_tests_scope" --test-excluded-oracle "$without_tests_oracle" \
  --narrowed-scope "$api_scope" --narrowed-oracle "$api_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --navigation-plan "$navigation_plan" --recovery-plan "$recovery_plan" --baseline "$recovery_baseline" \
  --go "$go" --log-dir "$logs" --output "$result"
```

`scripts/acceptance_tailscale.py` (#248) checks platform and feature-profile
isolation on the pinned Tailscale source in one owned service. Pass one
`--scope` and `--oracle` pair per prepared profile: `linux-amd64`,
`linux-arm64`, `darwin-amd64`, `darwin-arm64`, `windows-amd64` and `no-ssh`
(`ts_omit_ssh`). Before any agent starts, each profile is bound to its oracle
as in `campaign-replay`, Go lists its condregister membership again, and the
offline attach preflight must pass for its target and tags: `go list -m -json
all` when `go.mod` has a local replacement, then `go list -e -json ./...`. A
profile that is missing or fails this check is BLOCKED with the remedy
`prepare-profile --native-preflight`. The prepared module caches are then
linked into one shared cache, and each profile must pass the preflight again
and select the same files from it. Otherwise the profile keys would differ by
`GOMODCACHE` alone, and a key that ignored the target or the tags would go
unnoticed. The prepared checkout stays read-only under the guard, and
`--output`, `--budget-output` and `--log-dir` must lie outside it. Edits go to
disposable worktrees made from a commit of its exact bytes, and every worktree
must end with those bytes. The worktrees are removed with their Git entries on
exit. Entries of other worktrees stay, also when their directory is missing.
Cleanup problems are recorded in `worktreeCleanup`.

The `checkouts` cell also compares the type, size, inode, modification time
and change time of every shared module-cache file before the service starts and
after it ends. A file that was changed, replaced or removed fails the cell and
is named in `moduleCacheChanges`; a new file, such as Go's lock file, is not
judged. The shared cache hard-links the prepared caches, and a new or removed
link moves the change time, so no other run may use the same prepared caches at
the same time. A record without `moduleCacheChanges` comes from a driver that
did not compare the cache.

Each cell has its own verdict, and each acceptance criterion of the issue is
reduced from named cells. A criterion without evidence is BLOCKED, never PASS.
Anything that goes wrong before the product phase, including an oracle that
disagrees with the frozen fixture, is BLOCKED. After it starts, a wrong answer
or an unexplained error fails its cell and stops the run, and every cell not
reached is BLOCKED. Every exit writes the result file, with input digests and
host identity recorded first. It replaces an earlier file only once it is
complete. If the file system refuses it, the driver says so on standard error
and exits with 1. A refused attach with `timeout` or `not_ready`
is retried through a new `goplsd mcp` process, and the rows of refused reads
are left out of the timing trace. An attach, a first read, a reconnect, a
refusal or a followed change that arrives only after its `--timeout` fails.
- `concurrent` attaches every profile to the prepared checkout, compares the
  first answers and the warm rounds with the profile's oracle, and then sends
  strict batches in rotating profile order. Two profiles may never share a
  profile key, and two checkout and profile pairs may never share a context.
  `platform` and `feature` judge the Windows and SSH definition files from
  these answers. The condregister membership in `feature` comes from Go on
  both sides, so a mismatch is BLOCKED; goplsd's own view of it is not probed.
- `worktrees` adds Linux, Darwin and Windows contexts on separate worktrees,
  plus a Linux context on the Windows worktree. The answers must stay inside
  each worktree.
- `featureLevels` registers `GOAMD64=v3` and `GOARM64=v8.1`, records the
  SDK default, and reuses the base oracle only when the level selects the
  same files. A level that selects other files or equals the SDK default is
  BLOCKED.
- `unsupportedTarget` registers `freebsd/amd64`, which must be refused with
  `unsupported_index_profile` and without a native fallback.
- `alternateSDK` needs `--alternate-go`, a second verified SDK with another
  Go version. Its own private gopls answers the oracle queries over the shared
  module cache, and it must get its own profile key. Its oracle must match the
  pinned definition files and the primary oracle on every checkout probe;
  only the standard-library probe may differ. Otherwise, or without the
  option, the cell is BLOCKED.
- `platformEdit` inserts a comment line into the Windows file of one
  worktree. The Windows context there must publish a successor generation
  with shifted answers, while the Linux context in the same worktree and the
  Windows context on the prepared checkout keep their contexts and answers.
- `intentionalFailure` adds an undefined name to that Windows file. Private
  gopls reports it first. The resident and a new Windows client must be
  refused with `workspace_load_failed`, native `go_diagnostics` must report
  the error only for the edited Windows build, and the other contexts keep
  answering. Those diagnostics start three private gopls under the daemon,
  which go on working after they answered. The driver waits up to 120 seconds
  until the daemon and its children use less than 0.2 cores for 2 seconds, and
  records the wait in `beforeRepair` with the processes that used the most
  processor time during it, by command name; the calibration also starts its
  recovery with idle processes. If they never become idle, the repair is timed
  anyway.
  After the repair a new client must recover first; then the old client is
  watched as below.
- `profileChange` gives `linux-amd64` the `no-ssh` settings through `goplsd
  project update`. Every open connection is watched: it may wait while not
  ready, follow the current state, or report a retired-binding error. After
  such an error it is asked again for up to 10 seconds, and at least once,
  and an answer from the old state fails. A connection of the changed name
  must retire and never answer. The changed name must get a new profile key,
  and the original settings are restored afterward.
- `restart` drains the store, starts a second service on it, and requires
  every profile, feature level and alternate SDK to return its own answers.
  The views reconnect one at a time, and each must answer without a type
  check or a store error; the service as a whole must report store hits. A
  failed or dropped save in the first lifetime fails the cell, and a store
  that saved nothing blocks it.
- `sdk` requires that `goplsd doctor` reports the verified SDK's path and
  version for every profile, that the service ran with `GOTOOLCHAIN=local`
  and `GOPROXY=off`, and that no toolchain module appeared in a prepared or
  shared module cache. A wrong path or version fails, also when `doctor` did
  not report another profile. The repository's `tool/go` wrapper is recorded
  but not run.
- `performance` compares the slowest first answer, warm p95, peak memory and
  recovery with a budget passed through `--budget`. The budget must name the
  candidate's digest and be frozen before the run starts. Without one the
  cell is BLOCKED. A value over its limit fails, also when another metric was
  not measured.

The analysis target is labeled host or cross target; no target binary is
run. LSP clients and the native catalog are left to `campaign-replay`. The
type error uses only one platform file, and host-specific native tools on
release hosts are not covered.

Freeze the budget first with `--calibrate`, an oracle-only run on the host
that will run the candidate, with the same prepared profiles and
`--warm-repeats`. It never starts goplsd: `--broker` only supplies the
candidate digest. Every pinned profile must be bound, pass the offline
preflight and load from the shared module cache, as above. Each profile's
independent private gopls then answers that profile's queries on the
prepared checkout and is timed as `concurrent` times a client. The trace
starts before the process, so the first correct answer includes its start
and initial load, and the warm rounds give the p95 values (a p95 needs 20
warm samples per operation; the pinned queries reach that from two warm
rounds). Each oracle keeps running while the later profiles are measured,
and every trace samples all running oracles, because each `concurrent` trace
samples the one daemon that keeps every earlier profile attached. The oracle
processes share one empty Go build cache, as the service does.

Recovery is measured with a resident private gopls, because the candidate
recovers in a daemon that is already loaded. The six profile oracles keep
running on the prepared checkout and stay in the trace. One more private
gopls serves `windows-amd64` on the Windows worktree for both recoveries.
Before each edit it must return the frozen answers. The driver then writes
the `platformEdit` comment line or the `intentionalFailure` undefined name
and reports the change through `workspace/didChangeWatchedFiles`, since gopls
leaves file watching to its client. The same process must show that it
followed the edit: the answers shifted by the inserted line, or the type
error in the diagnostics it publishes together with answers that differ from
the frozen ones. A separate `gopls check` confirms the type error. The driver
restores the file, starts the timer, reports the change again, and stops the
timer at the end of the first complete pass that returns every frozen answer.
A rejected pass is asked again after 0.2 seconds, as in the candidate's
recovery, and `--timeout` limits the wait. A resident process that misses an
edit or a restore blocks the calibration. The raw file describes the method
in `recoveryMethod` and lists the loaded processes in
`samples.recoveryResident`. At this point the candidate's daemon also holds
the other worktree contexts, the feature levels and the alternate SDK; the
calibration does not load counterparts for them.

The slowest value of each metric over the profiles and both recoveries is
reduced as the candidate's is. Peak memory comes from the profile traces
only, on both sides.

The budget is then frozen automatically by the owner's rule: every time
limit is twice the oracle's value, peak memory 1.5 times, and recovery
twice the oracle's recovery, each rounded up to an integer. All five
budgeted metrics have an oracle measurement, so none is left out. The
artifact-store restart has no oracle counterpart, but it is not a budgeted
metric; its timings stay in the `restart` cell. `--output` receives the
raw calibration: the tool, scope, private gopls identity, input and catalog
digests, host facts, load averages and every trace. `--budget-output`
receives the budget in the format `--budget` reads, with `baselineSHA256`
(the digest of the raw file), `rule`, the oracle values under `oracle`,
`candidateSHA256` and `frozenAt`. A missing metric, an oracle that disagrees
with its record, a missing profile or an existing budget file writes no
budget; the raw file is BLOCKED with the reason and the exit status is 1.
The budget binds only the candidate digest and the time it was frozen, so
the host, profiles and warm repeats of the candidate run must match the raw
calibration.

```sh
python3 scripts/acceptance_tailscale.py --calibrate --prepared "$prepared" \
  --scope "$linux_amd64_scope" --oracle "$linux_amd64_oracle" \
  --scope "$linux_arm64_scope" --oracle "$linux_arm64_oracle" \
  --scope "$darwin_amd64_scope" --oracle "$darwin_amd64_oracle" \
  --scope "$darwin_arm64_scope" --oracle "$darwin_arm64_oracle" \
  --scope "$windows_amd64_scope" --oracle "$windows_amd64_oracle" \
  --scope "$no_ssh_scope" --oracle "$no_ssh_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --output "$calibration" --budget-output "$budget"

python3 scripts/acceptance_tailscale.py --prepared "$prepared" \
  --scope "$linux_amd64_scope" --oracle "$linux_amd64_oracle" \
  --scope "$linux_arm64_scope" --oracle "$linux_arm64_oracle" \
  --scope "$darwin_amd64_scope" --oracle "$darwin_amd64_oracle" \
  --scope "$darwin_arm64_scope" --oracle "$darwin_arm64_oracle" \
  --scope "$windows_amd64_scope" --oracle "$windows_amd64_oracle" \
  --scope "$no_ssh_scope" --oracle "$no_ssh_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --alternate-go "$alternate_go" --budget "$budget" \
  --log-dir "$logs" --output "$result"
```

`scripts/acceptance_prometheus.py` (#246) checks the three build-tag-selected
label implementations of the pinned Prometheus workspace in one owned service.
Pass one `--scope` and `--oracle` pair per prepared profile: `string-labels`
(no tags), `slice-labels` (`slicelabels`), `dedupe-labels` (`dedupelabels`)
and `string-labels-without-tests`. Every profile uses the committed five-module
`go.work` and the `go.work.sum` fixture that `prepare-source` writes beside it.
Binding, the offline preflight, the shared module cache, the read-only guard,
the worktrees and the result rules are those of the Tailscale driver above,
except that the preflight lists every workspace module and each checkout,
worktrees included, uses its own `go.work`: the registered profiles set
`gowork` to the empty string, and the oracle commands set `GOWORK` per
checkout.

- `concurrent` attaches all four profiles to the prepared checkout, compares
  first and warm answers with each oracle, and then sends at least 100 strict
  batches in rotating profile order. No two profiles may share a profile key,
  and every batch must come from the context and profile key its client
  attached to; only the generation may advance.
- `implementations` judges the `labels.Labels` and
  `labels.ImplementationName` definitions of the three implementation
  profiles: each must name its own `labels_*.go` file, as the catalog pins and
  the oracle answers, and the line of the `ImplementationName` definition
  must declare that profile's value (`"stringlabels"`, `"slicelabels"` or
  `"dedupelabels"`). The three files must differ, so an empty or shared answer
  cannot pass. Hover text is not probed; the declaration line carries the same
  value.
- `parser` requires every profile to resolve the generated PromQL parser into
  `promql/parser/generated_parser.y.go` with the oracle's references.
- `tests` requires the default profile to answer the test-file probe
  `engine-test-constructor` as its oracle does, and the test-free profile to
  refuse it with `unsupported_index_query` in both the indexed and the hybrid
  frontend, without a native fallback. The two oracles must also differ on a
  shared probe, so the setting is visible apart from the refusal.
- `worktrees` adds one worktree per implementation, plus the default profile
  on the slicelabels worktree.
- `intentionalFailure` adds an undefined name after the import block of
  `labels_slicelabels.go` in that worktree. Private gopls reports it first.
  The resident and a new indexed client and a hybrid client must be refused
  with `workspace_load_failed` without a fallback, native `go_diagnostics`
  must report the error only for the slicelabels build of that worktree, and
  the default profile there and the slicelabels profile on the prepared
  checkout keep their contexts and answers. The repair is timed as in the
  Tailscale driver, after the same quiet wait.
- `profileChange` gives `slice-labels` the `dedupelabels` settings, as the
  Tailscale driver does with `linux-amd64`, and restores them.
- `conflictingTags` registers `conflicting-labels` with both `slicelabels`
  and `dedupelabels`, which select two implementations of one package.
  Private gopls must report the redeclarations for these tags and none for
  `slicelabels` alone. The product must refuse an indexed and a hybrid client
  with `workspace_load_failed`. The profile never loaded, so a hybrid client
  is refused at attach; this is the preregistered result, and native
  diagnostics come from a native `goplsd mcp` client instead, which must
  show the redeclarations. `slice-labels` must still answer its oracle. The
  registration then gives the same name the `slicelabels` settings: a new
  client must answer the slicelabels oracle within `--timeout`, so a cached
  load failure fails the cell. Whether the repaired name shares the profile
  key of `slice-labels` is recorded, not judged. The name is removed again
  and `slice-labels` must still answer.
- `restart` drains the store, starts a second service and requires every
  profile, with all its probes, to answer from restored artifacts.
- `sdk`, `checkouts` and `performance` are judged as in the Tailscale driver.
  The budget covers the three implementation profiles and the
  `intentionalFailure` recovery. The test-free oracle was captured on a
  test-free mirror, which private gopls on the checkout cannot reproduce, so
  that profile is a correctness lane only.

`--calibrate` freezes the budget as the Tailscale driver does: one private
gopls per implementation profile on the prepared checkout, all of them
loaded, and one resident private gopls for `slice-labels` on the slicelabels
worktree, which must publish the type error. The sampled oracle processes
then get the candidate's bounded quiet wait, and the recovery is timed from
the restore to the first complete pass with the frozen answers. Both modes
require each oracle to answer exactly its profile's pinned query selection,
refuse a `--warm-repeats` value that gives a budgeted profile fewer than 20
warm samples of an operation, and refuse an `--output` or `--budget-output`
that names an input file.

```sh
python3 scripts/acceptance_prometheus.py --calibrate --prepared "$prepared" \
  --scope "$string_scope" --oracle "$string_oracle" \
  --scope "$slice_scope" --oracle "$slice_oracle" \
  --scope "$dedupe_scope" --oracle "$dedupe_oracle" \
  --scope "$without_tests_scope" --oracle "$without_tests_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --output "$calibration" --budget-output "$budget"

python3 scripts/acceptance_prometheus.py --prepared "$prepared" \
  --scope "$string_scope" --oracle "$string_oracle" \
  --scope "$slice_scope" --oracle "$slice_oracle" \
  --scope "$dedupe_scope" --oracle "$dedupe_oracle" \
  --scope "$without_tests_scope" --oracle "$without_tests_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --budget "$budget" --log-dir "$logs" --output "$result"
```

`scripts/acceptance_hugo.py` (#250) checks Hugo's optional deployment build
graph and the freshness of its embedded WASM assets in one owned service. Pass
the `default` (no tags) and `deploy` (`withdeploy`) scope and oracle pairs.
Both profiles keep `GOWORK=off` and their own anchor-package directory
filters, which the registration carries as a per-profile setting because the
two selections differ by the `deploy` packages. Binding, the whole-module
offline preflight, the shared module cache, the read-only guard, the worktrees
and the result rules are those of the Prometheus driver above. Preflight also
requires `go list` to report exactly the four pinned embedded files of
`internal/warpc` and lists the files its tests embed. The control file
`js/greet.js` must be present and selected by no pattern of the package or its
tests; `wasm/greet.wasm` is not a control, because `warpc_test.go` embeds it and
every package built for that test variant depends on it. Preflight also counts
the Go files of the nested `docs` module, which must be none.

- `concurrent` attaches both profiles to the prepared checkout, compares first
  and warm answers with each oracle and sends at least 100 strict alternating
  batches. `implementations` requires `newDeployCommand` to resolve into
  `commands/deploy_off.go` for `default` and `commands/deploy.go` for
  `deploy`, as each oracle does.
- `worktrees` adds a plain worktree with `default` and a deploy worktree with
  both profiles.
- `intentionalFailure` adds an undefined name after the imports of
  `commands/deploy.go` in the deploy worktree, as the Prometheus driver does
  with its slicelabels file. Only the `withdeploy` build of that worktree may
  fail; `default` there and `deploy` on the prepared checkout keep their
  answers. Its repair is the budgeted recovery.
- `assetChange` inverts the last byte of `wasm/webp.wasm` in the plain
  worktree, with all Go source unchanged. The first answer after the write
  must come from a successor generation and match the oracle, the store
  counters must show at least one new type check, and restoring the bytes
  must publish another successor.
- `assetMissing` moves `wasm/webp.wasm` out of its pattern. Private gopls
  must report `no matching files found` first. The resident, a new indexed
  and a hybrid client must be refused with `workspace_load_failed` without a
  fallback, native diagnostics must report the missing file, and both
  profiles on the prepared checkout keep their answers. Once the file is back,
  a new client must answer the oracle and the diagnostics must clear.
- `controlAsset` inverts a byte of the unselected `js/greet.js`. Three
  reads must keep the context and the oracle answers, and no package may be
  type-checked again. The result records the index counters that changed.
- `nestedModule` attaches with `--root docs`, a module without Go source.
  The preregistered outcome is an explicit refusal: `unavailable_root` for a
  root that is not Go, or `workspace_load_failed`, which initial validation
  returns for a module that loads no packages. An answer or another code
  fails the cell. Both profiles must still answer on the prepared checkout
  afterwards.
- `restart` drains the store, inverts another byte of `wasm/webp.wasm` in the
  plain worktree, starts a second service, and requires both profiles on the
  prepared checkout to answer from restored artifacts without a type check,
  while the plain worktree must type-check again.
- `sdk`, `checkouts` and `performance` are judged as in the Tailscale driver.
  The budget covers both profiles and the `intentionalFailure` recovery. The
  `checkouts` cell leaves out the plain worktree, which the restart changes
  on purpose.

`--calibrate` freezes the budget as the Prometheus driver does: one private
gopls per profile on the prepared checkout, both loaded, and one resident
private gopls for `deploy` on the deploy worktree, which must publish the
type error and is timed from the restore to the first complete pass with the
frozen answers.

```sh
python3 scripts/acceptance_hugo.py --calibrate --prepared "$prepared" \
  --scope "$default_scope" --oracle "$default_oracle" \
  --scope "$deploy_scope" --oracle "$deploy_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --output "$calibration" --budget-output "$budget"

python3 scripts/acceptance_hugo.py --prepared "$prepared" \
  --scope "$default_scope" --oracle "$default_oracle" \
  --scope "$deploy_scope" --oracle "$deploy_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --budget "$budget" --log-dir "$logs" --output "$result"
```

`scripts/acceptance_go_ethereum.py` (#249) checks go-ethereum's cgo native
routing and pure-Go isolation in one owned service. Pass the `pure-go`,
`native-cgo` and `native-cgo-ckzg` scope and oracle pairs, prepared with
`--native-preflight` on the measured host, because both cgo profiles analyze
the native host with the C compiler and flags pinned in their scope.
`pure-go` attaches through strict indexed mode; the cgo profiles, which the
index refuses, attach through hybrid native routing. Each cgo view answers
every selected probe but `crypto-ecdsa-dependency`, whose definition lies in
the module cache and which hybrid navigation must refuse with
`permission_denied`. The anchor-package closure of the probes includes the
root package, so preparation selects the whole root module (`./...`) with no
directory filters, and binding requires exactly that. The registration carries
the cgo profiles' `cgo: "1"` and the pinned `CC` and `CGO_*` settings. Binding, the shared module cache, the read-only guard,
the worktrees and the result rules are those of the Hugo driver above.
Preflight also reads the cgo preamble of `crypto/secp256k1/secp256.go`, which
must include `ext.h` from the package directory, and records gopls check
results for the clean wrapper files, the wrapper type error and the header
error.

- `concurrent` attaches every profile to the prepared checkout through its
  primary frontend, compares first and warm answers with each oracle, and
  alternates at least 100 query sets: strict batches for `pure-go`, one call
  per query for the hybrid views.
- `pureGo` asks `pure-go` through strict indexed mode, hybrid navigation and
  `goplsd lsp`. Every route must match the oracle and resolve `Ecrecover`,
  `SigToPub` and `VerifySignature` into `crypto/recover_nocgo.go`; the MCP
  routes must report the engine that `acceptance_suite.expected_probes`
  derives from the recipe.
- `nativeCgo` requires both cgo profiles to resolve the same probes into
  `crypto/recover_cgo.go`, the wrapper probe into
  `crypto/secp256k1/secp256.go`, and to report the `native-gopls` engine with
  `native-workspace` coverage and cgo enabled. The dependency probe must be
  refused with `permission_denied` and no fallback, and native diagnostics
  must report no error in the clean wrapper files, as gopls check does.
- `indexedRefusal` requires strict indexed mode to refuse both cgo profiles
  with `unsupported_index_profile`, never with an answer, and only the
  `pure-go` hybrid catalog to offer `goplsd_index_batch`.
- `ckzg` asks `pure-go` and `native-cgo-ckzg` for the KZG wrapper at the same
  time for ten rounds. Every round must resolve
  `crypto/kzg4844/kzg4844_ckzg_nocgo.go` and
  `crypto/kzg4844/kzg4844_ckzg_cgo.go` respectively, as each oracle does.
- `worktrees` adds a wrapper worktree with `native-cgo` and `pure-go`, a
  header worktree with `native-cgo` and a plain worktree with
  `native-cgo-ckzg`.
- `wrapperEdit` adds an undefined name after the imports of
  `crypto/recover_cgo.go` in the wrapper worktree. The first native answer
  after the write must come from a successor generation with the shifted
  oracle answers. `pure-go` there and `native-cgo` on the prepared checkout
  keep their answers, strict indexed mode still refuses with
  `unsupported_index_profile`, and only the edited build's native diagnostics
  may report the name. Its repair is the budgeted recovery.
- `headerChange` appends an `#error` line to `crypto/secp256k1/ext.h` in the
  header worktree. The native contract promises no refresh for a header, so
  the diagnostics and answers before any reload are recorded only. The frozen
  explicit reload is `goplsd context close` for that context followed by a new
  client: after it the native diagnostics must report the error, and after
  the restore a second reload must clear it and answer the oracle. Any later
  claim of stronger C-input freshness needs a contract change first.
- `missingCompiler` registers `native-cgo` once more as
  `native-cgo-missing-cc`, with `CC` set to a path that does not exist. The
  registration, the hybrid attach or each probe must be refused with
  `invalid_configuration` or `workspace_load_failed`; any answer is a partial
  analysis and fails the cell. The prediction in the record describes the
  original shakedown before #402. In the retained run, the missing compiler
  produced `workspace_load_failed`. The driver restores the registration
  and checks that the original profile still answers.
- `restart` drains the store, starts a second service, and requires `pure-go`
  to answer from restored artifacts without a type check and both cgo
  profiles to answer their oracles natively.
- `profiles`, `sdk`, `checkouts` and `performance` are judged as in the
  Tailscale driver. A missing cgo profile blocks `profiles` with its exact
  preparation error. The budget covers all three profiles and the
  `wrapperEdit` recovery.

`--calibrate` freezes the budget as the Hugo driver does: one private gopls
per profile on the prepared checkout, all loaded, and one resident private
gopls for `native-cgo` on the wrapper worktree, which must publish the type
error and is timed from the restore to the first complete pass with the
frozen answers.

```sh
python3 scripts/acceptance_go_ethereum.py --calibrate --prepared "$prepared" \
  --scope "$pure_scope" --oracle "$pure_oracle" \
  --scope "$cgo_scope" --oracle "$cgo_oracle" \
  --scope "$ckzg_scope" --oracle "$ckzg_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --output "$calibration" --budget-output "$budget"

python3 scripts/acceptance_go_ethereum.py --prepared "$prepared" \
  --scope "$pure_scope" --oracle "$pure_oracle" \
  --scope "$cgo_scope" --oracle "$cgo_oracle" \
  --scope "$ckzg_scope" --oracle "$ckzg_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --budget "$budget" --log-dir "$logs" --output "$result"
```

With the standalone profile options above, strict indexing must still refuse both cgo profiles. Hybrid navigation must report
`goplsd-engine` for their accepted probes and `shared-index` for pure Go.
Freeze a new budget for this broker before measuring it.

`scripts/acceptance_cilium.py` (#247) checks Cilium's vendored dependency
graph and committed generated Go in one owned service. Pass the `linux-vendor`
scope and oracle pair, prepared with `--native-preflight`. The profile is
pure Go for `linux/amd64` with `-mod=vendor` and only the `osusergo` tag, and
the registration carries `cgo: "0"`, `-mod=vendor` and the profile's
anchor-package filters, as the Hugo driver does. Binding, the shared module
cache, the read-only guard, the worktrees and the result rules are those of the
Hugo driver above. Binding also requires the SDK graph to have the package and
file counts that the oracle loaded and that `preparation.json` froze, no
selected file in the module cache, selected packages in `vendor/`, and both
seeded generated files selected with their `Code generated` header. It records
the vendored Kubernetes and cloud package counts, the embed patterns of the
selected main-module packages, and every custom tag that a selected or ignored
checkout file names, such as `ignore_autogenerated`; none of them is enabled.
Both worktrees must resolve Kubernetes `runtime.Object` and AWS EC2
`InstanceTypeInfo` to their own vendored definitions.
The index checks vendored dependencies and retains their declarations and
declared method facts. It builds occurrences and reference postings for
workspace packages, which supply the supported query origins and references.

Before any agent starts, the driver captures each edited state on a separate
oracle worktree with a new private gopls and requires its answers to equal a
prediction from the oracle record: a body-only statement in
`ParseEndpointSliceID`; a `net/netip` import with a new exported field of
`Endpoints`; and a variant of the generated `Backend.DeepCopy` that adds a
reference to `Endpoints` and rewrites one line. gopls check must report no
error in the edited file or, for the field, in any file that references
`Endpoints`. The SDK classifies the non-Go batch, and the Go SDK and gopls
check must report the broken vendor manifest. A state that cannot be captured
blocks only its cell.

- `cleanAttach` attaches the prepared checkout, compares first and warm answers
  with the oracle, and requires the shared index to report cgo disabled,
  `linux/amd64` and only `osusergo`. `generated` requires the handwritten
  `pkg/k8s` probes and the definitions in `pkg/k8s/zz_generated.deepcopy.go`
  and `api/v1/models/endpoint.go` to match the oracle.
- `worktrees` adds the edit, sibling and vendor-recovery worktrees and sends at
  least 100 strict batches across all four clients. The recovery checkout
  uses the name `vendor-recovery` so gopls treats its own packages as part of
  the workspace.
- `vendorDefinition` requires the prepared checkout and the sibling to resolve
  `runtime.Object` into their own
  `vendor/k8s.io/apimachinery/pkg/runtime/interfaces.go`, with no answer in the
  module cache. `vendorOrigin` requires both indexed operations of the query
  that starts in that vendor file to be refused with `unsupported_index_query`
  and no fallback, in both checkouts.
- `bodyEdit`, `apiEdit` and `generatedReplace` write their state into the edit
  worktree. The first answer after the write must come from a successor
  generation and match that state's oracle, native diagnostics must report no
  error in the edited file and up to three consumer files, the sibling and the
  prepared checkout keep their contexts, and the restore must publish another
  successor. Each edit must type-check at least one package again, and the API
  edit more packages than the body edit. The generated variant and its restore
  are renamed over the file, with no generator.
- `assetBatch` adds four C and header files under `bpf/`, which no selected
  package lists, then a header and an assembly file in `pkg/k8s`, which the SDK
  lists as `HFiles` and `SFiles`. The noise must keep the context and type-check
  nothing; the assembly file must give a successor generation and a new type
  check, and removing the batch must give another successor. The header's type
  checks and the changed index counters of each step are recorded only. A `.c` file in a pure-Go package would fail the package,
  so the batch has none there.
- `vendorFailure` removes the `## explicit` marker of `k8s.io/apimachinery` in
  `vendor/modules.txt` of the vendor worktree. The resident client may wait,
  then must settle on `workspace_load_failed` and never answer from the old
  graph; a new indexed and a new hybrid client must be refused with the same
  code. Native diagnostics are recorded only. After the external restore a new
  client must answer the oracle, and the resident must follow the repaired
  graph, keep the load failure or retire. The module cache must not change.
  The restore is the budgeted recovery.
- `restart` drains the store and writes a new body edit to the edit worktree
  while the service is down. Its bytes differ from the earlier body edit,
  whose artifacts can already be in the store. The second service must answer
  the prepared checkout from restored artifacts without a type check, while the
  edit worktree must match the new state's oracle and type-check again.
- `profiles`, `sdk`, `checkouts` and `performance` are judged as in the
  Tailscale driver. The budget covers `linux-vendor` and the `vendorFailure`
  recovery. The `checkouts` cell leaves out the edit worktree, which the
  restart changes on purpose.

`--calibrate` freezes the budget as the Hugo driver does: one private gopls on
the prepared checkout, kept loaded, and one resident private gopls on the
vendor worktree. It is told about the broken manifest through
`workspace/didChangeWatchedFiles` and must stop returning the frozen answers,
and it is timed from the restore to the first complete pass with them. A
candidate run without `--budget` is a shakedown: every other cell is judged
and `performance` is BLOCKED.

```sh
python3 scripts/acceptance_cilium.py --calibrate --prepared "$prepared" \
  --scope "$scope" --oracle "$oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --output "$calibration" --budget-output "$budget"

python3 scripts/acceptance_cilium.py --prepared "$prepared" \
  --scope "$scope" --oracle "$oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --budget "$budget" --log-dir "$logs" --output "$result"
```

`scripts/acceptance_grafana.py` (#244) checks Grafana's 44-module committed
workspace under frontend watcher noise in one owned service. Pass the
`committed-workspace`, `filtered-workspace` and `logger-module` scope and
oracle pairs. Binding requires each scope to be the pinned profile over the
prepared checkout: the committed `go.work` and all 44 module patterns for the
two workspace profiles, which differ only in the `-public/app/features`
directory filter and both declare a 768 MiB inventory budget, and
`pkg/infra/log` alone with `GOWORK=off` for the logger profile. The filtered
oracle must answer like the committed one and may select fewer files only
below `public/app/features`; at the pinned revision that directory holds
TypeScript and no Go file, which binding checks. Preflight lists every
workspace module offline, so a missing module or checksum blocks `profiles`
with its preparation error instead of a smaller corpus. Nothing installs
`node_modules` or builds the frontend. The service runs with the inventory
budget and the driver's `--idle-ttl` (300 seconds by default), and its status
must report both. Before the service starts, private gopls checks the frozen
Go edits, the generated file moved away and restored, and the excluded fixture
included again; a failure there blocks only the cell that needs it. The
shared module cache, the read-only guard, the worktrees and the result rules
are those of the Hugo driver above.

The noise is one frozen plan of exactly 1,000 create, write, rename and delete
events on `.tsx`, `.ts`, `.scss`, `.json` and `.md` files in a new
`public/app/features/goplsd-noise` directory, at most 48 files at once,
applied one event per `--noise-interval-ms` (50 by default). The frozen budget
binds the plan, edit positions, and interval. Every replay removes the
directory again.

- `concurrent` attaches every profile to the prepared checkout, compares
  first and warm answers with each oracle, records the index work behind the
  first answer, and alternates at least 100 query sets.
- `worktrees` attaches `committed-workspace` and `logger-module` to an edits
  worktree and `filtered-workspace` to a scope worktree. No unfiltered
  context watches the scope worktree until `excludedFixture`.
- `noiseDefault` and `noiseFiltered` replay the probes before and during the
  burst, in the edits worktree under the default scope and in the scope
  worktree under the filter. At least one complete oracle-correct pass must
  start and finish during the burst. After the last event, one deadline
  covers draining and the first correct pass. Noise alone may not type-check
  any package or report a store error. Planned filesystem changes, coalesced
  checkout watcher wakeups, updates published after wakeups, inventory scans,
  package loads (`metadataJobs`) and request latency are recorded separately.
- `noiseEdits` runs the burst in the edits worktree and holds it before
  events 300 and 600 while it saves, atomically, a new reference to
  `NewCfg` in `pkg/setting/setting.go` and then one to `New` in
  `pkg/infra/log/log.go`. The first answers after each save must come from a
  successor generation of every context that selects the file, with the
  shifted oracle answers and the new reference, while the logger context
  keeps its context for the root edit. Both views must answer during the burst
  after each save. Root-edit answers must arrive before the second hold.
  The candidate uses the advertised indexed batch tool for the saved-state
  queries. Private gopls answers the same logical requests through LSP. Both
  noise-only cells and the warm latency measurement still use single requests.
  File-scoped LSP diagnostics from
  private gopls and the native editor must report no errors on the edited
  files. Both edits are restored one at a time with the same navigation
  checks. Both calibration and verdict time root recovery from the atomic
  save to the end of the first matching committed-workspace pass.
- `generatedFile` replaces `pkg/server/wire_gen.go` atomically with a valid
  variant that adds a reference to `InitializeCloudRoutesLoader`, which must
  publish a successor generation, then restores it. Moving the file away and
  deleting it must each be refused with `workspace_load_failed` by the
  resident, a new and a hybrid client, report the undefined name in
  `pkg/server/routes_loader.go` through native LSP diagnostics, and recover
  after the restore.
- `excludedFixture` adds a Go package under
  `public/app/features/goplsdacceptance` that calls `log.New`. On the scope
  worktree the filtered profile keeps its answers while the committed profile
  must report the new references. A selected package that imports the
  fixture must be refused under the filter with `workspace_load_failed` and
  recover once removed. Native LSP diagnostics for that importer must match
  private gopls under the filtered profile. A profile update with
  `+public/app/features/goplsdacceptance` after the exclusion must retire the
  filtered connections and change its profile key, and the reconnected
  profile must answer as private gopls with those filters does. The
  registration is restored afterwards.
- `settle` closes every client and samples status every 30 seconds for the
  idle TTL plus 120 seconds. Afterwards no context, client, editor or
  request may remain, and backend processes may not have grown.
- `restart` drains the store, starts a second service, and requires every
  profile to answer from restored artifacts without a type check.
- `profiles`, `sdk`, `checkouts` and `performance` are judged as in the
  Tailscale driver. The budget covers all three profiles and the
  `noiseEdits` recovery. `--warm-repeats` defaults to 20 because the logger
  profile has a single references probe.

`--calibrate` freezes the budget as the Hugo driver does: one private gopls
per profile on the prepared checkout, all loaded, and one resident private
gopls for `committed-workspace` on an edits worktree. The same burst holds
before event 300 while the root edit is saved; the time runs from the save to
the first complete pass with the edited answers. Raise the open file limit
first, as for the Grafana profile above. For Linux qualification with
checkout journals, place the prepared checkout and `TMPDIR` on a supported
filesystem for both calibration and verdict. An overlayfs scratch directory
uses the portable checkout verifier and requires its own measurements.

```sh
ulimit -n 16384
python3 scripts/acceptance_grafana.py --calibrate --prepared "$prepared" \
  --scope "$committed_scope" --oracle "$committed_oracle" \
  --scope "$filtered_scope" --oracle "$filtered_oracle" \
  --scope "$logger_scope" --oracle "$logger_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --output "$calibration" --budget-output "$budget"

python3 scripts/acceptance_grafana.py --prepared "$prepared" \
  --scope "$committed_scope" --oracle "$committed_oracle" \
  --scope "$filtered_scope" --oracle "$filtered_oracle" \
  --scope "$logger_scope" --oracle "$logger_oracle" \
  --broker "$broker" --backend "$backend" --backend-manifest "$backend_manifest" \
  --go "$go" --budget "$budget" --log-dir "$logs" --output "$result"
```

The 10-to-11 driver runs five order-balanced rounds for the ten-only control and
the identical, function-body, and API-edit variants. The sustained driver opens
ten indexed agents and one editor, closes and reopens every agent, then applies
verified edits across all ten worktrees for at least two hours and samples a
final idle interval of at least ten minutes.

```sh
python3 scripts/scale_indexed_boundary.py x-tools --prepared "$fixture" \
  --oracle "$oracle" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --go "$go" --repeats 5 --output "$boundary_raw"
python3 scripts/scale_indexed_boundary_report.py "$boundary_raw" \
  --output "$boundary_summary"

python3 scripts/scale_indexed_churn.py x-tools --prepared "$fixture" \
  --oracle "$oracle" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --go "$go" --duration-seconds 7200 \
  --idle-seconds 900 --output "$churn_raw"
python3 scripts/scale_indexed_churn_report.py "$churn_raw" \
  --output "$churn_summary"
```

For [shared-engine qualification](shared-engine-qualification.md), the
boundary report binds the frozen Ptah or x/tools workload to the verified
standalone archive and checks the running broker's digest before and after
admission. The driver records sampled process-tree memory, descriptors, and
disk reads and writes alongside the admission timings.
To [measure a save after attachment](shared-engine-qualification.md#saving-a-change-after-the-eleventh-editor-attaches),
run the boundary driver with `--freeze-edits`, then use the resulting
`--attached-edits` file with the driver and report. This comparison
keeps eleven editors open and checks the saved buffer in addition to
navigation. It records CPU differences separately from admission.
`scripts/scale_engine_navigation_report.py` checks the saved-worktree memory,
warm batch and single-operation recordings against the same archive. It
accepts the Linux and macOS recording formats. It rejects a reference arm that
started without a load1 observation or above the frozen load1 limit.
For a saved editor comparison, add `--independent-control FILE` to validate
[one gopls per client](shared-engine-qualification.md#independent-gopls-control)
alongside the paired results. Its readings stay separate from the gates.
For indexed singles or batches on x/tools, pass `x-tools` to the driver
with the generated engine manifest and `--indexed-corpus x-tools` to
the report. The default indexed report requires Ptah, including the
macOS batch check for #228.
For a Linux engine comparison, a steady PSS slot allows one immediate
reread if a descendant exits during the walk. The second walk starts
at all original roots and must see the same root processes. The raw sample
keeps the first incomplete walk in `exitedChildAttempt`. The sampler never
retries a complete measurement or combines counters across walks.
If Linux cannot read the full process tree for a steady PSS sample, the
report identifies the blocked arm, repeat and zero-based sample indexes
in `blockedCells`. It keeps first-answer timings
but leaves the five-pair memory ratio unavailable. A missing sample also
blocks an indexed operation or batch comparison. Rerun all five pairs.
On macOS, a failed navigation attempt retains its original phase and error
even if the process tree disappears. Attachment CPU is available only after
the last client attaches. A later warm failure preserves that measurement.
The same two reducers accept the Tailscale and Kubernetes overlays of #251.
They check the analysis environment against the pinned corpus. Kubernetes
discovers each checkout's `go.work` with `GOWORK` unset and uses
`-mod=vendor`. Module-only corpora keep `GOWORK=off`. The boundary
report also checks the recorded workspace flag.
The memory, first-answer and incremental CPU gates require a frozen budget
per corpus and platform. Both reducers use `scripts/engine_corpus_budget.py`
to rebuild it from the two retained baseline recordings and compare the
fixture, SDK, private backend and oracle to the measured inputs. A missing
budget yields BLOCKED. Invalid evidence stops reduction. See
[shared-engine qualification](shared-engine-qualification.md#corpora).

The [four-project worktree results](../research/qualification/results/worktrees-07d6af99/)
include an offline replay of these comparisons. It checks matching answers,
workload labels, host load and resources against the recorded manifests.
Set `GOPLSD_TEST_WORKTREE_ARCHIVES` to the directory containing all three
[rebuilt ZIPs](../research/qualification/results/worktrees-07d6af99/rebuild.md)
to verify the packages during replay. The cleanup tests run local protocol
peers in disposable directories.

Add `--experimental-artifact-store` to the churn command to enable SQLite in
the owned runtime directory. The driver samples database and WAL file sizes
every 50 ms and records sizes and writer counters at each workload phase. The
report gives the largest sampled directory total and the file sizes after
shutdown.

Both reducers reject incomplete topology, missing semantic digests, shortened
windows, absent worktrees, inconsistent generations, and missing natural memory
samples. Darwin reports total process-tree physical footprint; Linux reports
PSS. Keep private service logs outside the repository. Publish only the raw JSON
and reducer output after auditing them for local paths and infrastructure names.
The public current-candidate inputs, summaries, and exact workload commands are
indexed in [`research/qualification/results`](../research/qualification/results/README.md).
The publication command drops the kernel-release field, records the source
SHA-256, and refuses machine paths or endpoint identifiers. Run the reducer on
the public copy so its observation digest names the committed bytes.

```sh
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
python3 scripts/scale_indexed_churn_report.py "$public_raw" \
  --output "$public_summary"
```

The report verifies the raw PSS samples and query counts before computing
medians and ranges. Matplotlib is required only for rendering the figure.
Use `--memory-settle-seconds` to record an explicit delay between the initial
workload and steady PSS sampling. The selected value is part of the workload
header, so the comparison reducer rejects samples taken with different settle
intervals.
Use `--scenarios saved --operation definition` or
`--scenarios saved --operation references` to measure one semantic operation
instead of a pair. The explicit scenario is required because operation cohorts
do not include the default mixed-editor workload. In this mode, `--rounds 1`
sends one request per agent and `--rounds 8` sends eight requests concurrently
on every agent connection. The raw observation records the indexed
inventory-scan counter immediately before and after the synchronized cohort.
Run definition and references in separate files so each p95 has an unambiguous
denominator.
For a saved body edit, use `--contexts 1 --save-body` to apply the frozen edit in
an owned clone and measure from the completed write to an answer that matches
the post-edit oracle. The evidence keeps failed attempts and records whether
indexed reconciliation preserved the index epoch.
The [reconciliation trials](indexed-mcp-reconciliation.md) report paired runs
against independent gopls and earlier indexed builds. Linux and macOS can
verify unaliased physical roots using a single kernel path resolution at each
fence. The watch scanner uses portable path and identity checks for aliases
and when native resolution is unavailable.
Indexed verification also observes alternate module package directories and
the source presence that can make an import ambiguous. Use
`go test ./internal/service -run '^TestIndexedMCPRejectsNewAlternateModulePackage$'`
for the native IPC regression.
Downloaded module inputs also include Go's extraction marker and archive
checksum state. Use `go test ./internal/service -run
'^TestIndexedMCPRejectsIncompleteModuleCache$'` for the offline native IPC
regression.

Acceptance scenarios for the real-codebase campaign (#239) prove that they left
each checkout unchanged apart from named harness mutations, using
`scripts/acceptance_guard.py`. The manifest hashes every file below the
checkout without recording its path and keeps symlinks as links. `go.mod`,
`go.sum`, `go.work`, `go.work.sum` and files under `vendor/` need an exact
`--allow` entry. A directory allowance never covers them. Exit status 0 means
no unallowed change, 1 a violation, 2 invalid input.

```sh
python3 scripts/acceptance_guard.py checkout-snapshot "$checkout" --output "$before"
python3 scripts/acceptance_guard.py checkout-snapshot "$checkout" --output "$after"
python3 scripts/acceptance_guard.py checkout-compare "$before" "$after" \
  --allow internal/churn/edit.go
```

`catalog-check` compares a recorded `tools/list` result with the catalog that a
mode admits. Indexed mode lists exactly the three `goplsd_index_*` tools.
Hybrid mode lists `goplsd_definition`, `goplsd_references`, the index batch
when the profile admits the index, and the native tools selected by the
profile's `mcpTools` settings over the defaults in
`internal/service/hybrid.go`. Native tools in every mode must keep the names
and schemas captured in `internal/service/hybrid_catalog.json`. Both modes also
accept the tools of the embedded engine with the schemas in
`internal/service/engine_catalog.json`, and the changed schemas in
`internal/service/engine_overrides.json`. In native mode the backend chooses
the default set, so pass `--expect` for each tool when a fixture freezes it.

```sh
python3 scripts/acceptance_guard.py catalog-check "$tools_list" --mode hybrid \
  --mcp-tools "$profile_mcp_tools" --index-available
```

Every latest indexed request validates the complete saved source scope of its
own worktree. That scope includes selected checkout packages, `go.work` modules,
local replacements, explicit files, and directory membership where Git does not
define the file list. Ordinary macOS and Windows notifications only start the
same validated rebuild before a request arrives. On supported Linux filesystems,
the fail-closed `SnapshotJournal` may retain the proof from a complete scan and
establish that no selected change has occurred since it; unsupported or
invalidated journals fall back to another complete traversal. The resolver
adds each directory that a symbolic link passes to the journal before it looks
up the next name there. `Snapshot.GoAliases` reports a link that can decide
which packages the Go command finds. Only such a link, and not one like
`README.md`, keeps the index from reusing a package graph without a new
listing.

All users of one checkout share its observation (`watch.CheckoutObservations`)
if their pinned roots, filters, links and budgets match: the indexed context,
the editor sessions and, on Linux, the native context. Each of them has its own
`Observation`, so a check that already started cannot supply the result of a
later request. The walks and the watches end when the last user leaves. This
shares no session, editor overlay, subscription or initial load barrier.

A load starts the observation with its first scan. On Linux, that scan opens
each file once: it takes a read lease, reads the file, and marks it before it
releases the lease. The inventory after the load, the baselines of the
subscriptions, the start of an editor and the first request then ask the
journal. `TestUsersOfACheckoutWalkItOnce` and
`TestEngineUsersOfACheckoutReadItOnce` count the walks.

Request admission and result delivery still take their separate checkout
freshness fences, but an authoritative unchanged journal lets both fences reuse
the last complete snapshot instead of walking the checkout again. An unsupported
or invalidated journal still falls back to a complete tracked scan. The native
backend's negotiated file-watch subscription remains a separate input fence;
its post-backend-current poll diffs the same retained observation instead of
walking the identical scope independently.

For a single in-place Linux save, the directory events must all name
one file and the fanotify events must identify its recorded inode.
Only a settled private observation can advance. The broker rejects
aliases, hard links, provider discovery, shallow roots and files larger
than 1 MiB on this path. It charges the other files against the byte
limit, hashes the changed file under a read lease, copies the previous
inventory, and computes the same revision as a fresh walk. The other
opens, root bindings and mount table still need their usual checks.
Any uncertainty discards the journal. `SnapshotJournal.Current` keeps
its unchanged-only contract. On a supported Linux filesystem,
exercise the save and fallback paths with this command.

```sh
go test ./internal/watch -run '^TestCheckoutSave' -bench '^BenchmarkCheckoutSave$'
```

On Linux, `TestSnapshotWatchQuota` injects `ENOSPC` while installing
the root or a nested directory. It verifies detection of edits and
membership changes throughout the one-minute retry delay, followed by
recovery. Only watch installation backs off. A missing path and an
unrelated observation still get an immediate attempt.
`TestRefusedFileMarksLeaveNoJournal` does the same for a refused fanotify
mark, and `TestDeniedFanotifyInstallsNoWatches` checks that a system without
fanotify installs no watches for a scope that needs the file marks. The journal
tests skip on such a system. Set `GOPLSD_TEST_REQUIRE_FANOTIFY=1` to make them
fail instead.

The observation of a checkout works without the file marks, too. Then it relies
on the watches of the directories and compares the whole scope at most every
five seconds. The tests in `internal/watch/directory_journal_linux_test.go`
cover this mode and need no fanotify. `BenchmarkUnchangedCheckout` compares a
check with and without the watches.

The Linux file journals share a fanotify group. The group leaves out the
opens of the goplsd process itself, which only reads the files of a project.
Its writes still count as changes. Journals that track at
least one common file take turns revalidating pending opens, so that one
check settles them for all. Waiting consumes the request's
deadline but holds no read leases. Pending opens stay visible while the
journal waits. A peer can clear them only after verifying the same file
and content under a current lease. The waiter checks for new events before
using that result and checks directory events again even if every open was
cleared. Checks with no opens and checks of disjoint files can proceed
concurrently.

Opens also reach journals that no request is checking. A package load by
another process opens thousands of the module cache files that every
journal tracks, and the next request on such a journal used to verify all
of them first (about 0.8 s for 22,700 files on the Tailscale corpus). When
the queue has stayed empty for half a second, the group now asks each
journal with queued opens to verify them. A journal that a request holds
is skipped, and that request sees the opens itself. A journal whose scan
has not finished is skipped too. If an overlapping peer is verifying the
same files, the idle check leaves the opens queued rather than wait for the
peer while it holds the journal. Run
`TestFanotifyIdleJournalVerifiesQueuedOpensBeforeTheNextCheck` on Linux
with `GOPLSD_TEST_REQUIRE_FANOTIFY=1` to exercise it.

When a rename makes a mark impossible to remove safely, the group can
reuse it if another journal observes that file. At 4,096 stranded marks
the broker invalidates all remaining journals in the group and closes
its descriptor before admitting a replacement. Run
`TestFanotifyGroupWithStrandedMarksStopsBeingShared` on Linux with
`GOPLSD_TEST_REQUIRE_FANOTIFY=1` to exercise repeated retirements with
live observers.

On APFS, a filter that starts by excluding everything and then includes
literal paths lets the scanner verify a fully included subtree with directory
attributes in bulk. It still traverses the ancestors of the included paths and
verifies each subtree's directory identity and membership. A mismatch or a
file in the recent modification window takes the ordinary filtered traversal.

Workspace resolution writes gopls's default `directoryFilters`,
`-**/node_modules` (`workspace.DefaultDirectoryFilters`), when neither the
registration nor the profile sets a list, and appends nested checkout
exclusions after it. gopls reads the whole list. `contextSpec` keeps the nested
checkouts out of the inventory's list, which has them as excluded roots. Filters
that
each exclude one literal name at any depth (`-**/name`) keep the proofs of an
unfiltered scope: parallel reuse, APFS bulk subtree proofs and deferred
subtrees, the equivalent-worktree seed, and indexed change hints. An earlier
inventory never holds such a name below the filter root. A proof that lists a
name without an entry asks `reuseManifest.skips` whether the ordinary walk would
pass over it, because of a name filter or an excluded root. An installed
`node_modules` or a nested worktree therefore costs a proof nothing. The
equivalent-worktree seed still requires a scope without excluded roots. Change
hints drop events below an excluded name or root.
The scanner matches these filters by path component instead of a regular
expression. The saved-file index still selects packages as for any filter: it
lists with `-e` and drops packages in unobserved directories, because `./...`
matches Go packages below `node_modules`. `TestNameFiltersKeepUnchangedProofs`,
`TestExcludedWorktreesKeepUnchangedProofs` and
`TestNameFiltersSkipLinksBelowExcludedNames` cover the proofs and pnpm-style
links; `TestEditorInventoryExcludesNodeModulesByDefault` covers the editor
path, including the inventory refusal that answers `initialize`.

The scan stops at directories that the Go command does not use
(`internal/watch/left_out.go`): names that begin with a dot, and other
checkouts. The snapshot keeps one entry for such a directory, with a fixed
digest and no identity, and the list `notListed`. The proofs of an unchanged
tree treat it as a leaf and check only that the name is still a directory.
`checkoutsStillNested` also looks for the Git metadata of a nested checkout,
because its removal changes the reason and not the parent. After the walk,
`listEmbedded` reads the Go sources above these directories, except those that
the previous snapshot has settled, and lists the hidden directories that a
`//go:embed` pattern can select. A nested checkout stays out: the Go command
does not embed files of another module, and a linked worktree holds another
version of the same files. The list `hidden` has the hidden directories with a
listing. An edit that can change either list takes no shortcut, and the
directories above a listed hidden one are walked in every ordinary scan. A
directory with a listing that gets a `.git` entry stays listed until its names
change. The Linux event source of an editor session does not watch embedded
hidden directories; a change there is found by the next poll or request.

A file over 1 MiB with a name that `GoInputName` does not know is recorded with
a digest of its size. `Fingerprint.MatchesContent` compares only the size of
such an entry. `TestLeftOutDirectoriesInLaterScans` compares each way to take
a snapshot with a new scan after a series of changes. When a scan exceeds its
budget, `largestDirectories` counts the checkout again for up to two seconds to
name the directories in the message.

On macOS, a single unfiltered indexed checkout can repair its inventory
after a save. On the first mismatch, one worker can hash a regular Go file
of up to 1 MiB through its checked parent, within the remaining inventory
budget. The scanner then checks the entire proposed inventory again,
including the original directory identities and the new file contents
under the usual recent-file rule. Only a successful second pass can reuse
the tree layout. Other changes, including another changed source, take
the ordinary scan. Run `TestCheckoutRechecksOneSavedSource` and
`TestCheckoutEdit` on APFS to exercise both paths.

On Linux, a first scan with no journal can read sibling entries concurrently
under its first read root, even when a workspace has multiple modules. On
macOS this requires a single read root. After the first 32 entries, up to
six readers including the caller share the file and byte limits. Each
reader checks files through the open parent directory. The caller waits
for child reads before rechecking and closing their parent. It combines
the results before scanning a nested root, a separate root or explicit
configuration paths. Run `BenchmarkScanExistingTreeCold` with
`GOPLSD_WATCH_BENCH_ROOT` pointing to a disposable checkout to measure
this step separately from Go package loading.

On Linux, when a symbolic link rules out reusing the whole checkout,
the scanner can still verify disjoint subtrees without links. It compares
the live directory names, directory identities and stable file metadata
through open parents. A recent write, a different name, a missing
`statx` field or a changed directory takes the ordinary scan path. This
also applies if a listing includes a name excluded by the default
`node_modules` filter. Links still go through the rooted resolver.
The scanner keeps no descriptors between Linux scans.

On macOS, unfiltered checkouts with aliases can use APFS bulk reads for
ordinary subtrees. The scanner follows and verifies aliases through the usual rooted
resolver. Large inventories can verify independent subtrees concurrently
within a fixed worker limit. An unfiltered directory already covered by a
deep read does not need a second traversal when named as an explicit input.
The process parks at most 512 APFS directory descriptors across all
checkouts. It reserves at least 1,024 slots from the soft limit. Each
SDK launch briefly copies the table, so even descriptors closed on exec
have a cost. A walk that cannot park a cursor closes it as usual.
Before accepting a parked APFS directory descriptor, the scanner rechecks
the live child name against its device, inode and metadata. If that check
fails, it drops the other idle descriptors for this checkout. This avoids
repeated fallbacks when several directories change timestamps but keep
the same contents. Workers finish checking any descriptors they already hold.

On macOS, each full scan with multiple read roots reserves space for its
pinned directories before opening them. Concurrent scans share a quarter
of the process's soft file limit. At a limit of 224, two editors cannot
both hold 36 module roots during a poll. A scan larger than the budget
runs alone and still checks every binding. A canceled wait opens no roots.
The scanner releases its reservation after closing the directories,
including on failure. Single-root scans do not wait for this budget.

`watch.Options.LinkRoot` names the selected checkout for symbolic links that
leave the read roots. `internal/watch/checkout_links.go` holds the rule: every
directory that the link passes must belong to that checkout, and only the final
regular file is read, with the usual file, byte, step, and handle limits. The
checkout is pinned apart from the read roots. It is opened only for such a
link and is never listed, watched, or passed to gopls. The target has no
inventory entry of its own. `Snapshot.LinkedFile` and `Snapshot.LinkedTarget`
tell the index and the edit guard about it. The external inventory sets
`LinkRoot` only when it covers a directory of the checkout, so that sibling
worktrees still share the observation of their other dependencies.

```sh
go test ./internal/watch -run 'CheckoutLink|CheckoutReplacement'
go test ./internal/editguard -run LinkedFile
go test ./internal/service -run SourceLinks
```

`TestIndexedMCPSourceLinksMatchNative` in the last command compares definitions
and references with gopls and skips without `GOPLSD_TEST_PRIVATE_GOPLS`.

Requests using the same project registry wait in a local queue before
acquiring the interprocess file lock. Each binding check reloads the
registration under that lock. The transaction deadline covers both waits.

A burst of indexed reads on one indexed or hybrid MCP connection can share
one binding check. Serial calls can skip enrollment. Each read still has its
own deadline, admission, and result validation. Native fallback verifies
its own binding. `TestHybridBridgeSharesOnlyTheCurrentIndexCheck` covers the
boundary between bursts and independent `go_*` calls.

A client can refill its eight-call MCP window immediately after reading a
response. The response ID is free by then, but the manager keeps its delivery
pin until the write returns. The bridge waits for a free delivery slot under
the new request's original deadline. The reader can still accept cancellation.
`TestRefillDeliveryWindow` holds the write open after the client reads the
response and checks both refill and cancellation.

The registration digest binds project directory filters to retained routing
evidence. An explicitly configured vendored workspace can also reuse routing
evidence when its declarations, module roots, and vendor directory belong to
one checkout and their configured paths have no aliases. Each request still
checks the selected source scope.

Editor-attached MCP calls use the same coordinated checkout observation.
Callers that enroll before an observation starts share its physical work, while
later arrivals join a successor observation. Editor calls use a five-millisecond
enrollment window, and indexed callers with an enrolled cohort start as soon
as a caller is ready. The pre-request and post-result
coordinated observations run outside the editor semantic lane. If an observation
detects a disk change, native synchronization and the final verification scan
still run while the lane is held. Publication rejects the result unless its
disk and document sequences still match, preserving the response fence across
concurrent saves and overlays.

An editor LSP session queues the editor's requests and notifications in
arrival order, within `MaxQueuedBytes`; each frame counts its size plus
1 KiB. The queue keeps only the frame bytes, and dispatch decodes each frame
again. When the queue is full the session stops reading from the editor, so
the editor waits on its socket, and the session stays open. Only a request
can be refused: beyond the pending-request limit it gets a retryable
`overloaded` reply, and when its deadline passes before it reaches gopls it
gets a `timeout` reply. A request's deadline runs from its arrival; a
notification's runs from the start of its dispatch. Responses to gopls and
`$/cancelRequest` skip the queue once read.

`TestEditorNotificationBurstKeepsTheSession` covers order, the byte bound
and a frame larger than the budget. `TestEditorBacklogLongerThanTheRequestTimeout`
covers a backlog that drains for longer than the request timeout, and
`TestEditorCallbackInsideANotification` a native session that waits for an
editor answer inside every notification, within and beyond the budget.
`TestEditorCancellationBehindABlockedBurst` covers a cancellation sent behind
a full queue, `TestEditorReaderWaitingForQueueSpaceEndsWithTheSession` the
end of the wait on cancellation, editor disconnect and a silent native
session, and `TestEditorRequestOverThePendingLimitGetsAnErrorReply` the
refusal. `TestEngineEditorKeepsANotificationBurst` sends 384 changes, three
times the old frame limit, through the embedded engine from a client with
`verboseWorkDoneProgress`.

A stable file is unchanged when its modification time and size match the prior
observation. Files less than two seconds old are read again, following the
conservative rule used by Go's module index. Equal-size edits with a restored
old modification time are outside the supported contract. Workspace
declarations and Git service files use the same metadata rule. Historical APFS
generation-counter and full-content proofs remain research evidence, but no
longer define production freshness.

Package discovery leaves Go's module index enabled. For workspace package
directories, its modification-time and size contract matches the product
freshness contract above. Downloaded module-cache packages are instead keyed by
their module root; the module index does not revalidate their files by size or
modification time. Forcing `GODEBUG=goindex=0` would repeat source traversal
during initial index builds without providing a supported correctness
guarantee. The
[Linux ten-agent and module-index report](go-module-index-results.md) separates
the measured CPU reduction from the larger shared-index resource result and
retains the direct gopls controls.

Dependencies and the Go SDK are observed when a context attaches and when
`go.mod`, `go.sum`, or `go.work` changes. They are not scanned on every semantic
request. Configuration changes create a new binding before a result can be
published. A compatible source-only successor retains the qualified package
graph and rebuilds only the affected package delta. A native read-only call
can race a save. The broker retries a successful call once if a compatible
successor was published or the final check itself discovers a source-only
change with current external inputs. Both attempts use the original deadline
and go through full refresh and validation. When that final check detects
a save, the broker can also recompute a successful saved-file rename preview or
diagnostics for explicitly named files. It requires the same context, backend
epoch, client, profile, configuration, arguments and complete input and target
fingerprints. It compares the entire result and edit preconditions after the
new generation passes the ordinary checks. A difference, a second save or a
failed call cannot deliver the old preview. No edit is applied.

Worktrees are modeled as a shared content base plus checkout-local replacements
and removals. During attach, Git establishes the selected tree and its delta
from the base. An identical clean sibling reuses the already analyzed package
graph and artifacts without another `go list`, parse, or type-check pass. Sharing
is keyed by verified content and build inputs rather than commit identity.
External dependencies use compiler export data where available; malformed or
unreadable export data falls back to the observed source path without publishing
partial type identities. Go compiles no workspace package for the index: the
graph listing asks for no export data, and a second `go list -export` asks for
it only for outside packages whose imports stay outside the workspace. An
outside package that imports a workspace package, and a test variant built for
a workspace package's tests, is checked from source after its imports. The
export listing must describe each package as the graph listing did, or the
attach fails with changed inputs. A workspace package that type-checks but that
the compiler would refuse, such as a function without a body and no assembly,
is indexed as gopls indexes it.

The checkout inventory covers the root and every other source directory that
the resolver selects with it: the vendor directory, `go.work` modules, and the
targets of local `replace` directives. The index treats all of them alike, even
outside the root. Their packages are checked from source and saved as
artifacts, the external inventory leaves them out, and an edit in one of them
rebuilds its importers only if it changes the API. An edit that keeps the
package clause and imports unchanged can reuse the retained graph without
running a Go command. For a selected Go source file already read in full,
the index looks for the first declaration within 64 KiB. This accommodates
long package comments. Unselected files keep the 4 KiB disk probe. An
incomplete header, `import "C"`, or `import "embed"` still requires fresh
discovery. Reuse needs `CGO_ENABLED=0` and a direct Go command of a version
that `internal/service` accepts for Go header proofs. It does not depend on
the target, directory filters, or the `go.work` file.

The retained graph can also survive changes to frontend data outside its
Go and embed inputs. Data-only links below `testdata` do not disqualify graph
reuse. In a checkout with direct links to sibling directories, an edit to
an unrelated Go file can reuse that checkout's in-memory graph. The scanner
records the directory links as well as the files reached through them.
Both observations must agree on every link and include both directories.
Changing either tree, moving a link, following a chain, or linking a Go
source file requires fresh discovery. These directory links never qualify a
graph for another checkout or a restart. Uncertain embed changes still need
fresh discovery. Publishing a successor still requires a complete current checkout
observation. With qualified header proofs, two complete observations can
prove the same indexed generation when their differences leave every Go and
embed input unchanged. The final successor check uses the successor's own
embed rules and retains the build inventory as its source map. Requests with
`lineDirectives: true` use exact inventories for both lookup and preview,
because a mapped target may sit outside the Go graph. Changes to Go
files, build declarations, or uncertain inputs still require the regular
freshness path. If an enumerated child disappears before the scan can stat
or read it, the scan refuses the observation with `not_ready`. The configured
root still has to resolve to its pinned incarnation. When a freshness check
fails transiently, an engine can keep up to
8 MiB of checked artifacts from the rejected build for its next attempt
on the same checkout and generation. The next build verifies their package
keys again. Only a published build can save them to the artifact store.

A binding to a single module keeps its resolution evidence when every local
replacement lies in the same checkout and is declared without a link. Its
`go.mod` is among the observed declarations, so later requests do not repeat
`go env` and `go list -m`. Its profile may set `directoryFilters`, which the
registration digest binds, but no other settings. The profile must also fix
`CGO_ENABLED` to 0 or 1 and leave out `-asan`: resolution then reads no C
input, but with an automatic setting Go enables cgo only when it finds a C
compiler, and `-asan` makes `go list` check the compiler's version. Only a root
that holds its own `go.mod` reuses a cached profile there. A native session keeps no
such evidence. It reuses the profile also with automatic settings, because each
check repeats the search for the compiler and for `go.work`. A hybrid binding checks
its resolution before and after each native request, so a cgo profile served
natively depends on this evidence for its warm latency.

A build keys a package once its imports are done, because the key covers the
API of its imports. Each miss goes to one of `GOMAXPROCS` workers, which reads,
parses and checks it, so packages that do not depend on each other are checked
at the same time. One goroutine owns the state of the build: it keys the
packages, loads every import that a worker's check asks for into one set of
packages, and records the results. Other jobs index the facts of packages
already checked. Checks and jobs share `GOMAXPROCS` CPU slots, and a check
releases its slot while it waits for an import.

Decoding export data can add declarations to a package that a check or a fact
job reads. A decode that can change a package that already exists runs only
while no fact job runs. Without other checks running, export data is decoded
as in a build that checks one package at a time. While other checks run, the
imports of a package are decoded before the package itself, so the decode only
creates that package; a decode that would add to a package that exists in part
waits until every other check waits for an import. This decodes whole
dependency closures, one at a time on the goroutine that owns the build: 8
packages that import different standard library packages loaded 221 compiler
exports (6.2 MB) at `GOMAXPROCS` 8, against 8 (1.1 MB) at 1. In a graph that
imports `net/http`, 187 loads took about as long as 4, since a deep export
holds most of the same declarations, but the extra loads are a known cost.

The keys, artifacts and failure of a build do not depend on the schedule: the
input budget is charged in the order of the graph, and a failed build reports
the earliest failing package in that order. The stage times in `status` are
sums over the checks and jobs.

The export listing asks only for packages whose exports the build cache
already holds. A `go list -json=ImportPath,Stale,EmbedFiles` query over the same packages
reports that without compiling anything. Other outside packages, for example
all of them after a new module cache or build cache, are checked from source
as gopls checks them: only the declarations, because the index keeps no facts
of these packages. When discovery deferred their exports, the first checker
that imports one checks it, and every other such dependency the build has
reached, in the order of the graph, so their sources can be parsed ahead too.
These checks run one at a time on the goroutine that owns the build, and other
checks wait for their imports meanwhile.
Each becomes an artifact with its own export data, which the snapshot keeps
and the store saves, so later builds do not read the dependency's source
again.

With an artifact store, the engine also keeps the package graph of each
checkout and profile. The first discovery after a restart can use that graph
to inventory external inputs before running the authoritative listing. If
the graph still matches, the engine can keep that inventory and replace any
changed export paths. A different package or file selection requires a new
inventory and listing.
On macOS, the store can keep external shallow-file digests with the graph.
The next lifetime repeats the directory walk and requires the same boot and
local APFS mounts before checking the saved digests. An unchanged, nonzero
write generation proves the contents of the same file. The scan also checks
the live name, metadata, read access, and header selection. It reads a file
when the proof is unavailable or changed. A writable mapping reports no
valid generation and therefore requires a content read. The new Go listing
and the post-listing input checks still run.
[Darwin file generation documentation](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/man/man2/getattrlist.2#L636-L654)

The stored graph is used only if every directory and module file it names
outside the checkout lies, with symbolic links resolved, in the profile's
`GOROOT` or `GOMODCACHE`, a workspace module, or a local replacement that the
current `go.mod` or `go.work` declares. This rejects stale paths when the
discovery starts; it does not cover a link that changes before the inventory
pins its roots.

Without a usable stored graph, discovery first lists packages without
exports to establish the outside scope. The index observes that scope
before the authoritative listing and verifies it again before using any
archive paths. A matching observation from reconciliation can supply the
first proof. When discovery fixes the boundaries of unselected Go headers,
the inventory keeps its reuse plan for those exact boundaries and the same
pinned scope. An edit during listing rejects the build before it can publish
or save artifacts for the changed inputs.

On the first observed attach, the checks do not wait for the authoritative
listing. While the external inventory is taken, a query asks Go which
dependencies have exports in the build cache. The others are checked from
observed source as soon as the inventory is ready, and only a check that
imports a cached dependency waits for the listing to name its export. An
answer that becomes outdated costs time but not correctness, because both ways
to load a dependency give the same types. Publication still requires that the
listing finishes, names the same packages and files, and finds the external
scope unchanged. This applies to filtered profiles too.

On the first observed attach of an unfiltered single-module checkout with
SQLite and test indexing disabled, the authoritative graph listing can run
alongside `go list -n -deps -export` for outside dependencies. Both start
after the external inventory. The dry run supplies cached compiler archives
only when the full graph confirms the initial package selection and the
external listing agrees with it. Uncached packages are checked from source.
If the parallel listing fails, the index runs the split listing. Both paths
verify the external inputs before loading any archive. The default
`-**/node_modules` filter makes a checkout filtered here, so this path needs
an explicit empty `directoryFilters` list in the profile.

On Darwin, an ordinary SHA-1 Git index v2 can also seed the checkout inventory
from an identical live sibling. A narrow built-in reader compares sorted path,
mode, and object-ID records without a Git subprocess. The APFS verifier then
enumerates the complete target tree, checks each target file against its own
index stat data, and hashes every regular target file before accepting the
source digest. That final proof prevents clean/smudge filters, EOL conversion,
working-tree encoding, or another checkout transformation from attaching the
wrong semantic content. Young files, content mismatches, dirty files, untracked
files, split or sparse indexes, merge stages, aliases, and unsupported layouts
fall back to the ordinary full scan. This is an attach optimization; every
latest request still verifies its own checkout. The
[content-equivalent worktree report](equivalent-worktree-seed.md) separates the
original five-run candidate from the review-hardened exact-content screen.
The [diverged-worktree report](diverged-worktree-results.md) repeats that
comparison after four existing files in different packages and one new file
are unique in every worktree, both with a retained clean base and after a cold
daemon restart. It records the reduced but still positive attach lead without
claiming metadata-graph delta reuse.

The scanner retains an immutable validation manifest with numeric node links,
stable metadata, and the prior entry table. When building or restoring a
manifest and when fixing Go header boundaries, it checks that each digest
covers exactly the required bytes. Repeated requests in the same pinned
scope can reuse that decision. An unresolved boundary or a saved prefix
where a full file is required forces a fresh walk. The scanner still checks
the complete selected source set on every latest request. On Darwin,
related linked worktrees share one parent FSEvents stream; stream failure removes
the dead group so a later subscription can establish a replacement. Listener
shutdown releases the native stream without holding the group lock.

On macOS and Linux, warm routing can validate an ordinary Git checkout
without starting a subprocess. Linux requires the system Git installation
at `/usr/bin/git` with its commands in `/usr/lib/git-core` or
`/usr/libexec/git-core`. A changed executable selection, configuration,
worktree registry or reciprocal link sends the request back through Git.
On Linux, saved navigation can also resolve a clean absolute path in one
kernel lookup when no component is a symlink. Aliases, missing paths and
unsupported kernels use the portable resolver. Read and edit permissions
are checked in either case.

The qualified ten-agent comparison and its raw observations are in the
[agent worktree report](agent-worktree-results.md). Reproduce the Darwin run with
the prepared fixture, frozen oracle, matched backend, and a fresh output path:

```sh
python3 scripts/scale_agent_worktrees_darwin.py corpus \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --output "$raw"
python3 scripts/scale_agent_worktrees_report.py "$raw" \
  --summary "$summary" --figure "$figure"
```

The driver fixes ten linked worktrees, ten agent clients, no editor, eight warm
definition/reference pairs per context, and five repetitions. It enforces
per-process and system descriptor guards, samples the complete product process
tree, preserves failed runs, and verifies every semantic answer against the
frozen oracle. `indexed-mcp` sends two calls per semantic pair; `indexed-batch`
sends one batch containing the same two operations and therefore performs one
freshness validation per user task.

On the idle 18-core reference host, pass `--max-reference-load1 4.5` to
wait for the one-minute load to settle before each observation. The driver
records the limit and starting load. A timeout stops the run before timing
that cell. A resumed run must keep the original limit.

The follow-up [Darwin request-inventory report](request-inventory-optimization.md)
documents the APFS bulk verifier, five paired before-and-after product runs,
and the resulting warm p50 lead over the prior direct-control medians.

The [WaveHouse report](wavehouse-results.md) (#431) measures a user-reported
repository outside the acceptance matrix: one stock gopls per worktree, as
one Claude Code session runs it, against the default embedded engine, on 1,
3 and 5 identical or diverged Linux worktrees. `research/wavehouse-study/run.py`
runs one cell in a prepared container, from a manifest that pins the
revision, the probes, the divergence edits and an `integration`-tagged
profile, and checks the answers against an independent gopls oracle.
`reduce.py` prints the report tables from the raw cells.

After an exact unchanged checkout inventory, a scope without out-of-tree Go
package candidates preserves its already proven revision instead of
serializing and hashing every fingerprint again. Candidate-bearing external
scopes retain provider discovery and the complete digest comparison. The
[revision-reuse report](revision-digest-reuse.md) records the five-pair product
result and isolated digest cost.

The Darwin verifier uses the same descriptor for `getattrlistbulk`, relative
child opens and the final directory check. When a worker has at least three
adjacent siblings under one parent in an ordinary checkout, it can reuse the
parent stream and device check. It opens each sibling without following links
and rechecks the live name before closing it. The first unverified sibling
goes through individual validation. A change of parent can start a new group.

For a nested directory with one to sixteen regular files, the parent enumeration
can establish membership from the saved directory identity, generation and
entry count. The worker checks every file relative to the parent with
symlink traversal disabled. It checks the live directory binding and
timestamps before and after the lookups. A missing attribute, recent edit
or mismatch sends the directory through the ordinary walk.

The ordinary checkout walk divides the tree into up to four partitions.
An APFS checkout with at least 256 directories can start from one open
root if two or more of its direct children each contain at least one
subdirectory and 16 entries including the child itself. Workers take
subtrees of at least 16 entries. The parent keeps its directory open
until those workers finish, then rechecks its identity and timestamps.
This keeps small leaves in their parent's enumeration and avoids separate
opens at partition boundaries.

If a bulk record for a Go file differs, a worker can flag that file for
the single-edit check. After joining the workers, the caller reopens the
file through its pinned parent. The failed walk supplies no proof. A new
revision still requires a complete check of the successor. While any
recorded file is inside the two-second reread window, a parallel request
uses the original partitions so a byte check stays local to one partition.

The scheduler budgets one parallel walk per four processors, with a
minimum of one walk. Each branching walk uses its share of GOMAXPROCS
up to six workers including the caller. Additional overlapping walks and
periodic editor polls verify an eligible single-root checkout serially.
If a request joins the poll before its scan starts, the batch uses the
request policy. Later callers still wait for a fresh observation.
Only the active walk count is shared. Each observation verifies its own
root, descendants and explicit inputs, including the fallback checks for
recent edits.
The worker keeps no extra descriptor between requests.
The worker checks the device and inode against the parent enumeration,
opens directories without following symlinks, and checks mode, size,
modification time and change time before returning. Parked cursors still
require a live name check. Any native mismatch or unsupported layout
rejects the proof and runs the portable subtree verifier. The
[single-descriptor report](darwin-bulk-fd.md) records the CPU attribution,
isolated scanner result, and five paired ten-agent product runs.

For request-stage attribution, use a scratch copy of the measured source at
`85cda6a`. Apply the `cmd/goplsd/main.go` and `internal/perftrace/trace.go` paths
from the [request-trace patch](../research/goplsd-patches/request-trace.patch),
then apply the [indexed MCP trace patch](../research/goplsd-patches/indexed-mcp-trace.patch).
Build this copy with `go build -trimpath -buildvcs=false ./cmd/goplsd` and
select that binary in a separate trial with `--scenarios saved --arms indexed-mcp
--contexts 1 --repeats 1 --trace-log "$trace"`. Pass the private trace file to the
reporter with `--trace-log "$trace"`. In a second trial, add `--profiles` with a
fresh directory for CPU, allocation, heap, block, mutex, and goroutine profiles.
Keep trace and profile runs separate from the control timing series.

M0 also includes [internal/contract](../internal/contract), an executable shared
state/request/error policy with scripted transport-contract tests, and the
opt-in [stock-gopls experiment](feasibility.md). The latter demonstrates isolated
native semantic results for two real same-module-path worktrees on Linux, with
one backend process, independent keepers, MCP reconnection, and endpoint
retirement. The [contract guide](contracts.md) describes precisely what its
policy layer enforces and what the future adapters must supply.

[S03](compatibility.md) adds [internal/backend](../internal/backend), the stock
compatibility adapter. It verifies executable bytes and release identity,
parses bounded owned startup records, obtains session identity on the actual
keeper connection, and validates LSP/native MCP initialization. Handles include
the backend epoch; readiness reports process, LSP, and MCP facts without claiming
workspace loading or freshness. The real-worktree harness uses this adapter.

The managed backend is a separately qualified private variant, pinned to the
same upstream source. [The patch ledger](backend-patch.md) records authenticated
MCP, inherited owner lifetime, structured readiness and cache generation fixes,
reproduced watcher/SSE lifecycle workarounds, and the signature-change import
step that no longer starts its own Go command. Stock qualification is never
silently treated as private-runtime qualification.

Production packages are `localipc`/`ownerfs` for owner boundaries,
`supervisor`/`keeper` for process and LSP ownership, `project`/`workspace` for
durable intent and Go profiles, `watch`/`manager`/`editguard` for disk state and
bounded context lifecycle, and `service`/`bridge` for management and MCP routing.
The [acceptance map](m1-acceptance.md) links each M1 story to its implementation
and automated evidence. M2 adds `lspwire`/`editor` for forwarding and overlays, `userdaemon` for
platform lifecycle, and deterministic packaging/release qualification scripts.
The [M2 acceptance map](m2-acceptance.md) identifies their native gates.
M3 adds [explicit cross-project search](search.md) and the [controlled measurement harness](m3-measurements.md). The [performance research report](performance-research.md) and [Ptah experiments](ptah-scale.md) cover request costs, cache reuse, and larger active cohorts.
The [shared-index experiment](shared-index-experiment.md) adds a standalone
saved-file index and a paired resource harness. Its research driver uses the
same [semantic index engine](../internal/semanticindex) that is being integrated
into the service. The index checks changed Go sources in their owning package.
For a local dependency, an unchanged API can preserve its callers'
artifacts across worktrees. The index digests a canonical form of the API, not
the export data: an edit that only moves declarations, or a check against
restored imports, leaves the callers' keys unchanged. Reuse also requires matching transitive import
identities, selected file names, non-Go inputs, module resolution, build
profile, and toolchain. Some inferred anonymous interfaces carry methods from
another package. The pinned Go export format can lose the declaring package
when it serializes such an interface through a facade. The index retains the
matching lookup facts and uses verified source if a checker later imports this
package or a dependent with the same limitation. The temporary type graph is
scoped to the current build. An artifact hit can therefore coincide with a
source type-check. The source-import timer includes nested imports. Published
measurements refer to the frozen revisions listed in the experiment report.

Exact method-reference coverage uses the fixed public corpus in
[`research/qualification/method-reference-corpus.json`](../research/qualification/method-reference-corpus.json).
The focused study validates every expected result before recording coverage,
artifact bytes, warm lookup latency, attach cost, and update cost:

The study driver and fixed corpus were introduced after the frozen baseline.
Copy those two paths from the candidate into the baseline checkout as untracked
measurement inputs; the copied driver imports and measures the baseline
checkout's own `internal/semanticindex` implementation:

```sh
git -C "$candidate_checkout" archive "$candidate_revision" -- \
  research/method-reference-study \
  research/qualification/method-reference-corpus.json | \
  tar -x -C "$baseline_checkout"
```

```sh
go run ./research/method-reference-study \
  -corpus research/qualification/method-reference-corpus.json \
  -output "$observation" -label "$arm" -expect "$arm" \
  -revision "$revision" -iterations 10000

python3 research/method-reference-study/reduce.py \
  "$private_observations"/*.json \
  --output "$private_summary"
```

Run five alternating rounds on the baseline and candidate with the same Go
executable and isolated caches. Both `$observation` and `$private_summary` must
name paths that do not yet exist; exclusive creation protects recorded
evidence. The reducer rejects incomplete pairs, changed
corpus or environment identities, unstable coverage, and any observation whose
expected results were not validated. The
[method-reference report](indexed-method-reference-results.md) records the
current outcome and the separate product-level workload check.

`internal/artifactstore` implements the SQLite cache enabled by default on
macOS and Linux. Scale harnesses set `GOPLSD_ARTIFACT_STORE=off` for the
memory-only control, and persistence arms pass an explicit private directory.
The [artifact store notes](semantic-artifact-store.md) describe its settings,
ownership, publication order, recovery, the removal of other
builds' databases, a full file system, and what its tests do not cover yet.
Its full-file-system tests skip unless `GOPLSD_TEST_SMALL_FILESYSTEM` names
a directory on a small file system that they may fill.
`internal/filelock` holds the advisory lock it shares with the project
registry.

`cmd/goplsd` owns signals and process exit. `internal/cli.RunContext` accepts
context, arguments and streams; protocol invocations use private broker IPC.
`internal/version` obtains
Go build metadata. Its `source` timestamp describes the source revision, not the
wall-clock time of compilation. Release packaging sets its `version`, `commit`, and source `date` variables
from immutable Git inputs. Native candidate qualification is separate from
ordinary PR smoke and never publishes a release automatically.

macOS release signing is explicit: only a default-branch dispatch preparing a
specific version for publication receives Apple credentials. Routine PR builds,
scheduled qualifications and local builds remain unsigned and do not contact
Apple. The package job first reproduces unsigned bytes, then signs both macOS
executables, regenerates the backend and archive inventories, and notarizes the
final ZIP. Fresh native jobs validate publisher identity, Apple notarization,
quarantined execution and installed lifecycle before acceptance. Release
qualification then attests the five archives, the checksums, and the acceptance
inventory. Publication verifies that provenance and uses those exact qualified
bytes without rebuilding or signing again. The
[release policy](releases.md) documents setup, rotation and the retained unsigned
provenance. For a standalone package, the same signing and verification
commands require [explicit engine mode](releases.md#standalone-macos-publisher-checks)
and check just the broker. The regular CI smoke tests use unsigned standalone
packages. On a manual default-branch qualification with both signing
switches enabled, the runner uses `engine_upgrade_smoke.py --retain-release`.
It verifies Apple evidence on macOS and repeats the CLI checks on the exact
Linux and macOS binaries before installation. The collector compares the
broker in each standalone ZIP with its native build before signing. It
requires all four standalone targets together. The publishing workflow
requires a separate [explicit choice](releases.md#publishing-a-release)
that matches the qualified inventory. The installation tests check the installed digest,
the running identity and, for signed packages, quarantine and notarization.
Script tests simulate Apple responses without credentials.

## Toolchain and first run

[go.mod](../go.mod) pins Go 1.27.5 as the minimum and default compiler. A
`toolchain` directive can select a newer preferred compiler. CI disables
automatic toolchain switching and tests the preferred compiler
on Linux, macOS, and Windows. When the minimum differs from the preferred
version, CI adds a Linux job for the minimum. The SDK selected by a project
profile is independent of the broker's build toolchain.

A toolchain update needs one change in the code. `qualifiedLoader` in
[internal/service/indexed.go](../internal/service/indexed.go) names the Go
releases whose package loader is known to select files by their headers alone.
For any other release the index hashes complete files and saves no package
graph, and the artifact restart tests fail. Before adding a release, compare
its `go/build`, `go/parser`, and `cmd/go` loader sources with the last listed
release. When they differ, run `scripts/probe_go_metadata_coverage.py` with the
new SDK. See
[the header check](indexed-mcp-reconciliation.md#checking-only-the-go-header-where-it-determines-selection).

The external feasibility backend is stock gopls v0.24.0, whose own build
requires Go 1.27 or newer. Use the preferred compiler for `make backend-tools`
and `make feasibility`. The experiment is Linux-only and locates its ephemeral
LSP listener through sockets owned by its child PID in `/proc`; MCP and debug
listeners are discovered separately from owned startup logs. Its scope is not
a claim of portable production endpoint discovery or access control.

By default, the Make target passes `GOPLS_VERSION` from `tools/versions.env`
into the fixture as `GOPLSD_TEST_GOPLS_VERSION`. Read a configured pin without
installing a tool using `python3 scripts/tools.py pin gopls`. Set
`FEASIBILITY_BACKEND=/absolute/path/to/gopls` and `FEASIBILITY_VERSION=v0.24.0`
to exercise an explicitly installed qualified binary. CI uses these overrides
to run every row of the [backend compatibility matrix](compatibility.md), with
three repetitions and separate artifacts for each version. An override cannot
bypass executable, checksum, version, or protocol qualification.

Local automation requires GNU Make, Bash, Python 3.10 or newer with pip,
Git, and Go.
The first installation of tools and Go dependencies requires network access.
On Windows, Git for Windows provides Bash; the native Go checks can run directly
without installing Make. The race detector also requires a supported C compiler.

```sh
go mod download
make tools
make check
./bin/goplsd --help
./bin/goplsd version
```

For a compiler outside `PATH`, use `make GO=/absolute/path/to/go check`.
The analyzer launcher also accepts a versioned or renamed Go entry point. It
asks that executable for its effective `GOROOT` and compiler identity, verifies
the SDK's `bin/go` (`bin/go.exe` on Windows) with automatic switching disabled,
and uses that SDK for tool installation and analyzer subprocesses. A missing
or mismatched SDK fails before either operation. A custom wrapper may select
an SDK; its other per-command rewrites or side effects are not replayed.
Configure shared flags through the Go environment, such as `GOFLAGS`.
Use `PYTHON=python` if that is the local Python 3 executable. Native Windows
commands are `bash scripts/check-go.sh test` and
`bash scripts/check-go.sh smoke`; the resulting executable is `bin/goplsd.exe`.
The CI matrix tests these commands on the Windows runner itself.

CI downloads module dependencies in a separate setup step, then runs native
unit, smoke, and race checks with `GOPROXY=off`, `GOSUMDB=off`, and
`GOTOOLCHAIN=local`. To reproduce that distinction locally after
`go mod download`, use `GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local make test smoke`.
Dependency setup needs network access; the fixture execution itself does not.
These Go environment settings prevent implicit module downloads; they are not
an operating-system network sandbox.

## Check commands

| Command | Purpose |
| --- | --- |
| `make build` | Build the local executable with trimmed filesystem paths |
| `make test` | Unit tests with a four-minute per-package test timeout |
| `make test-race` | Internal package tests under the race detector, with a three-minute timeout |
| `make smoke` | Build and run help/version; require explicit backend selection before starting `serve` |
| `make fmt` | Apply gofmt and gci import formatting |
| `make fmt-check` | Report formatting differences and fail without changing source files |
| `make lint` | Run golangci-lint, qtlint, and nolintguard |
| `make mod-check` | Require tidy module files using `go mod tidy -diff` |
| `make security` | Run govulncheck against reachable Go vulnerabilities |
| `make check-repo` | Validate instruction structure, local documentation links, action pins, and repository-tooling regression fixtures |
| `make check` | Sequential local gate: repository policy, formatting, lint, modules, unit tests, and CLI smoke |
| `make tools` | Install the exact development-tool versions below into ignored `.tools/` paths |
| `make backend-tools` | Install the explicitly pinned stock gopls used only by the feasibility experiment |
| `make private-backend` | Run stock/patch qualification regressions, build the private backend and emit its digest manifest and upstream license |
| `make private-service` | Require native private IPC and run real backend ownership/worktree conformance twice |
| `make feasibility` | On Linux, exercise the production backend adapter and real-worktree/native-MCP scenario three times and retain evidence |
| `make tool-versions` | Print the currently configured Go tool versions |

The local aggregate deliberately leaves race, vulnerability, and real-backend
feasibility/private-runtime checks explicit; CI requires them. The test timeout does not
bound downloads or compilation.

The private runtime gate runs natively on Linux, macOS and Windows with
`GOPLSD_REQUIRE_PRIVATE_IPC=1`: inability to create a private socket is a failed
gate. In restricted local executors, ordinary socket tests may explicitly skip
an OS-denied operation. Such a skip is not runtime qualification. Set
`GOPLSD_TEST_PRIVATE_GOPLS` to the absolute private binary path to enable the real
service/CLI tests; the matching manifest must be beside it. Never point these
tests at a user's running service or repositories.

The Linux and macOS private-service jobs also require a dedicated foreign-UID
test. CI compiles the local IPC test binary, then runs the focused test twice
through `sudo -n` with `GOPLSD_TEST_FOREIGN_UID=1` and
`GOPLSD_REQUIRE_PRIVATE_IPC=1`. Its helper actually changes OS credentials. The
test makes an owned socket accessible to that helper, checks server rejection,
then checks successful same-owner admission on the same listener. It also
checks client rejection of a foreign listener behind an owner-validated socket
pathname. Missing privilege, credential switching, or socket support fails
this dedicated gate. Ordinary unprivileged runs explicitly skip this fixture;
that skip is not evidence of foreign-UID isolation. Elevated privilege is
needed only to construct the test identities.

Use a wall-time budget for a whole check and retain its exit status if output is
redirected. Run focused checks while iterating, then the applicable final gate.
Reuse unchanged results; force an uncached run when testing external state or
demonstrating a regression, not on every ordinary invocation.

The pictures in the README are generated by `scripts/readme_figures.py` and
`scripts/readme_animation.py`, and `scripts/test_readme_figures.py` runs with
`make check-repo`. The [README figures guide](readme-figures.md) explains how
to render them, how to change a number or a scene, and which rules they
follow.

The service cgo tests use the executable selected by `GOPLSD_TEST_BINARY`
for compiler and pkg-config subprocesses. For a local race run,
`scripts/check-go.sh` builds an ordinary broker for those subprocesses and
selects it with `GOPLSD_TEST_CGO_ADAPTER`. The embedded engine and the cgo
observer package tests still run under the race detector.
On Intel macOS, cold cgo rebuilds can exceed the standard fixture deadline.
The cgo fixtures use longer request and sequence deadlines on that platform
and the packaged cgo group has a 75-minute limit.

The packaged workflow runs the user-daemon tests in a separate Go process.
`scripts/run_native_lifecycle.py` drains its JSON stream through EOF and
checks the exit status before the soak starts. Both this step and the
release recorder require one final package pass for `internal/userdaemon`.
Individual test results alone leave an interrupted run unqualified.

A packaged CLI can be selected with `GOPLSD_TEST_BINARY`. The native lifecycle
requires `GOPLSD_TEST_PLATFORM_LIFECYCLE=1`. The same opt-in runs
`TestNativeLifecycleRefusalAndRecovery`: a mismatched backend manifest and a
registry in an unsupported format must change nothing, and one refused start
request of a candidate must restore the working generation with byte-identical
installation state and service definition. A candidate that starts but never
becomes ready is not covered. An update to a copy of the SDK in a non-default
location must record the copy's launcher while `PATH` names a failing `go`
first. The running service must resolve the `go` in the copy's GOROOT, not the
original, and report its version. The copy hard-links files where it can,
because Linux resolves a symbolic link to the original.
`TestNativePreviousReleaseUpgrade` also needs an extracted previous
release package: `GOPLSD_TEST_PREVIOUS_GOPLSD` and
`GOPLSD_TEST_PREVIOUS_PRIVATE_GOPLS` select its binaries, with the backend
manifest beside the backend, and the optional `GOPLSD_TEST_PREVIOUS_VERSION`
checks the installed version. `scripts/previous_release.py prepare` selects the
package pinned for one target in
[previous-release.json](../research/qualification/previous-release.json),
verifies its digest and inventory, extracts it and writes those variables. For a
target without a pinned digest, or without a published archive, it writes
`GOPLSD_TEST_PREVIOUS_UNAVAILABLE` with the reason, and the test skips with that
reason instead of passing. With `GOPLSD_TEST_PREVIOUS_REQUIRED=1`, as in the
native release job, receiving neither a package nor a reason fails the test.
`release.py record --previous-release` binds the verdict to the test outcome.
On Linux and macOS, keep the three `TestEngineCgo*PkgConfig*` checks in
the packaged service run. Recording and collecting evidence both require
passing results for the launcher, profile search, and selected file checks
in `internal/service`, even when the package as a whole passed.
The opt-in `TestNativeSoak` reads
`GOPLSD_SOAK_DURATION`, `GOPLSD_SOAK_SEED` and absolute `GOPLSD_SOAK_REPORT`.
The release collector requires at least 900 seconds, every native target and
matching artifact/commit digests. See [releases](releases.md).

Tests must use owned temporary paths and child processes. Future worktree and
protocol tests must not read a contributor's project registry, attach to a live
daemon, or terminate an unverified PID. See
[goplsd-verification](../.agents/skills/goplsd-verification/SKILL.md).

## Pinned development tools

[tools/versions.env](../tools/versions.env) is the sole configuration source for
Go development-tool versions. The local Make targets and CI use the same
installer and commands. Runtime module dependencies do not include development
analyzers or the gopls backend. `make tools` installs analyzers and Python policy
parsers; backend installation is an explicit separate target.

| Tool | Initial pin | Role |
| --- | --- | --- |
| golangci-lint | v2.15.0 | Go analysis and formatting |
| qtlint | v1.15.0 | Quicktest conventions, data tables, and subtest usage |
| nolintguard | v0.4.2 | Justified suppression directives |
| govulncheck | v1.10.0 | Reachable known vulnerability analysis |
| gopls | v0.24.0 | Default qualified backend for the opt-in worktree/adapter experiment |

The installer verifies the golangci-lint archive against its published SHA-256
checksum and installs the other tools at exact Go module versions. Installation
uses temporary output followed by replacement; generated tools are kept out of
Git. Quicktest is a test dependency pinned through `go.mod` and `go.sum`.

Repository-policy parsers are pinned separately in
[tools/requirements.txt](../tools/requirements.txt): `markdown-it-py` 4.0.0,
its `mdurl` 0.1.2 dependency, and PyYAML 6.0.3. `make tools` and
`make check-repo` prepare an isolated package cache under `.tools/` using
[scripts/policy.py](../scripts/policy.py). Its cache key includes the Python
runtime, platform, and requirements content; unchanged checks reuse it without
installing packages again. A fresh environment needs network access for setup.
Installation uses a temporary directory followed by atomic publication, so
concurrent first runs do not modify each other's installed packages. Checks
run with Python's user/system site packages disabled and only the pinned cache
added to the module path.
Run `python3 scripts/policy.py test` for the Python regression fixtures directly.
The installed check itself performs no network access.

Renovate is the single configured dependency updater. Its configuration covers
Go modules, action digests, Python requirements, and the tool-version file, with
bounded PR volume and no automerge. Changing the minimum Go version is a deliberate compatibility
decision, so automated updates to the `go` directive are disabled. When a
separate `toolchain` directive is present, Renovate can propose updates to it
on any day. Other dependency updates wait for Monday.
Files under `research/` record the inputs of finished studies and are not
updated. Bot execution requires the GitHub App to have access to this repository
and to be in interactive mode; see the
[repository settings](repository-settings.md#security-and-dependency-automation).
Weekly vulnerability scanning is a separate read-only GitHub Actions workflow.

## Linter adaptation from Ptah

The baseline is [stokaro/ptah at
0b573d7](https://github.com/stokaro/ptah/tree/0b573d72b54cba9f6d11ab1a67c7202e602901a4).
The adapted [.golangci.yml](../.golangci.yml) enables 18 linters: `asciicheck`,
`copyloopvar`, `depguard`, `errcheck`, `gochecknoinits`, `gocritic`, `gosec`,
`govet`, `importas`, `ineffassign`, `modernize`, `nakedret`, `nolintlint`,
`revive`, `rowserrcheck`, `staticcheck`, `unused`, and `whitespace`. Seventeen
come from Ptah's 25 enabled checks; `errcheck` is added for explicit handling
of I/O failures. `rowserrcheck` was enabled with the experimental artifact
store, the first SQL code.

| Ptah check omitted | Reason for this repository |
| --- | --- |
| `dupl` | Similar table-driven test cases can be useful independent examples |
| `funlen`, `gocognit`, `gocyclo`, `nestif` | Review behavior and ownership before enforcing arbitrary size/complexity thresholds |
| `lll` | Avoid a hard line-length gate for source and test data |
| `goprintffuncname` | Naming convention does not justify another initial blocking gate |
| `forbidigo` | A global printing ban needs package-aware protocol policy; the CLI legitimately writes output |

The adaptation retains exact import aliases, Quicktest conventions, justified
suppressions, obsolete-dependency restrictions, concurrency-related checks,
and security analysis. It has no broad legacy, test, or path exclusions.
`gci` uses this repository's module prefix. The original MIT notice for adapted
configuration is preserved in [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md).

## CI contract

[CI](../.github/workflows/ci.yml) runs on pull requests, pushes to `master`,
merge groups, and manual dispatch. All third-party actions are pinned to full
commit SHAs. Permissions are read-only, checkout does not retain credentials,
and obsolete runs for the same ref are cancelled.

| Gate | Environment and coverage |
| --- | --- |
| Repository policy | Ubuntu, preferred Go; skill metadata, size budgets, routing, local links, action pins, and tooling fixtures |
| Lint and dependencies | Ubuntu, preferred Go; formatting, all analyzers for Linux, macOS and Windows files, module tidiness, and govulncheck |
| Native tests and CLI smoke | Ubuntu on minimum and preferred Go; macOS and Windows on preferred Go; Python tooling fixtures on each platform |
| Race detector | Ubuntu on preferred Go; internal packages |
| Stock gopls worktree feasibility | Ubuntu on preferred Go; every qualified backend version, three real executions per version through the adapter, two same-module-path worktrees, native MCP tools, retention/retirement, and cleanup assertions |
| Standalone engine archive | The Linux and macOS package jobs build and extract the broker alone, then run `TestEngineCLIStdio` with package sharing off and on before building private gopls |
| Private shared service | Linux, macOS and Windows on preferred Go; qualified private backend, real IPC/process ownership, worktree isolation and CLI; `GOPLSD_REQUIRE_PRIVATE_IPC=1` makes missing IPC capability a failure |
| `CI` | Aggregate check that succeeds only when every prerequisite job succeeded |

Policy has a five-minute job deadline, lint, native test, and feasibility jobs
have fifteen minutes, private-service jobs have twenty-five, and the aggregate
has three. A failed or skipped prerequisite cannot turn the aggregate green.
The private-service matrix is part of the required CI contract. OS service
installation remains an M2 gate. Required branch checks are hosted repository settings;
the workflow provides the stable check name `CI` for that configuration.

GitHub cancels a job if no hosted machine takes it for about 15 minutes, which
happens to the macOS jobs. [Another
workflow](../.github/workflows/restart-unserved-jobs.yml) restarts such jobs of
the newest run of a branch, up to ten attempts. It leaves a run with any other
failure. This workflow runs from `master`, and its token can restart runs.

See [hosted repository settings](repository-settings.md) for the merge policy,
private reporting, and dependency-bot setup.

[Acceptance smoke](../.github/workflows/acceptance-smoke.yml) is the pull-request
tier of the real-codebase acceptance campaign. It runs only when a pull request
changes the broker, the backend patch, module inputs, or the campaign driver and
its frozen inputs. On Ubuntu with the preferred Go, it builds the qualified
private backend and the candidate broker. It then runs the pinned Ptah and
Tailscale controls through `scripts/shared_index_oracle.py campaign-smoke` for
the linux/amd64 analysis target, and Tailscale again for windows/amd64. Source
and module preparation happen before the offline oracle and candidate queries.
A `FAIL` or `BLOCKED` cell fails the job. Raw results are kept as the
`acceptance-smoke-evidence` artifact even when the job fails. The job has a
45-minute deadline and is not part of the aggregate `CI` check. The
deterministic driver, guard, and verdict tests run with the repository policy
tests.

## Repository instructions and skills

[AGENTS.md](../AGENTS.md) is the short entry point and routing table.
[CLAUDE.md](../CLAUDE.md) imports it. Six narrow skills cover Go implementation,
protocols, lifecycle, workspace identity, verification, and debugging.
Their canonical location is `.agents/skills`; no global hooks or personal
installations are needed. Follow links only when their trigger matches the task.

The policy checker enforces a 5 KiB budget for each instruction file, a 4 KiB
total skill-description budget, complete routing, and valid local links. Its
small frontmatter parser intentionally accepts this repository's convention:
exactly `name` and a JSON-quoted `description`; it is not a general YAML parser.
Markdown links are read from CommonMark tokens, so code spans, fenced examples,
and literal escaped backticks retain their proper meaning. Workflow mappings
are parsed with PyYAML, rejecting duplicate keys and unsupported merge keys.
Quoted keys and aliases receive the same pin checks as ordinary mappings;
`run` strings and environment variables are not action references. Remote step
actions and reusable workflows require commit SHAs; local references are allowed.
Structural validation does not prove skill selection, client discovery, or
lower token use. The [research and evaluation plan](skills-research.md) and
[source register](../.agents/SOURCES.md) record those distinctions.
