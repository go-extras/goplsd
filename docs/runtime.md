# Shared service and saved-file contexts

The service registers projects, discovers worktrees, resolves Go workspaces
and build profiles, retains disk-only LSP keeper sessions, and exposes the
gopls tools over MCP stdio. The [development guide](development.md)
is the implementation inventory. [Compatibility](compatibility.md) and the
[patch ledger](backend-patch.md) define exactly which backend is accepted.
The [cgo guide](cgo.md) explains profile identity, request routing, compiler
admission, cache invalidation, and the boundary of Go-to-C navigation.

## Build and run

Use the preferred Go compiler from `go.mod`. Dependency installation is an
explicit setup operation; ordinary workspace resolution does not download a
toolchain or install packages.

```sh
go mod download
make build
./bin/goplsd serve --go /absolute/path/to/go
```

On Windows, use `goplsd.exe`. Native Windows requires
pathname AF_UNIX support and verified owner ACLs; startup refuses unsupported
or insecure environments. Linux and macOS use owner-only Unix permissions and
peer credentials. Optional [platform installers](install.md) run the same foreground service,
which handles interrupt/termination signals and authenticated graceful shutdown.
See [editor integration](editors.md) for independent LSP and unsaved-state access.

### Embedded engine

In this source tree and its standalone packages, `serve` runs the embedded
gopls core and shares reusable package analysis between worktrees. It starts
no private backend. `--engine --share-packages` explicitly selects the same
mode. Use `--share-packages=false` to isolate package analysis. For a service
managed by the OS, see [installing the embedded engine](install.md#install-the-embedded-engine).

The release archives also contain a private backend, the only mode of v0.1.0. To
run that mode from this checkout for comparison, run `make private-backend` and supply
both `--backend "$PWD/.tools/private-gopls/gopls"` and
`--backend-manifest "$PWD/.tools/private-gopls/gopls.manifest.json"` to
`serve`. An incomplete pair fails at startup.

Before switching from the private v0.24 backend, remove `moveType` and
`moveDeclaration` from profiles and editor settings. The embedded v0.25
core reports either key as an unexpected setting even when set to `false`.
See the [shared engine contract](shared-engine-contract.md#exclusions).

Worktrees with matching inputs can reuse a type-checked package and
its analyzer results. See the [measurements](shared-engine-architecture.md#shared-analysis). Each
session runs the Go command of its profile, as a backend process would. A
profile's Go executable must be named `go` (`go.exe` on Windows), since the
core looks that name up on the profile's `PATH`; another name is refused
with `invalid_configuration`. Hybrid MCP answers a query that the index
refuses from an engine session and labels the result `goplsd-engine`
instead of `native-gopls`. `backend restart` starts a new backend epoch with
a fresh engine. `backend upgrade` is not available, because upgrading the
engine means installing a new goplsd binary. In `status`, `backendProcesses`
reports the engine's epoch, the manager and editor sessions it has opened
under `sessions`, and, under `work`, the process-wide counts of
package loads, parses, type checks, analyzer runs, cache hits and retained
shared packages. Retained packages are bounded by 1,024 results and 8 MiB
of Go source. The core's own log goes to the service log at debug level.

The default configuration directory is `os.UserConfigDir()/goplsd`; transient
state is `os.UserCacheDir()/goplsd/run`. Override them using `--config-dir` and
`--runtime-dir`. Every client must use the same runtime directory. Keep its path
short enough for pathname sockets: every generated backend socket must fit 100
bytes, which allows a runtime directory of at most 74 bytes on Linux and macOS
and 68 bytes on Windows. The service refuses a longer runtime directory when it
starts and names the allowed length. The service creates private leaf directories and refuses insecure or
substituted paths; it never repairs permissions on unrelated directories.

In another terminal, register a repository:

```sh
./bin/goplsd project add --root /absolute/path/to/repo --name example --json
./bin/goplsd project list --json
./bin/goplsd context list --json
./bin/goplsd doctor --root /absolute/path/to/repo --json
./bin/goplsd status --json
```

Registration and discovery create no gopls process. `--discovery git` is the
default and reads `git worktree list --porcelain -z`; `--discovery none` registers
one directory without Git discovery. If a tool call names a path in another
worktree of its repository, goplsd registers that worktree separately, also with
`none`. Branches with identical module paths stay
independent. Missing or temporarily unmounted registrations remain in the
registry, with one exception: a worktree that goplsd registered on its own, for
a session, an editor or a tool call, disappears from the list within a minute
after the worktree is deleted. The same goes for any other directory that goplsd
registered [for a tool call](#automatic-project-selection). A registration stays if
the repository or the volume is not available, if
the worktree has a `git worktree lock`, if somebody changed its settings, or if
somebody also added it with `goplsd project add`. Registrations that an older
goplsd or launcher made stay, too. Remove them with `goplsd project remove`.
goplsd cannot tell a deleted directory outside Git from one behind a bind mount
of the same file system, or behind a volume that Windows mounts in a folder. If
such a mount goes away, the registration goes, too, and the next call for the
directory registers it again.
Refreshing discovery never creates, moves, repairs or prunes a worktree.

```sh
./bin/goplsd project get --id PROJECT_ID --json
./bin/goplsd project refresh --id PROJECT_ID --json
./bin/goplsd project update --id PROJECT_ID --revision 1 --config project.json --json
./bin/goplsd project remove --id PROJECT_ID --revision 2 --json
```

Updates and removals use the returned registration revision as a compare-and-swap
precondition. A conflict leaves the accepted configuration unchanged. Removal
reports how many leases were detached and drains their contexts; repository
files are never deleted. Inspection redacts arbitrary environment, settings and
flag values. Keep the original explicit configuration file for editing.

Atomic publication and retirement are reported separately. If an update or
removal has committed but retirement fails, the response retains the project and
revision with `committed: true`, `affectedLeases`, `action: "retiring"` and a safe
`drainError`. `detachedLeases` is confirmed only after retirement completes.
A failure after registry replacement also retains the published result;
`durability: "unconfirmed"` means directory sync or post-publication cleanup
failed. Do not retry that operation using its old revision: read current state
first. These outcomes are visible in both JSON and human-readable CLI output.

## Automatic project selection

For a client that starts in a trusted checkout, use the same local command
in every repository. Start the service first. The launcher registers a
missing project on its first use.

```sh
goplsd mcp --auto-project --multi --resilient
```

With `--resilient` the launcher connects first and looks for the project while
the client already has its tool list. Without it, the launcher selects the
project before it reads any MCP messages. In both cases it uses its own startup
directory. It selects a containing `go.work` or the nearest `go.mod`, stopping
at a Git checkout boundary, the home directory or the filesystem root.
If the active profile sets `gowork` to `off`, automatic mode selects the
nearest module. Otherwise, when a workspace leaves out the launch module,
the launcher declines to select the other members. This also applies when
`go.work` and `go.mod` share a directory.
When started at a checkout root with neither file, it selects the module or
workspace that is the least deep, if there is only one at that depth. This
search reads at most 20,000 directories and selects nothing in a larger
checkout. It skips hidden directories, names that begin with an underscore,
nested checkouts, `node_modules`, `vendor` and `testdata`. A later `cd` in a
shell does not move the connection.

With `--multi`, the launcher also registers the checkout if it has modules
outside the selected one and no registration covers them. The tools can then
answer for these modules with `dir`. An edit plan of a module can then also
change other files of the checkout, for example if a `replace` directive points
to a module beside it. A checkout that contains the home directory is never
searched or registered.

Automatic registrations persist under `project list` with discovery set to
`none`. A linked worktree covered by a Git registration uses that project's
profile. If discovery cannot establish a linked worktree's owner, the
launcher leaves it unregistered. With `--multi` the broker tools remain
available. Check `project list` and Git discovery before reconnecting.
The launcher preserves existing registrations and never takes
registration paths from a tool call or the MCP roots list.

The service adds a path from a tool call in two cases. The first is a worktree:
`git worktree list` of a registered repository contains its checkout. A repository
inside that checkout does not count. The new registration copies the build profiles and directory filters, but no permitted
edit roots. If several checkouts have a registration of the project, the main
checkout decides. Without one there, the settings must agree, or the call
returns `ambiguous_context`.

The second case is any other Go module, and it needs `--auto-project` with
`--resilient`. If no project contains the path, the service registers the
checkout around it, or the directory of the module if there is no Git
repository. The registration has the default settings. The service then runs
`go list` there, as it does for the directory in which the agent starts, so a
session with this option can load any module that your user can read. It
downloads nothing. The service does not register the module cache, a Go SDK, or a
directory that contains your home directory or the directory for temporary
files. Without `--auto-project`, the call returns `unknown_context`.

With `--multi`
and no clear choice, use `goplsd_contexts` and `goplsd_dispatch` to select
an existing context. With [`--resilient`](#keep-the-connection-open-during-a-load-failure),
call `goplsd_workspace_status` for the reason a selected project did not
load. Without `--multi`, ambiguous or absent projects stop
the launcher. For a fixed project or a nondefault profile, use an explicit
selection instead of `--auto-project`.

### Optional public dependency preparation

The service operates offline. To let the **local launcher** populate a
cold module cache on startup, add a separate flag and use the same Go SDK
and cache settings as the service.

```sh
goplsd mcp --auto-project --multi --resilient --prepare-public --go /absolute/path/to/go
```

Only enable this for trusted projects whose public dependency names and
versions may be sent to `proxy.golang.org`. Configure `GOPRIVATE` first.
The launcher consults Go's effective `GOPRIVATE`, `GONOPROXY` and `GONOSUMDB`
settings, including those from `go env -w`. Service startup captures
the SDK's cache paths before it sets `GOENV=off` for analysis. Use the
same `GOMODCACHE` for the launcher and the service. After changing cache
paths, restart the foreground service or run `daemon update` for a managed
installation. Inconclusive checkout discovery disables public preparation.
The launcher considers requirements with both archive and `go.mod` hashes
in `go.sum` or `go.work.sum`. It downloads at most 128 missing modules in
a private temporary module, verifies both checksums, and allows one minute.
There is no direct VCS fallback. The launcher never runs a download in your
checkout. Remote requests cannot trigger another preparation. With
`--resilient` the client is connected during the preparation, and the Go tools
report the stage `preparing dependencies`.

Preparation skips workspace members, replacements, vendored projects,
unrecognized hosts and profiles with custom cache or privacy settings.
The supported public hosts are `github.com`, `golang.org`, `google.golang.org`,
`gopkg.in`, `go.opentelemetry.io`, `go.uber.org`, `charm.land`, `modernc.org`,
`go.mongodb.org`, `k8s.io`, `sigs.k8s.io`, `mvdan.cc`, `honnef.co` and
`cloud.google.com`. If preparation fails, the launcher reports the problem
on stderr and tries the original project offline. Run `goplsd doctor --root
/absolute/path/to/repo` for the load verdict. Use your normal project
workflow for private, unavailable or unpinned dependencies.

## MCP launcher

For setup instructions by host, see [migrating AI clients from gopls MCP](ai-clients.md).

Configure an MCP client with a command and arguments:

```json
{
  "command": "/absolute/path/to/goplsd",
  "args": ["mcp", "--root", "/absolute/path/to/repo/.worktrees/task"]
}
```

The launcher speaks newline-delimited MCP JSON on stdout only. Lifecycle
diagnostics use stderr. It does not expose backend addresses, bearer credentials
or native session IDs. Each downstream connection gets its own upstream MCP
connection while compatible clients share the retained keeper.

Explicit `--editor-session` selects one live editor and is exclusive to
single-session attachment. A successful LSP `shutdown` retires the editor
handle before the reply. Existing MCP attachments expire at that point,
and new attachments to the handle return `stale_generation`.
Saved-file selection precedence is an explicit `--context`, an explicit `--root` and
optional `--profile`, negotiated MCP client roots, then the launch process's
captured cwd. A subsequent shell `cd` cannot change it. Equivalent symlink roots
canonicalize to one choice; multiple distinct roots return `ambiguous_context`
with choices. Register a Go project before attaching. Automatic invocation from
a non-Go directory initializes an inactive session with an empty tools list and
does not launch gopls. An explicitly selected non-Go root is `unavailable_root`;
a selected module that loads no packages is `workspace_load_failed`.
Relative `--root` values are made absolute by the launcher before IPC, using its
own cwd rather than the daemon's working directory.

MCP roots are queried only after `initialized`. In native mode the qualified backend omits
`InitializeResult.instructions`; the bridge does not invent that field. An
explicit attachment forwards native instructions exactly when supplied. When
client roots change, an implicitly selected connection rejects further work
with `stale_generation` and releases its old lease. Reconnect to select the new
roots. Explicit launcher selection remains authoritative.

The protocol version is `2025-11-25`, matching the qualified native endpoint.
The SDK is restricted to that version; requests selecting newer sessionless
protocol semantics are rejected before tool dispatch.
Native tools, descriptions, schemas, content, structured content and protocol
errors are preserved. The broker advertises only its supported capability
surface. It does not advertise client sampling/elicitation upstream or pretend
to support arbitrary server-initiated features. The qualified attached endpoint
does not use them; unsupported requests fail explicitly.

### Indexed saved-file queries

Use `goplsd mcp --indexed --root /absolute/path/to/checkout --profile index`
to select the shared index for one registered context. Set `goos` and `goarch`
in the profile to choose one of the following analysis targets. You can select
any target in this table on any supported broker host.

| Target OS | Target architectures |
| --- | --- |
| `linux` | `amd64`, `arm64` |
| `darwin` | `amd64`, `arm64` |
| `windows` | `amd64` |

Indexed profiles require `CGO_ENABLED=0` and offline module resolution. The
index accepts `-mod=readonly` and `-mod=vendor`, including the SDK's automatic
vendor selection. With `GOWORK=off`, select one main module at the checkout root.
To index a workspace, omit `gowork` from the profile to discover the checkout's
`go.work`, or set it to the absolute path of an explicit workspace file. The
index loads the main modules selected by `use` and applies the workspace's
`replace` declarations. At least one selected main module must belong to the
checkout. In Git-discovered projects, selecting a module in a sibling
worktree returns `unsupported_index_profile`. An explicitly selected external main module can
contribute definitions and references. Edit authority follows the registered
checkout and its explicit permitted edit roots.

The index respects registered directory exclusions and profile
`directoryFilters`. Nested checkout boundaries apply even when a filter admits
the directory. An excluded directory contributes no symbols or references to
the parent scope. A selected package that needs excluded inputs causes a load
error. A child checkout can be selected in its own context.

| Profile option | Indexed behavior |
| --- | --- |
| `-mod=readonly`, `-mod=vendor` | Use the selected SDK's module or vendor graph. The index never rewrites dependency declarations. |
| Build tags and `indexTests` | Apply the selected tags and include test variants when requested. |
| `directoryFilters` | Select the allowed source directories, subject to physical checkout boundaries. |
| `fileWatcher` | Accept `"off"` for native gopls subscriptions. The index still performs its own freshness checks. |
| `diagnosticsDelay`, `verboseWorkDoneProgress` | Accept a nonnegative Go duration string and a boolean, respectively. They affect native diagnostics or progress only. |

`GOFLAGS` accepts an empty value, `-mod=readonly`, or `-mod=vendor`. Other
indexed build flags, unknown gopls settings, alternate module files, arbitrary
overlays, tool executors, and writable module modes are refused.

Vendor mode reads `vendor/modules.txt` from the SDK-selected vendor tree and
checks saved vendor sources within the attachment's allowed roots. Definition
and references queries start in main-module files. Results can include vendored
declarations. Both operations return `unsupported_index_query` when the query
starts in a vendor file. The SDK
rejects missing or inconsistent vendor metadata when the selected graph needs
it. Repair the vendor tree before retrying. Reconnect after changes to workspace
membership, the profile, or the target of a vendor alias. Missing workspace
checksums surface as `workspace_checksum_missing`. Populate the checksum file
outside the broker and reconnect.

Set `GOAMD64` or `GOARM64` in the profile's `env` to select an architecture
feature level.
Otherwise the resolved Go SDK supplies the default. Supported levels are
`GOAMD64=v1` through `v4` and `GOARM64=v8.0` through `v8.9` or `v9.0` through
`v9.5`, with the optional `lse` and `crypto` suffixes. Equivalent feature
spellings use the same profile key. See the [Go build constraints](https://pkg.go.dev/cmd/go#hdr-Build_constraints).

The index uses the selected target and tags to load Go metadata, and compiler
exports for packages outside the checkout. Source analysis uses that target's
type sizes. Both the single and batch responses report the effective
`scope.goos` and `scope.goarch`. Checkout packages are type-checked from
source and never compiled. A package outside the checkout loads from its
compiler export only when the Go build cache already holds it; otherwise it is
type-checked from source, so a new module or build cache does not make the
index compile dependencies. As in gopls, a package that type-checks is indexed
even if the compiler or assembler would reject it, for example a function
without a body and no assembly. A type error returns `workspace_load_failed`.
A target or feature level accepted by the Go SDK can still fall outside the
indexed profile and return `unsupported_index_profile`. A feature value the
SDK rejects during resolution returns `invalid_configuration`.
The single-module profile keeps its existing settings and directory-exclusion
restrictions. Build flags are limited to tags and `-mod=readonly`.
`--indexed` is exclusive with `--editor-session` and `--multi`.

For one connection that can also use native tools, select
`goplsd mcp --hybrid --root /absolute/path/to/checkout --profile index`.
It offers `goplsd_definition`, `goplsd_references`, and the audited native
tool catalog. Single navigation calls use the shared index when it supports
the selection. Eligible refusals borrow a native saved-file keeper for the
request, with the same build profile and read scope. A timed-out request
can also time out while closing its borrowed client. The bridge reports
that cleanup failure at shutdown and keeps the connection usable.
An index-eligible hybrid
connection also advertises `goplsd_index_batch` for strict indexed batches
and historical snapshot reads. See the [unified MCP contract](unified-mcp-contract.md)
for the response schema, fallback limits, and keeper lifetime.

Indexed profiles exclude Go test variants by default. Set `"indexTests": true`
on a separate registered profile when navigation must include tests:

```json
{
  "goos": "linux",
  "goarch": "amd64",
  "cgo": "0",
  "gowork": "off",
  "indexTests": true
}
```

That profile indexes the ordinary package, its augmented internal-test package,
and an external `foo_test` package as separate build identities. Definitions in
test files and references between tests and production code are included without
duplicating production locations. Test-only imports, examples, benchmarks, fuzz
targets, and test files selected by the profile's build tags are analyzed; tests
are never compiled into binaries or executed. The synthetic test-main package is
not part of navigation. Adding, deleting, or renaming a selected test file, or
changing a test-only dependency API, publishes a new indexed generation.

The indexed connection accepts an absolute saved-file `uri` and a zero-based
UTF-8 `byteOffset` into an identifier for each lookup. As on the native route,
an offset past the end of the file, inside a UTF-8 code point, or between the
two bytes of a CRLF line ending returns `invalid_configuration`. The check
reads the saved file and uses it only when its bytes match the indexed
generation's inventory.

| Tool | Result |
| --- | --- |
| `goplsd_index_definition` | Definition of a supported symbol in the selected source scope |
| `goplsd_index_references` | References in the loaded packages of the selected main modules, with `includeDeclaration` defaulting to `true` |
| `goplsd_index_batch` | Definitions and references from one verified saved-file snapshot |

The batch tool accepts one to 16 entries in a `queries` array. Each entry
specifies `operation` as `definition` or `references`, along with its `uri`
and `byteOffset`. Reference entries may include `includeDeclaration`, and any
entry may include `lineDirectives`.
The response contains an ordered `results` array with `locations` for each
entry. A failed lookup, invalidated snapshot, or exceeded result limit fails
the call as a whole. Agents should send every saved-file query needed for one
task in a single batch so the checkout is verified once. The individual tools
are intended for tasks that need only one query.

Single-tool results carry `engine`, `coverage`, `scope`, and `locations` in
`structuredContent`. Batch results carry `engine`, `coverage`, `scope`, and
`results`. `scope` declares `savedFiles`, `mainModules`, `tests`, `goos`,
`goarch`, `cgoEnabled`, and `buildTags`. `mainModules` counts the main modules
selected by the workspace, or one for a single-module profile. The `tests`
field declares whether test variants participate. `coverage: "complete"`
applies only to that declared scope. Profiles that do not satisfy the indexed contract are
rejected with `unsupported_index_profile` rather than returning a narrower
result silently.
Locations use zero-based UTF-16 line and character ranges. The broker attaches
its context and generation to the result metadata. The indexed slice covers
supported functions, methods, variables, fields, constants, types, and labels.
Field lookups distinguish an embedded field from the type named by the same
token: definition follows the embedded type, while references follow the field.
Method references include corresponding concrete and interface methods when
their method sets can be compared exactly, including implementations assembled
from promoted methods on several embedded types. Exact reference search also
supports aliases, generic receiver instantiations, and anonymous structural
interfaces whose complete method sets can be serialized. Constraint interfaces
and signatures that depend on function-local named types remain
`unsupported_index_query`; the index does not substitute printed type names for
semantic identity. A method reference query is also refused when the
declaring package calls a corresponding method of an anonymous interface, or
of a named interface that no indexed workspace package declares, such as
`error` or `io.Reader`, because native gopls reports that call and the index
has no candidate for it. A call there on a concrete type from outside the
workspace, such as `*bytes.Buffer`, is returned when its method set
corresponds to the queried interface. Calls of a method that a corresponding
type embeds are returned from the packages that native gopls searches: those
that depend on the package of that type or on the declaring package. The
[method-reference report](indexed-method-reference-results.md#semantic-scope)
describes the rule.
Supported definitions can point into the selected SDK, module-cache version,
or local replacement. A reference query can include
that declaration while searching references in the loaded workspace packages.
Dependency locations are read-only results. The
[dependency definition report](indexed-dependency-definitions.md) describes
the verified source and cache boundaries. Like native gopls, the index ignores
`//line` and
`/*line*/` directives: a result names the physical file that contains the
identifier, with its physical line and UTF-16 range. A directive cannot move a
result to another file or grant access to the path it names, whether that path
is relative, absolute, missing or malformed. The directive is part of the saved
file's bytes, so changing it rebuilds that file's package like any other edit.

An index tool query, or a batch entry, can set `lineDirectives: true` to also
see where a directive places each location. The location stays physical and
gains a `lineDirective` object with a `status`. Only `mapped` adds the target
`uri` and `range`; `columns` is `utf-16`, or `unknown` when the directive
names no column, in which case the range starts at character zero. Targets
resolve like `go/token` adjusted positions: a relative name is joined to the
directory of the file that contains the directive. The service uses the same
anchored path resolver as the checkout proof. Every source and target must
resolve to an inventory entry in a selected read root, pass the directory
filters and exclusions, and match the observed bytes. The target URI names
the resolved file, or the link when that file lies outside the read roots.

Other statuses give the reason without revealing the path. `outside_scope`
includes filtered directories and excluded roots such as nested registered
checkouts. `unobserved` reports an in-scope file that exists outside the
observed generation. Other statuses include `no_filename`, `missing`,
`not_regular_file`, `unreadable`, `outside_target`, `target_changed`,
`source_changed`, and `unsupported_source`. `outside_target` means the line
or column falls outside the target or within a multi-byte rune. An edited
or deleted file cannot produce a stale mapping. Dependency declarations in
the module cache or SDK report `unsupported_source`.

One request, including a whole batch, budgets 16 MiB for directive reads
and retained input data. It reserves budget for line tables before creating
those tables and returns `resource_exhausted` when the budget is exhausted.
Historical `snapshot` reads cannot request targets, because the files on disk
may no longer match the snapshot. The `goplsd_definition` and
`goplsd_references` tools do not offer the option, because their native
fallback cannot report targets.
Packages with cgo files remain outside the index. The [cgo guide](cgo.md)
explains when hybrid requests use native gopls or the embedded engine and why
strict indexed requests are refused. Unsupported profiles return
`unsupported_index_profile`. A changing, unreadable, or over-budget graph can
return a readiness, load, or resource error. Save edits to include them in an
indexed generation.

The first indexed attach builds the in-memory semantic index and can be much
slower than a warm attach. Initial attachment uses a fixed 120-second
initialization budget even when ordinary requests use the default 30-second
budget. If the agent receives
JSON-RPC `-32803` with `retryable: true` and the message that initial indexing
exceeded the time limit, keep the daemon running and retry `initialize` through
a new `goplsd mcp --indexed` invocation. The daemon keeps the in-progress build
after the first client deadline; restarting it discards that work. Measured
first-run costs and the same-daemon retry result are in the [indexed acceptance
report](indexed-agent-acceptance.md#cold-first-start-and-retry).

Ordinary saved-file changes can replace an indexed generation within the same
session. Unchanged package artifacts stay available while the broker builds and
validates the successor. The broker waits for prior result deliveries before
replacing a generation and prunes the live artifact map after publication.
Without a store, an engine can reuse [recently dropped packages](semantic-artifact-store.md)
on the next branch switch until it releases its last checkout.
A verified checkout change can use the 120-second initialization budget for
background publication. The rebuild holds that checkout's publication lane.
A latest request waiting for the lane can reach its own 30-second deadline
while the rebuild continues. Keep the session open and retry the request
once the successor is ready.
On macOS and Linux the broker also saves package artifacts to SQLite in
`<runtime-dir>/artifacts` so a restarted daemon can restore them by key.
The [artifact store guide](semantic-artifact-store.md#default-location-and-overrides)
describes the memory-only fallback and how to opt out.
Every latest indexed request validates the complete saved source scope of its
own worktree, including selected `go.work` modules, local replacements, and
directory membership outside Git. A stable file is unchanged when its
modification time and size match. Files younger than two seconds are read again.
An edit that restores both an old modification time and size is unsupported.
When Go selects a source file through a symbolic link, the index reads its
observed target. The target must be a regular file in a read root or elsewhere
in the selected checkout, which is the selected worktree with Git discovery
and the registered root with discovery `none`. In the second case only that
file becomes readable, under the name of its link. Its directory is not
listed, a query by the target's own path returns `permission_denied`, and no
edit proposal may change the link or the target, even when the edit roots
cover them. Native contexts and editor sessions follow the same rule, and so
do links in local replacements inside the checkout.
The whole context is refused with `permission_denied` when a link outside this
rule is in the inventory: the link or a link it passes through leaves the
checkout, or it enters an excluded root, `.git`, or a directory below the
checkout root that has its own `.git` entry, such as a nested worktree or
clone, or it names a directory or a special file outside the read roots.
Each request verifies the link and its target, so an edited, retargeted, or
deleted target is noticed as other saved changes are. File notifications do
not cover links: a checkout whose inventory has one at attach reports
`watchingCheckout: false`, and its idle index is rebuilt by the next request.
Native contexts and editor sessions find the change at their next poll or
request.
Dependencies and the Go SDK are checked when the context attaches and after a
`go.mod`, `go.sum`, `go.work`, `go.work.sum`, selected vendor-tree, or local
replacement configuration change, rather than on every request.

For a ready generation the indexed tool can perform its semantic read before
the source scan and validate the result before delivery. If the scan detects a
compatible source change, the broker can publish a successor and retry the read
once using the same request deadline.
For an active indexed checkout, native filesystem notifications can start a
verified rebuild while the client is idle. On macOS the broker registers one
recursive FSEvents stream for related siblings. On Windows it uses a recursive
directory watch. Those notification streams only schedule work.

Linux has one fail-closed exception. On ext4, XFS, Btrfs, and tmpfs, a
`SnapshotJournal` can retain the proof established by a complete scan. A later
request checks that journal and may reuse the prior snapshot only while its
directory and file coverage remains complete and it has observed no selected
change, queue overflow, watch loss, mount change, or binding change. For a
symbolic link, the journal also watches every directory that the link passes. A
link that leaves the checkout's read roots ends the journal. The
public journal only proves the absence of changes.

If Linux reports an exhausted quota of inotify watches during installation,
the broker discards the incomplete journal. For one minute that observation
uses the portable file checks on every poll and request. The next check after
the minute tries again. Other observations can still establish or use their own
journals. If only the quota of fanotify marks is exhausted, the observation
works for at least a minute like one without fanotify.

The journal needs fanotify to watch the files. Docker's default seccomp
profile denies it, and older kernels and some filesystems do not report file
identifiers. There the broker relies on the inotify watches of the
directories, which Docker permits. They report every ordinary change: a write,
a replacement, a new, moved or deleted file. They miss two rare cases: a write
through a hard link that is in a directory outside the checkout, and a write
through a memory mapping before the mapping ends. To find these, the first
request after five seconds compares the metadata of the whole checkout with the
last snapshot, which takes tens of milliseconds for a checkout of 10,000 files.
A file inside the checkout that is a mount of its own also needs this
comparison, for every request.

The broker does not put an inotify watch on every file. Reading a file to
verify it wakes every other observer of that file, so two observations of one
checkout would keep invalidating each other, and a few large checkouts would
use up the watch limit of the user.

`goplsd status --json` reports the reason for comparisons of the whole checkout
in the `fullScans` field of a context. With `watch-limit` and
`unsupported-filesystem`, every request needs one. With `no-file-events`, one in
five seconds is enough, except for the mounts above. `indexedInventoryScans`
counts the comparisons and complete scans of a context with an index, and
`diskScans` those of an editor session. A
context whose requests use the observation of another context reports the
reason of that observation. The field is absent while a journal with file
events is in use, and always on macOS and Windows. A journal that has only the
watches of the directories keeps `no-file-events`. The field is also absent when
the journal is missing for a passing reason, such as a file that another program
has open for writing. Raise `fs.inotify.max_user_watches`,
`fs.inotify.max_user_instances` or `fs.fanotify.max_user_marks` for
`watch-limit`. A container that reports `no-file-events` has to be allowed to
call `fanotify_init`.

A retained observation can also refresh one regular file of up to 1 MiB
after an in-place save. Linux must report a single name through inotify
and the corresponding inode through fanotify. The broker reads that file
under a fresh lease, checks the remaining coverage, and computes a new
revision. Replacement by rename, ambiguous names, another changed file
or lost events still require a complete scan.

For opens without a change event, the request verifies each opened
file's recorded content under a read lease, at most 64 files at a time.
It checks a file again if it was reopened during verification.
A build, search or editor that reads many checkout files therefore incurs
only the cost of checking those files.
The verification budget covers the initial set of opened files plus one
retry per watched file in total, with a minimum budget of 64. Exhausting
that budget, a change during verification, a lost lease or a content
difference forces a complete scan. If Linux cannot remove 4,096 file
marks from a shared fanotify group after paths move, the broker
invalidates the remaining
journals and closes the group immediately. Their next checks rescan the
affected scopes. Unsupported filesystems and every coverage or validation
failure fall back to a complete worktree traversal.
Thus every request still checks its own worktree, but a supported Linux check
need not repeat the traversal when the retained kernel proof remains current.

During a save burst the broker coalesces pending wakeups. A foreground request
can preempt an uncommitted background scan. Status reports `watchingCheckout`
for an armed listener and
`observedUpdates` for successor generations published in response to a wake.

All reads in a batch share one generation and worktree-source validation. A
retry after a save reruns the whole batch against one successor.

To request a particular published version, copy `snapshot` from
`_meta["go-extras.github.io/goplsd/context"]` on a verified indexed result
into the next batch's `snapshot` argument. Use the snapshot's canonical
saved-file URIs, such as those returned in its locations. The answer uses the
requested immutable input version and reports `fresh: false` because it does
not observe disk changes. Only the byte offset check reads the saved file;
when a query's file no longer matches the snapshot, the batch returns
`stale_generation`, as for a replaced generation. The token does not retain a snapshot. If the
generation is replaced, retired, or unavailable, omit the token to get a
newly verified version. After an edit, omit `snapshot` whenever the request
must reflect the saved bytes.

Use a separate native `goplsd mcp` connection for broader Go tools or explicit
attachment to an editor's unsaved buffers. An indexed request uses its selected
checkout and profile throughout and does not automatically open a native keeper.
Editor LSP connections use native gopls.

### Several contexts in one client

Opt in with `mcp --multi`. This adds broker-specific tools while keeping all
ordinary native tool schemas unchanged:

Without an explicit `--root` or `--context`, this mode starts as a broker-only
connection and advertises the broker tools. It works from an unregistered
cwd and does not pick a default from client roots. With an explicit selection it
also advertises that context's native tools.

- `goplsd_contexts` lists the registered projects and their worktrees without
  activating them. With many worktrees the list is long. Set `path` to an
  absolute file or directory to get only the project that contains it. On a
  resilient connection, the answer is a short text with the projects, their
  own contexts and the number of worktrees.
- `goplsd_dispatch` takes `contextId`, a native `tool` name and its `arguments`.
- [`goplsd_search`](search.md) searches saved-file workspace symbols in an explicit set of contexts and returns each context's outcome.

```json
{
  "name": "goplsd_dispatch",
  "arguments": {
    "contextId": "c-REPLACE_WITH_RETURNED_ID",
    "tool": "go_search",
    "arguments": {"query": "Handler"}
  }
}
```

Each call captures its own context and epoch. There is no global current project
and no implicit cross-branch search. Context listing is bounded at 1,024 resolved
choices; registry status is separately paginated. Context IDs must be obtained
from the running broker; a removed or no-longer-indexed ID is `unknown_context`,
and a changed checkout/configuration incarnation is `stale_generation`.

### Keep the connection open during a load failure

For a registered project, connect with
`goplsd mcp --multi --resilient --root /absolute/path/to/repo`. Install the
same version of the service and launcher. An ordinary `--multi --root`
connection waits for the project and fails if it cannot load.

A resilient connection answers `initialize` at once and loads the project in
the background. The client gets the full tool list, with the Go tools, before
the load ends. A Go tool call waits up to 20 seconds for the project. If the
load takes longer, the call returns a `not_ready` error with `retryable` and
`retryAfterMillis`, the current stage and the elapsed time. The text asks the
agent to repeat the same call. `goplsd_dispatch` to another context does not
wait.

Files can change during the load. goplsd then tells the loaded session about
them, and the first request checks the result. Another load is only
necessary after a change of a module file, of the vendored packages, of a
`go:embed` file or of a cgo input.

A file that has nothing to do with Go does not delay an answer, for example a log
or a database that changes all the time. The files that count are the Go files,
the module files, the C sources and headers, the files that `go:embed` selects,
the files that a cgo tool has read, and all directories. In some projects with
cgo, each file counts, see
[the exceptions](cgo.md#embedded-engine-cache-and-invalidation).

After a project has loaded, a failed check of its files does not end the
session, for example if another program saves a Go file just then or if the
client cancels its request. The next check finds the same changes. The project
loads again only if gopls has ended or refuses the changes.

A Go tool call can name another project or worktree by an absolute
path, see [the client guide](ai-clients.md#other-projects-and-worktrees). The
connection then attaches to that checkout as well, with the same background
load, partial answers and recovery. If the other project has a profile with
the name of the session's profile, the call uses it, and otherwise its default
profile. Up to eight other checkouts stay attached at a time. One that has no
call for five minutes is released.

`go_workspace`, `go_search`, `go_symbol_source`, `go_package_api`,
`go_file_context`, `go_symbol_references` and `go_call_hierarchy` do not wait
that long. Five seconds after the start of the load they answer from the source
files. If the project is loaded for another client already, only the new connection is
slow, for example on a busy machine, and these tools wait like the others.

These tools also answer from the source files if the project is loaded, but the
complete answer does not come in time. For this, a call keeps a quarter of its
time, at most eight seconds. With the default limit of 30 seconds, the complete
answer has 22 seconds. The questions of one `go_query` call share this time.
Questions about the same project and file selection share a list of files and
the contents of each file as first read during the call. If the engine is slow,
goplsd starts reading up to eight seconds before the time for complete answers
ends. A quick answer needs no extra read. The service keeps at most 192 MiB of
source buffers across all calls. Questions read any files that do not fit
independently. The service releases the buffers when the call ends.

A partial answer has two text parts. The first begins with
`PARTIAL ANSWER` and says what can be missing, why there is no complete answer,
and when to repeat the call. The second has the format of the complete answer.
`_meta["go-extras.github.io/goplsd/partial"]` holds the same facts for a
program: `basis`, `canMiss` and `state`, then `stage` and `retryAfterMillis`
during a load, only `retryAfterMillis` after a late answer, or `failure` if the
project could not be loaded. There is no
context metadata, because the answer does not belong to a loaded context. A call
with `minSequence` always waits for the loaded project.

A call of `go_symbol_source` [without
`symbols`](ai-clients.md#list-what-a-file-or-a-package-declares) is different.
It always comes from the saved files, before and after the load. It is not
partial and has no context metadata. It waits for the loaded project only with
`minSequence`, because only the project can check that number.

A partial answer covers the main modules of the workspace with the target and
the build tags of the profile. It does not cover dependencies or the standard
library. `go_search` finds names that contain the query, but not those that
match only roughly. `go_symbol_source` does not find methods that a type has
from an embedded type. `go_file_context` shows package-level declarations, but not
the methods and fields that the file uses. `go_symbol_references` and
`go_call_hierarchy` compare names, as a text search does, but they know imports,
declarations and the files of the build. For a function of a package this is
nearly always the complete list. For a method or a field, the list can also have
those of another type with the same name, and the answer says so. The callers have
one level, and a path between two functions needs the loaded project. If the
source files do not answer a question, for example one about a package of a
dependency, the call waits for the project as before.

If the service cannot read the project or a Go cache, for example because macOS
[waits for the user](install.md#cache-access-at-login), the load cannot end. The
tools then name the directory and what the user has to do, after 5 seconds
instead of 20. After the repair, the same connection loads the project.

Diagnostics, vulnerabilities and renames never come from source files alone: an
incomplete list would look like a complete one. Their `not_ready` error names the
tools that already answer.

The service gives one load attempt two minutes. After a timeout or an
overload the connection starts the next attempt by itself, up to five in a
row. Each one continues from the caches that the previous one filled. Other
failures, such as a missing workspace checksum or an inventory limit, end the
load. A missing dependency [ends it only](#work-with-a-project-that-has-missing-dependencies)
if no package is complete. The Go tools then return the reason and the
next step. The tools above still answer from the source files if goplsd
can read the build configuration, and add the reason. After a repair, the next
Go tool call repeats the load, at most once in 10 seconds. The client does not
have to reconnect.

If the service retires the workspace, for example after a change of its
configuration, the connection loads it again and repeats the call. A client
that disconnects cancels the load.

The tool list before the first load is the default list of the pinned
engine. If the project turns out to offer other tools, for example because
its profile sets `mcpTools`, the connection sends
`notifications/tools/list_changed`.

### Load a project before the first question

An agent often makes a new worktree for each task, and its first question would
meet a project that is still loading. The [hooks of the
plugin](ai-clients.md#a-text-at-the-start) see the start of an agent and its
commands before that. If an agent starts in a module, or a command names or
searches Go files, the hook sends the module to the service and does not wait.
The service then loads the project without a client. This is only a guess, so it
has limits:

- It loads only registered projects and their worktrees. Another module of a
  registered repository has to wait for a call.
- It never closes another project to make room, also not the same project with an
  older configuration.
- It uses at most a third of the simultaneous loads (`--max-initializing`), or
  one of two or three. With a limit of one there is no such load.
- It loads each module at most once a minute. With an `--idle-ttl` of more than a
  minute, this also keeps a project open while the agent works there without
  goplsd. It does not count as a question, so the background checks of the files
  slow down and end as in any project that nobody asks about.

### Work with a project that has missing dependencies

A project loads if the Go command can list its packages and at least one of
them is complete. Other packages can have an import without a module, a module
that is not in the cache or in `go.sum`, or a file with a broken package
clause. They limit the answers instead of the whole project:

- The first answer to a client starts with a note. It gives the number of
  packages with a problem in themselves or in a dependency, the file and line
  of each unresolved import, the module, and a command that can repair it.
- Later answers that depend on all packages, such as `go_search`,
  `go_symbol_references`, `go_rename_symbol` and `go_diagnostics`, start with
  one sentence. A missing package makes such a list shorter without any other
  sign.
- `goplsd_workspace_status`, `goplsd doctor`, `goplsd status --json` and the
  entries of [`goplsd_search`](search.md) have the details in `incomplete`. A
  support bundle has only the two counts, except with `--include-paths`.

The next Go tool call notices a repair in the project files or a module that
was added to the module cache, and says when all packages are loaded. goplsd
lists the packages when it loads the project and when a file with a known
problem changes. A new import of a missing package does not start the note, but
`go_diagnostics` reports it.

goplsd still refuses a project in which every package has a problem, and one
whose packages the Go command cannot list, for example because `go.mod` is
invalid or `go.work.sum` lacks an entry. In the first case `goplsd doctor`
lists the problems too. The saved-file index and the separate gopls backend
need every package. An `--indexed` connection, a `--hybrid` one that can use
the index, and that backend refuse a project with any gap.

### Read the state of the selected project

Use the MCP client's tool inspector to call `goplsd_workspace_status` with
`{}`. It answers at once. It does not check the freshness of an individual
answer.

| State | What to do |
| --- | --- |
| `inactive` | No default was selected. Use an explicit context ID. |
| `loading` | Wait, or repeat the call. `stage`, `elapsedMillis` and `attempt` show the progress. |
| `degraded` | Read `failure.code`, `failure.message` and `nextStep`. Check the same profile with `goplsd doctor --root /absolute/path/to/repo --json`. |
| `attached` | The default workspace has a live attachment. Use the Go tools or dispatch to the returned `contextId`. |

`{"retry":true}` starts a new attempt for a degraded workspace at once and
waits for it like a Go tool call. It cannot change the path or profile, start
a download or edit project files. If the selection itself is invalid, fix the
configuration and reconnect.

For `timeout`, check service load and [access to the Go caches](install.md#cache-access-at-login).
For example, macOS can wait for a decision about a removable volume while
the service already accepts control requests. A timeout alone cannot tell
you which operation was slow.

### Keep the connection open during a restart

A resilient connection also stays open when the service stops, for example
for `goplsd daemon update` or after a crash. The launcher waits for the
service, connects again, repeats the initialization and selects the project
again. Then it sends the calls that had no answer. This is safe because no MCP
tool changes files, and the new service reads the saved files again. The
client gets `notifications/tools/list_changed`, because the service can be
another version.

A call waits up to 20 seconds for the service. After that it returns a
`not_ready` error with `retryable`, and the text asks the agent to repeat the
call. If eight calls wait already, the next one gets this error at once. If the
service stops twice during the same call, the call returns a `backend_failure`
error and is not sent again. Without a service, the launcher answers a `ping`
itself.

The first connection needs a running service. Without one, `goplsd mcp` ends
with an error. It also ends if a new service does not support its launcher.
Then check that the client's configuration names the updated `goplsd` binary,
and reconnect in the client. Connections without `--resilient` end with the
service. The [language server for several
checkouts](editors.md#serve-several-checkouts-to-one-client) always waits for
the service.

## Files that the build leaves out

A loaded project has one platform and one set of build tags. The engine knows
nothing about a `_linux.go` file on a Mac or about a file behind
`//go:build integration`. A resilient connection looks at these files itself
and adds a text part to the answer. It names a setting that selects each file,
such as `GOOS=linux` or `-tags=integration`.

| Tool | Addition |
| --- | --- |
| `go_workspace` | The platform of the build, and the number of files that it leaves out, by setting. |
| `go_search` | Declarations in these files. If the engine finds nothing either, the answer says that they were searched. |
| `go_symbol_source` | The code of a declaration that only these files have, or the positions of the variants for other builds. |
| `go_package_api` | The files of the package that are left out. |
| `go_symbol_references` | Files that mention the name and are in the same package or import it. |
| `go_call_hierarchy` | The same list for a question about callers, and for any question about a function in such a file. The call names that file with `file`, or with `from_file`. |
| `go_rename_symbol` | The same list as for references, marked `INCOMPLETE`: the edits do not cover these files. |
| `go_file_context` | For such a file, a `PARTIAL ANSWER` for the build that selects it, in place of an error. |
| `go_diagnostics` | For such a file, the reason for the error and a `go vet` command that checks it. |

All of this is found by name, without type information. A mention can be
another symbol with the same name, and a call through an interface can be
missing. For complete answers, add a profile with the other `goos` or build
tags to the project. If the files cannot be read within five seconds, the
answer comes without the addition. If `go_symbol_references` asks about several
symbols and at least one of them is complete by then, the answer keeps its
notes and names the symbols that are missing. Connections without `--resilient`
and `goplsd_dispatch` return the native answers unchanged.

## Profiles and dependency scope

A project file can define several profiles:

```json
{
  "name": "example",
  "root": "/absolute/path/to/repo",
  "discovery": "git",
  "defaultProfile": "linux",
  "profiles": {
    "linux": {"go": "/absolute/path/to/go", "goos": "linux", "goarch": "amd64", "cgo": "0"},
    "darwin": {"go": "/absolute/path/to/go", "goos": "darwin", "goarch": "arm64", "cgo": "0"}
  },
  "directoryFilters": ["-generated"],
  "permittedEditRoots": []
}
```

`directoryFilters` follow gopls: entries apply in order, relative to the
directory of the project, or to its counterpart in a worktree. Another module
of the project gets the part of the list that is for its directory. When neither the registration nor the selected profile sets
`directoryFilters`, a context uses gopls's default, `["-**/node_modules"]`, so
an installed JavaScript frontend is neither loaded nor charged to the inventory
limits. A list set by either replaces the default; add `-**/node_modules` to
keep that exclusion. An empty profile list, `"directoryFilters": []`, includes
`node_modules`. The broker passes the effective list to gopls and applies the
same list to the checkout inventory. An editor's own `directoryFilters` can
narrow the backend's view, but cannot add an excluded directory back.

Most projects need no list. The inventory also leaves out these directories,
with any filters:

- Directories whose names begin with a dot, such as `.claude` or `.cache`. The
  Go command skips them in `./...` too.
- Other checkouts below the selected one: linked Git worktrees, and clones or
  submodules with their own `go.mod`.

A hidden directory is still listed if a `//go:embed` pattern selects it, and
both kinds are if a module of the workspace is inside. To list another one, add an
inclusion that names it or something below it, for example
`["-**/node_modules", "+.github"]`. An inclusion of its parent is not enough.
A tool request for a file in a directory that is left out is refused with
`permission_denied`, because goplsd would not notice when the file changes. Two
cases are not detected: a package that is imported by a path with an element
that begins with a dot, and other files of a package in such a directory that
an editor has open.

An explicit profile overrides captured service inputs. Its explicit target,
workspace, build flags and analysis settings belong to the keeper. Verified Go
executable identity and incompatible launcher/cache inputs belong to the process
shard key. `doctor` reports the fingerprint, selected Go version and reason for
sharing or sharding. Root paths and module names are not substitutes for these
identities. `GOWORK=off`, explicit workspace files and ordinary ancestor discovery
are distinct modes. Local replacement and `go.work use` directories become
read dependencies with explicit provenance, even when outside the checkout.

A workspace file serves a module only if it names this module or one below its
directory. For any other module, goplsd uses the `go.work` file that the Go
command finds and that does so, or else `GOWORK=off`. So a profile can name a file
outside the repository: its `use` directives are for the main checkout, and a
worktree never gets answers from there. `goplsd doctor --root DIRECTORY` shows such
a file as `unusedWorkspaceFile`. At the root of a worktree, goplsd
takes the counterpart of the module that the file names. If it names several,
the answer lists the modules to choose from.

The resolver forces local/offline Go resolution: `GOTOOLCHAIN=local`, `GOENV=off`,
`GOPROXY=off`, `GOSUMDB=off`, `GONOPROXY=none` and `GOVCS=*:off`. It reads workspace/module JSON and validates
the installed toolchain. Missing dependencies require a separate user operation;
`doctor` does not fetch them or modify the checkout. These settings are a Go
execution policy, not an OS network sandbox.

Package loads use a validated readonly/vendor module mode. Write-enabling flags,
alternate module files, arbitrary overlays and tool executors are rejected. A
read-only overlay protects `go.work.sum` because Go can update that file even
in readonly module mode. The embedded MCP keeper uses a private copy from
startup through shutdown. A missing file starts as an empty copy. If the Go
command needs to add a checksum, attachment reports `workspace_checksum_missing`
and leaves the original file alone. Restore the required checksums with your
usual project tooling and retry.

When a workspace declares local replacements, the resolver asks the Go SDK
which of those modules the build selects. It uses a module pattern for each
replacement path so that caching unrelated modules for another project does
not trigger a checksum update. The patterns also match nested modules under
the same prefix. For unusual paths or an oversized argument list, the resolver
uses the full module listing. Both queries keep the same read-only guard.

The managed runtime uses `fileWatcher: off`; the broker owns watch registrations
and disk observation. Explicitly enabling gopls's server-side watcher is rejected
by the qualified policy. See the reproduced lifecycle findings in the patch
ledger. Parent contexts exclude discovered nested checkouts before initialization,
except those in hidden directories, which gopls skips itself. A child remains
independently selectable despite the parent's filters.

## Freshness and edit proposals

Every admitted native semantic operation reconciles a bounded source inventory
before dispatch and checks it again before accepting the result. Stable files
reuse their modification time and size; files younger than two seconds are read
again. For a source-only change, the broker sends the negotiated watched-file
events to the existing keeper and follows them with a `gopls/sessions` request
on the same LSP connection. Its reply is both an ordering fence and a check that
the acknowledgement came from that keeper. The broker then repeats its final
inventory validation, publishes the next generation, and reconnects the
client's native MCP transport without rebuilding the keeper. A change to
`go.mod`, `go.sum`, `go.work`, `go.work.sum`, a selected vendor tree, or local
replacement configuration keeps the full rebuild and initial-load path.
Creating, deleting or changing a file that a `//go:embed` pattern selects
takes the same path. gopls reloads package metadata only for Go and module
files, so the existing keeper would keep the go command's earlier embed
result, such as `no matching files found`. The broker reads the patterns from
the saved Go sources in the directories that enclose the changed file. A file
that no pattern selects stays on the source-only path. A source that cannot
be read against the inventory, or a directive that cannot be parsed, counts
as selecting every file below its directory. Polling also discovers package
additions, atomic file replacement, embedded resources, local dependencies and
bulk Git changes. When a native read-only call races a save, the broker
discards its old answer. It can replay the call up to four times under the
original deadline if a compatible successor has already been published or if a
check found a source change with current external inputs and unchanged
configuration. Each retry refreshes the session and checks the new answer. A
save during that refresh also leads to a retry.
If the final check itself discovers a concurrent save, the broker can
recalculate a successful `go_rename_symbol` preview or `go_diagnostics` with
an explicit, nonempty file list once under that same deadline. The named
files and all proposed targets must still have the same complete fingerprints.
The new generation must yield an identical response and identical edit
preconditions. Only the newly validated result can reach the client. A changed
preview returns `not_ready`. The broker never applies the proposed edits or
retries a failed call.

An opt-in indexed query can read the published immutable snapshot immediately.
Indexed lookups and checkout verification can overlap within a context under
the normal global request budget. A full checkout observation can serve the
requests that registered before that observation started. The broker also
requires the published generation and its pinned configuration to agree before
delivery.
Ordinary saved-source changes can reconcile the index and trigger one retry
within the original request deadline. Indexed contexts do not duplicate this
proof with periodic background checkout walks. Their status reflects the last
verified publication; every new latest query observes its worktree source scope
and file membership on its own path before delivery.

Repeated checks of a bound index reuse pinned dependency, SDK, and Go build
facts. Changes to `go.mod`, `go.sum`, `go.work`, or another selection input fall
back to full workspace resolution before another result is published.

A delivered LSP notification is not a flush acknowledgement. Freshness means
the broker accepted matching bounded disk observations around the operation.
It does not claim an atomic snapshot against arbitrary concurrent filesystem
writers. A racing observed change rejects the result. Invalid or changing
configuration, overflow, load failure and expired refresh remain explicit errors;
they do not become a ready context. Changing workspace membership or profile
identity requires a new connection rather than silently retaining old roots.

Optional `_meta["go-extras.github.io/goplsd/context"]` records context identity,
backend epoch, generation, observed sequence, disk revision, profile and client
provenance. A client can request an integer minimum sequence using:

```json
{
  "name": "go_search",
  "arguments": {"query": "Handler"},
  "_meta": {"go-extras.github.io/goplsd/minSequence": 4}
}
```

The minimum is a nonnegative JSON integer no greater than `2^53-1`. If it has
not been observed within policy, the request fails explicitly; the broker does
not invent a sequence. Native content is not rewritten to add provenance.
Omitting the minimum and sending zero are valid; an explicit JSON `null` is
rejected.

Audited file, directory and location selectors are validated against the
physical context scope, then sent to native tools using canonical filesystem
paths. This makes aliases such as macOS `/var` and Windows short directory names
select the same files as the keeper. Other arguments, native schemas and result
content retain their native form.

`go_call_hierarchy` follows calls between functions, and `go_symbol_source`
shows code by name. They are part of the embedded engine, and the private backend
does not have them. See [follow a call chain](ai-clients.md#follow-a-call-chain)
and [read code by name](ai-clients.md#read-code-by-name).

Rename and diagnostics quick fixes return proposed edits. The broker never
applies them and the keeper denies `workspace/applyEdit`. The whole proposal is
validated against context edit roots, canonical paths, nested checkout exclusions
and file content/existence preconditions. An external dependency is read-only
unless `permittedEditRoots` explicitly grants an appropriate subdirectory of
that already-resolved dependency. The same holds for a module of another Git
repository inside the checkout, such as a clone or a submodule that a `replace`
directive selects. A repository that contains a main module, for example through
`use` in `go.work`, belongs to the project and can be edited. A session in such
a repository edits only that one, not the checkout around it, if all main
modules are in it. An out-of-scope proposal is rejected as a whole.

The qualified mutation audit denies `go_vulncheck`: it starts a separate process
and has cache/network effects outside this release's bounded execution contract.
Its native catalog entry is preserved and invocation returns a broker policy
error. Unknown future tools also require an audit before execution. Other admitted
native tools retain their semantics. Unsaved editor overlays and file application
are outside the headless M1 interface.

## Limits and recovery

The shared engine allows 24 warm contexts and six simultaneous
initializations. The private backend and isolated engine allow eight
contexts and two simultaneous initializations. A lower explicit context
limit also caps the default number of simultaneous initializations in
shared mode. All modes allow eight active operations, 128 pending
operations, eight pending per client, 8 MiB queued request
bytes, 1 MiB input frames and 4 MiB results. A slow socket writer has five seconds
to accept a result. Connection admission is bounded at 64. Notification queues
are bounded independently.

An editor's LSP connection queues its requests and notifications in order,
up to the 8 MiB budget, where each frame counts its size plus 1 KiB. When the
queue is full, the broker stops reading from that editor until it has
forwarded earlier frames to gopls, so a burst of `didOpen` or `didChange`
notifications slows the editor down instead of closing its session. Nothing
is dropped or reordered. A request beyond 128 pending requests of that editor
gets a retryable `overloaded` error reply, and a request that has waited
longer than the 30-second request timeout before the broker can forward it
gets a retryable `timeout` reply. The session continues in both cases. A
notification's timeout starts when the broker begins to forward it, so a
slow backlog does not end the session.

The editor's answers to gopls requests and its `$/cancelRequest`
notifications do not wait for queue space, but the broker reads them only
after the frames sent before them. If gopls needs such an answer to finish a
notification while the queue is full, the session ends with `timeout` 30
seconds after that notification was forwarded. Only an unbounded queue could
avoid this. It needs more than 8 MiB of frames queued behind the answer from
an editor that gopls waits on, for example one that sets
`verboseWorkDoneProgress`, so gopls asks it for a progress token in every
`didOpen` and `didChange`.

The broker sees that an editor has disconnected when it next reads from it.
With a full queue that happens only after earlier frames were forwarded, so
the editor's handle can stay listed and attachable for that time. It is then
retired as after any other disconnect.

Inventory defaults are 100,000 files and 512 MiB of
scanned data per context; the broker stores fingerprints, not all file contents.
Directories excluded by `directoryFilters`, hidden directories and nested
checkouts are not scanned and do not count. A file over 1 MiB that cannot
decide what the Go command loads, such as a built program or a video, counts as
a file but not as bytes. The broker observes it by size and modification time.
Use `goplsd serve --max-files N` and `--max-inventory-bytes N` to raise the
limits for a foreground service with larger inventory requirements.
`goplsd status --json` reports the effective byte limit under
`manager.limits.maxInventoryBytes`. A context above either limit is refused
with `resource_exhausted`. The message names these settings and up to three
directories that use the most of the limit. A support bundle omits those
names, except with `--include-paths`. An editor receives it as the error response to `initialize`.
The `runtime` object of `status --json` describes the broker process's own Go
runtime: the goroutine count, completed collections, the heap that the last
collection marked live (`heapLiveBytes`), and the `runtime/metrics` memory
classes, which add up to `totalBytes`. `heapReleasedBytes` has been returned to
the operating system. `metadataBytes` (span, cache and other runtime metadata)
mostly stays sized for the largest heap the process has reached; parts of it,
such as the collector's work buffers, can shrink again.
A project without a client closes after five minutes (`--idle-ttl`). The six
projects that clients asked last stay open for 30 minutes (`--recent-contexts`,
`--recent-ttl`), because an agent with `goplsd query` has no connection between
its questions. A project that a client still holds counts as one of the six. This longer time does not apply while the live heap is larger than
an eighth of the memory of the machine or container, and to a project that was only
[loaded ahead](#load-a-project-before-the-first-question). An explicit `--idle-ttl` without one of the two flags is for all projects.
So is the default time without shared packages (`--share-packages=false`).

A background check looks for changed files every second after a request, and less
often later. A project without a client is not checked at all after `--idle-ttl`
without a request. When a check has found a change, it stops until the next
request, which looks at the files itself. Shards also have a cumulative
session-creation budget and are drained to release process-global caches.

An indexed `CallTool` read releases its active-operation slot before the
immutable lookup while retaining its pending-request and byte budgets. This lets
simultaneous queries for the same worktree reach the shared observation instead
of serializing behind the global execution limit. Snapshot reads retain their
active slot through the lookup. The per-client limit still bounds one agent to
eight pending calls. The MCP transport groups bursts for up to 5 ms of quiet
in indexed mode and 1 ms in hybrid mode. A full group can start immediately.
Indexed queries in the same group share a binding check. Direct hybrid
`go_*` calls skip the wait and perform their own checks. When peers are
queued for the same worktree, a reader waits at most 100 ms for their
immutable lookups. A ready group can start its checkout proof immediately.
Callers that arrive during an active proof share the next observation.

On large workspaces, a cold module load may take longer than the default
two minutes. Use `goplsd serve --initialization-timeout 6m` to allow a
longer context or client initialization. This does not change the separate
30-second budget for individual requests, including editor requests during
startup. Adjust `--request-timeout` separately if needed. The client also
needs to allow enough time for the response.

The following example sets explicit limits for a busy service.

```sh
goplsd serve --backend /path/to/gopls --backend-manifest /path/to/gopls.manifest.json \
  --max-contexts 16 --max-initializing 2 --max-concurrent 8 \
  --max-pending 128 --max-backends 4 --idle-ttl 3m --request-timeout 45s
```

Registrations may greatly outnumber resident contexts. When all contexts are
pinned or another budget is exhausted, the service returns a typed overload or
resource error. It does not claim a per-context RSS estimate. Polling cost grows
with watched source size; benchmark-driven optimization belongs to M3.

A native context or an editor session that nobody uses is polled less often.
The time between two polls is a tenth of the time since the last request or
editor message, but at least `--poll-interval` and at most 30 seconds. A longer
`--poll-interval` stays as it is. A request checks the files itself, so it sees
every saved change at once. Only `status` and the diagnostics of a silent editor
can lag behind the disk by that time. The `status` of a project that stays open
without a client and is no longer checked can lag until the next request. An editor session on a separate gopls
(`--backend`) is always polled at `--poll-interval`, because its requests do not
check the files.

After five minutes without any request, the shared engine drops results that it
kept only for reuse, collects its garbage and returns free memory to the
operating system. It does this once until the next request. Loaded projects stay
loaded.

Backend failure invalidates its epoch. Recovery is bounded and reconstructs
from saved files and explicit profiles. Requests are not automatically replayed.
Ordinary client disconnect releases its MCP transport, not another client's
keeper. Retirement closes native transports before keeper teardown. Process
ownership uses an inherited lifetime pipe/handle; persisted PIDs never authorize
attachment or signalling. Abrupt broker death closes the owned backend's lifeline.

A restart, drain, or upgrade gives a backend a five-second stop budget. Each keeper
first asks gopls to shut down its session; these requests can use at most four
seconds. The supervisor then closes the lifetime pipe, and the backend exits.
It always has at least one second to do so before the supervisor kills it. A
shutdown request that gopls did not answer in time does not fail the restart
when the backend exits on its own. If the backend also ignores the closed pipe,
it is killed and the restart reports the unanswered shutdown.

```sh
goplsd context close --id CONTEXT_ID --json
goplsd context refresh --id CONTEXT_ID --json
goplsd backend restart --id SHARD_KEY --json
goplsd backend upgrade --backend /new/gopls --backend-manifest /new/gopls.manifest.json --json
```

Replacement preparation copies the binary and manifest into a private owned
snapshot and qualifies that pair before pausing admission or draining leases.
The pair is inspected again before and after drain. Changes to the installer
paths cannot replace this prepared candidate. Failed preparation preserves the
accepted executable and active leases; a failure after drain keeps the previous
executable selected but cannot restore already-closed leases. A later failure
does not publish an unverified replacement.
The private variant is pinned; arbitrary newer gopls versions are not accepted.

## Diagnostics and access boundary

`status --json` has `version: 1` and a result with `schemaVersion: 1`. Use
`--offset` and `--limit` to page registrations, and `--id` to inspect one context.
Context state, generation, epoch, lease/request counts, freshness, queues,
watch registrations, configured budgets and recent removal events are distinct
from process state. A live PID alone never means ready.

The [live dashboard](dashboard.md) draws the same status as a local web page.

`startedAt` and `sampledAt` date the reply. `processes` separates the daemon,
private backends and the Go and Git commands running at that moment. It
reports CPU time, memory, open files and the daemon's own file limit.
A null value means that the platform does not report it. `memoryKind` names the
measurement: `footprint` and `resident` count physical memory on macOS and Linux.
`private` on Windows counts committed private memory, which may not all be in
physical memory. All projects share the daemon, so nothing here belongs to a
single project.
`system` holds the file table of the whole computer.

`worktrees` names the checkout, branch and profile behind each context ID. A
context reports its request count, client IDs, the times of its last analysis
and failure, and that failure. `manager.projects` keeps the last outcome of a
project after its context is gone, and of one that failed before it had a
context. Reading the status does not extend an idle period. A support bundle
omits worktree names and branches, except with `--include-paths`. Check them
before you share that bundle.

The `index` section counts resident profile groups, checkouts, snapshots,
package artifact entries, replacement handoffs, and occupied engine slots.
It also totals metadata commands, verified metadata matches, artifact hits,
and type checks from successful publications in the resident groups. These
counters expire with a group. Use the manager's activity and queue fields
alongside them when checking cleanup under load.

`index.externalBytes` and `index.externalHashedBytes` describe the external
inventories used during successful index builds. The former counts the full
file sizes charged to the inventory budget. The latter counts hashed bytes.

`doctor` resolves a selected workspace and runs the same read-only package
preflight used after keeper initialization, without starting a backend. It
distinguishes an invalid SDK, an unavailable cache path, inputs absent from the
selected offline module cache, a missing workspace checksum, and other package
load failures. Each category has a fixed remediation; native stderr, source
text, cache values and credentials stay private. For a project that works with
[missing dependencies](#work-with-a-project-that-has-missing-dependencies) it
is healthy and lists them in `incomplete`. The preflight lists packages
without compiling them, so it never runs cgo. When a selected package has cgo
files, it also looks up the C compiler that `go env CC` names, using the
profile's `PATH`, and reports a missing one as a package load failure
(`workspace_load_failed`) instead of letting gopls answer from a partial
analysis. See [cgo compiler admission](cgo.md#compiler-admission) for the
launcher lookup and remediation contract.

`support --json` emits a local support bundle with project names and paths
omitted by default; `--include-paths` explicitly includes them, together with
the packages and modules that did not load. Neither command
uploads anything. Environment values, source text, credentials and arbitrary
backend exception strings are excluded. Opaque IDs and fixed failure categories
remain for correlation. Structured logs include generated request and client
IDs, context generation, epoch and latency. Metrics use fixed latency buckets
and scalar counters, without per-project/request label cardinality.

Broker and LSP use private owner-checked pathname sockets. Raw native MCP is
still loopback TCP but requires a random per-epoch bearer, read from a private
owned credential file. Every route authenticates before serving SSE or POST.
No token is placed in a URL or ordinary log. The optional dashboard is a
separate process with its own [access rules](dashboard.md#access-and-privacy);
its link carries a one-time code in the fragment, never a token. Debug
listeners are disabled.
Same-user authentication does not sandbox code against a compromised process
running as that user, and this is not a remote multi-tenant service.

CLI exit codes are 0 for success, 1 for an operational/diagnostic failure and
2 for invalid invocation. MCP stdout remains protocol-only on every path.
