# Install, update and remove goplsd

The optional `goplsd daemon` controller installs a service for the current user
on Linux, macOS and Windows. It needs no administrator rights and installs no
system service.

## Prerequisites and release contents

You need a local Go SDK and Git. Releases have archives for Linux amd64 and
arm64, macOS amd64 and arm64, and Windows amd64. Each one passes the
[release qualification](releases.md#supported-target-policy) on that platform.
Windows is qualified on Windows Server 2025. Other Windows versions need AF_UNIX
sockets and peer-process identity support, and are not tested by that run.

`bin/goplsd` (`goplsd.exe` on Windows) is all that the service needs. It contains
the gopls core. The archive also has `bin/gopls` with its manifest, a private
build for the [older mode with a separate process](runtime.md#embedded-engine),
the release manifest, license notices and this guide.

The macOS executables have a Developer ID Application signature from
V-Media s.r.o., Team ID `G663WAP3L2`, and Apple notarization since v0.2.0. The
Linux and Windows executables are unsigned. CI artifacts and local builds are
unsigned, too. The provenance of a release archive can be verified through GitHub
on every platform.

## Verify release provenance

Download `qualification.intoto.jsonl` and `acceptance.json` alongside your ZIP
from the expected GitHub release. Set `version` to the tag of the release. v0.1.0
predates these attestations. Get the full commit SHA from the release tag
in the repository. Use a current GitHub CLI to check the archive and inventory
before extraction. For example, on macOS and Linux:

```sh
revision=FULL_RELEASE_COMMIT_SHA
archive=goplsd_${version}_darwin_arm64.zip
for asset in "$archive" acceptance.json; do
  gh attestation verify "$asset" --bundle qualification.intoto.jsonl \
    --repo go-extras/goplsd \
    --cert-identity 'https://github.com/go-extras/goplsd/.github/workflows/release-qualification.yml@refs/heads/master' \
    --source-ref refs/heads/master --source-digest "$revision" \
    --signer-digest "$revision" --deny-self-hosted-runners || exit 1
done
```

On Windows, run `gh attestation verify` with the same options for the Windows
ZIP and the inventory. Check the command's exit status for both files.
For supporting files, compare SHA-256 digests with the verified inventory or
verify `SHA256SUMS` with the same command before using it.
Older releases predate this provenance bundle. macOS executable verification
still uses the Apple checks below.

## Download a published release

Published versions are on the
[releases page](https://github.com/go-extras/goplsd/releases). Download the
archive for your platform and its checksum, check the digest, and extract into
a new directory. On Linux and macOS:

```sh
version=v0.2.0
target=darwin_arm64 # or darwin_amd64, linux_amd64, linux_arm64
base="https://github.com/go-extras/goplsd/releases/download/$version"
curl -fsSLO "$base/goplsd_${version}_${target}.zip"
curl -fsSLO "$base/goplsd_${version}_${target}.sha256"
shasum -a 256 -c "goplsd_${version}_${target}.sha256" # Linux: sha256sum -c
unzip -q "goplsd_${version}_${target}.zip" -d "$HOME/goplsd-$version"
```

On Windows, in PowerShell:

```powershell
$version = 'v0.2.0'
$base = "https://github.com/go-extras/goplsd/releases/download/$version"
Invoke-WebRequest "$base/goplsd_${version}_windows_amd64.zip" -OutFile goplsd.zip
Invoke-WebRequest "$base/goplsd_${version}_windows_amd64.sha256" -OutFile goplsd.sha256
(Get-FileHash goplsd.zip -Algorithm SHA256).Hash.ToLower() -eq (Get-Content goplsd.sha256).Split(' ')[0]
Expand-Archive goplsd.zip -DestinationPath "C:\Tools\goplsd-$version"
```

The comparison must print `True`. A checksum downloaded from the same place as
the archive detects a damaged download; it does not prove who published the
files. Compare it with the digest in the release notes when that matters.

For a signed macOS release, verify both executables before installation:

```sh
for binary in goplsd gopls; do
  codesign --verify --strict --all-architectures --verbose=4 \
    -R='anchor apple generic and certificate leaf[subject.OU] = "G663WAP3L2" and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and notarized' \
    --check-notarization "$HOME/goplsd-$version/bin/$binary" || exit 1
done
"$HOME/goplsd-$version/bin/goplsd" version
```

Keep quarantine on browser downloads. Archive Utility, or the validated
extractor below, carries it to extracted files; `daemon install` and `update`
retain it on their installed copies. The ZIP and standalone command-line tools
cannot have notarization tickets stapled to them, so the first verification
requires access to Apple's service. Do not select the release's `unsigned-`
reference ZIPs for normal installation: those preserve reproducible build bytes
for auditing. If publisher or notarization verification fails, use another
qualified release or build locally; removing quarantine is not the release
installation procedure.

For the complete inventory check, validate and extract from a source checkout
instead of using `unzip`:

```sh
python3 scripts/release.py extract \
  --archive /absolute/path/goplsd-release.zip \
  --sha256 EXPECTED_SHA256 \
  --destination /absolute/path/goplsd-release
```

Use the published expected digest from a trusted release channel. The extractor
rejects traversal, links, duplicates, missing files and digest mismatches. It
does not overwrite an existing destination. Installation does not download
packages, executables or Go toolchains; macOS's first notarization trust check
still needs Apple network access. Source builds use `make build` for the shared engine. To build the private
backend as well, run `make private-backend`. The selected Go compiler must
satisfy the repository's documented toolchain requirements.

## Linux and macOS quickstart

Put `goplsd` in a directory of your `PATH`, so that editors and agents find it.
If `~/.local/bin` is not in the `PATH` yet, add the second line to the profile of
your shell as well. Then install and start the service with the Go SDK that it
has to use:

```sh
mkdir -p ~/.local/bin && cp "$HOME/goplsd-$version/bin/goplsd" ~/.local/bin/
export PATH="$HOME/.local/bin:$PATH"
goplsd daemon install --go "$(go env GOROOT)/bin/go" --login
goplsd daemon start
goplsd daemon doctor --json
```

`install` checks and stages the files but does not start the service. It records
the Go launcher and an explicit environment, so an editor, launchd or systemd
cannot use a different interactive-shell `PATH` by accident. Repeating the same
installation is safe. The doctor result separately reports `installed`, `loaded`
and `ready`. Only an authenticated answer of the service with the identity of
this installation makes it ready. The output includes the native service label,
the selected immutable executable, the Go launcher, the runtime directory and the
configuration directory.

Continue with the [guide for AI clients](ai-clients.md) or for
[editors](editors.md). An agent registers its project on its own. For an editor,
register it with `goplsd project add --root /absolute/path/project`.

### Install the embedded engine

`daemon install` and `daemon update` use the embedded engine and share package
analysis between worktrees. The installed version contains only the goplsd
executable. For isolated analysis, pass `--share-packages=false` on install and on
each update. Starting an existing installation preserves its saved selection.

An installation of v0.1.0 has a separate gopls. Run the new executable with
`daemon update` to move it to the engine. Before that, remove `moveType` and
`moveDeclaration` from profiles and editor settings, because gopls v0.25 does not
accept them. The update and rollback journal records the engine mode and the
sharing setting with each immutable version. A rollback to v0.1.0 uses its
retained backend and manifest. To install the mode with a separate process, pass
both `--backend` and `--backend-manifest`. See the
[embedded engine runtime](runtime.md#embedded-engine) for the behavior.

`--login` is optional. Without it, explicit `daemon start` still works. On Linux,
the controller links a user unit and enables it only with `--login`; it never
enables lingering or changes system policy. On macOS, login installations write
a LaunchAgent into `~/Library/LaunchAgents`; non-login definitions live in the
private installation directory. A GUI launchd domain must exist to start a
LaunchAgent. No root LaunchDaemon is installed.

The service runs with the priority of an ordinary program, because an agent
or an editor waits for its answers. On macOS the definition sets
`ProcessType` to `Interactive`. The launchd default throttles CPU and disk
access, and a first load can take minutes on a busy machine. On Windows the
task has priority 5 instead of the default 7, which is below normal.
An installation from an older version gets this with the next `daemon update`.
Run the update with the new program itself. An older program that installs it
through `--executable` keeps the old definition, and a later update to the same
files does not change it.

Linux requires an available systemd user manager for `daemon` start/stop. A
desktop logout may stop that manager; SSH and lingering behavior follow the
host's existing configuration. macOS LaunchAgents are scoped to GUI login. A
missing user manager produces an actionable error and retains the verified
installation; foreground mode remains available.

## Windows quickstart

Run these commands as the intended ordinary user in PowerShell. Use the real
Go SDK path and the extracted `.exe` filenames:

```powershell
& 'C:\Tools\goplsd-v0.2.0\bin\goplsd.exe' daemon install `
  --go 'C:\Program Files\Go\bin\go.exe' `
  --login

& 'C:\Tools\goplsd-v0.2.0\bin\goplsd.exe' daemon start
& 'C:\Tools\goplsd-v0.2.0\bin\goplsd.exe' daemon doctor --json
```

Agents and editors start `goplsd` by its name. Add the directory to the `Path` of
your user, and restart the terminal and the agent:

```powershell
$path = [Environment]::GetEnvironmentVariable('Path', 'User')
[Environment]::SetEnvironmentVariable('Path', "C:\Tools\goplsd-v0.2.0\bin;$path", 'User')
```

In a new terminal, `(Get-Command goplsd).Source` has to name this directory.
After an update from another directory, change the entry.

The optional login job is an inspectable Task Scheduler task using the current
user SID, `InteractiveToken` and `LeastPrivilege`. It stores no password, runs
only in that user's logged-on session and requires no machine-wide service.
Duplicate task instances are ignored. Startup failures have a bounded retry
count. Executable arguments preserve spaces and Unicode. Windows IPC uses the
already-qualified native AF_UNIX transport with protected owner-only DACLs and
peer-process token verification; this is not an unauthenticated loopback fallback.
Systems without the required transport fail before semantic access.

## Paths and environment

The default installation is `goplsd/installation` below the OS user configuration
directory. The project registry remains in its parent `goplsd` directory. The
runtime path is `goplsd/run` below the OS user cache directory. Linux deliberately
uses this owner-only cache fallback rather than relying on an absent or insecure
`XDG_RUNTIME_DIR`. The systemd user manager itself may need its normal XDG/DBus
session environment; the controller does not invent a privileged substitute.

For isolated installations, use `--install-dir`, `--runtime-dir`, `--config-dir`
and `--service-dir` during install, then supply the same `--install-dir` to daemon
operations and the same `--runtime-dir` to editor/agent/management commands.
The installation path determines a unique native label. The installer refuses
an unmanaged conflicting definition, modified owned definition or active runtime
belonging to a different service. It does not repair these by killing a PID or
deleting unknown files.

Install and update ask the explicitly selected Go SDK once for `GOPATH`,
`GOCACHE` and `GOMODCACHE`. This includes values saved by `go env -w` even when
the launching shell does not export them. An exported value at install or update
wins over the Go env file, including a file explicitly selected through `GOENV`.
An explicit project profile wins when that project is resolved. Rollback restores
the previously captured paths.

Only documented environment variables are persisted: `PATH`, home/user-profile
directories, temporary directories, Windows system directories, the three Go
paths above, `LANG` and `LC_ALL`. `GOENV`, arbitrary values from its file, shell
variables and credentials are not copied. Foreground `serve` performs the same
one-time import for its process lifetime. Ordinary workspace commands then use
the frozen values with `GOENV=off`, `GOTOOLCHAIN=local`, and downloads disabled.
Install with the intended Go SDK and run
`goplsd doctor --root /absolute/path/project` before attaching clients.

### Cache access at login

The login service can have different file access from your terminal. For
example, a Go cache on a removable volume can trigger a separate macOS
access prompt for `goplsd`. macOS decides for each program that launchd
starts, and an updated binary would be a new program. Therefore launchd starts
the same installed version after each update, and this launcher runs the active
version as its child. It is the first installed version that can do this, and it
uses about 17 MB. One answer is enough until you uninstall the service. The
prompt comes back once after an update from a version without a launcher, and
after a rollback to one.

`daemon install`, `start`, `update`, `status` and `doctor` ask the running
service whether it can read its Go caches. If it cannot, they print the
directory and what to do, and set `access` in the JSON output. Answer the
macOS dialog, or allow the access in System Settings > Privacy & Security >
Files and Folders. Until then no project can load. The Go tools, `goplsd
doctor`, `goplsd status` and the dashboard give the same reason. You can also
use local caches.

Run `/absolute/path/to/go env GOCACHE GOMODCACHE` with the SDK used for
installation. Compare the output with the `GOCACHE=` and `GOMODCACHE=`
entries in the installed `installation.json` file's `environment` array.
Keep that file private. Check for project profile overrides too. A successful
terminal command tests the terminal's access only.

To select other paths for the service, export `GOCACHE` and `GOMODCACHE` in
the shell that runs `daemon update` below. Choose writable absolute paths
available at login. Prepare the required modules in the new module cache
before switching. The offline service cannot populate an empty module cache.
Run `goplsd daemon doctor --json` to check the service and
`goplsd doctor --root /absolute/path/project --json` to check the project.

## Update, rollback and interruption

Verify and extract each new bundle into a new directory. Updating never
overwrites a running binary, including on Windows:

```sh
/absolute/path/new-release/bin/goplsd daemon update

# If the new version does not work for you:
/absolute/path/new-release/bin/goplsd daemon rollback
```

macOS and Linux use the [artifact store](semantic-artifact-store.md#default-location-and-overrides)
by default. Use `--no-artifact-store` on install or update to keep this daemon
in memory-only mode. Updates preserve that choice.

Update checks Go build identity, platform, version output and the pinned backend
manifest before stopping anything. It stages content-addressed immutable files,
records an atomic activation journal, drains the owned service, activates the
new definition and waits for authenticated readiness. A failed activation
restores the previous binary and captured Go environment when possible. The
previous version is retained; rollback does not silently downgrade the project
registry schema. Unsupported schemas fail without rewriting recoverable data.

If the controller or machine stops between publication steps, run `daemon
rollback` using the same installation directory. Recovery accepts only the
exact previous/candidate definitions recorded in the private journal; unrelated
changes are retained and reported. An unknown future journal/installation schema
is not rewritten. At most 32 immutable versions are retained; a clean uninstall
and reinstall preserves the project registry and resets installer history.

An MCP connection with `--resilient`
[outlives the update](runtime.md#keep-the-connection-open-during-a-restart) and
repeats its unanswered calls, which read saved files only. A connection that
an older `goplsd mcp` started, from before this feature, ends with the update.
Reconnect it once in the client. No other request is replayed. Editor clients must reconnect and reinitialize their own unsaved
state; attached agent handles expire with the owning sessions. A mounted project that disappears becomes
unavailable and must be revalidated before use. Suspend/resume and external disk
changes use the same freshness/recovery contract as foreground mode.

## Stop and removal

```sh
goplsd daemon stop
goplsd daemon uninstall
# Explicitly delete the project registry as well:
goplsd daemon uninstall --purge
```

Stop sends an authenticated installation-bound shutdown, waits for service and
backend lifetime locks, and writes a private stop latch. That latch also makes
an already-queued Windows job exit before starting a backend. Stop remains in
effect across login triggers until `daemon start` explicitly clears it. Stop
and removal have finite deadlines; an unconfirmed shutdown leaves recoverable
state and reports an error.

Uninstall removes the verified owned user-service definition/task and its
installation manifest. By default it retains project registration/configuration.
`--purge` deletes only the private registry file; unrelated configuration files
and source checkouts are preserved. Immutable binary directories are retained
for explicit removal, including when a Windows installer is itself running from
one of them. No uninstall path recursively deletes a user-selected directory.
Repeated uninstall is safe.

The second command in the example removes installation state. If you want purge,
choose `uninstall --purge` instead of first running plain `uninstall`; after the
manifest is removed the controller no longer assumes authority over old data.

## Foreground operation and diagnostics

For containers, remote hosts without a GUI/user manager or another supervisor:

```sh
goplsd serve --go /absolute/path/go/bin/go
```

`serve` handles SIGINT/SIGTERM, drains sessions and owns child lifetimes. Exit 2
means invalid CLI usage; exit 1 reports operational failure; successful shutdown
returns 0. Protocol stdout belongs to `mcp` and `lsp`; foreground diagnostics use
stderr. Linux service diagnostics use the journal and macOS uses separate
service stdout/stderr paths in the private installation directory. Task
Scheduler exposes Windows launch/exit status; `daemon doctor` and foreground
`serve` expose actionable startup failures.

Use `daemon doctor` for installed-job state, `status` for context/resource state,
`doctor --root PATH` for a cold workspace diagnosis and `support` for redacted
support output. A loaded but unready job is a startup or ownership problem,
not proof that the native backend can serve a workspace. Verify the selected
SDK/bundle and available mount before retrying; deleting the project registry
is not the default recovery procedure.

Architecture, client examples and backend patch provenance are maintained in
the [goplsd documentation](https://github.com/go-extras/goplsd/tree/master/docs).
The [launchd guide](https://developer.apple.com/library/archive/documentation/MacOSX/Conceptual/BPSystemStartup/Chapters/CreatingLaunchdJobs.html),
[systemd user-service reference](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html)
and [Task Scheduler documentation](https://learn.microsoft.com/en-us/windows/win32/taskschd/logon-trigger-example--xml-)
describe the underlying OS lifecycle mechanisms.
