# Install, update and remove goplsd

The optional `goplsd daemon` controller installs a service for the current user.
The same verified backend, private IPC and foreground implementation are used
on Linux, macOS and Windows. No administrator-owned system service is installed.

## Prerequisites and release contents

Use a native release for your OS and architecture. The v0.1.0 release
provides Linux amd64, macOS arm64 and amd64, and Windows amd64 packages.
The qualification workflow also targets Linux arm64. Native Windows
qualification uses Windows Server 2025; other Windows versions require both
AF_UNIX and peer-process identity support and are not separately qualified by
that run. Release qualification records the actual runner versions;
cross-compiled artifacts without native evidence are not
declared supported. A local Go SDK and Git must be available. The backend is the
pinned private `v0.24.0-goplsd.4` variant; an arbitrary stock `gopls` installation
cannot replace it because the service requires authenticated backend endpoints.

The archive contains `bin/goplsd` and `bin/gopls` (`.exe` on Windows), the backend
manifest next to `gopls`, the release manifest, license notices and this guide.
Current release publication requires both macOS executables to carry a
Developer ID Application signature from V-Media s.r.o., Team ID `G663WAP3L2`,
and accepted Apple notarization. Check the release's `acceptance.json`; older
releases, ordinary CI artifacts and local builds may be unsigned. Linux
executables are unsigned. Check the Windows executable signing status in the
verified `acceptance.json`. Release archive provenance is verified through
GitHub on every platform.

## Verify release provenance

Download `qualification.intoto.jsonl` and `acceptance.json` alongside your ZIP
from the expected GitHub release. Set `version` to the tag that published this bundle. The v0.1.0 release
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
version=v0.1.0
target=darwin_arm64 # or darwin_amd64, linux_amd64
base="https://github.com/go-extras/goplsd/releases/download/$version"
curl -fsSLO "$base/goplsd_${version}_${target}.zip"
curl -fsSLO "$base/goplsd_${version}_${target}.sha256"
shasum -a 256 -c "goplsd_${version}_${target}.sha256" # Linux: sha256sum -c
unzip -q "goplsd_${version}_${target}.zip" -d "$HOME/goplsd-$version"
```

On Windows, in PowerShell:

```powershell
$version = 'v0.1.0'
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

These commands target the released v0.1.0 bundle. For a standalone
candidate built from this checkout, use the [embedded engine instructions](#install-the-embedded-engine).

All paths below are examples; use the absolute paths to your extracted bundle
and intended Go SDK. Installation resolves the Go launcher and records an
explicit environment, so an editor, launchd or systemd cannot accidentally use
a different interactive-shell `PATH`.

```sh
/absolute/path/goplsd-release/bin/goplsd daemon install \
  --backend /absolute/path/goplsd-release/bin/gopls \
  --backend-manifest /absolute/path/goplsd-release/bin/gopls.manifest.json \
  --go /absolute/path/go/bin/go \
  --login

/absolute/path/goplsd-release/bin/goplsd daemon start
/absolute/path/goplsd-release/bin/goplsd daemon doctor --json
/absolute/path/goplsd-release/bin/goplsd project add --root /absolute/path/project
/absolute/path/goplsd-release/bin/goplsd context list
```

`install` verifies and stages the files but does not start the service. Repeating
the identical installation is safe. The doctor result separately reports
`installed`, `loaded` and `ready`; only an authenticated broker response with
this installation's identity establishes readiness. The output includes its
native service label/domain, selected immutable executable, Go launcher, runtime
directory and configuration directory.

### Install the embedded engine

The standalone candidate defaults to shared analysis on install and update.
Use the goplsd executable and a verified Go SDK.
The installer checks that the selected executable supports this mode before
staging it. The installed version contains only the goplsd executable.

```sh
/absolute/path/goplsd daemon install --go /absolute/path/go/bin/go
/absolute/path/goplsd daemon start
```

Run the new executable with `daemon update` to migrate a native installation.
For isolated analysis, pass `--share-packages=false` on install and on each
update. Starting an existing installation preserves its saved selection.
The update and rollback journal records the engine mode and
sharing setting with each immutable version. A rollback to a native installation
uses that version's retained backend and manifest. The same commands work with
`goplsd.exe` on Windows. See the [embedded engine runtime](runtime.md#embedded-engine)
for the engine's behavior.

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
& 'C:\Tools\goplsd-release\bin\goplsd.exe' daemon install `
  --backend 'C:\Tools\goplsd-release\bin\gopls.exe' `
  --backend-manifest 'C:\Tools\goplsd-release\bin\gopls.exe.manifest.json' `
  --go 'C:\Program Files\Go\bin\go.exe' `
  --login

& 'C:\Tools\goplsd-release\bin\goplsd.exe' daemon start
& 'C:\Tools\goplsd-release\bin\goplsd.exe' daemon doctor --json
& 'C:\Tools\goplsd-release\bin\goplsd.exe' project add --root 'C:\Projects\example'
```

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
/absolute/path/new-release/bin/goplsd daemon update \
  --executable /absolute/path/new-release/bin/goplsd \
  --backend /absolute/path/new-release/bin/gopls \
  --backend-manifest /absolute/path/new-release/bin/gopls.manifest.json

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
goplsd serve \
  --backend /absolute/path/gopls \
  --backend-manifest /absolute/path/gopls.manifest.json \
  --go /absolute/path/go/bin/go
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
