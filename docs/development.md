# Development

This is the canonical inventory of implemented behavior and developer commands.
The [architecture](architecture.md) describes the intended service; the
[roadmap](roadmap.md) and linked issues define its acceptance criteria.

## Implemented scope

The foreground service implements `serve`, project registration/discovery,
context inspection and retirement, qualified backend restart/upgrade, an MCP
stdio bridge, status, read-only doctor and redacted support export. `help`, `-h`,
`--help`, `version` and `--version` remain available. Invalid invocation returns
exit 2; operational failure returns 1. MCP stdout contains protocol data only.
`lsp` forwards independent editor sessions; `editor list` exposes expiring
attachment handles and `mcp --editor-session` explicitly selects their unsaved
state. `daemon` provides optional per-user install/start/stop/update/rollback/
uninstall operations; `shutdown` drains a foreground broker. The [runtime guide](runtime.md)
documents command examples, configuration, routing, freshness and policy limits.
The [workspace resolution guide](workspace-resolution.md) specifies registration
schema, path/incarnation rules, offline profiles and read/edit authority.

`mcp --indexed` selects single and batched saved-file definitions and references for the scoped
profiles described in the [runtime guide](runtime.md#indexed-saved-file-queries).
The service uses `internal/semanticindex` for package artifacts and immutable
snapshots. The service tests exercise the selected wire tools over local IPC,
including divergent worktrees and dependency changes with a preserved file size
and modification time. Run them with
`go test ./internal/service -run '^TestIndexedMCP'`. With the qualified backend
selected through `GOPLSD_TEST_PRIVATE_GOPLS`, the
`TestNativeEditorAndIndexedMCPIsolation` test compares exact definition and
reference locations against native LSP and exercises an unsaved editor buffer
alongside the saved-file index.

The [indexed MCP service pilot](indexed-mcp-pilot.md) records matched native
controls, product process-tree measurements, and request-stage attribution.

On Linux, use `scripts/scale_indexed_mcp.py` with a prepared [shared-index fixture](shared-index-experiment.md),
its native oracle, and the matched broker, Go SDK, and backend. It runs independent
gopls, retained shared gopls, and the indexed MCP CLI over the same query pairs.
Select `--arms indexed-mcp indexed-batch independent-gopls` to compare two
MCP calls with one batch and the same native query pair.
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

The report verifies the raw PSS samples and query counts before computing
medians and ranges. Matplotlib is required only for rendering the figure.
Use `--memory-settle-seconds` to record an explicit delay between the initial
workload and steady PSS sampling. The selected value is part of the workload
header, so the comparison reducer rejects samples taken with different settle
intervals.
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

Inventory reads compare descriptor identity with the initial pathname and
verify the pathname and metadata once more after reading. The scanner lists
names through the checked directory handle and loads metadata for each
selected entry. During an indexed save, a matching prior external observation
can overlap Go metadata discovery.
When a semantic request triggers in-place reconciliation, the broker can replay
that request privately against the successor. Publication and delivery require
both final input proofs to run after the private lookup. A request that follows
a successor published by someone else still verifies the inputs after its own
lookup.

When a new indexed checkout has a compatible sibling, admission can observe
that sibling's external scope before running the new checkout's Go loader. A
matching graph after checkout-path projection and an exact match of the
alternate-provider scope and configuration files let admission use that
observation. A different graph or invalidated scope uses ordinary discovery and
confirmation. Both checkout and external proofs still run before serving.

The same request can carry its successful external observation into
reconciliation. It is eligible only for the same predecessor, Go package
graph, and alternate-provider scope. With a qualified direct Go SDK, that
matching graph can be confirmed by one loader invocation between the
request's input observations and the successor's final input checks.
For an ordinary edit that changes only selected Go function bodies, the
successor can instead decode the retained qualified package graph. Eligibility
requires the same checkout inventory predecessor, build tags, external input
witness, selected source set, and loader-visible package/import/build headers.
Changes to file membership, imports, build constraints, workspace declarations,
module state, alternate providers, aliases, or external inputs use ordinary
discovery or fail closed. Both final input observations still precede
publication. The retained graph is compressed and independently capped at
2 MiB per live checkout; an encoding failure only disables this fast path.
If the checkout observation proves a local edit before the concurrent external
observation finishes, the request can cancel its participation in that first
external scan. The indexed session may build a private successor from the
retained graph and retained predecessor fingerprints. This authority is
separate from ordinary reconciliation and always requires a new complete
external observation plus checkout validation after analysis and before
publication. The retained external inventory is shared with an equivalent
external witness and exists only when graph retention succeeded. Its package-key
fingerprints use a sorted compressed representation capped at 4 MiB. A private
rebuild borrows the immutable entry map already held by the observer when the
pinned witness, revision, alias status, file count, and byte count agree.
An observation of a changed scope drops the reference. The rebuild can then
decode the original compressed entries. Encoding or decoding failures fall back
to ordinary discovery. Index status reports the logical file count, retained
compressed bytes, and speculative metadata reuses that borrowed entries
(`externalInputBorrows`). Publication still verifies both live input scopes.

The scanner can also reuse a prior SHA-256 digest when a platform-qualified
file identity proves that the pathname still names the same unchanged file.
The optimization is deliberately narrower than metadata-only freshness: it is
enabled only for qualified macOS generation counters and qualified Linux
mounts with multigrain change timestamps, and otherwise reads and hashes the
file. The [reconciliation report](indexed-mcp-reconciliation.md#reusing-qualified-content-identities)
documents the safety boundary, measured result, and raw evidence.
A full scan opens each directly verified shallow-only APFS root for the duration
of its own read when the filesystem supplies a stable directory incarnation.
The scoped open and final check both compare that incarnation to the original
binding. It retains roots that also anchor explicit files, deep traversal,
identity checks or Go-provider discovery until the end of the scan. Use
`go test ./internal/watch -run '^TestShallowScanFitsDescriptorBudget$'` on Darwin
with APFS to verify bounded admission under a low descriptor limit.

On APFS, the verifier can check selected regular files in a shallow package
directory using two bounded `getattrlistbulk` passes. It compares each file's
identity, nonzero generation, size, mode, and modification time. It checks
directory membership separately using the pinned directory's identity,
generation, timestamps, and current list and search access. A changed or
unsupported directory is enumerated again. Individual file checks handle
incomplete bulk results. Workers whose partitions intersect the same shallow
directory share its bulk result within one observation. Each worker retains
its own scalar fallback. Every directory stream closes in the same pass.

On qualified Linux and macOS hosts, the scanner also retains a compact directory
validation manifest for an immutable snapshot. An unchanged observation
validates path-contiguous subtrees with at most four workers, hashes inputs that
do not have a safe content identity, and shares the previous fingerprint map
instead of cloning it. Directory membership, shallow roots, explicit files,
Go-provider presence, root identity, and the final revision remain part of the
proof. Unsupported platforms and layouts, any mismatch, or any I/O failure
fall back to a complete scan. The
[parallel-validation result](indexed-mcp-reconciliation.md#parallel-validation-of-the-retained-inventory)
records the production comparison and raw evidence.

The indexed manager owns an optional native checkout listener per active
context and joins it during retirement. A filesystem notification schedules a
cancellable exact scan. A confirmed edit takes the existing publication lane
and follows the normal external and final checkout proofs. Latest reads still
verify their inputs. The service test
`TestIndexedCheckoutEventPublishesBeforeQuery` makes an equal-size atomic
replacement with restored mtime, waits for publication without sending a
semantic request, and verifies divergent reference locations across worktrees.

Use the [recorded warm request trace](indexed-mcp-reconciliation.md#where-a-warm-macos-query-waits) to compare Git discovery with the two concurrent input checks. A checkout with unambiguous canonical Git output uses one process to verify its top-level, common, and worktree directories. Other output retains the per-path queries.

For a retained binding on macOS, the system Git can report the primary checkout's common directory during the porcelain worktree listing. The resolver accepts the exact setup for a physical primary `.git` directory and checks its identity before and after the command. Git still verifies each selected worktree's membership after enumeration. Linked registrations, alternate executables and unfamiliar layouts use ordinary discovery. When the platform omits the requested setup output, the resolver remembers that capability for its lifetime. [Git setup tracing](https://git-scm.com/docs/git#Documentation/git.txt-GITTRACESETUP)

On macOS a direct, qualified Go SDK can retain a content proof for its executable.
Two equal nonzero Darwin data generations bracket the initial hash of the same
inode. Each warm binding opens the file for reading and checks the current
device, inode, birth time, and generation. A different or unavailable proof
uses the full digest, including when a writable mapping suppresses generation
information. The resolver still checks the SDK path, defaults, module, and
checkout membership. See the [SDK routing trial](indexed-mcp-reconciliation.md#checking-the-go-executable-on-a-warm-route).

The Linux journal retains coverage only for supported filesystems across the
observed directory and file paths. It polls the mount namespace before reusing
an inventory and holds read leases through the last verification of read
opens. It watches the ancestors of explicit files and falls back when a
Go-provider entry follows a symlink. A tracked inventory invalidated during
its initial scan requires a fresh portable scan before publication. Separately,
the editor's advisory inotify source bounds traversal work during registration
and rearming. An incomplete rearm requests reconciliation and switches back
to polling. The editor retries an initial observation that reports `NotReady`.

On macOS, indexed checkout verification can hash one changed Go source of up to
1 MiB through its pinned parent directory. For an atomic replacement it can
also verify the existing parent and its complete membership. It checks the
entire proposed manifest before returning the new inventory. Multiple edits,
unrecognized change identities, unsupported layouts, and budget violations
continue through the complete scan.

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
plus reproduced watcher/SSE lifecycle workarounds. Stock qualification is never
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
For a local dependency, unchanged Go export data can preserve its callers'
artifacts across worktrees. Reuse also requires matching transitive import
identities, selected file names, non-Go inputs, module resolution, build
profile, and toolchain. Some inferred anonymous interfaces carry methods from
another package. The pinned Go export format can lose the declaring package
when it serializes such an interface through a facade. The index retains the
matching lookup facts and uses verified source if a checker later imports this
package or a dependent with the same limitation. The temporary type graph is
scoped to the current build. An artifact hit can therefore coincide with a
source type-check. The source-import timer includes nested imports. Published
measurements refer to the frozen revisions listed in the experiment report.

`cmd/goplsd` owns signals and process exit. `internal/cli.RunContext` accepts
context, arguments and streams; protocol invocations use private broker IPC.
`internal/version` obtains
Go build metadata. Its `source` timestamp describes the source revision, not the
wall-clock time of compilation. Release packaging sets its `version`, `commit`, and source `date` variables
from immutable Git inputs. Native candidate qualification is separate from
ordinary PR smoke and never publishes a release automatically.

## Toolchain and first run

[go.mod](../go.mod) is the source of truth for the minimum supported Go version
and preferred toolchain. This foundation uses Go 1.26.11 as the compatibility
floor and Go 1.27.4 for development and analysis. CI disables automatic toolchain
switching so the minimum-version job actually exercises that compiler.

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
| `make test` | Unit tests with a two-minute per-package test timeout |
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

A packaged CLI can be selected with `GOPLSD_TEST_BINARY`; native lifecycle
requires `GOPLSD_TEST_PLATFORM_LIFECYCLE=1`. The opt-in `TestNativeSoak` reads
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
decision, so automated updates to the `go` directive are disabled. Bot execution
requires the GitHub App to have access to this repository; a configuration file
alone does not establish that access. Weekly vulnerability scanning is a
separate read-only GitHub Actions workflow.

## Linter adaptation from Ptah

The baseline is [stokaro/ptah at
0b573d7](https://github.com/stokaro/ptah/tree/0b573d72b54cba9f6d11ab1a67c7202e602901a4).
The adapted [.golangci.yml](../.golangci.yml) enables 17 linters: `asciicheck`,
`copyloopvar`, `depguard`, `errcheck`, `gochecknoinits`, `gocritic`, `gosec`,
`govet`, `importas`, `ineffassign`, `modernize`, `nakedret`, `nolintlint`,
`revive`, `staticcheck`, `unused`, and `whitespace`. Sixteen come from Ptah's
25 enabled checks; `errcheck` is added for explicit handling of I/O failures.

| Ptah check omitted | Reason for this repository |
| --- | --- |
| `dupl` | Similar table-driven test cases can be useful independent examples |
| `funlen`, `gocognit`, `gocyclo`, `nestif` | Review behavior and ownership before enforcing arbitrary size/complexity thresholds |
| `lll` | Avoid a hard line-length gate for source and test data |
| `goprintffuncname` | Naming convention does not justify another initial blocking gate |
| `forbidigo` | A global printing ban needs package-aware protocol policy; the CLI legitimately writes output |
| `rowserrcheck` | No SQL implementation or dependency exists |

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
| Lint and dependencies | Ubuntu, preferred Go; formatting, all analyzers, module tidiness, and govulncheck |
| Native tests and CLI smoke | Ubuntu on minimum and preferred Go; macOS and Windows on preferred Go; Python tooling fixtures on each platform |
| Race detector | Ubuntu on preferred Go; internal packages |
| Stock gopls worktree feasibility | Ubuntu on preferred Go; every qualified backend version, three real executions per version through the adapter, two same-module-path worktrees, native MCP tools, retention/retirement, and cleanup assertions |
| Private shared service | Linux, macOS and Windows on preferred Go; qualified private backend, real IPC/process ownership, worktree isolation and CLI; `GOPLSD_REQUIRE_PRIVATE_IPC=1` makes missing IPC capability a failure |
| `CI` | Aggregate check that succeeds only when every prerequisite job succeeded |

Policy has a five-minute job deadline, lint, native test, and feasibility jobs
have fifteen minutes, private-service jobs have twenty-five, and the aggregate
has three. A failed or skipped prerequisite cannot turn the aggregate green.
The private-service matrix is part of the required CI contract. OS service
installation remains an M2 gate. Required branch checks are hosted repository settings;
the workflow provides the stable check name `CI` for that configuration.
See [hosted repository settings](repository-settings.md) for the merge policy,
private reporting, and dependency-bot setup.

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
