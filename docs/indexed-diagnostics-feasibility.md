# Saved-file diagnostics feasibility

**NO-GO for production integration.** The prototype matched native ranges
for its three selected error classes. On three linked worktrees it returned
diagnostics without native sessions, but an ordinary indexed definition
timed out after the first clean save in both execution orders. The native
control completed both workloads.

## Experiment design

The production baseline is `906435a`, using the qualified private gopls
backend and Go 1.27.4. Use the fixed `golang/tools` revision in the
[open-corpus manifest](../research/qualification/open-corpus.json). The
[previous hybrid comparison](unified-mcp-measurements.md) establishes the
cost of borrowing one native keeper for navigation and symbol search. This
experiment measures native diagnostic calls after saves across three linked
worktrees. Each agent uses one `mcp --hybrid` connection and there is no editor.

Run two pairs in opposite order on macOS ARM64. Both arms attach to the same
clean fixture, apply the same saved edits, and check indexed navigation after
each return to valid code. The diagnostics arm also calls native
`go_diagnostics` after each save. The workload covers parser errors, type
errors, a missing import, and recovery to a clean file. Give each worktree
distinct error identifiers and verify that no result contains identifiers
from another tree. Both arms prewarm the Go build and module caches and
give each broker a fresh native disk cache. Keep up to three worktrees and
512 descriptors per process for the experiment.

Measure checkout-level correctness, save-to-answer time, native context and
session counts, and product-tree CPU and physical footprint. Separate the
first call that activates native gopls from subsequent calls. Retain the
backend's own CPU and footprint alongside tree totals. Give both arms the
same 15-second initial phase, six seconds per save, and five seconds of idle
sampling. Record any phase that takes longer than its scheduled duration.
Keep raw samples and failures.

`go_diagnostics` requests diagnostics for all workspace packages before
augmenting the results for the selected files. The selected-file alternative
is `go_file_diagnostics`, enabled through the profile's `mcpTools` settings.
Measure the file-scoped route separately with the same save schedule before
attributing workspace diagnostics costs to file-local type checking.
[Workspace tool](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/workspace_diagnostics.go),
[file tool](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/file_diagnostics.go)

A single hybrid connection with `mcpTools` enabled entered the native
navigation path. The indexed profile validator treats `mcpTools` as an
unsupported setting. The navigation oracle stopped that trial before edit
timing. The file-scoped comparison uses a default hybrid connection for
navigation and a separate native connection whose profile enables the file
tool. CPU and footprint include both connections and native descendants.
[Indexed profile validator](../internal/service/indexed.go),
[refused trial](../research/qualification/results/indexed-diagnostics-hybrid-file-refusal-darwin-arm64.json)

The initial resource comparison determines whether to prototype. Proceed
only if file-scoped native diagnostics account for at least 20% of combined
CPU or short-idle physical footprint in both pairs, and the saved-file cases
identify a useful parser/type-check subset. Allow four timed cells for each
native tool and four for a subsequent isolated candidate comparison. Report
a failed or inconclusive prerequisite explicitly.

A positive recommendation requires matching the qualified backend for the
declared subset, including file positions, error-to-clean transitions, and
worktree isolation. It also requires at least 20% less product-tree CPU or
short-idle footprint in both paired comparisons, with at most 10% growth in
the other resource and no higher median save-to-answer latency. An
experiment may refuse cases outside the subset only when the normal native
path remains available. The comparison covers saved files and requires
continued access to native analyzers, quick fixes, rename proposals, and
diagnostics for unsaved editor buffers. The deliverable is a feasibility
recommendation with supporting measurements.

## Workspace diagnostics observations

The two `go_diagnostics` pairs ran on macOS ARM64 with 11 logical CPUs, 36 GiB
of RAM, and a 512-FD process limit. The service binary used the tracked sources
at `906435a`. Untracked study files made its VCS build stamp dirty. The private
backend was `v0.24.0-goplsd.4`. All four cells verified 18 edits and nine
indexed navigation answers after recovery. The diagnostics arm also verified
each of the 18 diagnostic responses, including the missing import, clean
recovery, and distinct markers in each linked worktree.
[Workspace raw observations](../research/qualification/results/indexed-diagnostics-workspace-darwin-arm64.json)

| Pair | Workload | Whole-tree CPU through edits, s | Backend self CPU, s | Median short-idle footprint, MiB | Backend portion, MiB | Native sessions |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 1 | Navigation | 95.58 | 0 | 171.7 | 0 | 0 |
| 1 | Navigation and diagnostics | 119.77 | 73.50 | 1,349.6 | 1,152.3 | 3 |
| 2 | Navigation and diagnostics | 114.23 | 71.71 | 1,555.5 | 1,363.2 | 3 |
| 2 | Navigation | 21.33 | 0 | 161.8 | 0 | 0 |

CPU starts after indexed attachment and includes native activation. The idle
footprint is the median of five one-second samples. In the diagnostics cells,
18 save-to-answer times per cell had medians of 978 ms and 1,618 ms and ranged
from 603 to 3,093 ms across the two cells. The first call per agent ranged
from 3.81 to 8.66 s. Each cell ended with its three indexed sessions. The
diagnostics cells retained three native sessions with zero persistent native
client leases.

Another local benchmark overlapped this series. The first navigation-only
cell overran one scheduled save phase by 23.6 s, and its CPU differed from
the second navigation-only cell by 74.3 CPU-s. The direct native footprint
and CPU attribution show substantial native residency and work in this
scenario. Treat comparative latency and the total CPU difference as
observations under host contention.

## File-scoped native control

Both split-connection pairs verified the same saved edits, indexed
navigation after recovery, and diagnostic isolation. The file tool returned
one error for each of the syntax, type, and missing-import edits and none
after the corresponding clean save. The raw observations record its exact
UTF-16 ranges. The diagnostic arms kept three native client leases during
idle. The experiment included their additional launchers in the process tree.
[File-scoped raw observations](../research/qualification/results/indexed-diagnostics-file-darwin-arm64.json)

| Pair | Workload | Whole-tree CPU through edits, s | Backend self CPU, s | Median short-idle footprint, MiB | Backend portion, MiB | Native sessions |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 1 | Navigation | 90.58 | 0 | 165.3 | 0 | 0 |
| 1 | Navigation and file diagnostics | 98.60 | 50.20 | 1,314.4 | 1,087.3 | 3 |
| 2 | Navigation and file diagnostics | 98.71 | 48.57 | 1,188.5 | 974.5 | 3 |
| 2 | Navigation | 23.17 | 0 | 161.5 | 0 | 0 |

The first file diagnostic including its native connection took 4.25–5.16 s
across six launches. The 18 post-save calls per diagnostics cell had medians
of 951 and 922 ms, with a combined range of 525–1,590 ms. One navigation-only
save phase overran its schedule by 13.5 s. The two navigation-only CPU totals
again varied considerably.

Adding file-scoped diagnostics increased median short-idle footprint by
1,149 and 1,027 MiB. The native backend itself accounted for 83% and 82% of
the corresponding whole-tree footprint. Both pairs therefore pass the 20%
resource prerequisite for prototyping on footprint. Native self CPU was
about 49–50 CPU-s in both cells. The spread in navigation-only CPU leaves
the net CPU contribution less certain. These figures characterize the
measured sessions and short idle window.

## Candidate boundary

Start with parser and type-check errors for saved files in a package whose
membership and dependency inputs can be established. Resolve immutable
imports from the selected profile's previously verified package graph. Pin
that graph during analysis and check the requested source with the existing
freshness contract. Compare parse and type positions with native file
diagnostics across the three linked worktrees and after recovery. Keep
incomplete imports as an explicit outcome until the candidate can identify
and position those errors against the same dependency selection. Use native
fallback for unproved graphs, uncovered diagnostics, and requested fixes,
and count those sessions in the candidate's resource measurements.

The current index's package load requires a complete export graph, so
invalid code must be diagnosed independently of a successful new index
publication. The baseline establishes the case for testing reuse. A product
recommendation requires the separate paired candidate comparison and its
correctness checks.

The [experimental broker patch](../research/goplsd-patches/experimental-file-diagnostics.patch)
implements this probe on `906435a`. It checks syntax errors and undefined
identifiers in a single selected file. For a standalone blank import added
on its own line, it confirms that removing the line restores the verified
header and leaves a type-correct file. The pinned Go SDK must confirm that
the module graph cannot supply the added path. Other import changes, package
membership changes, and uncovered type errors return an explicit refusal. The file query
borrows dependency exports from the last valid graph and verifies the live
checkout before checking the file and before handing off its result. Delivery
cannot begin during a refresh.

The matched candidate comparison adds the same `go/token` import to both arms.
The experimental arm must borrow that export even after a syntax error is
fixed. The driver checks native and candidate ranges only when both cells
complete. Neither timed pair reached that check. The partial records match
native ranges for six syntax errors and four recoveries. The live
native differential covers all three supported error classes. The timed
observations used the [original experimental patch](https://github.com/go-extras/goplsd/blob/2e317d3d03a22f6413fcd5a16b91fa411a2a1bb8/research/goplsd-patches/experimental-file-diagnostics.patch).
Review changes to the retained patch were checked separately.

On macOS ARM64, both the engine race test and the live native differential
passed. The wire test verifies that the normal file diagnostic tool still
works when an import replacement is outside the experiment's coverage.
It also compares the ranges of the three supported error cases and checks
recovery to clean source. The driver records the host load before and after
each timed cell. Its short temporary runtime directory leaves room for the
native backend's Unix socket path.

## Paired candidate comparison

The one-agent pilot matched all six native diagnostic results and kept zero
native sessions active in the candidate arm. An initial range comparison
treated native tuples and candidate lists as unequal. The serialized
observations matched exactly, and the timed driver normalizes the
representations before comparing them.

| Order | Workload | Recorded save diagnoses | Median save diagnosis, ms | Whole-tree CPU through all edits, s | Median short-idle footprint, MiB | Outcome |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| Native first | Native file diagnostics | 18 | 3,872 | 105.63 | 2,237.6 | Verified |
| Native first | Shared-index prototype | 4 | 1,161 | — | — | Navigation timeout |
| Prototype first | Shared-index prototype | 6 | 690 | — | — | Navigation timeout |
| Prototype first | Native file diagnostics | 18 | 2,060 | 95.89 | 2,093.9 | Verified |

Both experimental cells failed at navigation after the first clean save and
ended before idle sampling. The reverse-order cell recorded all three clean
diagnostic answers in 651–1,561 ms. The matching definition calls took
4.36 s, 19.91 s, and 30.03 s, with the last call timing out. It reported zero
native sessions at failure. The candidate medians summarize partial cells.
The native controls each retained three native sessions through idle.
[Forward pair](../research/qualification/results/indexed-diagnostics-candidate-forward-darwin-arm64.json),
[reverse pair](../research/qualification/results/indexed-diagnostics-candidate-reverse-darwin-arm64.json)

The host was busy in both orders. The one-minute load averages at cell
boundaries ranged from 74 to 132 on the 11-logical-CPU host. In the reverse
pair, the native control completed with higher load readings than the
experimental cell. The next navigation request follows the diagnostic
response, so an earlier response changes when the request arrives at the
broker. The experiment identifies a repeatable failure in the mixed
workload. It leaves the cost of the navigation queue, checkout proof,
metadata load, and publication to a separate attribution run.

The acceptance gate requires two successful paired cells per route. The
timed experiment exhausted its four-cell budget with two failed candidate
cells. The early diagnostic answers justify a narrow feasibility conclusion
about checking syntax, undefined identifiers, and missing imports against
an attached graph. Full-workload savings and cold attachment to an already
invalid workspace remain unverified. Keep native diagnostics and guarded
edits on the normal route. Before revisiting integration, attribute the
first clean recovery across the three worktrees and require every diagnostic
and exact navigation result to meet the existing request deadline in both
orders.

## Reproduce the native controls

Prepare the pinned public checkout and the qualified backend from the
[open-corpus manifest](../research/qualification/open-corpus.json) and
[private backend guide](backend-patch.md). Build the broker from `906435a`.
Prewarm the Go build and module caches for the selected target before opening
the measured sessions. The executable hashes in the raw files identify the
measured build. The native file route includes initialization of its separate
connection in the first-answer sample.

```sh
ulimit -Sn 512
GOWORK=off GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOMAXPROCS=2 \
  "$go" -C "$corpus" list -deps -export -test ./... > "$prewarm_log"
python3 scripts/scale_saved_diagnostics.py --source "$corpus" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --tool go_diagnostics --output "$workspace_raw"
python3 scripts/scale_saved_diagnostics.py --source "$corpus" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --tool go_file_diagnostics --output "$file_raw"
```

Apply the experimental patch in a separate checkout at `906435a`. To replay
the recorded timed comparison, use the original patch linked above. Build that
broker with the same Go SDK and compile flags as the control. Run its unit
check and its qualified native differential before the timed comparison.

```sh
git -C "$candidate_source" apply "$experiment_patch"
"$go" -C "$candidate_source" test -race ./internal/manager ./internal/semanticindex \
  -run '^(TestExperimentalDiagnosticsFromLastValidGraph|TestDeliveryPinBlocksRefreshAndIgnoresHandlerReturnCancellation)$'
GOPLSD_TEST_PRIVATE_GOPLS="$backend" \
  "$go" -C "$candidate_source" test ./internal/service \
  -run '^TestNativeExperimentalFileDiagnostics$'
"$go" -C "$candidate_source" build -trimpath -o "$candidate_broker" ./cmd/goplsd
python3 scripts/scale_saved_diagnostics.py --source "$corpus" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --tool go_file_diagnostics --candidate-broker "$candidate_broker" --output "$candidate_raw"
```

Use `--repetitions 1 --reverse-first` to reproduce the standalone
reverse-order pair. The driver preserves request-level failures and attempts
the other arm after an ordinary measurement failure.
