# Editors and explicit agent attachment

`goplsd lsp` forwards a single editor's LSP stream to its own native gopls
session. Compatible editors and saved-file contexts share a backend process,
while each connection retains its own document versions, unsaved text,
capabilities, requests and diagnostics. `goplsd mcp` continues to select saved
files unless an editor handle is explicitly requested.

## Start a session

Build or extract the [qualified bundle](releases.md), start the foreground
service or [optional user service](install.md), then register the project:

```sh
goplsd project add --root /absolute/path/to/repo --json
goplsd doctor --root /absolute/path/to/repo --json
```

Configure the editor's language-server command as:

```sh
goplsd lsp --root /absolute/path/to/repo --client-name "primary editor"
```

`--root` and optional `--profile` select the registered checkout and build
profile. A current `--context` ID is an alternative. The explicit root must
match the editor's LSP initialization root; a different workspace or more than
one workspace folder is refused. The refusal is the error response to
`initialize`, with the typed failure in its `data`, and the connection then
closes. A checkout whose inventory exceeds the service's file or byte limit is
refused the same way.
Use a separate LSP connection for each checkout, or
[one connection for all of them](#serve-several-checkouts-to-one-client). There
is no per-project port file. Add `--runtime-dir` to each command when the service uses a custom runtime
directory. On Windows, use the absolute `goplsd.exe` path and native paths in
the argument list; the LSP connection itself uses file URIs.

Native gopls validates the spelling of workspace paths. On Windows, the broker
uses the full directory names and case reported by the filesystem at the native
boundary, and maps standard LSP URI fields back to the editor's spelling.
This accommodates short path aliases such as `RUNNER~1` while preserving the
client's document identity. Opaque extension payloads remain unchanged. See the
pinned [native path validator](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/cache/os_windows.go).

### Emacs Eglot

The Eglot command-list configuration accepts a program followed by arguments,
as described in the [official Eglot server configuration manual](https://www.gnu.org/software/emacs/manual/html_node/eglot/Setting-Up-LSP-Servers.html).
For a registered checkout, evaluate:

```elisp
(require 'eglot)
(add-to-list 'eglot-server-programs
             '((go-mode go-ts-mode) .
               ("/absolute/path/to/goplsd" "lsp"
                "--root" "/absolute/path/to/repo" "--client-name" "Eglot")))
```

Open a Go file in that checkout and run `M-x eglot`. Set a checkout-specific
root when using another worktree. Two Emacs processes create two independent
editor sessions even if they visit the same URI. Eglot's own reuse of one
connection within one project remains client policy. The required native gate
executes the same shipped LSP command/protocol with scripted clients; this does
not claim UI automation of every Eglot/Emacs release.

## Serve several checkouts to one client

An agent keeps one language server for its session and edits files in several
worktrees. For such a client use

```sh
goplsd lsp --auto-project
```

The launcher answers the client itself. It finds the project of each file and
opens an editor session for it when its first file arrives. The options
`--root`, `--context` and `--profile` do not apply. A registered project uses
its default profile. A missing project is registered only if it belongs to the
Git repository, or is the module, in which the client was started. Other
projects have to be [registered](runtime.md#build-and-run) first,
because an agent can be talked into editing a file anywhere.

- Diagnostics of files that the client has opened are passed on unchanged.
  Other files show errors only.
- An open file hides its text on disk. Once the client has saved a file, the
  launcher compares it with the disk every second, so changes by a shell
  command or another agent are seen.
- The launcher offers hover, definition, type definition, implementation,
  references, highlights, document and workspace symbols and the call
  hierarchy. It offers no edits. Use an MCP tool or a connection with `--root`
  for them.
- `workspace/symbol` names no file. It searches the project that was used last.
- A session closes after 15 minutes without use, when its checkout is removed,
  or when a ninth project needs room. The next edit opens it again.
- The client stays connected when the service restarts. The launcher waits for
  the service up to 20 seconds, opens the files again and repeats the requests
  that had no answer. If the file changed after such a request, the answer is
  the error `ContentModified` instead. Edits made in the meantime are checked
  afterward. A project that was not used for a minute is loaded again when the
  client uses it.
- A project that cannot be checked shows a warning on the edited file, and a new
  edit tries it again after 10 seconds. The same happens if the service does not
  come back, or if the connection ends three times within a minute.

For a real editor with unsaved buffers, completion and edits, use one
connection with `--root` per checkout.

## Choose the unsaved state an agent may observe

```sh
goplsd editor list --json
goplsd mcp --editor-session editor-REPLACE_WITH_RETURNED_HANDLE
```

`editor list` identifies the root, client name, profile, backend epoch and
native session. Select the intended client before copying its opaque handle.
Handles expire when the editor disconnects, its context changes, or the backend
restarts. A reused numeric native session ID does not revive an old handle.
`--editor-session` cannot be combined with root/context/profile or multi-context
selection. MCP root changes cannot retarget an explicit attachment.

Example agent command entry:

```json
{
  "command": "/absolute/path/to/goplsd",
  "args": ["mcp", "--editor-session", "editor-REPLACE_WITH_RETURNED_HANDLE"]
}
```

For saved files, use the same command with `--root /absolute/path/to/repo`.
The JSON command entries in [examples/clients.json](examples/clients.json) are
validated against the shipped parser; the native CLI and editor tests execute
their transports and semantic behavior. Never persist an editor handle as a
permanent replacement for root selection.

## Freshness and edits

The broker records an ordered document sequence and the versions of the open
documents for each editor. Attached MCP results include these fields, the
selected editor handle/native session and backend epoch, plus a disk observation
sequence in `go-extras.github.io/goplsd/context` metadata. This describes the
observed state; it is not an atomic snapshot against an arbitrary concurrent
writer. A change detected during a call invalidates successful publication.

Each attached request reconciles the tracked source scope before publishing a
result. Stable files reuse their modification time and size; files younger than
two seconds are read again. Restoring both an old modification time and size is
outside the supported contract. On eligible Linux filesystems, the accepted
event journal may prove that the tracked snapshot is unchanged instead of
repeating the traversal. Detected disk changes are sent to the selected editor
session without closing or reopening its unsaved documents. Rebuilding a
saved-file keeper never replays, saves or replaces another client's overlays.
Concurrent attached requests may share the physical observation only when they
enroll before that observation starts. The coordinated pre-request and
post-result observations do not occupy the editor's semantic lane. If an
observation detects a disk change, native synchronization and the final
verification scan still run in the lane. Each result checks the current disk
and document sequences before publication, so an intervening disk or overlay
change rejects the older result instead of returning it as current.
Automatic process recycling respects live editor pins; exhausting the retained
native-session budget can require explicit reconnect rather than unbounded
growth or silent loss of unsaved state. The process-lifetime budget counts both
saved-file keepers and editor connections, including failed startup attempts.
After the last session closes, the configured idle timeout also reclaims an
editor-only process and releases its backend slot.

Native rename results remain proposals. LSP document edits retain document
version preconditions. Attached MCP rename diffs are validated against the
selected editor's content/version provenance and the registered edit roots;
they do not save buffers. The existing [edit/freshness policy](runtime.md)
applies to disk requests. Application belongs to the initiating editor or an
explicit authorized application step. A response with an uncertain outcome
must be inspected before retrying an effectful operation.

Configuration and server-to-client callbacks remain with their owning editor.
The selected build profile, offline toolchain, exclusion and write policies
remain authoritative; an incompatible environment or workspace change is
refused rather than silently sharing a differently configured process. Use a
registered profile and reconnect when those inputs change.

The managed backend admits audited inspection commands and edit proposals whose
application returns to the owning client through the validated `workspace/applyEdit`
callback. Commands that start debug/web servers, run tests or generators, alter
module files directly, or bypass the managed Go invocation policy are refused.
The advertised execute-command list contains only admitted command families;
arguments and lazy code-action resolution are checked again before forwarding.
`change_signature`, the `unusedparams` fix and the parameter actions
(remove unused parameter, move parameter left or right) are admitted. Their
import step uses names from the type-checked package instead of a separate Go
runner (backend patch P6), and only removes imports that became unused. Their
edits are proposals like any other: an unsaved buffer keeps its document
version precondition, a closed file gets a disk content precondition, and a
change outside the edit roots, for example to a signature in a replaced
dependency, refuses the whole proposal. A command without `ResolveEdits` sends
the edit back through the validated `workspace/applyEdit` callback. Adding a
parameter is not supported by gopls. Ordinary rename, formatting and
organize-import proposals retain their native LSP paths. Implicit network access and `linksInHover=gopls` are refused;
native vulnerability prompting is pinned to `vulncheck=Off`. These restrictions
prevent an editor configuration or command from creating an unmanaged endpoint
or escaping the service's invocation and write policies.

`extract_to_new_file` is admitted. Its proposal edits the source file, creates a
file in the same directory and then fills that file. The edit guard checks the
fill against the proposed content of the created file in memory, starting from
an empty file. With `ignoreIfExists` and no `overwrite` it starts from the
existing content. The source edit is checked against the editor's buffer
version or the disk content, and the new path must be missing unless the
create allows an existing file. The new file must not be open in the editor,
also under another letter case, and its edits must use version 0 or null and
the same path as the create. Nothing is written during validation, and
application stays with the editor. A create followed by text edits is the only
supported reuse of a path. A rename or delete after a create, or edits after a
rename, are refused for the whole proposal. Every edit and resource operation
is refused for a path with a `.git` component or a `.` or `..` segment.

These checks describe the state when goplsd forwards the edit. The editor
receives only the edit itself, not the disk digests goplsd computed. A closed
file that changes between forwarding and application is therefore not
detected by goplsd. For an open buffer, the document version in the edit lets
the editor reject a stale change.

## Recovery and visibility

| Symptom | Inspection | Recovery |
| --- | --- | --- |
| Agent reports `stale_generation` | `editor list --json`; compare handle/epoch | Reconnect the editor if needed, then explicitly choose its new handle |
| Editor initializes the wrong root | `doctor --root ... --json` and editor command | Select the physical registered checkout in both the command and editor project |
| `unavailable_root` after wake/mount loss | `doctor`, then `project refresh --id ...` | Restore the volume and revalidate; keep the registry |
| Missing dependency or incompatible toolchain | `doctor` selected Go/profile and errors | Install required dependencies/toolchain separately and reconnect |
| `initialize` fails with `resource_exhausted` naming the inventory limit | `status --json` limits; the project's `directoryFilters` | The message names the largest directories. Exclude those without Go code with `directoryFilters` (keep `-**/node_modules` in a custom list), or restart the service with higher `--max-files` or `--max-inventory-bytes` |
| Session budget reached with pinned editors | `status --json` | Close idle clients; reconnect editors before an explicit backend restart |
| Backend exits during editing | Editor disconnect and expired attachment handle | Let the editor reconnect and send initialize/open documents again |

The broker never reconstructs abandoned unsaved text. Supported replay is the
editor sending its own initialization and document notifications on a new
connection. Shutdown of one editor closes only that session; a deliberate
backend restart or installed-service update disconnects all sessions in that
process and requires client reconnection.

All participants must see the same filesystem paths and local user identity.
A container needs a daemon inside that container or a fully matched mounted
filesystem and private IPC boundary. A remote editor/agent should run the stdio
launcher on the remote host alongside the daemon. No unauthenticated TCP bridge,
cross-user sharing, host/container path mapping, or overlay merging
is supplied. Windows requires the qualified native AF_UNIX/ACL boundary.

M3 [measurement](https://github.com/go-extras/goplsd/issues/23),
[warm-load research](https://github.com/go-extras/goplsd/issues/24),
[cross-worktree cache research](https://github.com/go-extras/goplsd/issues/25)
and [cross-project search](https://github.com/go-extras/goplsd/issues/35) remain
separate roadmap work.
