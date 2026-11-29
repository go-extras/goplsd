# Portable release candidates

M2 adds native package construction and qualification. A successful ordinary PR
build creates **candidate artifacts**; it does not create a release or qualify
sustained use. The separate `Release candidate qualification` workflow requires
all native packages, their semantic/lifecycle gates, static and security checks,
and at least 15 minutes of sustained workload per target against the same source
revision. The acceptance collector emits `acceptance.json` only after every
required input passes. No workflow in this repository creates a Git tag, uploads
a public release, or receives `contents: write` permission.

## Supported target policy

| Target | Native validation runner | Minimum deployment baseline |
| --- | --- | --- |
| Linux amd64 | `ubuntu-24.04` | Linux with private Unix sockets, peer credentials, and stable checkout birth-time identity; tested on Ubuntu 24.04 |
| macOS amd64 | `macos-15-intel` | macOS 15 |
| macOS arm64 | `macos-15` | macOS 15 |
| Windows amd64 | `windows-2025` | Windows with AF_UNIX pathname sockets and user token/ACL support; tested on Windows Server 2025 |

This is the required **qualification matrix**, not a statement that a particular
candidate has already passed it. A candidate is qualified only when its archived
evidence and `acceptance.json` identify that candidate's exact revision and
digests. Cross-compiled or untested architectures are not part of the supported
release matrix. The runner architecture mapping follows the
[GitHub runner reference](https://docs.github.com/en/actions/reference/runners/github-hosted-runners).

Windows desktop deployment must satisfy the documented native AF_UNIX and token
requirements; the Server 2025 CI result alone does not qualify every Windows
desktop version. Other Linux distributions must meet the same identity and IPC
requirements. Unsupported filesystem capabilities produce explicit errors.

## What is shipped

`goplsd_<version>_<goos>_<goarch>.zip` contains these regular files, with `.exe`
on Windows:

- `bin/goplsd`: the manager, editor forwarding command, MCP bridge and installer.
- `bin/gopls`: the separately pinned private native backend.
- `bin/gopls.manifest.json`: backend source, patch, compiler and binary digests.
- `manifest.json`: source version/revision, source date, target, compiler,
  supported LSP/MCP contract, signing status, binary reproduction results and
  every payload file's SHA-256, size and mode.
- `LICENSE`, `THIRD_PARTY_NOTICES.md`, `licenses/LICENSE.upstream` and
  `licenses/DEPENDENCIES.txt`: project, upstream, Go standard library and linked
  dependency notices. Dependency notices are collected from the prepared module
  cache using each binary's actual embedded module inventory. Missing notices
  fail packaging.
- `README-install.md`: the platform installation and removal instructions.

The sibling `.manifest.json` file duplicates the internal manifest, and the
`.sha256` file contains the archive digest. The manifest's upstream identity is
read from the qualified backend sidecar and checked against
[the builder's pins](../scripts/build-backend.py); changing the filename is not
enough to select another backend. The live runtime repeats the stronger
executable/module/version/capability checks before semantic access.

The supported protocol contract is LSP 3.17 and MCP `2025-11-25`, with the
`bearer-file-v1` private backend transport. The current upstream source and
temporary patch rationale are in the [patch ledger](backend-patch.md).

## Integrity and publisher identity

Candidates have **no publisher signature, notarization, or artifact attestation**.
The manifest states `signing.status=unsigned` and `signing.attestation=none`.
The Go linker may produce a platform-required ad-hoc code signature; that does
not establish a publisher identity. No unavailable signing credentials are
assumed by this pipeline.

A separately obtained SHA-256 protects against a corrupted or replaced archive
relative to that digest. It does not authenticate the publisher when an attacker
can replace both the archive and its expected checksum. Obtain the archive,
checksum and immutable source revision through a trusted release channel. The
current candidate channel is a known GitHub Actions run in this repository.

From the corresponding source checkout, verify and extract with Python 3.10 or
newer (Windows uses `python` where appropriate):

```sh
python3 scripts/release.py verify \
  --archive /absolute/downloads/goplsd_v1.0.0-rc.1_linux_amd64.zip \
  --sha256 EXPECTED_64_CHARACTER_SHA256
python3 scripts/release.py extract \
  --archive /absolute/downloads/goplsd_v1.0.0-rc.1_linux_amd64.zip \
  --sha256 EXPECTED_64_CHARACTER_SHA256 \
  --destination '/absolute/new directory/goplsd-v1.0.0-rc.1'
```

Use a new destination. The extractor refuses existing destinations, duplicate or
case-ambiguous paths, absolute/parent traversal paths, Windows device names,
symlinks and other non-regular entries. It bounds compressed/expanded bytes,
checks the complete file inventory and extracts from a private verified snapshot
so a later replacement of the downloaded pathname cannot replace the verified
bytes. It never executes a downloaded binary. Installation and service startup
are explicit subsequent operations described in [installation](install.md).

The installed service uses immutable version directories and retains the prior
generation for rollback. It never overwrites a running executable in place.
Ordinary uninstall retains project/registry state; purge is explicit.

## Rebuild locally

Use the preferred Go compiler from `go.mod`, Git and Python 3.10 or newer. Backend
qualification additionally requires the dependencies documented in
[development](development.md). First prepare Go modules and pinned tooling while
network access is available. Package creation itself does not fetch or provision
anything. Runtime Go work may require module access unless the selected profile
and module caches are prepared for offline use.

```sh
go mod download
python3 scripts/build-backend.py --output .artifacts/backend-first/gopls
python3 scripts/build-backend.py --skip-tests --output .artifacts/backend-second/gopls
python3 scripts/release.py build --version v1.0.0-rc.1 \
  --backend .artifacts/backend-first/gopls \
  --backend-rebuild .artifacts/backend-second/gopls --output dist
```

On Windows append `.exe` to the two backend output paths. The first backend build
runs all mandatory stock/patch regression qualification. The second build may
skip repeated tests because its purpose is an independent binary reproduction;
the first build's successful qualification remains mandatory. Packaging rejects
unequal binary bytes or sidecars.

The manager is built twice with `CGO_ENABLED=0`, `GOTOOLCHAIN=local`,
`GOWORK=off`, `-mod=readonly`, `-trimpath`, `-buildvcs=false`, and explicit version,
revision and source-date linker values. Both binaries must have equal digests.
ZIP ordering, modes, timestamps and compression parameters are fixed and the ZIP
is produced twice and compared. Reproduction claims apply to identical inputs
in the same controlled compiler/Python environment; they do not assert that
different compilers, linkers or compression implementations produce equal bytes.

Clean source is required. `--allow-dirty` is available for a local development
smoke artifact, but its manifest marks the tree dirty and the evidence collector
refuses to qualify it. Omitting `--backend-rebuild` likewise creates a development
candidate that cannot pass full release acceptance. Existing package paths are
never overwritten.

## Qualification and evidence

Ordinary PR CI invokes the same [native workflow](../.github/workflows/release-native.yml)
as release qualification, without the costly soak. Each native job builds and
reproduces its archive, verifies/extracts it into a path with spaces and Unicode,
then uses the **packaged executables** for CLI and user-service lifecycle checks.
The service integration suite uses the packaged backend and manager production
paths. The required test inventory is defined in
[the collector](../scripts/release.py), including:

- Same-module-path worktrees and independent editor overlays plus saved-file MCP.
- Native backend ownership/isolation, restart and connection retirement.
- Packaged MCP and editor LSP CLI startup, semantics, independent overlays and
  shutdown through their actual stdio framing.
- Live editors retained while saved-file contexts expire under idle policy.
- Native per-user install, start, stop, update, rollback and uninstall.
- Registry prior-format migration and preservation of accepted bytes on refusal.
- Forced process termination immediately before atomic registry publication and
  immediately after publication but before directory durability, for both
  ordinary updates and v1-to-v2 migration. Reopening must recover the complete
  last published state, release the OS lock, ignore orphan staging files and
  permit a subsequent revision-checked write.

No missing or skipped mandatory test counts as a pass. JSON test logs and package
digests are retained per target. Unix jobs separately execute the real
foreign-UID IPC rejection test. Windows jobs create a disposable ordinary local
account and exercise both foreign-client and foreign-listener denial with that
account's actual logon token, plus same-owner controls; the test removes its
account and helpers after completion. Linux CI creates a systemd user manager for its
disposable runner account; the product installer never enables lingering or
changes system-level service policy.

Run `Release candidate qualification` on the intended immutable branch revision
with a release candidate version, an explicit seed, and 900–1800 seconds of soak.
For a pull request containing a workflow that has not reached the default branch,
the repository owner can explicitly opt in by adding the `release-candidate`
label. The label event and subsequent commits/reopening run the qualification
against that PR's immutable merge snapshot; unlabelled PRs skip these jobs. A
labelled candidate receives a run-specific `v1.0.0-rc.<run-number>` version. This
provides reviewable native evidence before merge without running a soak for
every ordinary PR.
It also runs weekly on the default branch with the run ID as a changing recorded
seed. The workload uses that seed for reproducible randomized interleavings. Its separate
quality job requires repository policy, formatting, static analysis, tidy
dependencies, race tests and vulnerability checks. Every native target records
actual elapsed duration, workload, seed, backend identity, resource samples,
failures and cleanup. Resource observations are evaluated against configured
limits; an arbitrary RSS ceiling is not inferred from a single machine.

The collector requires all four targets and both mandatory workflow jobs,
checks their archived logs and soak report digests, verifies every candidate ZIP
again, and requires a single version/revision/compiler/patch identity. A missing
platform, skipped or failed job, changed artifact, wrong source revision, short
soak or unconfirmed cleanup prevents acceptance. Unit tests cover those refusal
cases with synthetic fixtures; those tests themselves are not native evidence.

`acceptance.json` records qualification of the candidate **without publishing
it**. The repository owner must review the associated CI and issue acceptance,
then explicitly authorize any public release/tag creation. Publish the already
qualified immutable archives and checksum inventory; rebuilding different bytes
after qualification requires another qualification run. M3 research remains
independent and is not silently treated as part of M2.

## Upgrade and registry compatibility

The registry has controlled v1-to-v2 migration and forced process-termination
fixtures. The kill fixture executes the production transaction in a child and
uses the existing replacement/directory-sync boundaries to stop exactly at the
requested point; it does not simulate process death with a returned error.
Before replacement the v1 bytes remain unchanged and a later current-version
reader can migrate them. After replacement the complete v2 state is retained;
rollback does not reinterpret it as v1. Interrupted, unpublished temporary
registry files are ignored rather than promoted. Their presence is not a reason
to delete or reset the accepted registry. This proves process-crash recovery,
not recovery from power loss or arbitrary filesystem corruption. Unsupported
schemas and corrupt records fail safely while preserving prior accepted bytes.
This initial packaged release has no previously published goplsd package to
claim a historical binary-to-binary upgrade from. Lifecycle tests therefore
exercise immutable generations of the candidate and controlled prior-format
state. They demonstrate staging, activation, rollback and preservation of data;
they do not fabricate a released predecessor.

Rollback selects the retained executable generation and reinitializes supported
clients; abandoned unsaved editor state is never recovered by the daemon.
Future releases that change the registry format must add explicit backward
compatibility or safe refusal fixtures before promising rollback across that
format boundary.
