# Project, checkout and build resolution

M1 separates durable registration from checkout discovery, Go configuration and
resident analysis. Listing or inspecting the registry does not initialize gopls.
Management resolves a requested project, physical checkout and named profile
before admitting a keeper through the context manager.

## Registration and persistence

The version 2 registry stores an opaque project ID, configured and resolved root,
display name, discovery policy, named profiles, default profile, relative
directory filters and optional permitted external edit roots. A registration can
refer to a temporarily missing directory. Its ID and configuration revision remain
stable when the directory disappears or returns.

Adding an equivalent canonical root and configuration is idempotent, including
symlink aliases and temporarily dangling aliases. A conflicting registration
returns `conflict` with the existing project ID and revision. Updates and removals
require the observed nonzero revision. A stale revision fails before publication;
the caller can inspect that ID and retry deliberately. Removing registration
metadata does not remove repository files, Git worktrees or Go caches.

Each operation reloads the registry under a bounded interprocess lock. The lock's
inode remains in place so concurrent processes cannot lock different replacement
files. Writes use an exclusive temporary file, sync it, then atomically replace
the document. Unix also syncs the containing directory; Windows uses a write-through
replacement. Version 1 migration preserves IDs and is published only after the
whole requested transaction succeeds. Corrupt documents, trailing JSON, unknown
fields and unsupported newer versions are rejected without rewriting them.

The registry is limited to 4 MiB and 4,096 projects; one supplied configuration is
limited to 2 MiB. Unix validates owner-only directory/file permissions and refuses
symlinks in the resolved storage path. Windows creates objects with the process
user's SID and a protected owner-only DACL, validates opened object handles, and
coordinates writers with `LockFileEx`. Existing public files are rejected, not
silently repaired. Runtime sockets, backend epochs and process state are separate
from the registration document.

## Physical checkout identity

Initial Git discovery uses `git worktree list --porcelain -z`. NUL record parsing preserves
spaces, Unicode, tabs, newlines and carriage returns where the filesystem permits
them. Bare records are inspectable but cannot become editable checkouts. Detached,
locked and prunable states are descriptive: discovery does not repair, prune,
remove or check out anything.

On supported macOS and Linux layouts, the resolver captures a bounded proof of the Git
configuration, common directory, worktree registry, and selected binding during
attach. Later checks re-read those files through the built-in Go reader and
start no system Git subprocess while the proof matches. This holds for every
profile. If a worktree was added or removed, or a branch was switched, the
reader reads the metadata again. A changed configuration or an unfamiliar
layout returns to ordinary Git discovery instead of guessing; such a layout is
examined again after a minute.

An include in the user's or the system's Git configuration, for example an
`includeIf` with another identity, does not prevent the proof, because Git takes
the layout of a repository only from the repository's own files. An include
there does prevent it. With `extensions.worktreeConfig`, the proof requires that
neither the primary nor the selected checkout has a `config.worktree` file.

Resolution checks the Git membership of the selected checkout. Of a nested
checkout it uses only the path, so locked worktrees and records of deleted ones
need no further check.

An editor or native MCP client uses these checks during attachment and before
each call. Routing still considers all containing
checkouts. Resolution selects the deepest one and excludes nested checkouts.
For a verified direct SDK, the resolver also reuses the answers of `go env` while
their inputs are the same:

- the executable, the SDK defaults, the target and the other settings of the
  profile
- the closest `go.work` file above the root, if the profile does not select one
- the C compiler in `PATH`, if the profile leaves the choice of cgo to Go. For the
  platform of the host, Go uses cgo if it finds its default compiler.

The root needs its own `go.mod` file or has to be the root of the workspace. If Go
decided about `go.work` or cgo in another way than goplsd expects, or if a flag
such as `-asan` makes it check the compiler, the resolver asks Go again each time.
It always reads the current module declarations, checks local replacements and
selects the vendor mode.

The common Git directory is a repository grouping key. A checkout ID additionally
depends on physical directory and Git metadata identities. Linux uses device,
inode and filesystem birth time. Both the checkout root and its Git metadata
directory must expose stable birth time. If Linux cannot obtain this evidence,
the checkout remains listed as unavailable with
`unavailableReason: "stable_incarnation_unavailable"`. It does not substitute
mutable ctime or inode-only identity and does not write a marker into the
checkout. Darwin uses device, inode and birth time. Windows uses
volume/file identity and creation time. This evidence is recomputed rather than
kept only in an in-memory cache, so a deleted checkout recreated at the same path
cannot inherit an earlier identity after a daemon restart. A move preserves the
physical checkout ID when the filesystem proves continuity, changes its location
generation, and produces a new context route.

Polling fingerprints also retain this stable incarnation evidence for inventoried
directories, so replacing an empty directory changes the observation revision.
On Linux, a directory without filesystem birth-time evidence makes the inventory
unavailable rather than falling back to an inode that the filesystem may reuse.

Discovery is bounded by a 30-second operation deadline and 10 seconds per command.
The resolver reports unavailable roots separately and never erases registration
intent on a failed scan. With `discovery: none`, the configured directory is
the fixed checkout root even when it contains Git metadata. The broker checks
physical directory identity and source freshness. Register each root separately
with this policy. For automatic worktree enumeration and Git membership checks,
choose `discovery: git`. No shell interprets path arguments.

## Go workspace and dependency scope

The resolver verifies the selected Go SDK and runs read-only `go env` with
explicit directory and environment arguments. It parses selected `go.work` and
`go.mod` declarations in process with `golang.org/x/mod/modfile`; it does not
start `go work edit` or `go mod edit` subprocesses. It does not call `os.Chdir`
or `os.Setenv`. Declaration size and modification time are checked before and
after the read. A configuration change during resolution returns `not_ready`
instead of combining one declaration's roots with another declaration's revision.

Automatic ancestor `go.work` discovery, an explicit absolute `GOWORK` path and
`GOWORK=off` remain distinct inspection modes. A keeper receives the resolved
absolute workspace file, or explicit `off` when none was selected. Subsequent
management resolution detects newly selected workspace declarations. No global
workspace is generated, and source declarations are never rewritten to make a
failed load succeed.

A workspace records its main modules, local replacements, source roots and
configuration files. Relative `use` and workspace replacements resolve from the
`go.work` directory; module replacements resolve from their declaring module.
Workspace replacements take precedence. Duplicate module paths or directories,
conflicting replacements, malformed declarations and unavailable required Go
versions fail explicitly. The minimum Go versions in workspace and module
declarations must be compatible with the verified local SDK.

External `use` modules and local replacements are readable/watchable dependencies.
They do not become edit roots automatically. `permittedEditRoots` must contain
absolute paths within those explicitly selected external source roots; broad
ancestors and unrelated paths are refused. Default edit authority is the selected
physical checkout, with nested checkout exclusions enforced separately. For a
context in a Git repository inside the checkout, it is only that repository, if
all main modules are in it. A permitted path inside the checkout is accepted,
too. It grants edits in another Git repository that a local replacement selects
there.

Configuration watch inputs also include `go.work.sum` and the workspace's vendor
directory, even before they exist. Ordinary source changes leave the logical
context ID unchanged and advance freshness in the context manager. Declaration,
profile, filter, edit-authority and checkout-incarnation changes produce a new
resolution revision or context ID.

## Named profiles and compatibility

Configuration precedence is deterministic: the selected SDK's setup-time
`GOPATH`/`GOMODCACHE`/`GOCACHE` values (with exported command values taking
precedence over `go env -w`), explicit profile environment, then dedicated
profile fields (`goos`, `goarch`, `cgo`, `gowork`). The configured Go executable
overrides the service's selected Go.
Resolution verifies its reported SDK and uses that SDK's actual `bin/go`, rather
than assuming changing a subprocess's `PATH` changes executable lookup. Environment
keys are normalized case-insensitively on Windows.

On Windows the SDK path may pass through directory symbolic links or
junctions, including links to another drive. At attachment, the resolver
uses the target of the open launcher and the physical directory reported
by the SDK. It puts that SDK's `bin` first on the session's `PATH`. Switching
the link selects a new profile and process shard on the next attachment,
even when the two executables have identical bytes. A missing or unreadable
target produces an SDK diagnostic without disclosing the path.

M1 uses an explicit offline policy: `GOTOOLCHAIN=local`, `GOENV=off`, `GOPROXY=off`,
`GOSUMDB=off`, `GONOPROXY=none` and `GOVCS=*:off`. The last two settings prevent
`GOPRIVATE` from enabling direct VCS or vanity-import lookups. Required modules or
toolchains absent from the local cache fail instead of downloading implicitly.

Go package loading uses an explicit `readonly` module mode, preserving explicit
or automatic `vendor` selection. Flags that enable module writes or substitute
untracked sources/toolchains are rejected, including `-mod=mod`, `-modfile`,
`-overlay`, `-toolexec`, `-C`, `-pkgdir`, `-compiler`, output-file flags and
`-modcacherw`. Tags and ordinary build/compiler flags remain available. The managed
backend separately protects workspace checksum writes: `-mod=readonly` alone does
not prevent Go from updating `go.work.sum`.

The effective fingerprint includes the verified Go executable digest, backend
identity, effective environment, target, cgo, tags/flags and analysis settings.
Named profiles have independent context identities. Equivalent settings have the
same fingerprint and process compatibility decision. The shard key includes
process requirements: backend identity, SDK and launcher/cache environment. Target,
workspace and build flags are supplied per keeper, so changing them does not by
itself require another backend process. Status exposes the reason for the shard
decision and configured/effective toolchain and target values; arbitrary environment,
flag and setting values are redacted.

The [cgo guide](cgo.md) describes how this profile identity selects the saved-file
index, qualified private gopls, or embedded engine; how compiler launchers are
resolved; and which C-family changes invalidate a live disk context.

The pinned managed backend requires `fileWatcher: "off"`; other explicit values
are rejected. Client-owned bounded polling implements watches and freshness while
the backend's watcher shutdown behavior is qualified separately.

## Nested checkout filters

Project filters are followed by the named profile's filters, all relative to the
project directory or its counterpart in a worktree. For a module below this
directory, `filtersBelow` translates them. When neither sets `directoryFilters`, resolution uses gopls's
default, `-**/node_modules`, and writes it into the resolved settings, so a
mandatory exclusion appended after it cannot replace it in gopls. A list set by
either, including an empty profile list, replaces the default. The inventory
leaves out hidden directories and nested checkouts with any list; see
[Profiles and dependency scope](runtime.md#profiles-and-dependency-scope). A parent receives
mandatory exclusions for discovered nested checkouts. They are part of the
identity of its context, so the parent loads again when such a checkout is added
or removed. A checkout in a hidden directory, such as `.claude/worktrees/task`,
needs no exclusion and does not change the parent. Go, gopls and the inventory
skip that directory, and requests or edits for a file in a linked worktree are
refused. If an inclusion filter is set, all nested checkouts are excluded. An
explicitly attached child receives its own relative filters and
keeper; the parent's path does not become the child's filter prefix. Empty-prefix
filters such as `"-"` followed by `"+src"` are supported.

Symbolic-link targets retain the operating system's path semantics: on Unix,
links are followed before a subsequent `..`; Windows applies its lexical
normalization first. Each resolved intermediate step remains subject to the
pinned scopes and mandatory exclusions. One path resolution follows at most
40 links, retains at most 128 directory handles, and processes at most 4,096
steps. Exceeding the handle or step budget returns `resource_exhausted`; these
navigation limits are separate from the inventory's file-count limit.

A `go.work` module or local replacement explicitly inside a mandatory excluded
child is a configuration conflict: the service refuses to load that child while
claiming it was excluded from freshness. Attach it independently. A nested Git
checkout with no module of its own also cannot silently fall through to the
parent checkout's `go.mod`.

## Native platform boundary

Windows local endpoints use pathname AF_UNIX sockets inside owner-only DACL
directories. The socket's AF_UNIX reparse tag is checked, and peer process IDs
from `SIO_AF_UNIX_GETPEERPID` are checked against the current user's token SID.
There is no unauthenticated TCP fallback. Cleanup compares captured filesystem
identities and leaves a replacement object untouched. Unix endpoints use their
native socket permissions and peer credential checks.

The relevant operating-system contracts are Microsoft's
[AF_UNIX security model](https://devblogs.microsoft.com/commandline/af_unix-comes-to-windows/),
[file security descriptors](https://learn.microsoft.com/en-us/windows/win32/secauthz/security-descriptors),
and the selected Go SDK's native Unix-socket implementation. Native Windows
tests exercise ACL inheritance/refusal, lock contention, peer checks, stale socket
recovery and replacement preservation; cross-compilation alone is not runtime
qualification.
