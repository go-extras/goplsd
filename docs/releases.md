# Release candidates and published releases

M2 adds native package construction and qualification. A successful ordinary PR
build creates **candidate artifacts**; it does not create a release or qualify
sustained use. The separate `Release candidate qualification` workflow requires
all native packages, their semantic/lifecycle gates, static and security checks,
and at least 15 minutes of sustained workload per target against the same source
revision. The acceptance collector emits `acceptance.json` only after every
required input passes.

A release is published by one more step, described in
[Publishing a release](#publishing-a-release). The manually dispatched
`Publish qualified release` workflow is the only workflow that creates a Git
tag, uploads a public release, or receives `contents: write` permission. It
publishes the archives of an already qualified candidate and builds nothing.

## Supported target policy

| Target | Native validation runner | Minimum deployment baseline |
| --- | --- | --- |
| Linux amd64 | `ubuntu-24.04` | Linux with private Unix sockets, peer credentials, and stable checkout birth-time identity; tested on Ubuntu 24.04 |
| Linux arm64 | `ubuntu-24.04-arm` | The same Linux requirements; tested on Ubuntu 24.04 |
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

## Standalone engine candidates

For a local build without a private backend, use a clean checkout
and the pinned Go SDK. The builder checks two builds of the broker,
records the linked fork modules, and reproduces the ZIP before verifying
its contents. The `goplsd-engine_` prefix and format 2 distinguish this
archive from the native release. Each archive includes the broker,
[installation instructions](engine-install.md), and license notices for
the linked dependencies.

```sh
make engine-package RELEASE_VERSION=v0.0.0-engine
# Substitute the target and SHA-256 from the build result.
archive=dist/goplsd-engine_v0.0.0-engine_linux_amd64.zip
python3 scripts/release.py verify --engine --archive "$archive" --sha256 "$expected"
python3 scripts/release.py extract --engine --archive "$archive" --sha256 "$expected" \
  --destination /absolute/path/to/a/new/directory
```

To check the standalone package on a clean checkout, run `go mod download`
and then `python3 scripts/engine_cli_smoke.py`. The Linux and macOS package jobs
run this check offline before building the private backend. The check extracts
the reproduced archive into a temporary directory, runs the CLI's MCP and
editor test against that executable, and verifies that the embedded core
opened both kinds of sessions. It requires a pass with plain `serve`,
`serve --share-packages=false`, and `serve --engine --share-packages`.

The package job stages that exact ZIP and its SHA-256 for a fresh Linux
or macOS runner. Before exercising the native release, the runner separates
the standalone input from the release assets. It verifies the archive, target,
version, and clean source revision. `scripts/engine_upgrade_smoke.py` then
tests a fresh install and, where a pinned predecessor exists, updates a
running installation to the standalone broker, restarts it, and rolls it back.
The tests check the installed executable, the project registry, and live MCP
answers. A missing digest for an existing predecessor blocks the check.
Linux arm64 has no v0.1.0 package, so its upgrade is recorded as inapplicable.
The fresh install must still pass.

The runner records the archive and broker digests, revision, target, and
test outcomes in `dist/engine-lifecycle-<target>.json`. Engine qualification
uses an independent oracle outside the candidate installation.

The [eleven-worktree comparison](shared-engine-qualification.md#arms) can
use the same extracted broker. Keep the ZIP and its expected digest for
the report. The reproducible build omits Go's VCS stamp, so the verified
archive supplies the revision.

### Standalone macOS publisher checks

The standalone archive contains one executable. A signing job must pass
`--engine` to each of `scripts/macos_release.py sign`, `notarize`, and
`verify`. These commands reject a mismatched archive format or host target.
Signing preserves the reproduced ZIP as `unsigned-goplsd-engine_…`. Only
the broker and its file inventory entry may change. The fork versions,
dependency hashes, build identity and every other payload file must match
the unsigned input. The final ZIP needs its own accepted Apple submission
and a fresh check of the publisher, ticket and quarantined executable.
Submission and log filenames include `engine-` to keep the two sets of
evidence separate. Never reuse a native submission for this archive.

For the signed candidate, use a fresh macOS runner. Keep the final ZIP, its
unsigned input, package metadata and Apple responses together. Use the
ZIP filename relative to the metadata or its absolute path on this runner.
Preserve download quarantine. Run the following command with the pinned previous
release record from the same runner.

```sh
python3 scripts/engine_upgrade_smoke.py \
  --macos-package "$package" --macos-evidence "$directory/engine-auth.json" \
  --version "$version" --target "$target" --previous "$previous" \
  --output "$directory/engine-lifecycle.json"
```

This checks publisher identity, the ticket and quarantine before the CLI
tests. The same signed broker goes through installation, update and rollback.
Each installed engine generation must retain its download quarantine and
publisher identity and match the tested digest. The lifecycle record binds
the authentication record by its SHA-256. The unsigned `--stage` path
refuses signed packages.

For a manual qualification on the default branch, enable both
`macos-signing` and `standalone-macos-signing` to include this check. The
second switch is off by default. It requires the first switch and a full
qualification. Each Mac signs and submits one additional ZIP to Apple.
The build job keeps the original name and relative package metadata with
the ZIP. The test job downloads the bundle on a fresh runner, marks the ZIP
with download quarantine and tests the signed bytes. Its
`standalone-publisher-<target>` artifact contains the input, signed archive,
Apple responses and authentication and upgrade records.

Normal CI uses unsigned standalone candidates. When both signing switches
are on, the fresh runners also retain the exact standalone ZIPs for Linux
and macOS on amd64 and arm64. They repeat all three CLI modes on the
downloaded executables and use the same files for installation and
migration. The regular five package checks and the semantic campaign still
run in full.

Standalone distribution requires two complete semantic campaigns on Linux
amd64 and macOS arm64. The first runs the native package. The second runs
the exact standalone ZIP retained by the lifecycle job. It extracts the
native package separately so an independent gopls can supply the expected
answers. The service runs without a backend in that second campaign.

Both campaigns must cover every pinned profile and frontend with the same
source, query and profile manifests. Each host must use the same SDK and
oracle across the two campaigns. The collector checks the ZIP and broker
digests separately for each package. The two report digests appear in
`acceptance.json` under `semanticCampaign` and `standalone.semanticCampaign`.
Staging downloads both reports from the selected run and checks them again
before creating a tag. A qualification that lacks either report cannot
supply standalone assets.

The collector binds each standalone ZIP to the same revision, SDK, source
date and pre-signing broker bytes as the corresponding native package.
All four standalone archives must use the same embedded modules. The
collector checks the install and upgrade records against the archive
digest, final executable digest and pinned previous release. On macOS
it also verifies the separate signing input, Apple log and authentication
record. The four additional digests become provenance subjects alongside
the regular archives. Look in `acceptance.json` under `standalone.targets`
for the result for each target, including the Linux arm64 upgrade skip.

## Integrity and publisher identity

Ordinary PR, scheduled and local candidates remain **unsigned development or
qualification artifacts**. Their manifest states `signing.status=unsigned` and
`signing.attestation=none`. The Go linker may produce an ad-hoc code signature;
that does not establish a publisher identity. These routine builds never submit
anything to Apple.

To prepare a specific version for release, explicitly dispatch default-branch
qualification with `macos-signing=true`. This signs **both** `bin/goplsd` and
`bin/gopls` for each macOS architecture using
`Developer ID Application: V-Media s.r.o. (G663WAP3L2)`, hardened runtime and a
secure timestamp. It notarizes the exact final ZIP, then tests that ZIP on a
fresh native runner with quarantine retained. Publication requires both macOS
targets to pass this path. Missing or placeholder credentials fail explicitly.
Linux executables remain unsigned. Windows signing requires the publisher setup
described below.

The signed manifest records the original unsigned archive and manifest digests,
and limits its reproduction claim to `reproducible.scope=unsigned-input`.
Signing changes bytes. Neither signatures nor their timestamps are claimed to
reproduce. Backend and archive manifests, checksums and the acceptance inventory
are regenerated against the final signed bytes. Apple submission IDs, Accepted
logs, native authentication evidence and the exact `unsigned-` reference ZIPs
are retained and published alongside the installation ZIPs. A JSON manifest or
checksum alone is not proof of Apple's signature: the native verification uses
the Apple trust anchor, Developer ID Application certificate type, expected Team
ID and notarization requirement on each executable.

After all native checks pass, the release qualification workflow attests each
final installation ZIP, `SHA256SUMS`, and the exact `acceptance.json` with
GitHub artifact attestations. The signed inventory binds archive and supporting artifact digests,
including the unsigned references and native authentication evidence. The
`signing.attestation=none` field inside an archive still describes that archive
at build time. The signed provenance bundle is distributed alongside it as
`qualification.intoto.jsonl`. It identifies the GitHub repository, qualification
workflow and source revision. OS-level Windows publisher verification remains
open in [#123](https://github.com/go-extras/goplsd/issues/123).

See [installation verification](install.md#verify-release-provenance) for the
verification command. Obtain the immutable source revision from the expected
release tag. Use the verified inventory for expected digests of supporting
files. A checksum distributed with an archive establishes integrity relative to
that checksum. [GitHub artifact attestation documentation](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations)

Each release lists the archive digests in its notes, in `SHA256SUMS`, and in a
`.sha256` file per archive. The [installation guide](install.md) shows the
short download-and-check sequence. For the complete inventory check, verify and
extract from the corresponding source checkout with Python 3.10 or newer
(Windows uses `python` where appropriate):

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
bytes. On macOS it propagates the downloaded archive's quarantine attribute to
the extracted files. It never executes a downloaded binary. Installation and service startup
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
as release qualification, with a one-minute run of the sustained workload in
place of the full soak. That short run is not release evidence: it exists so
that a change that breaks the release gate fails its own pull request. The
package matrix builds and reproduces its archives. When preparing a signed
release, macOS signing runs only after those builds, using a temporary keychain,
then submits each final ZIP once and requires Apple's `Accepted` result.
Credentials are removed before the package leaves that job. A separate native
matrix downloads the immutable inputs on fresh runners, verifies/extracts them
into paths with spaces and Unicode, then uses the **final packaged executables**
for CLI and user-service lifecycle checks. Signed macOS verification marks the
ZIP quarantined, checks that extraction retains the attribute, and checks both
publisher identity and `notarized` using `codesign --check-notarization` before
executing either binary. The installed generations retain quarantine as well.
The service integration suite uses the packaged backend and manager production
paths. The required test inventory is defined in
[the collector](../scripts/release.py), including:

- Same-module-path worktrees and independent editor overlays plus saved-file MCP.
- Native backend ownership/isolation, restart and connection retirement.
- Packaged MCP and editor LSP CLI startup, semantics, independent overlays and
  shutdown through their actual stdio framing.
- Live editors retained while saved-file contexts expire under idle policy.
- On Linux and macOS, three service tests for `pkg-config`. They cover a
  changed launcher, profile-specific search paths, and changes to selected
  files. Both smoke and qualification records require all three to pass.
- Native per-user install, start, stop, update, rollback and uninstall.
- Refusal of a mismatched backend manifest and of an unsupported registry,
  recovery from one failed activation, and an update to a copy of the Go SDK in
  a non-default location while `PATH` names a failing `go` first: the
  installation records the copy's launcher, and the running service resolves
  the `go` in the copy's GOROOT and reports its version until rollback.
- Upgrade from the pinned previous release package and rollback to it, for
  every target whose verdict is ready (see
  [upgrade and registry compatibility](#upgrade-and-registry-compatibility)).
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
provides reviewable native evidence before merge without running the full soak
for every ordinary PR.
It also runs weekly on the default branch with the run ID as a changing recorded
seed. The workload uses that seed for reproducible randomized interleavings. Its separate
quality job requires repository policy, formatting, static analysis, tidy
dependencies, race tests and vulnerability checks. Every native target records
actual elapsed duration, workload, seed, backend identity, resource samples,
failures and cleanup. Resource observations are evaluated against configured
limits; an arbitrary RSS ceiling is not inferred from a single machine.

The collector requires all five targets and both mandatory workflow jobs,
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

## Publishing a release

A release has the version that its archives were built and qualified with. The
binaries report that version, so a candidate qualified as `v1.0.0-rc.90` cannot
be published under another name.

1. Add a `## <version>` section to the [changelog](../CHANGELOG.md) and merge it
   to the default branch. The section becomes the release notes.
2. Dispatch `Release candidate qualification` on the default branch with the
   version intended for publication, for example `v0.1.0`, and enable
   `macos-signing`. Wait for every job, including provenance, to succeed.
   The same explicit path supports a release candidate or
   prerelease version intended for publication.
3. If the README names this version, dispatch `Quick start` with the run ID of
   that qualification, and wait until it succeeds. It runs the installation
   commands of the README on clean Linux and macOS machines with the qualified
   archives, and asks the service a question over MCP. It does not install the
   plugins for Claude Code and Codex.
4. Dispatch `Publish qualified release` on the default branch with the same
   version and the run ID of that qualification. Wait until the release is
   published.
5. Dispatch `Quick start` once more without a run ID. It uses the published
   files.

```sh
gh workflow run release-qualification.yml --ref master -f version=v0.1.0 -F macos-signing=true
gh run list --workflow release-qualification.yml --event workflow_dispatch --limit 1
gh run watch RUN_ID --exit-status
gh workflow run quickstart.yml --ref master -f qualification-run=RUN_ID
gh workflow run release.yml --ref master -f version=v0.1.0 -f qualification-run=RUN_ID
gh workflow run quickstart.yml --ref master
```

`gh workflow run` does not wait. Find each run with `gh run list` and wait for its
success with `gh run watch RUN_ID --exit-status` before the next command.

For a release with standalone archives, set `standalone-macos-signing` to
`true` in step 2 along with `macos-signing`. Set `include-standalone` to
`true` in step 4. Both options default to `false`. A mismatch between
the two dispatches stops staging before creating a tag or draft. The
standalone choice adds all four `goplsd-engine_` ZIPs in one operation.

The publishing workflow refuses to continue unless all of these hold:

- the selected run is a successful `Release candidate qualification` started
  by an explicit signed-release dispatch on the default branch, and its revision
  is part of the default branch (a pull request candidate is built from a merge
  snapshot and is never publishable);
- the workflow files of that revision equal those of the default branch. The
  built-in workflow token cannot create a tag at a revision with different
  workflow files, so a workflow change after qualification requires another
  qualification;
- no tag, release, or draft with this version exists;
- [`scripts/release.py stage`](../scripts/release.py) recomputes the acceptance
  inventory from the retained test logs, soak reports and archives, and the
  result equals the stored `acceptance.json` for this version and revision;
- every archive, its `.manifest.json` and its `.sha256` file agree with the
  qualified digests;
- both macOS targets have valid final-byte authentication evidence, Accepted
  notarization logs covering both executables, retained unsigned provenance and
  successful native tests;
- the provenance bundle from that run independently verifies every staged ZIP,
  `SHA256SUMS`, and the staged inventory. Verification requires this repository, the release
  qualification workflow on the default branch at the selected revision, and
  a GitHub-hosted runner.

It uploads the five native packages and any qualified standalone packages
with their manifests, checksums, unsigned macOS reference ZIPs, Apple logs
and native authentication records. The draft also includes `SHA256SUMS`,
`acceptance.json` and `qualification.intoto.jsonl`. The workflow then
publishes that draft. The tag
is created at the qualified revision at that moment, so an interrupted upload
leaves a draft and no tag. Delete such a draft before retrying. The final step
downloads the published assets and compares them with the staged files.

Qualification artifacts are retained for 30 days. Publish within that period or
qualify again. The changelog is read from the default branch at dispatch time,
so release notes can be corrected after qualification without rebuilding. A
published version is never replaced: a defect is fixed in the next version.

## Plugin directory of Claude

The plugin in `integrations/claude-code/goplsd` follows the
[checklist](https://claude.com/docs/plugins/pre-submission-checklist) of the public
directory, and `scripts/test_plugin.py` checks the rules that a file can break. The
owner of the project submits it, because the listing belongs to their account on
claude.ai. It needs a paid plan and a GitHub account that can push here.

1. Open [claude.ai/directory/manage](https://claude.ai/directory/manage), select
   **Submit new** and **Plugin bundle**.
2. Repository `go-extras/goplsd`, plugin path `integrations/claude-code/goplsd`, no
   branch. Select **Validate**. The report can hold the plugin for a reviewer,
   because its commands start a program that is not a part of the plugin. That is
   intended: the plugin does not download or install anything.
3. **Data handling:** the plugin sends no data to other services and collects no
   personal data. It is a tool for developers and not for people under 18. What it
   keeps on the machine, and for how long, is on the page about
   [data and privacy](privacy.md).
4. **Tools:** all of them are read-only. They write no code and no settings. A call
   about another Go module adds it to the list of projects of goplsd itself, so that
   the service can load it. The README of the plugin says so too.
5. **Compliance:** the contact address, and the acknowledgements after you have
   read them.

The directory follows the default branch and reads only the folder of the plugin.
It takes a new version when `version` in `plugin.json` is higher. A change of the
plugin must therefore work with the last published release of goplsd.

The public directory of Codex accepts no plugins with hooks, and local MCP servers
only from [approved partners](https://developers.openai.com/plugins/deploy/desktop-only).
Codex users install the plugin from this repository. The MCP Registry has no entry:
it needs a package that runs by itself, and goplsd needs its service.

## macOS credentials, verification and rotation

The reusable organization action lives in
[`go-extras/.github`](https://github.com/go-extras/.github). Its immutable commit
is pinned in `release-native.yml`. Configure organization Actions secrets
`APPLE_CERTIFICATE_BASE64` (exported Developer ID Application certificate **and
private key** in password-protected PKCS#12, Base64 encoded),
`APPLE_CERTIFICATE_PASSWORD`, `APPLE_API_KEY`, `APPLE_API_KEY_ID`,
`APPLE_API_ISSUER_ID` and `APPLE_TEAM_ID`. `APPLE_API_KEY` is the complete raw
App Store Connect `.p8` PEM private key, including its BEGIN/END lines and actual
line breaks; do not Base64-encode it. `APPLE_API_KEY_ID` and
`APPLE_API_ISSUER_ID` identify that key and its issuer. This uses App Store
Connect API authentication for notarization and does not require an Apple ID or
an app-specific password. Set `APPLE_SIGNING_IDENTITY` as an Actions variable. The expected
publisher is the identity and Team ID above. Grant this repository access to
those organization values; repository or environment values with the same names
override organization values and must not contain stale credentials.

The setup action rejects `REPLACE_ME` placeholders. It imports the certificate
into a temporary keychain, creates a notarytool profile and removes the keychain
on success or failure. Credentials are forwarded only for an explicitly signed
release preparation on the default branch. PRs and scheduled runs receive no
signing credentials. Do not grant unreviewed workflows access to this identity.

Check certificate expiry locally in Keychain Access or the Apple Developer
account. Before expiry, issue/export a replacement Developer ID Application
certificate for the same Apple team, replace the organization certificate and
password, and prepare a signed release. Update the identity variable only if its
common name changes; a publisher/team change additionally requires a reviewed
change to the expected identity in `release.py`. Rotate the notarization API key
and its key ID separately when revoked; update the issuer ID if its Apple team
changes. Credential rotation does not require changing binaries of an already
published version. If the Developer ID signing private key is compromised,
revoke its certificate through Apple, rotate the certificate secrets, and ship
a newly qualified version; previously signed products may then fail trust
checks, so do not promise rollback to a revoked identity.

ZIP archives and standalone command-line executables cannot carry a stapled
notarization ticket. The fresh macOS verification fetches tickets online;
`codesign` retries ticket propagation for a bounded period without resubmitting
the archive. First-use Gatekeeper verification therefore needs access to Apple.
An offline installation requirement would need a separate stapled installer or
disk image design. Do not remove quarantine to make a qualification pass.

A rejected or timed-out submission fails qualification. Its submission response
and any available Apple log remain in the `portable-input-darwin-*` artifact;
inspect the recorded ID with `xcrun notarytool info` or `log` before retrying.
Publishing never submits, signs, strips or rebuilds anything. For product
rollback, select an already qualified signed version using the documented
`daemon rollback` command. The signed native lifecycle test changes backend
manifest serialization to model a distinct immutable version while keeping
signed code unchanged; it does not append data to signed executables.

Primary platform references:
[Apple's notarization workflow](https://developer.apple.com/documentation/security/notarizing-macos-software-before-distribution),
[Testing a Notarised Product](https://developer.apple.com/forums/thread/130560),
and [Developer ID certificates](https://developer.apple.com/help/account/certificates/create-developer-id-certificates/).

## Windows publisher onboarding

Windows publication currently authenticates the ZIP through GitHub provenance.
Authenticode requires an approved public-trust code-signing identity. Azure
Artifact Signing is one option. It requires a verified publisher identity, a
public-trust certificate profile, and a workload identity permitted to sign with
that profile from the protected release job. Obtain the expected certificate
subject from the approved publisher before configuring the verification policy.
[Microsoft Artifact Signing trust models](https://learn.microsoft.com/en-us/azure/artifact-signing/concept-trust-models)

Run the native verifier in PowerShell 7 on Windows with the approved publisher
subject and the extracted `bin` directory:

```powershell
./scripts/verify-windows-publisher.ps1 -BinDirectory $packageBin -PublisherSubject $approvedSubject
```

The verifier checks both executables using Windows Authenticode trust, requires
an embedded signature and timestamp, and compares the full certificate subject.
Its JSON evidence identifies the exact file and signer digests for each
executable. The Windows CI check exercises it with a signed PowerShell fixture,
a different expected publisher, and the unsigned backend from the
candidate build. [Microsoft Authenticode verification](https://learn.microsoft.com/en-us/powershell/module/microsoft.powershell.security/get-authenticodesignature)

A Windows qualification must sign and timestamp both `goplsd.exe` and
`gopls.exe` after unsigned reproduction. Once the signer is wired into the
protected qualification, configure `WINDOWS_PUBLISHER_SUBJECT` with its approved
certificate subject. Signed qualification and publication then require both
Windows signatures. The signer may receive the exact reproduced files in a
private staging directory. Seal the returned executables on Windows with:

```powershell
python scripts/windows_release.py seal --package $unsignedPackageJson `
  --signed-bin $signedBin --publisher-subject $approvedSubject --output $newPackageDirectory
```

Sealing checks that the original PE32+ bytes are retained through signing. It
permits updates to the PE checksum and certificate directory, zero alignment
padding, and an appended certificate table. It regenerates the backend and
archive manifests and preserves the exact unsigned ZIP. A fresh Windows runner
verifies both signatures before running the native product tests. Acceptance and
publication bind the native evidence and original ZIP to the final archives.
Rotation requires a new native qualification. Use a previously qualified
version with a currently trusted signer for rollback.
[Microsoft PE format](https://learn.microsoft.com/en-us/windows/win32/debug/pe-format#the-attribute-certificate-table-image-only) ·
[Microsoft SignTool verification](https://learn.microsoft.com/en-us/windows/win32/seccrypto/signtool)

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

The required native lifecycle test exercises immutable generations of the
candidate itself and controlled prior-format state. It demonstrates staging,
activation, rollback and preservation of data; it does not fabricate a
released predecessor. `TestNativePreviousReleaseUpgrade` covers a real one: it
installs an extracted previous release package with that release's own CLI,
updates it in place to the candidate, restarts, rolls back, and requires the
same correct fixture answers from both releases. After each step the running
broker must report the expected release's backend identity. The previous
release, v0.1.0, and the SHA-256 of its archive per target are pinned in
[previous-release.json](../research/qualification/previous-release.json).

Each native job turns that record into a verdict for its target, stored as
`previous-release-<target>.json`. For a ready target the job fetches the
archive, retrying a failed or altered transfer, and verifies the digest and
inventory before it extracts the previous release for the test. `release.py
record` then requires `TestNativePreviousReleaseUpgrade` to pass; a skip, for
example when the selected package never reached the test, fails the record
step. A target whose archive digest is not pinned is blocked, and v0.1.0 has
no Linux arm64 archive, so that target is not applicable. For those two
verdicts the test must skip with the reason, and the qualification report
records the verdict and reason instead of a pass. The collector checks each
verdict again against its file digest, the test logs and the record committed
at the qualified revision, and `acceptance.json` lists the verdict for every
target. Today linux/amd64, darwin/amd64,
darwin/arm64 and windows/amd64 are ready and linux/arm64 is not applicable.

Rollback selects the retained executable generation and reinitializes supported
clients; abandoned unsaved editor state is never recovered by the daemon.
Future releases that change the registry format must add explicit backward
compatibility or safe refusal fixtures before promising rollback across that
format boundary.
