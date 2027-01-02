# Shared engine qualification schedule and budgets

Status: frozen before any candidate timing (#341). Changing a workload,
count, patch or budget below requires a recorded revision of this page in
the same change that explains why, before the affected cell is measured.

This page fixes the workloads and budgets for release qualification.
The [default service](runtime.md#embedded-engine) uses the embedded core
with sharing enabled. The measurements select each arm explicitly so
that a change to the default cannot switch the baseline. See #251 and
#240 for the procedure, hosts and evidence rules. The corpora and
scenarios come from #251 and the ten-repository matrix of #239. The
[boundary results](shared-engine-boundary-results.md) record measured cohorts.

## Arms

| Arm | Process tree | Role |
| --- | --- | --- |
| Candidate | `goplsd serve --engine --share-packages` with default retention | Measured |
| Baseline | `goplsd serve --backend "$backend" --backend-manifest "$backend_manifest"` with one retained shared private gopls daemon (`v0.24.0-goplsd.4`) | Gate denominator, as in #251 |
| Reference | One independent gopls process per worktree | Reported separately from the acceptance baseline |

The commands above select the service for mixed workloads. The drivers
also set the capacity limits required for each workload. Both measured
arms use the same SDK, profiles, test scope, module selection and cache
state. For the original #251 navigation comparison,
`scripts/scale_indexed_mcp.py --arms shared-gopls shared-engine` queries the
retained gopls daemon directly and the engine through `goplsd lsp`. Both use
the target selected by the prepared profile, with cgo off. The candidate's
fork tag and the baseline's backend are recorded with the results.

Run the original ten-to-eleven admission workload with
`scripts/scale_indexed_boundary.py --arms shared-gopls shared-engine`. It
alternates arm order and uses the ten-only, identical, body and API scenarios.
For each trial the raw record captures the effective build profile, host load
around the cell, and the engine's session and work counters surrounding the
timed boundary. The reducer subtracts each arm's own ten-only CPU in the
same round, divides the engine increment by the retained-gopls increment,
and reports the median of those paired ratios. An invalid or missing pair
leaves the median empty. The full mixed workload below has its own schedule.

The qualification report lists `engineWork` for every completed engine
trial by repeat and scenario, including ten-only controls. Each delta
covers all worktrees during the interval, including background requests
from the ten existing clients. Both samples must come from the same
engine epoch. A missing sample or a decrease in a cumulative counter
makes the record invalid. Shared cores, retained entries and retained
bytes can decrease, so the report gives both readings for these
gauges. The CPU and first-answer limits stay fixed.

For the Ptah boundary run, set `GOPLSD_QUALIFICATION_MANIFEST` to
`research/qualification/shared-engine-ptah.json`. This manifest pins the
original Ptah fixture by hash and requires Go 1.27.5 and private gopls
`v0.24.0-goplsd.4` built with Go 1.27.5. Use the same host's Go executable,
backend and build manifest for oracle capture and replay. The fixture,
oracle and measured results record the tool digests.
Each cell gets a copy of the prepared Go caches, spaces the ten initial
admissions 11 seconds apart, and verifies eight warm query pairs per
worktree. Six workers serve the ten fixed background pairs at the boundary,
alongside the eleventh admission.
Freeze the host's starting load limit before the cohort. After copying
the caches for each cell, the driver waits for load1 to settle below that
limit before starting the service. A preflight timeout leaves the partial
record and can be retried with `--resume` under the same limit.

```sh
export GOPLSD_QUALIFICATION_MANIFEST="$PWD/research/qualification/shared-engine-ptah.json"
export GOTOOLCHAIN=local GOENV=off
python3 scripts/shared_index_oracle.py prepare ptah --go "$sdk_go" --prepared "$fixture"
python3 scripts/shared_index_oracle.py oracle ptah --go "$sdk_go" --prepared "$fixture" \
  --backend "$backend" --backend-manifest "$backend_manifest" --output "$oracle"
python3 scripts/scale_indexed_boundary.py ptah --go "$sdk_go" --prepared "$fixture" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --oracle "$oracle" --arms shared-gopls shared-engine --repeats 5 \
  --max-reference-load1 "$reference_load_limit" --output "$result"
python3 scripts/scale_indexed_boundary_report.py "$result" --candidate "$commit" \
  --oracle "$oracle" --backend-manifest "$backend_manifest" --output "$report"
```

With `--candidate`, read the report's `status` or check the command's
exit code. A full pass requires the load and oracle checks, all CPU and
first-answer comparisons, and any required corpus budget.

| Exit | Result | Meaning |
| --- | --- | --- |
| 0 | PASS | Every required check passed. |
| 1 | FAIL | A measurement failed or a measured ratio exceeded its limit. |
| 2 | Invalid input | The command could not validate the evidence or write the report. |
| 3 | BLOCKED | No check failed, but the evidence cannot establish a full pass. |

A failure takes precedence over a missing comparison. The report keeps
the individual checks and the digest of the input recording for PASS,
FAIL and BLOCKED. A load check that stops the run before the next
measurement leaves it incomplete. After resuming, the report uses all
recorded measurements. Without `--candidate`, a successful command
produces a descriptive summary with no qualification verdict.

For a [standalone engine archive](releases.md#standalone-engine-candidates),
set `broker` to the extracted `bin/goplsd` and add
`--archive "$archive" --sha256 "$expected"` to the report command.
The expected ZIP digest comes from the build. The report verifies the
archive's clean source revision, target, Go version and broker digest,
and records the archive digest and fork versions. The driver checks the
running broker's digest and editor count on both sides of each measured
admission. Historical reports from Git builds retain their original
revision and clean-tree checks.

For each completed round the reducer checks both arms, including the
ten-worktree controls. The reported CPU must equal the change in the
process tree's CPU counters. The first answer must allow time for workspace
readiness and the first verified query pair. All remaining pairs must fit
in the admission time, and the admission and each concurrent background
query must fit in the measured window. The saved navigation comparison
checks every first answer against that client's attachment time on both
platforms. The LSP readiness time includes the handshake. Indexed MCP
records only the handshake before the queries. The same checks apply when
freezing a new corpus budget.

The reducer reports the idle-load gate separately from the numerical
results. A recording without a frozen per-cell load limit leaves that
gate blocked.

For x/tools, generate the manifest in a new file before preparing the
fixture. It combines the x/tools source revision, queries and edits from
`open-corpus.json` with the same Go and private gopls pins as Ptah.

```sh
python3 scripts/scale_steady_mix.py manifest x-tools --output "$work/x-tools.json"
export GOPLSD_QUALIFICATION_MANIFEST="$work/x-tools.json"
```

Repeat the commands starting at `export GOTOOLCHAIN` with `x-tools` in
place of `ptah` and separate fixture, oracle, result and report paths.

The report reconstructs the plan from the recorded corpus independently of
the environment. It verifies the revision, manifest digest, query and
operation counts, alternating arm order, oracle and backend manifest.
It checks every completed observation's returned answer hashes against the
oracle in query order. Each scenario reports a paired verdict for
incremental CPU and for time to the eleventh worktree's first correct answer,
retaining all five pairs, including invalid or missing denominators.

### Saving a change after the eleventh editor attaches

Use the same prepared checkout, oracle and standalone archive as the
admission test. Freeze the editor probes before either arm runs. For
Ptah, run the following commands with the manifest selected above.

```bash
inputs=(ptah --go "$sdk_go" --prepared "$fixture" --oracle "$oracle"
        --backend "$backend" --manifest "$backend_manifest")
python3 scripts/scale_indexed_boundary.py "${inputs[@]}" \
  --freeze-edits --output "$work/edit-oracle.json"
python3 scripts/scale_indexed_boundary.py "${inputs[@]}" \
  --broker "$broker" --arms shared-gopls shared-engine --repeats 5 \
  --max-reference-load1 "$reference_load_limit" \
  --attached-edits "$work/edit-oracle.json" --output "$work/saves.json"
python3 scripts/scale_indexed_boundary_report.py "$work/saves.json" \
  --candidate "$commit" --archive "$archive" --sha256 "$expected" \
  --oracle "$oracle" --backend-manifest "$backend_manifest" \
  --attached-edits "$work/edit-oracle.json" --output "$work/saves-report.json"
```

For x/tools, Kubernetes or Tailscale, choose that corpus and its own
prepared inputs and manifest. The probe file binds the existing oracle,
tool digests, clean and patched sources, and two cursor positions. For
each version a separate gopls process must return the same selection
ranges twice. The three versions must give distinct answers. The file
also records the edited package and the conservative reverse-import
closure among selected production packages. This is an upper bound on
the API edit's reach. It does not assert that every importer needs a
new type check.

Each cell warms ten editors, adds a disposable clean worktree and checks
its open document and navigation. After a one-second pause, all three
cases release the same ten background queries. The eleventh editor
stays idle in the control. In the other cases the controller sends a body
or API change, writes the file and sends the save notification. All three
cases use the same six workers exclusively for background queries. The clock
runs from the change through a matching selection and the first correct
definition and references pair. The driver also checks the remaining
queries. A call site can still point to the same declaration after an
edit, so a correct navigation answer alone cannot prove freshness.
The client closes before the driver removes the temporary checkout.

The two arms alternate over five rounds. A passing save report requires
all 30 cells and covers the protocol and answer checks. Keep the raw
process-tree counters with the report. Each row in `editComparisons`
gives both arms' absolute CPU, signed difference from the idle control
and first-answer latency. Noise can make a difference negative or zero.
The report gives no speedup ratio or admission verdict for these saves.
Only the original 40-cell admission run uses the CPU and first-answer
limits, including the calibrated budgets for Kubernetes and Tailscale.

### Comparing saved worktrees

Run the physical memory gate separately for Ptah and x/tools with a
standalone archive on each host.
Use the same prepared fixture, private backend and independent oracle as for
the admission run. Choose the idle host's one-minute load limit in advance.
Use a new recording for each combination of `identical` or `diverged`
worktrees and warm or cold Go build cache. Both drivers accept
`--cold-build-cache` to copy only the prepared module cache. Before launching
each arm the driver checks the caches, then waits for the load to settle.
Keep the raw file when the host is busy or a process guard stops the run.

For Linux, run the following command with the selected worktree state.
For x/tools, use the manifest generated above and replace `ptah` with
`x-tools` on both hosts. Keep separate recordings and reports. The diverged
runs apply the same edits as the mixed workload before starting the timer.
Each worktree gets four distinct private constants appended to existing Go
files and a fifth in a new file. For x/tools these are in packages, analysis,
ssa, typeutil and astutil, respectively. The report checks the affected
paths and each patch digest in attachment order against the corpus recipe.
Before timing, the driver checks the modified bytes against the original
Git blobs plus those additions.

```sh
python3 scripts/scale_indexed_mcp.py ptah --go "$sdk_go" --prepared "$fixture" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --oracle "$oracle" --arms shared-gopls shared-engine --extended \
  --scenarios saved --contexts 10 --rounds 8 --repeats 5 --worktree-state "$state" \
  --max-reference-load1 "$reference_load_limit" --output "$navigation"
```

On macOS, use `scripts/scale_agent_worktrees_darwin.py` with
`--repetitions 5` and omit `--extended --scenarios saved`. Keep the other
arguments. Reduce either recording with the archive that supplied the broker.

```sh
python3 scripts/scale_engine_navigation_report.py "$navigation" \
  --candidate "$commit" --archive "$archive" --sha256 "$expected" \
  --oracle "$oracle" --backend-manifest "$backend_manifest" --output "$summary"
```

The report verifies the executable digest, the two initial query pairs and
the eight warm pairs on every worktree. It takes the median of five steady
samples per arm and repetition, using Linux PSS or macOS physical footprint.
The memory gate compares the median of the five paired ratios with 70%.
Each attachment position has its own 110% first-result limit. The timer starts
before opening the LSP client and stops when the first definition and
references pair has been verified. Total attachment time includes the
remaining probes. Missing repetitions block the comparison. A failed
measurement stays in the recording when resuming. Exit codes are 0 for
PASS, 1 for FAIL, 2 for invalid evidence and 3 for BLOCKED.

For the one- and five-worktree controls, select `--contexts 1` or
`--contexts 5` in both the driver and the report. These recordings verify
the same oracle answers and retain the five paired measurements. The
70% memory and 110% first-answer gates are evaluated on the ten-worktree
recording.

### Independent gopls control

To see what each worktree costs with its own gopls server, repeat the
saved-worktree run with `--arms independent-gopls` alone and a separate
output file. Keep the prepared fixture, oracle, tools, worktree state,
cache mode, repetitions, client count and `--max-reference-load1` limit
from the paired run. Both drivers copy the Go caches into a fresh
directory for each observation and check the load after setup. With
`--cold-build-cache` they copy only the module cache. A failed preflight
stays in the record. Use a new output file for another attempt.
If a macOS run includes a clean seed worktree, the driver saves the
initial reading in `seedReferenceLoadBefore` and checks the load again
after the seed exits. `referenceLoadBefore` records the reading for
timed clients, even if a later request fails. The second check keeps
the caches populated by the seed.

The broker path identifies the comparison build. The independent
clients start gopls directly. Keep each observation's answers, server
count, host load, first-answer timing and total physical memory alongside
the paired report. Only the retained shared gopls server supplies the
denominator for the engine gates. The navigation reducer rejects the
independent control as a paired result.

To check both files together, pass the paired recording as the input
and the independent recording as a separate control. Use the same host
and recorder revision for both. Adjust the context count for smaller runs.

```sh
python3 scripts/scale_engine_navigation_report.py "$navigation" \
  --candidate "$commit" --archive "$archive" --sha256 "$expected" \
  --oracle "$oracle" --backend-manifest "$backend_manifest" \
  --contexts 10 --independent-control "$independent" --output "$summary"
```

The report matches the recording headers and checks all five repetitions,
including the load limit, every answer, the first correct response times and
one gopls process root per client in each steady sample. `independentControl`
contains its own input digest, timings, physical memory and CPU seconds. An
invalid control exits with code 2. A valid control leaves the paired verdict
and both denominators unchanged.

Use two original recordings or two public copies from
`publish_qualification_evidence.py`. Unpack compressed copies before running
the command. Each public copy retains the digest of its own original.
The redaction settings must match. The report hashes the actual JSON
files supplied to the command.

### Selecting a corpus for indexed requests

The batch and single-request examples below use Ptah. Run x/tools
separately with the generated x/tools manifest in
`GOPLSD_QUALIFICATION_MANIFEST`, its prepared tree and its oracle.
Replace the driver's positional `ptah` with `x-tools` and add
`--indexed-corpus x-tools` to `scale_engine_navigation_report.py`.
Use new output paths for every corpus, operation, store and tree state.
Keep the same ten clients, cache settings, starting load checks and five
pairs. The two x/tools probes cover the call to `packages.Load` and its
declaration. The report checks their answers against the x/tools oracle.

Without a corpus flag, the indexed report requires Ptah. Only the
diverged macOS Ptah batch can qualify #228. The older
`scale_indexed_report.py --paired-batch` also remains specific to Ptah.
Attachment and memory reports select their fixture separately and reject
`--indexed-corpus`.

### Checking the Linux warm batch

For #251, run the Ptah batch pair on the idle Linux amd64 reference
host. Use the same prepared Ptah fixture, baseline backend, independent
oracle and standalone engine ZIP as the Linux memory comparison. Run once
with `state=identical` and once with `state=diverged`, writing to separate
files. The broker uses the default request timeout, extended context
capacity, package sharing and no artifact store. Both arms use a fresh
copy of the prepared build and module caches for each observation.

```sh
python3 scripts/scale_indexed_mcp.py ptah --engine-batch --extended \
  --go "$sdk_go" --prepared "$fixture" --oracle "$oracle" --broker "$broker" \
  --backend "$backend" --manifest "$backend_manifest" --arms indexed-batch shared-gopls \
  --scenarios saved --contexts 10 --rounds 8 --repeats 5 --worktree-state "$state" \
  --max-reference-load1 "$reference_load_limit" --output "$batch"
python3 scripts/scale_engine_navigation_report.py "$batch" --linux-batch \
  --candidate "$commit" --archive "$archive" --sha256 "$expected" \
  --oracle "$oracle" --backend-manifest "$backend_manifest" --output "$batch_summary"
```

The report identifies the target as `linux/amd64` and checks the same
five paired p50 and p95 ratios described below. The macOS gate for #228
requires its own recording and rejects Linux results.

### Checking the macOS warm batch

For #228, run the original Ptah batch workload separately on the idle
18-CPU Apple Silicon reference host. Use the same Ptah manifest, independent
oracle, archive and frozen starting load limit as above. The baseline uses
the private gopls daemon. The candidate runs the extracted broker with
`--engine --share-packages --no-artifact-store`. Each of its ten clients
sends an atomic definition and references request through `mcp --indexed`.
The broker must have zero editor and native sessions. The comparison
checks the ten indexed clients and contexts, the running executable digest,
the saved answers and the five alternating pairs. Each arm gets its own
copy of both prepared Go caches.

```sh
python3 scripts/scale_agent_worktrees_darwin.py ptah --engine-batch \
  --go "$sdk_go" --prepared "$fixture" --oracle "$oracle" --broker "$broker" \
  --backend "$backend" --manifest "$backend_manifest" --arms indexed-batch shared-gopls \
  --contexts 10 --rounds 8 --repetitions 5 --worktree-state diverged \
  --max-reference-load1 "$reference_load_limit" --output "$batch"
python3 scripts/scale_engine_navigation_report.py "$batch" --engine-batch \
  --candidate "$commit" --archive "$archive" --sha256 "$expected" \
  --oracle "$oracle" --backend-manifest "$backend_manifest" --output "$batch_summary"
```

The `pairedWarmBatch` section retains the absolute nearest-rank p50 and
p95 of 80 requests per arm and the ratios for all five rounds. Each
median ratio must be at most 110%. The two percentiles have separate
verdicts. A missing pair blocks both medians. A failed operation fails the
recording. Measure LSP memory and first answer time in their own run.

### Checking individual indexed operations

For #251, keep each Ptah recording separate by host, worktree state
(`identical` or `diverged`), operation (`definition` or `references`),
concurrency (`1` or `8` per agent) and artifact store (`default` or `off`).
Use the same reference hosts, load limits, warm cache copies, standalone
ZIP and oracle as for the batch comparisons. On Linux run

```sh
python3 scripts/scale_indexed_mcp.py ptah --extended --scenarios saved --repeats 5 \
  --go "$sdk_go" --prepared "$fixture" --oracle "$oracle" --broker "$broker" \
  --backend "$backend" --manifest "$backend_manifest" --arms indexed-mcp shared-gopls \
  --contexts 10 --worktree-state "$state" --engine-single "$store" \
  --operation "$operation" --rounds "$inflight" --max-reference-load1 "$reference_load_limit" \
  --output "$calls"
```

On macOS use `scripts/scale_agent_worktrees_darwin.py` and replace
`--extended --scenarios saved --repeats 5` with `--repetitions 5`.
Verify each recording against the selected operation, concurrency and store.

```sh
python3 scripts/scale_engine_navigation_report.py "$calls" \
  --engine-single "$store" --operation "$operation" --rounds "$inflight" \
  --candidate "$commit" --archive "$archive" --sha256 "$expected" \
  --oracle "$oracle" --backend-manifest "$backend_manifest" --output "$calls_summary"
```

Each agent verifies two initial query pairs before the ten agents start
together. Each sends its full set of single requests on one connection
before reading replies. The default run must save artifacts in its fresh
runtime directory and finish with an idle writer, no dropped saves and no store errors.
The control explicitly disables the store. Both use `mcp --indexed` with
zero embedded editor or native sessions.

The `singleOperation` gate takes the nearest-rank p95 of all 50 or 400
warm calls per arm across five alternating pairs. Only the indexed p95
must be at most 300 ms. Each trial retains its absolute p50 and p95 and
its ratios to shared gopls. A missing pair blocks the pooled result.
A failed call fails the recording. The batch comparison for #228 and the
LSP memory comparison each require their own recording.

## Corpora

- Ptah at `e4bfb85d0da1aa1ca4ab3090301e0517c48b6980` with the profiles of
  `research/shared-index/experiment.json`: the original #44 denominator.
- golang/tools at `1f9922d1dcc5836d5c5bcb552c8fed230f885372` from
  `research/qualification/open-corpus.json`.
- The #239 snapshots for the scenarios that their child issues assign to
  #251, each as a separate cell. A new corpus never replaces the Ptah
  denominator.

On December 17, 2026, before any candidate timing on them, we added the
#239 Tailscale and Kubernetes snapshots to the saved-worktree and
ten-to-eleven cells of #251. Their overlays,
`research/qualification/tailscale-corpus.json` and
`research/qualification/kubernetes-corpus.json`, pin the snapshot revision,
two definition and references probes, the body and API patches and the
per-agent divergence edits. The engine, SDK and baseline pins stay those of
the Ptah plan. Tailscale is the single root module. Kubernetes is the
36-module `go.work` workspace with workspace vendoring (`-mod=vendor`),
tests excluded as in the base profile. Both API patches add a variadic
parameter to the probed function, so every caller still builds while the
package's export data changes.

Freeze a separate budget for each new corpus and platform before timing the
candidate. The [limits](#budgets) are fixed ratios. The calibration records
the baseline's memory, first answers and incremental CPU so a later run can
show whether its own baseline drifted.

Run only `shared-gopls`. Record five saved ten-worktree observations and five
complete sets of `ten-only`, `identical`, `body` and `api` boundary observations.
Both recordings must use the same platform, pinned fixture, Go executable,
private gopls binary and manifest, and oracle. The baseline does not start
the broker. Its build can differ from the later candidate.

```sh
python3 scripts/scale_steady_mix.py manifest tailscale --output "$work/tailscale.json"
export GOPLSD_QUALIFICATION_MANIFEST="$work/tailscale.json"
# Prepare the fixture and oracle as for Ptah, then calibrate the baseline:
python3 scripts/scale_indexed_mcp.py tailscale ... --arms shared-gopls --contexts 10 \
  --extended --scenarios saved --rounds 8 --repeats 5 --output "$calibration_nav"
python3 scripts/scale_indexed_boundary.py tailscale ... --arms shared-gopls --repeats 5 \
  --output "$calibration_boundary"
python3 scripts/engine_corpus_budget.py tailscale --platform linux-amd64 \
  --navigation "$calibration_nav" --boundary "$calibration_boundary" \
  --output research/qualification/engine-budgets/tailscale-linux-amd64.json
```

Preserve both JSON files exactly, including whitespace. The budget records
the SHA-256 of each uncompressed file. The freezer accepts either plain JSON
or a gzip file with the `.gz` suffix. For the Linux example above, store the
controls alongside the budget using these names.

```sh
controls=research/qualification/results/calibration-251
mkdir -p "$controls"
gzip -nc "$calibration_nav" > "$controls/calib-tailscale-nav-linux-amd64.json.gz"
gzip -nc "$calibration_boundary" > "$controls/calib-tailscale-boundary-linux-amd64.json.gz"
```

Check the controls for private data and commit them with the budget before
timing the candidate. Keep the original freeze time. Both reducers rebuild
the budget from those files and check the candidate's analysis inputs against
the controls. A missing budget leaves the corresponding gates BLOCKED. If a
committed budget lacks its controls or fails verification, reduction stops.
To verify all four published pairs offline, run
`(cd scripts && python3 -m unittest test_engine_corpus_budget.CorpusBudgetTests.test_all_four_original_budgets_reproduce)`.

## Mixed development schedule

Every arm runs the same schedule from the same fixed seed. One agent and,
where stated, one editor work on each worktree. Counts are per worktree.

1. **Attach.** Attach 1, 5 and 10 worktrees, clean and independently
   diverged, through MCP. Each attachment ends at its first correct
   definition plus references answer.
2. **Steady mix, 10 minutes, ten worktrees.** Per minute and agent:
   12 `go_search`, 20 definitions and 20 references (single requests at one
   and at eight in flight, plus 4 atomic definition and references batches),
   4 `go_diagnostics` on 3 files, 2 `go_file_context`, 1 `go_package_api`,
   1 `go_symbol_references` and 1 `go_rename_symbol` proposal that is not
   applied. Per minute and editor: open one file, type 20 changes with 5
   completion requests, pull diagnostics after every fifth change, hover and
   go to definition twice, keep the buffer unsaved for 30 seconds, then save
   or discard it alternately.
3. **Edits.** In one worktree apply the frozen body patch, then the frozen
   exported-API patch, then a syntax error and its repair. Each step ends at
   the first correct answer for the frozen probes of the affected package
   closure. The patches and expected closures are committed with the
   corpus manifest before timing.
4. **Eleventh worktree.** With the ten-worktree background running at the
   fixed rate of step 2, admit worktree 11 in separate fresh runs: identical
   inputs, body patch and API patch. Repeat the patches in an already
   attached eleventh worktree. A ten-only background control runs for the
   same time.
5. **Recovery.** Restart the service over its persisted state and measure
   the first correct answer per worktree; kill the engine process once and
   measure the same.

Each operation is counted. An incorrect, stale, cross-worktree or
incomplete result, an unexpected refusal and a timeout each fail the cell;
a preregistered refusal is reported separately. Omitting an operation to
gain time is a failure of the cell.

`scripts/scale_steady_mix.py` runs all five steps. A corpus workload file lists the
navigation probes, search queries, agent files, packages, symbols, rename
targets and editor files, and the registered profile. Editor files must
not share a package with an agent file, so saving a typed function cannot
change a frozen agent answer. `freeze` draws the seeded schedule and computes
every expected answer with independent private gopls before either arm is
timed. It uses LSP for navigation, a headless `gopls mcp` for the agent
tools, and a replay of each editor timeline at its buffer states. It asks
each question twice and refuses an input whose answer changes, or whose
answer changes after the editor saves.

On Linux and macOS, each arm creates its own short runtime directory under
`/tmp` for the broker and backend sockets. Worktrees and Go caches stay in
the configured temporary directory. Both directories are removed on exit.

For `go_search`, gopls can return identically named symbols from
different files in either order. Examples include the two `Lookup`
functions in the small fixture and two gRPC reflection methods returned
by Ptah's `SelectBuilder` query. The harness sorts paths only within
consecutive hits with the same displayed name, symbol kind and source
(checkout, module cache or SDK). It compares all paths, including
duplicates, and preserves the order of the groups. Reordering two distinct
symbols fails even if the two oracle calls happened to disagree in that
way. A different symbol at the 100-result cutoff also fails the comparison.
Regenerate frozen answers after changing the comparison code.

On December 16, 2026, before timing the x/tools mix, we changed the
third search probe from `Analyzer` to `'analysis.Analyzer`. On the pinned
checkout, repeated private gopls searches returned different files at the
100-result cutoff. Adding the package name alone still changed the last
hits. The leading apostrophe requests a literal substring. On the same
checkout this returned the intended type and ten other hits consistently
across six calls before and six after the editor saves. Both arms use the
same query, search count, seed, ranking checks and budgets. Freeze new
answers for both arms. Results for the old query are a separate workload.

On the pinned Ptah checkout, the fuzzy query `CompareWithDatabase`
returned two different functions at rank 100 in 40 repeated calls to the
private gopls oracle on Linux amd64. The first 99 matches were identical.
The second Ptah probe now uses the literal substring
`'CompareWithDatabase`. All 58 diagnostic calls returned the same 75 hits,
with the function in `migration/schemadiff/database.go` first. The calls
included checks before and after the editor saved changes. The schedule
still has 1,200 searches across ten agents and ten minutes. Regenerate
the Ptah freeze for both arms. The schedule digest includes the workload,
so a recording for the fuzzy query cannot qualify the literal query.

For `go_file_context`, gopls visits referenced files in map order.
The harness compares the introduction and each file's package and
declaration block exactly after normalizing paths. Only the order of
whole file sections may vary. Duplicate file sections block the oracle
or fail the measured answer.

For rename proposals, gopls can return files in any order.
The harness compares each file's unified diff
with its own oracle diff, preserving hunk order and line order. Duplicate
file sections and empty proposals block the oracle or fail the measured
answer. The harness never applies the proposed edits.

The pinned v0.24 oracle skips unchanged lines between edits in one hunk
when computing the next hunk's output line ([Go issue 81453](https://github.com/golang/go/issues/81453)).
The v0.25 engine includes the upstream fix. Before timing this arm the
driver checks the oracle's hunk sizes and old calculation, then computes
the expected output line from the input line and all preceding length
changes. It leaves the captured oracle intact. The actual answer must
match the corrected headers and every body line exactly. The native
baseline and v0.24 engine still use the captured headers.

`research/qualification/steady-mix/` holds the workloads: `small.json` for
smoke runs, and `ptah.json` and `x-tools.json` for the frozen Ptah and
x/tools revisions. The corpus workloads start with the frozen navigation
queries and record the Git blob of every file they name. `check` compares
a workload with the prepared repository without Go or gopls: the revision
and blobs, unique anchors, declared symbols, packages inside the root
module, and editor files that are always built and name no probed symbol.
`freeze` and `run` repeat the check before any answer is computed or timed.
The text oracle takes no build tags yet, so a workload refuses a profile
with tags or test scope.

Generate a manifest for `small`, `ptah` or `x-tools` before preparing the
checkout. Keep the same manifest for both arms. It selects the original
fixture and the boundary run's Go and private backend versions. The freeze
validates the private build manifest and records the local executable
digests. Both arms must use that Go executable, and the native arm must
also use that backend and its manifest. After the last oracle call and
after each native run, the driver hashes both files again outside the
timed interval. A missing or changed file blocks the run. The report
checks each native observation's `nativeBackendAfter` digests against
the freeze. The shared engine runs without either file.

Choose the idle host's one-minute
load limit before freezing a comparison. After setup each arm waits up to
`--timeout` seconds for the starting load to reach that limit before
launching the broker. For a smoke test use `small`, omit
`--max-reference-load1` and add `--worktrees 1 --minutes 1` to the freeze
command.

```sh
workload="$PWD/research/qualification/steady-mix/$corpus.json"
export GOPLSD_QUALIFICATION_MANIFEST="$results/manifest.json"
python3 scripts/scale_steady_mix.py manifest "$corpus" --output "$GOPLSD_QUALIFICATION_MANIFEST"
python3 scripts/shared_index_oracle.py prepare "$corpus" --go "$go" --prepared "$prepared"
python3 scripts/scale_steady_mix.py check --workload "$workload" \
  --prepared "$prepared" --output "$checked"
python3 scripts/scale_steady_mix.py freeze --workload "$workload" \
  --prepared "$prepared" --seed "$seed" --backend "$gopls" \
  --backend-manifest "$gopls_manifest" --go "$go" --output "$frozen" \
  --max-reference-load1 "$reference_load_limit"
python3 scripts/scale_steady_mix.py run --arm native --freeze "$frozen" \
  --workload "$workload" --prepared "$prepared" --broker "$goplsd" \
  --backend "$gopls" --backend-manifest "$gopls_manifest" --go "$go" \
  --output "$native"
python3 scripts/scale_steady_mix.py run --arm shared-engine --freeze "$frozen" \
  --workload "$workload" --prepared "$prepared" --broker "$goplsd" \
  --go "$go" --output "$engine"
```

For all five steps, use the same `bin/goplsd` from the standalone engine
ZIP in both arms. Set `archive` to that ZIP and `expected` to the SHA-256
recorded by the build. The paired report verifies the archive inventory,
clean revision, target, Go version, broker digest and both fork versions.
An archive mismatch blocks qualification. For a local source comparison,
omit both archive arguments. The resulting `archiveSHA256` is null and
the comparison cannot qualify a package.

### Comparing MCP attachment

Run step 1 separately from the editor workload. Use the same ten-worktree
freeze and prepared repository for each combination of 1, 5 or 10 worktrees,
`identical` or `diverged` inputs and a `warm` or `cold` build cache. Each
of these 12 cells needs five alternating pairs on each reference host.
Start a new broker for each arm of each pair. A warm run gets the frozen
build cache. A cold run verifies that its private build cache is empty
immediately before starting the broker. Both use a private copy of the
same prepared module cache.

For example, the first pair for five diverged worktrees with a cold
build cache uses the following commands. Give every arm a new directory.
Reverse their order for rounds 2 and 4.

```bash
cell=(--worktrees 5 --worktree-state diverged --build-cache cold)
inputs=(--workload "$workload" --prepared "$prepared" --go "$go"
        --freeze "$frozen" --broker "$goplsd")
python3 scripts/scale_steady_mix.py attach "${inputs[@]}" "${cell[@]}" \
  --arm native --backend "$gopls" --backend-manifest "$gopls_manifest" --output "$results/n1"
python3 scripts/scale_steady_mix.py attach "${inputs[@]}" "${cell[@]}" \
  --arm shared-engine --output "$results/e1"
```

After the fifth pair, supply the reports in execution order.

```bash
python3 scripts/scale_steady_mix_report.py --attach 5 diverged cold \
  --archive "$archive" --sha256 "$expected" \
  --freeze "$frozen" --candidate-revision "$revision" --output "$results/attachment.json" \
  "$results"/{n1,e1,e2,n2,n3,e3,e4,n4,n5,e5}/report.json
```

Ptah uses the existing per-agent edits from `diverged_worktrees`. For
x/tools the harness appends a different private constant per worktree
in packages, analysis, ssa and typeutil, and adds a Go file in astutil.
These declarations leave the first probe's symbol and references in
place. The freeze records every edited file's digest. The driver checks
the changed paths and bytes before and after the run. Both states get
the same wait outside the young-file window. The disposable worktrees
leave the prepared repository untouched.

Keep all earlier MCP clients connected until the final pair of replies.
The report checks each attachment position separately against the 110%
budget using the median of the five paired ratios. A slow first result
cannot disappear into an average over later clients. The driver samples
the process tree through the last attachment and takes a final observation
while all clients remain connected. No editor starts in this phase.
When the route is `shared-index`, report this as MCP navigation latency.
The engine or native backend may still have zero sessions. The step 1
verdict covers only the specified cell.

### Shared inputs and process measurements

Both the oracle and each replay ask the selected Go executable for
`GOTOOLDIR`. They hash the host compiler, assembler and linker there
before and after the workload. A profile with cgo enabled also records
the Go `cgo` tool. The current profiles disable cgo and do not qualify a
C compiler. Every replay must match the frozen tool digests, including
when a tool was replaced without changing the Go launcher or its version.
The report stores tool names and digests without local SDK paths.

The oracle and each warm arm get private copies of the prepared build
and module caches. Even offline, gopls can write a lock file to the module
cache. The freeze records both copies' initial content digests. Each
replay checks its copies before launching the broker. After oracle
capture and after each replay the harness hashes the original module
cache again. All scans run outside the timed workload.
The paired report rejects a cache change even if all ten replays used the
same new inputs. Only the dependency-free small fixture may have an empty
module cache. Regenerate earlier freezes before replay.

Both arms use one `goplsd mcp --hybrid` connection per agent and one
`goplsd lsp` connection per editor. The scripted editor keeps reading
between keystrokes and answers server requests during the oracle replay
and both measured runs. Otherwise a progress request following `didOpen`
or `didChange` can hold up the server until the next timed editor query.
The freeze binds the editor peer implementation. Regenerate older freezes
before comparing timings.

Each minute, each agent sends ten definition requests and ten reference
requests one at a time, plus ten more of each through a window that keeps
eight requests in flight. Four atomic pairs use
`goplsd_index_batch` in the shared-engine arm on an index-eligible profile.
The native arm answers each pair with its two singles, timed together. The
report keeps every operation's outcome, start delay, latency and route. It
fails on any failed or unrun operation, and on any operation that starts
more than five seconds late. It requires one retained native backend in the
native arm and no backend process below the broker in the shared-engine
arm. The harness checks broker status and the process tree before and
after the mix. At attachment and at each subsequent status check the
embedded engine must report the measured broker's SHA-256. A recovery
run checks both the original and the restarted broker. The comparison
repeats these checks for every pair. During the mix each resource sample
also checks the executables below the broker. The report keeps the lowest and highest
observed gopls counts and the number of valid and missing observations.
An unreadable or changing executable makes the observation unavailable.
On macOS this also applies to a forked child before `PROC_FLAG_EXEC` is
set. The child can still carry the parent's executable name while
launching `go`. Its resource use stays in the process-tree totals.
A process that starts and exits between samples can escape detection.
A broken baseline topology blocks the run. A candidate that breaks its
topology fails the run. The report keeps the ledger in either case.

The broker runs with 24 contexts, enough for ten indexed agent contexts and
ten editor contexts. The run must use the same Go executable, prepared
fixture, workload driver, sampler and ledger code as the freeze. It records
process-tree CPU and samples memory, descriptor and disk peaks separately
for setup and the mix. A sample that spans the boundary is discarded.
On Linux the memory metric is PSS. On macOS the same sampler as the worktree benchmark records
physical footprint, CPU, descriptors and disk counters. Disk counters cover
process lifetimes, including setup, even when sampled during the mix. On
macOS the harness also checks the identities of the broker and its descendants
on both sides of the executable lookup. An unobservable tree cannot pass.
A correct mix with no valid backend observation during the timed window or
missing CPU, memory, descriptor or disk evidence is BLOCKED.
The oracle and both arms run `go telemetry off` in their own temporary
homes and verify that the mode is `off` before checking the SDK version. Setting
`GOTELEMETRY=off` alone lets the pinned gopls start a second process for
telemetry. During the mix the native arm requires exactly one gopls
process even when the broker reports a single backend. Every replay
checks the oracle, launch and service scripts against the freeze,
reconstructs the schedule from the workload and seed, and checks the
full event list before launch.

During setup, the harness caches the query offsets and answer files before
starting the broker. It then attaches one MCP client at a time, keeping
earlier clients connected. Each entry in `attachments` measures client
launch and initialization, tool discovery, definition and references.
`firstCorrectMs` runs from just before launching the client through receipt
of the second reply. The harness verifies both replies against the oracle
after stopping the clock. Only then can it attach the next worktree.
After the last verified pair and before the first editor connects,
`topologyAfterAttach` records indexed contexts, their client leases,
editors, backend processes, sessions and the embedded engine's cumulative
work since broker startup. Each client with an admitted
batch tool holds an index lease. A fallback borrows its lease for one
request. The broker reports current native sessions and cumulative
embedded session opens. The harness reads status once outside the
attach timings and counts gopls descendants independently. When both
replies came from `shared-index`, a native run can still have zero
gopls processes at this point. In that case the timings describe indexed
navigation. Starting an editor can then launch gopls. The native arm must
have one gopls process by the start of the mix and throughout it.
Regenerate the freeze and both arms before comparing the new reports.

The private oracle advertises more tools than the broker admits. The
freeze checks the seven default Go tools against the captured catalog
before and after editor saves. It never calls `go_vulncheck`. Each broker
connection must list the tools admitted by the selected Hybrid profile
in one response with unique names. After the second navigation reply,
the driver checks the Go schemas and the required navigation inputs.
It records a digest of each tool's input and output schemas, a digest
of its annotations and the value of `readOnlyHint` (`null` if absent).
The seven Go tools must match the oracle schemas. The native arm and the
v0.24 embedded engine must also match the oracle annotations. The v0.25
embedded engine must report exactly `readOnlyHint: true` and
`idempotentHint: false` for these tools, including rename proposals. The
edit guard still checks each proposal. The paired report keeps both
catalogs in `hybridCatalogs` and checks every connection against its arm
across all five pairs. The broker's navigation and batch tools must match
across both arms. The embedded module tags must identify the same fork
release for gopls and its matching x/tools version.

The report keeps both routes. Either arm may use the saved-file index.
Only the native arm may report `native-gopls`, and only the embedded arm
may report `goplsd-engine`. An atomic batch must use `shared-index`.
These setup observations describe the worktrees in this run. They do
not establish the cold and warm, clean and diverged step 1 comparison.

For steps 2 through 5, `engineSetupWorkDelta` counts work between the end
of MCP attachment and the last status check before the workload or fault.
That interval includes editor initialization, any background work and,
for an already attached eleventh worktree, its setup. In recovery it
includes the warm definitions. The new broker starts its own counters,
so the report preserves the recovery snapshot without subtracting the
previous broker's counters.

For steps 2 through 4, `engineWorkDelta` counts work during the workload.
Each mix observation also keeps the operation counts, latency percentiles
and routes checked against the full ledger. Missing clients, incomplete
work samples or a reset of cumulative counters within one broker lifetime
block comparison. The counters include syntax checks, analysis runs and
bindings to another session's results. These process-wide counts cannot
identify which packages were rechecked.

Read `SharedCores`, `Retained` and `RetainedBytes` at each endpoint.
They can decrease as the engine releases results. `RetainedBytes` counts
Go source bytes for retained results. Use the process-tree samples for
physical memory.

During the mix the harness reads no checkout file except the one an editor opens,
because client reads count as opens in the Linux snapshot journal (#242).
Latencies cover only the protocol call. Each window records ten request
latencies and the peak number of outstanding requests on its connection.
Missing or invalid timings or a peak other than eight block qualification.
The harness never substitutes the duration of a window for a request
latency. Missing replies fail the run.

### Comparing the steady workload

For one host and one pinned Ptah or x/tools workload, run five pairs with
a separate directory for each arm and round. Reverse the order every
round. Keep the same freeze, broker binary and prepared caches throughout.
Pass all ten reports in execution order. With the native arm first, run
the following command after the fifth pair.

```bash
python3 scripts/scale_steady_mix_report.py --freeze "$frozen" \
  --archive "$archive" --sha256 "$expected" \
  --candidate-revision "$revision" --output "$results/steady-comparison.json" \
  "$results"/{n1,e1,e2,n2,n3,e3,e4,n4,n5,e5}/report.json
```

The report checks the pinned schedule and oracle coverage. It recomputes
request percentiles from the individual replies, preserving every pair's
absolute measurements and ratio. It checks the broker revision, fork
versions, host, start load, build cache digest and execution order. The
raw reports retain every sampled memory value during the mix, with null
for a missed observation. The steady value for this workload is the median
of observed tree PSS on Linux or physical footprint on macOS. Setup and
peak memory stay separate. The report retains the number of valid samples.
A missing arm, an empty series or a zero ratio denominator blocks the
comparison. A failed operation or a missed budget fails it.
If an arm reports a failure, the comparison keeps that failure even
when another arm or a ten-only control is blocked. The `problems` list
identifies each failed or blocked run by position and includes the
digest of each readable report with a known verdict. If a run claims
`PASS` but fails validation, the comparison stops computing ratios and
continues reading verdicts in both series. When another run reports
`FAIL`, the result stays `FAIL`. The rejected run appears in `problems`
with `status: BLOCKED`, `reportedStatus: PASS` and the validation error.
Incomplete pairs produce no performance ratios.

The baseline itself can miss the schedule. On a 12-core host it started
hundreds of Ptah operations late and refused a few after 30 seconds. The
comparison still returns `FAIL`, and each entry in `problems` names the arm
and the reasons. When only baseline runs failed, and only because of late or
refused operations, the report adds a `slowBaseline` section with all
pairs, the budgets and their own verdict. The replies that are left favor
the baseline: a refused request is missing from its percentiles, and its
load is lower than scheduled. A wrong or missing answer in the baseline, a
stopped run, or any failure of the candidate gives no such section. The
admission comparison does the same for its runs and controls. This section
does not change the frozen rules. Whoever accepts the result has to
decide about it explicitly.

Only the step 2 budgets below contribute to this result. The original #44
and #251 workloads, macOS warm batch check, attach, edit and restart
measurements have separate verdicts. The exit codes are 0 for PASS, 1 for
FAIL and 3 for BLOCKED.

### Comparing saved edits

For step 3 add `--edits` to the `freeze` command above. The
[edit manifest](../research/qualification/steady-mix/edits.json) pins
the file hashes, the syntax error, a caller and one diagnostic file per
package. The original corpus supplies both patches. Before collecting
answers, the independent oracle uses `go list -deps ./...` under the
registered profile to verify the complete reverse dependency closure
of the production package. The expected counts include the edited
package and are 2 for the small fixture, 8 for Ptah and 35 for x/tools.
A different closure or an unselected probe file blocks the freeze.

The native arm runs gopls v0.24.0 and the engine is based on v0.25.0. The
newer release reports more, for example an unused struct field in x/tools.
Build that release without changes, using the same Go release as the
measurement, and add it to the freeze command:

```bash
GOBIN="$tools" GOTOOLCHAIN=go1.27.5 go install golang.org/x/tools/gopls@v0.25.0
# Add to the freeze command: --edits --engine-gopls "$tools/gopls"
```

The freeze checks the module version, its checksum, the absence of
replacements and the Go release in the executable. The engine arm must
then match the answers of this executable, and the native arm those of its
own release. The report lists every probe that the two releases answer
differently. Without `--engine-gopls`, both arms are compared with the
native answers.

Keep all ten agents and editors connected. Open the unmodified file in
the first editor and verify the original answers. Save each change in
turn. Derive both patches from the pristine bytes and replace the body
variant directly with the API variant. Append the syntax error to the
API variant and repair it by restoring that exact variant.

- Pull diagnostics on the edited file first. For the API change, syntax
  error and repair, also pull diagnostics in every reverse dependent.
- The body change must alter the selection range at a fixed cursor and
  preserve the caller's hover. Changing the API must change that hover.
  A syntax error must produce a parser diagnostic. The repair must
  reproduce every answer from the API state.
- After each step, check that the caller in every other editor still
  reports the original signature. These checks run outside the step's
  latency interval. The scenario CPU measurement includes them.

Time from sending `didChange` through the first diagnostic response and
through the last requested response, including the disk write and
`didSave`. A wrong response fails the run. No retries enter
the distribution. Keep the two clocks separate. The 110% gates cover
first diagnostics on each save and all required replies after the body
change, API change and repair. The five-pair report checks every input
hash, ordered probe, answer, sibling control and elapsed time against
the frozen plan. These checks establish what editors observe. Measuring
how many packages the engine actually rechecked requires separate
evidence from its counters.

```bash
python3 scripts/scale_steady_mix.py edits --arm native --freeze "$frozen" \
  --workload "$workload" --prepared "$prepared" --broker "$goplsd" \
  --backend "$gopls" --backend-manifest "$gopls_manifest" --go "$go" \
  --output "$results/n1"
python3 scripts/scale_steady_mix.py edits --arm shared-engine --freeze "$frozen" \
  --workload "$workload" --prepared "$prepared" --broker "$goplsd" \
  --go "$go" --output "$results/e1"
```

Alternate the order for the next four pairs. Use a fresh output directory
for every arm. Compare the ten reports in execution order.

```bash
python3 scripts/scale_steady_mix_report.py --edits --freeze "$frozen" \
  --archive "$archive" --sha256 "$expected" \
  --candidate-revision "$revision" --output "$results/edits.json" \
  "$results"/{n1,e1,e2,n2,n3,e3,e4,n4,n5,e5}/report.json
```

### Comparing admission under load

For step 4, add `--boundary` to the ten-worktree, ten-minute freeze
command. This includes the saved edit probes and captures private gopls
definitions and references twice at the same caller in three checkouts.
The source is pristine in one checkout and carries the body or exported
API patch in the other two. The freeze must finish before timing.

Each arm starts a fresh service and creates the same eleven linked
worktrees. Ten agents and ten editors replay the full step 2 schedule.
At the five-minute mark, the driver runs one of the following actions.

| Scenario | Worktree 11 before timing | Action at the midpoint |
| --- | --- | --- |
| `ten-only` | Clean, disconnected | Keep it disconnected |
| `identical` | Clean, disconnected | Connect an agent and editor |
| `body` or `api` | Patched, disconnected | Connect an agent and editor |
| `attached-body` or `attached-api` | Clean, both clients connected and verified | Apply and save the patch |

Time the foreground from launch or `didChange` through receipt of the
last navigation reply. Check the editor probes for the selected state,
then require fresh MCP definitions and references at the caller. For a
new connection also report the first correct MCP pair before the editor
connects. Both latency limits are 110% of the corresponding native time.
Keep the clients connected through the end of the schedule. Verify
client counts at both ends, every background reply and the engine work
counters. The counters cover all worktrees during this interval.

Run a separate comparison for each of the five scenarios with foreground
work. Each round runs two `ten-only` controls followed by two foreground
runs in the same arm order. Reverse the order in rounds 2 and 4. For
example, run the first round of `body` as follows.

```bash
inputs=(--workload "$workload" --prepared "$prepared" --go "$go"
        --freeze "$frozen" --broker "$goplsd")
for scenario in ten-only body; do
  mkdir -p "$results/$scenario"
  python3 scripts/scale_steady_mix.py boundary "${inputs[@]}" --scenario "$scenario" \
    --arm native --backend "$gopls" --backend-manifest "$gopls_manifest" \
    --output "$results/$scenario/n1"
  python3 scripts/scale_steady_mix.py boundary "${inputs[@]}" --scenario "$scenario" \
    --arm shared-engine --output "$results/$scenario/e1"
done
```

After five rounds, supply each set of reports in execution order.

```bash
python3 scripts/scale_steady_mix_report.py --freeze "$frozen" --boundary body \
  --archive "$archive" --sha256 "$expected" \
  --candidate-revision "$revision" --output "$results/body.json" \
  --controls "$results"/ten-only/{n1,e1,e2,n2,n3,e3,e4,n4,n5,e5}/report.json \
  "$results"/body/{n1,e1,e2,n2,n3,e3,e4,n4,n5,e5}/report.json
```

The driver reads the process-tree CPU immediately before the action and
60 seconds after the midpoint. The control reads it at the same moments.
Subtract each arm's own control from its foreground run in the same
round. The CPU of the whole ten minutes stays in the report, but it
varies between runs by more than one worktree adds. Work of the eleventh
worktree after this minute does not count. An action that takes longer
than the minute, a reading more than one second late, a nonpositive
native difference or a negative engine difference blocks the CPU
comparison. Keep all five pairs. The median of their ratios must be at
most 50% for identical and body cases and 100% for API cases, including
patches saved after connection. Step 2 retains its own steady memory and
latency comparison.

### Comparing recovery

Run step 5 as two separate cells, `restart` and `engine-kill`. Use the
ten-worktree freeze above. Use five alternating pairs per cell on each
reference host. Each arm starts from a fresh broker with its own registry,
prepared Go caches and private home. The driver registers one project,
verifies MCP attachment, then checks the first navigation probe through
`textDocument/definition` in a live editor on every worktree. This forces
engine work even when the index handled every MCP call. All warm editors
close before the interruption.

- In `restart`, request a clean shutdown, require a successful exit and
  restart the broker with the original runtime and configuration.
- In `engine-kill`, interrupt the process running the semantic engine once.
  The native arm keeps its broker and replaces its private gopls child.
  The harness checks the direct parent, executable and process start time
  before signaling it. Linux also requires a PID file descriptor.
  The embedded engine runs inside the broker, so this arm restarts the
  broker after SIGKILL. A stale socket must be replaced before reconnecting.

The driver never re-registers the project. It checks that the original
registration survived and uses the same home and caches throughout the
arm. SQLite remains off, as in the freeze. The artifact-store fault and
restore tests for #254 are separate.

Measure elapsed time from the shutdown request or signal through the
first correct LSP definition on each worktree. Reconnect in the original
order, retain the earlier editors and include their startup time in the
later worktrees' elapsed times. Compare every returned span against the
frozen oracle. Any refused or incorrect response fails the run. The report
checks session counts and applies the 110% budget to each position using
the median of five paired ratios. It also reports the new product tree's
CPU through the final reply, or the CPU delta of the surviving native
broker and its tree. The latency includes stopping the old process.
The new tree's CPU excludes that old process's shutdown work.

For example, start the first pair for a service restart as follows.
Give every arm a new directory and reverse the order for rounds 2 and 4.

```bash
inputs=(--workload "$workload" --prepared "$prepared" --go "$go"
        --freeze "$frozen" --broker "$goplsd" --fault restart)
python3 scripts/scale_steady_mix.py recover "${inputs[@]}" --arm native \
  --backend "$gopls" --backend-manifest "$gopls_manifest" --output "$results/n1"
python3 scripts/scale_steady_mix.py recover "${inputs[@]}" --arm shared-engine --output "$results/e1"
```

After the fifth pair, compare the reports in execution order. For the
other cell use `engine-kill` for both `--fault` and `--recover`.

```bash
python3 scripts/scale_steady_mix_report.py --recover restart --freeze "$frozen" \
  --archive "$archive" --sha256 "$expected" \
  --candidate-revision "$revision" --output "$results/restart.json" \
  "$results"/{n1,e1,e2,n2,n3,e3,e4,n4,n5,e5}/report.json
```

## Budgets

All ratios compare the candidate with the baseline under the same schedule,
cell and cache state, as the median of five alternating paired runs.

| Dimension | Budget |
| --- | --- |
| Original #44 workload, total steady physical memory, ten worktrees | <=70% of baseline |
| Full-function memory: steady physical memory during step 2 | <=70% of baseline |
| First correct result, clean and diverged, warm and cold caches | <=110% of baseline |
| 10→11 incremental CPU, identical and body patch | <=50% of baseline |
| 10→11 incremental CPU, API patch | <=100% of baseline |
| Definition plus references batch, p50 and p95 | <=110% of the two equivalent baseline calls |
| Single definition or references, p95, one and eight in flight | <=300 ms and <=110% of baseline |
| Completion and hover in editors, p95 | <=300 ms and <=110% of baseline |
| Diagnostics after an edit, p95 | <=110% of baseline |
| First correct result after body patch, API patch and repair | <=110% of baseline |
| First correct result after a service restart or engine kill | <=110% of baseline |
| Correctness | No failed operation as defined above |

The #251 gates keep their frozen definitions and remain the release
gates; the rows that extend them apply to the full workflows of #341. The
macOS warm batch p50 gate remains tied to #228 and is reported on its own.

## Measurement

Use the idle recorded Linux and macOS reference hosts of #251, five
alternating paired runs per cell, the specified cache controls and the
ten-worktree background control. Count the whole process tree: the broker,
launchers, backend or engine, go command and compiler subprocesses and
persistence. Report physical footprint, shared and retained memory, CPU,
disk activity, file descriptors and client-observed request latency,
including queueing and freshness proofs. Bind each result to the candidate
SHA, fork tag, baseline backend, SDK and compiler, profile, corpus
revision, host and load, and cache state, and report PASS, FAIL or BLOCKED
per cell under the #240 evidence contract.

The navigation and 10-to-11 drivers collect disk activity on the existing
background sampling schedule, outside the request and CPU measurement code.
On Linux, `sampledResources` reports peak PSS, descriptor count and the
highest sampled tree sums of [procfs I/O counters](https://man7.org/linux/man-pages/man5/proc_pid_io.5.html).
The counters include waited-for children, so adding successive samples would
count the same work more than once. A missing counter or an unstable process
identity discards the disk sample. Check `validDiskSamples` separately from
`validProductSamples`.

On macOS, `descriptorGuard` records the sum of the last observed
`RUSAGE_INFO_V2` disk counters for each distinct process in a stable sample.
The sampler distinguishes processes by PID and start time and publishes only
aggregates. Both platforms can miss activity between samples, particularly
from short-lived tools. Missing disk measurements remain null. These
per-cell observations have no effect on CPU and latency verdicts.
