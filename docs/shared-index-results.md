# Shared semantic index results

**Status** — GO for the qualified saved-file agent slice in
[#49](https://github.com/go-extras/goplsd/issues/49). The original prototype
qualification, representation study, and integrated production qualification
are complete. In the final ten-agent linked-worktree workload, the batched
production path beat both independent gopls processes and retained sessions in
one shared gopls daemon on attach time, attach CPU, warm p95, warm CPU, and
physical footprint. Warm p50 remained 3.8% above independent gopls and 10.0%
above shared gopls in the fully interleaved series. See the
[integrated results](agent-worktree-results.md).

The candidate builds immutable Go package artifacts. A worktree binds to a
common package map and stores its own replacements and removals. The Go
frontend discovers the package graph and validates input bytes before the
candidate looks up an artifact. A reused package skips parsing and type
checking.

## Decision for the indexed slice

**GO for production integration of saved-file definitions and exact references
within the qualified scope.** The frozen profile is Linux amd64 with cgo
disabled and saved module sources. Use immutable package artifacts in a
common base with per-worktree replacements and removals. Choose dense numeric tables with
encoded postings because they used less resident memory in both layout cells
and returned the same results. The five-repetition resource and latency gates
were measured with the plain prototype. The layout comparison supports the
representation choice on resident memory, with latency still inconclusive.

Use the pinned Go frontend to resolve the selected package graph. The artifact
builder uses Go parsing and type checking, and rehydrates dependency export data
in a coherent type identity map. Preserve checkout-local location rebinding and
tie each answer to the validated build profile and published generation.
The qualifying executable is built from
[`acb3297e28a0`](https://github.com/go-extras/goplsd/tree/acb3297e28a0ef49ab95c0cb96d7a14192264516/research/shared-index)
using the [frozen commands and inputs](shared-index-experiment.md#reproduce-the-experiment).

Keep the native routes for editor LSP, diagnostics, unsaved overlays,
refactoring, and operations or configurations outside the qualified slice.
The production measurement accounts for every indexed process and descendant,
uses the real agent IPC entry point, validates coherent snapshots, and retains
explicit descriptor and memory guards. Its freshness contract follows the
owner policy documented in the [runtime guide](runtime.md#indexed-saved-file-queries).

## Synthetic qualification

The Linux run used the exact Go SDK and private gopls digests in the
[frozen manifest](../research/shared-index/experiment.json). The harness kept
ten actual Git worktrees active, ran saved-file definitions and references,
then attached the eleventh and verified every required answer against an
independent gopls process.

| Eleventh worktree | Sharing | Parse actions on attach | Type-check actions on attach | Unique artifacts after attach | Delta entries across live snapshots |
| --- | --- | ---: | ---: | ---: | ---: |
| Identical | On | 0 | 0 | 5 | 0 |
| Local function body edit | On | 2 | 2 | 7 | 2 |
| Exported API edit | On | 2 | 2 | 7 | 2 |
| Each case | Off | 5 | 5 | 55 | 55 |

The identical attach still ran one metadata job, read 568 bytes of inputs,
and hashed 4,312 bytes including keys. A local edit invalidated the package
and its consumer. The prototype uses package dependency keys conservatively.

All six correctness controls passed. Closing the edited worktree returned
the unique payload count to five while the sibling remained pinned. Closing
the last checkout reduced the count to zero. The re-opened checkout
received a new generation and its saved edit remained visible.

| Representation | Temporary encoded file | Same reference results |
| --- | ---: | --- |
| Plain table | 4,712 B | Yes |
| Dense numeric tables | 2,711 B | Yes |
| Dense tables with encoded postings | 2,686 B | Yes |

The layout table is from the identical case and uses the same JSON-lines
writer for every representation. The file includes type export bytes. The
small qualification uses one repetition without the large-suite pacing.
Natural memory, wall time, and CPU are retained as raw observations. The
Ptah suite determines the performance gates and layout choice.

## First corrected Ptah repetition

The first of five matched repetitions completed all twelve cells across the
three primary modes. The oracle verified 1,338 definition/reference pairs,
including the ten-worktree controls. A separate run verified 112 more pairs
with one direct gopls server per worktree. Each steady window had five
samples. The direct arm had ten server roots and twenty total processes
before the eleventh attach, and eleven roots and twenty-two processes
afterward. Shared gopls had one server root and two total processes. The
native product trees include the [Go telemetry child](https://go.googlesource.com/telemetry/+/refs/heads/master/start.go).
The PSS and CPU measurements charge those descendants.

![Physical memory, incremental CPU, and first verified answer across four modes in one trial.](scale-figures/shared-index-identical-corrected.svg)

| Mode | First checkout and answer | PSS with ten | CPU to add an identical checkout | First verified answer on the added checkout |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls processes | 5.32 s | 22.80 GiB | 28.72 s | 4.03 s |
| Shared gopls | 5.78 s | 10.89 GiB | 30.65 s | 3.96 s |
| Prototype, reuse off | 14.01 s | 4.42 GiB | 15.66 s | 13.30 s |
| Prototype, reuse on | 13.75 s | 0.64 GiB | 2.17 s | 1.45 s |

The off/on pair uses the same binary, Go frontend, and saved-file query
scope. Reuse cut its ten-checkout PSS by 85.6% and incremental CPU by 86.1%.
The identical attach skipped 9,222 parses and 2,044 type checks. The selected
function-body and exported-API edits each checked eight packages with reuse
and 2,044 with reuse off. Both native modes run normal gopls diagnostics.

The prototype's first cold checkout took longer than both native modes.
For the identical attach with reuse, `go list` took 1.21 seconds and the prototype
read 125 MB of verified inputs. Metadata, reads, and key construction remain
part of the reported admission cost. The independent-process mode reached
25.06 GiB PSS with eleven active checkouts and had zero OOM kills.

The schedule targets an 11-second interval between the first ten checkout
starts. Serial initialization delayed actual starts by up to
1.64 seconds in direct gopls, 2.03 seconds in shared gopls, 9.98 seconds with
reuse, and 28.90 seconds with reuse off. Steady PSS is sampled after all ten
checkouts are admitted and the warm query workload has finished. The added
checkout runs the same two probe pairs while the ten live checkouts each
run one background pair.

The primary binaries and harness for this repetition are reproducible from
`acb3297e28a0ef49ab95c0cb96d7a14192264516` using the [pinned protocol](shared-index-experiment.md#reproduce-the-experiment).
The report uses the first definition/reference pair's return time and
rejects CPU samples that overlap a process reap. The absolute comparison
above describes one repetition. The decision gates require all five.

[Raw primary observations](../research/shared-index/evidence/ptah/observations.json.gz) ·
[raw independent-process observations](../research/shared-index/evidence/ptah/independent.json.gz) ·
[normalized oracle spans](../research/shared-index/evidence/ptah-pilot/oracle.json.gz) ·
[exact query coordinates](../research/shared-index/evidence/query-coordinates.json)

## Results across all five repetitions

All 60 cells completed in the frozen arm order without OOM or retries.
The report replayed 6,690 definition/reference pairs against the pinned
oracle. The structural estimate of per-checkout metadata peaked at 1,896
bytes, below the fixed 1 MiB allowance before counting the per-package
allowance. All 14 numerical gates passed.

![Median paired ratios and acceptance limits for steady PSS, CPU, and latency across three worktree scenarios.](scale-figures/shared-index-gates.svg)

This table uses five matched pairs in each row. The acceptance limits apply
to the median of the per-run ratios. Absolute medians are shown separately.

| Input | Metric | Shared gopls median | Prototype median | Median paired ratio [range] | Limit | Result |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| Identical | Ten-worktree PSS | 10.75 GiB | 0.63 GiB | 0.059 [0.058–0.061] | ≤0.70 | Pass |
| Identical | 10→11 CPU | 30.65 s | 2.17 s | 0.071 [0.063–0.075] | ≤0.50 | Pass |
| Identical | First correct pair | 3.96 s | 1.45 s | 0.366 [0.350–0.382] | ≤1.10 | Pass |
| Identical | Warm p50 | 64.04 ms | 0.69 ms | 0.011 [0.010–0.011] | ≤1.10 | Pass |
| Identical | Warm p95 | 103.68 ms | 1.18 ms | 0.011 [0.009–0.015] | ≤1.10 | Pass |
| Function body | Ten-worktree PSS | 10.46 GiB | 0.61 GiB | 0.059 [0.058–0.061] | ≤0.70 | Pass |
| Function body | 10→11 CPU | 30.89 s | 2.09 s | 0.068 [0.064–0.071] | ≤0.50 | Pass |
| Function body | First correct pair | 4.02 s | 1.45 s | 0.361 [0.357–0.372] | ≤1.10 | Pass |
| Function body | Warm p50 | 64.47 ms | 0.65 ms | 0.010 [0.010–0.013] | ≤1.10 | Pass |
| Function body | Warm p95 | 95.18 ms | 1.25 ms | 0.011 [0.007–0.018] | ≤1.10 | Pass |
| Exported API | Ten-worktree PSS | 10.50 GiB | 0.62 GiB | 0.059 [0.058–0.062] | ≤0.70 | Pass |
| Exported API | First correct pair | 3.89 s | 1.45 s | 0.372 [0.348–0.385] | ≤1.10 | Pass |
| Exported API | Warm p50 | 63.61 ms | 0.66 ms | 0.010 [0.010–0.011] | ≤1.10 | Pass |
| Exported API | Warm p95 | 120.56 ms | 1.22 ms | 0.011 [0.006–0.017] | ≤1.10 | Pass |

The incremental CPU threshold applies to the identical and function-body
scenarios. The
ten-only control ran one query pair per checkout. It used 0.78–2.55 CPU
seconds in shared gopls, 0.01–0.02 with prototype reuse off, and 0.01 with
reuse on. The 10→11 CPU measurement includes the corresponding background
work and remains a separate observation.

For identical inputs, the median cold first checkout and verified answer
took 5.41 seconds with shared gopls and 13.83 seconds with prototype reuse.
After eleven checkouts were live, median steady PSS was 10.50 GiB for
shared gopls and 0.62 GiB with reuse. These are whole-process-tree samples.

The prototype recovered its cold startup penalty by the fifth checkout in
four repetitions and by the sixth checkout in the fourth,
based on cumulative checkout service time. Across ten
checkouts that total was 26.84–27.31 seconds with reuse and 38.59–41.76
seconds in shared gopls. Including scheduled pauses, the tenth checkout's
first verified answer was ready at 100.46–100.51 seconds with reuse and
102.42–102.77 seconds in shared gopls. These timings apply to the experiment's
saved-file operations and the frozen admission schedule.

### Reuse on and off in the same binary

The two prototype modes use the same frontend, layout, admission schedule,
and saved-file query scope. The PSS samples include the ten live worktrees
before the eleventh attaches. The CPU window includes the same concurrent
queries against the ten live worktrees in both modes. Absolute values are
medians, and reductions use the median of the five paired ratios.

| Input | Pairs | Ten-worktree PSS off → on (GiB) | 10→11 CPU off → on (s) | First pair off → on (s) | Median paired PSS reduction | Median paired CPU reduction |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Identical | 5 | 4.40 → 0.63 | 16.88 → 2.17 | 13.37 → 1.45 | 85.7% | 87.0% |
| Function body | 5 | 4.44 → 0.61 | 16.54 → 2.09 | 13.31 → 1.45 | 86.0% | 86.9% |
| Exported API | 5 | 4.52 → 0.62 | 15.55 → 2.17 | 13.21 → 1.45 | 86.3% | 86.5% |

All five identical attaches with reuse skipped 9,222 parses and 2,044
type checks each. Across eleven identical snapshots, 2,045 unique package
payloads served 22,495 bindings. Both selected edits parsed ten files,
checked eight packages, and left 2,053 unique payloads with reuse. These
figures describe the frozen saved-file operations.

### Where the prototype spends admission time

The table uses all five repetitions with reuse enabled. Each
non-control cell starts with an identical first checkout. The subsequent
attach contains the identical, body-edit, or API-edit inputs for that cell.

| Stage (wall time, ms) | First checkout, 15 samples | Identical attach, 5 samples | Edited attach, 10 samples |
| --- | ---: | ---: | ---: |
| `go list` subprocess | 1,368–1,530 | 1,190–1,254 | 1,182–1,242 |
| Input validation and key construction | 283–304 | 229–237 | 223–237 |
| File reads within input validation | 182–200 | 147.5–152.7 | 142–152 |
| SHA-256 and digest encoding within input validation | 57–58 | 56–57 | 55–59 |
| Source parsing | 1,387–1,551 | 0 | 0.4–0.7 |
| Type checking | 3,646–3,933 | 0 | 6.9–9.3 |
| Definition and reference table construction | 5,615–5,991 | 0 | 1.2–1.3 |
| Export serialization | 1,183–1,396 | 0 | 2.0–2.3 |

Type checking includes 6.0–8.1 ms of cached export rehydration in the edited
attaches. The counters come from `initial[0].work.stageNanos` and
`boundary.added.work.stageNanos` in the raw observations. The largest timed
cold-build stage is table construction at 40–42% of admission wall time.
For an identical attach, the `go list` subprocess accounts for 83–84% of that
admission. The two paths have different measured bottlenecks.

## Compact layout comparison

The layout study used the same candidate executable and added an oracle
probe returning 527 references. All six cells completed without OOM or
retries, and 738 definition/reference pairs matched the oracle. The
original probes and their source scope also matched the primary series.
There was one cell per layout and scenario, with five steady PSS
samples and 20 warm RPCs to the frequent-reference declaration per cell.
The steady window held ten identical checkouts before adding the eleventh.

![Physical memory, serialized size, encoding CPU, and warm reference latency for the three layouts.](scale-figures/shared-index-layouts.svg)

| Input | Format | Steady PSS (MiB) | Sampled peak PSS (MiB) | JSONL size (MiB) | Serialization CPU (s) | Warm references p95 (ms) | Cold first answer (s) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Identical | Plain | 630.20 | 1075.28 | 258.11 | 1.02 | 15.49 | 14.17 |
| Identical | Dense | 378.29 | 853.00 | 118.17 | 0.37 | 14.31 | 13.99 |
| Identical | Dense with postings | 349.85 | 852.64 | 113.56 | 0.31 | 6.80 | 14.18 |
| Function body | Plain | 639.48 | 1143.42 | 258.50 | 0.96 | 16.79 | 13.64 |
| Function body | Dense | 375.91 | 901.30 | 118.39 | 0.31 | 14.94 | 13.81 |
| Function body | Dense with postings | 354.62 | 817.78 | 113.77 | 0.31 | 15.12 | 14.05 |

Dense tables with encoded postings saved about 45% of steady PSS and
20.7–28.5% of sampled peak PSS relative to plain tables. Relative to dense
tables alone, postings saved another 21–28 MiB of steady PSS. The temporary
wire file covered every counted live payload. Serialization took 0.31 CPU
seconds with postings in both cells and 0.96–1.02 seconds with plain tables.

Even with the same ten inputs and the same postings layout, the warm
full-reference p95 varied from 6.80 to 15.12 ms across the two cells.
This series establishes a measured memory advantage for the postings
layout. Its latency effect remains inconclusive at this sample size.
Cold first answers still cost about 14 seconds. These are saved-file
prototype measurements.

[Plain raw data](../research/shared-index/evidence/ptah/layout-plain.json.gz) ·
[dense raw data](../research/shared-index/evidence/ptah/layout-dense.json.gz) ·
[postings raw data](../research/shared-index/evidence/ptah/layout-postings.json.gz) ·
[layout oracle](../research/shared-index/evidence/ptah/layout-oracle.json.gz)

Recreate the summary and both charts from the repository root.

```bash
evidence=research/shared-index/evidence
out=/tmp/shared-index-report
mkdir -p "$out"
python3 scripts/shared_index_report.py "$evidence/ptah/observations.json.gz" \
  --controls "$evidence/controls-fixed.json.gz" \
  --oracle "$evidence/ptah-pilot/oracle.json.gz" \
  --independent "$evidence/ptah/independent.json.gz" \
  --layout "$evidence/ptah/layout-plain.json.gz" "$evidence/ptah/layout-dense.json.gz" \
    "$evidence/ptah/layout-postings.json.gz" \
  --layout-oracle "$evidence/ptah/layout-oracle.json.gz" \
  --allocator "$evidence/ptah/allocator-baseline.json.gz" "$evidence/ptah/allocator-fixed.json.gz" \
  --summary "$out/summary.json" --chart "$out/gates.svg" --layout-chart "$out/layouts.svg"
```

## Ptah identical-worktree pilot

The first paired trial kept ten Ptah worktrees live and admitted an identical
eleventh. Each arm finished the same queued workload and matched the
independent gopls oracle. Both native variants ran their normal diagnostics.
The direct comparison started one independent stdio gopls process per
checkout at the same admission pace. Both prototype arms served the same
saved-file definitions and references.

![Three bar charts show steady physical memory, CPU to add an identical worktree, and time to its first correct answer.](scale-figures/shared-index-identical-pilot.svg)

| Variant | Ten-worktree steady PSS | 10→11 CPU | Attach and both verified pairs | Warm p50 / p95 |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls processes | 23.41 GiB | 29.77 s | 4.16 s | 68.66 / 104.20 ms |
| Shared gopls | 10.48 GiB | 34.11 s | 4.42 s | 70.76 / 134.59 ms |
| Prototype, reuse off | 4.58 GiB | 15.92 s | 13.45 s | 1.31 / 2.86 ms |
| Prototype, reuse on | 0.62 GiB | 2.19 s | 1.45 s | 0.70 / 1.23 ms |

The independent comparison held ten native processes during all five steady
samples and eleven during all five samples after the attach. Its sampled
peak was 25.63 GiB and it completed without an OOM kill. The scoped prototype
with reuse used 37.7 times less steady physical memory in this sample.

With reuse on, 2,045 package artifacts supplied 22,495 live bindings. The
eleventh attach added zero artifacts, zero parses and zero type checks.
With reuse off, it added 2,045 artifacts, parsed 9,222 inputs and checked
2,044 packages. The two prototype modes differed by 3.96 GiB of steady PSS,
13.73 CPU seconds and 12.00 seconds to complete both qualifying probe pairs in this trial. Admission with reuse still ran one metadata job and read 125,072,396
bytes of inputs. Metadata discovery took 1.20 seconds of the 1.45-second
user-visible cycle.

Building the first cold prototype snapshot took 14.22 seconds to readiness.
The first shared-gopls workspace took 5.58 seconds. The first independent gopls workspace took
5.62 seconds. Across the ten paced admissions, the prototype with reuse used
39.77 CPU seconds, the same prototype without reuse used 167.61 seconds,
shared gopls used 300.62 seconds, and independent gopls processes used
299.04 seconds. The initial full index has an upfront cost even when the subsequent
checkouts avoid repeating it.

The reuse-on PSS change from ten to eleven was minus 9 MiB in this sample.
The artifact and parse counters show avoided allocation and work directly.
The full series will show the range of the physical-memory change. This
pilot covers identical inputs and the two named saved-file operations.
Review found two measurement limitations. The original timer ended after
both probe pairs. The process CPU sampler could miss a child reaped during
collection. The pilot remains available for mechanism and PSS evidence.
The decision series measures the first verified pair and rejects CPU samples
that overlap a reap.

### Base retention after worktree churn

The first prototype kept the original base alive when its owner closed and
the surviving checkouts replaced that generation. Its obsolete base held
55.4 MiB of export data alone. Each row compares the churned process with a
fresh process serving the same two worktrees and the same answers.

| Build | Run | Obsolete base payloads | Churned PSS | Fresh PSS | Excess PSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| Before pruning | 1 | 2,046 | 1,411.2 MiB | 1,013.5 MiB | 397.7 MiB |
| Before pruning | 2 | 2,046 | 1,389.0 MiB | 990.3 MiB | 398.8 MiB |
| After pruning | 1 | 0 | 1,390.5 MiB | 977.5 MiB | 413.0 MiB |
| After pruning | 2 | 0 | 1,357.9 MiB | 1,007.7 MiB | 350.1 MiB |

Release now prunes base bindings overridden in every surviving snapshot.
Full turnover promotes the oldest surviving snapshot to the base. Publication
replaces views so a reader can finish on its original snapshot. Each fixed
run retained exactly 2,045 live payloads, matching the fresh control, and
preserved the normalized answer digests for both semantic operations.

PSS remained elevated throughout the short, five-sample observation window
after churn and after the last checkout closed. The diagnostic below
distinguishes retained live objects from physical pages that the runtime can
return to the OS. Natural reclamation over a longer idle window remains a
product qualification measurement.

Both builds used `go build -trimpath -buildvcs=false -mod=readonly` with
`CGO_ENABLED=0` and the manifest SDK. Build the fixed candidate from
`acb3297e28a0ef49ab95c0cb96d7a14192264516`. From that commit's root, decompress
the source reconstruction and pass it to
`git apply -p2 --directory=research/shared-index` to build the earlier binary.
Run `scripts/shared_index_retention.py ptah`
with each binary against the same prepared inputs and independent gopls.

[Raw baseline](../research/shared-index/evidence/retention-baseline.json.gz) ·
[raw fixed build](../research/shared-index/evidence/retention-fixed.json.gz) ·
[baseline source reconstruction](../research/shared-index/evidence/restore-retention-baseline.patch.gz) ·
[fixed build semantic controls](../research/shared-index/evidence/controls-fixed.json.gz)

[Raw pilot observations](../research/shared-index/evidence/ptah-pilot/observations.json.gz) ·
[first full paired repetition](../research/shared-index/evidence/ptah-pilot/first-repeat.json.gz) ·
[independent gopls observations](../research/shared-index/evidence/ptah-pilot/independent.json.gz) ·
[oracle answers](../research/shared-index/evidence/ptah-pilot/oracle.json.gz) ·
[controls on the same binary](../research/shared-index/evidence/ptah-pilot/controls.json.gz)

### Allocator attribution

The diagnostic repeats churn and fresh-process controls twice per build.
Excess PSS subtracts the fresh process serving the same two live snapshots
from the churned process. Both builds return the same oracle answers.
The diagnostic forces a Go garbage collection and page scavenging outside
the timing gates.

| Build | Run | Obsolete payloads | Natural PSS excess (MiB) | PSS excess after scavenging (MiB) | Heap after GC, churned / fresh (MiB) | PSS after final release and scavenging (MiB) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Before pruning | 1 | 2,046 | 337.9 | 301.7 | 450.0 / 224.9 | 42.0 |
| Before pruning | 2 | 2,046 | 430.9 | 302.5 | 450.1 / 224.9 | 44.7 |
| After pruning | 1 | 0 | 380.5 | 76.3 | 225.5 / 224.8 | 42.1 |
| After pruning | 2 | 0 | 394.7 | 86.8 | 225.8 / 224.9 | 42.4 |

After pruning, post-GC allocated heap was within 0.7–0.9 MiB of the fresh
control. Forced collection and scavenging lowered churned PSS by 907–928 MiB, while the natural short-window excess remained
380–395 MiB. The remaining 76–87 MiB of PSS excess tracked a 68–77 MiB
difference in in-use Go heap spans. That pattern is consistent with unused
space in spans that still hold live objects. [Go runtime counters](https://go.dev/src/runtime/mstats.go)

After releasing all checkouts, both builds retained zero package payloads.
Forced collection and scavenging brought PSS to about 42–45 MiB. This was
a diagnostic intervention. The resource gates use natural PSS, and the
service qualification will measure reclamation under idle and churn.

Build the diagnostic candidate from
[`383c10ecabf2`](https://github.com/go-extras/goplsd/commit/383c10ecabf279203fde742daf5ece3fb77441a5)
and reconstruct the pre-pruning variant using the same source patch and
build flags above. Run the two variants with
[`--allocator-probe`](shared-index-experiment.md#reproduce-the-experiment).

[Baseline diagnostic raw data](../research/shared-index/evidence/ptah/allocator-baseline.json.gz) ·
[pruned diagnostic raw data](../research/shared-index/evidence/ptah/allocator-fixed.json.gz)

### Cost of a configuration-only edit

The retention run also isolates a comment appended to the surviving
checkout's `go.mod`. The checkout has already published its source changes
when this stage starts. Both baseline runs and both pruning runs counted the
same work in the [configuration update stage](../research/shared-index/evidence/retention-fixed.json.gz).

| Update to the surviving checkout | Payload hits | Payload misses | Parses | Type checks |
| --- | ---: | ---: | ---: | ---: |
| Edit a function body, shift a definition, remove a package | 2,037 | 8 | 10 | 8 |
| Append a comment to `go.mod` | 0 | 2,045 | 9,222 | 2,044 |

The prototype includes the root `go.mod` and `go.sum` byte digests in every
package key, including dependencies. A comment changes that input even
when package selection and compiler inputs stay the same. The follow-up
for [#51](https://github.com/go-extras/goplsd/issues/51) is to resolve the
new workspace configuration before deciding which package analysis can
survive it. Reuse would still require equality of selected files and
their bytes, compiler settings, each package's language version, and
resolved dependency identities. A changed build tag, local replacement,
or dependency source must invalidate the affected analysis. The table
measures the current invalidation cost.

## Review trail

The protocol review identified fixture assertions that needed stable query
targets and called for an explicit rule to reduce five paired observations.
Those changes appear in the frozen manifest before the prototype commit.
[Protocol review](https://github.com/go-extras/goplsd/pull/54#pullrequestreview-6104861008)

The pilot review asked for the full matrix, finer attribution of admission
costs, churn with surviving snapshots, independent correctness controls, and
explicit separation of reuse from feature coverage. The completed checks
include independent gopls answers across divergent source configurations and
rejection of source-mapped results by all three layouts. Issue #121 later
removed that rejection: native gopls ignores line directives and reports
physical locations, and the index now returns the same spans (see
[runtime scope](runtime.md)). The executable
test checks named Go type identity after rehydrating multiple cached
dependencies. [Pilot review](https://github.com/go-extras/goplsd/pull/54#issuecomment-7263485464) ·
[mapped-source review](https://github.com/go-extras/goplsd/pull/54#discussion_r4733471096) ·
[type and coverage tests](../internal/semanticindex/facts_test.go)

The reducer keeps pilot charts outside the decision path. A second reduction
of the archived primary, direct-process, and layout data reproduced all 14
gates and the 6,690, 112, and 738 answer-pair counts, respectively. The
checks cover the frozen admission order, shared and direct process counts,
checkout-relative oracle locations, and the exact answers used by each arm.
[Decision-status review](https://github.com/go-extras/goplsd/pull/54#discussion_r4733725698)

## Evidence and reproduction

- Full comparison and oracle answers.
  [Paired observations](../research/shared-index/evidence/small/paired-final.json.gz),
  [oracle answers](../research/shared-index/evidence/small/oracle.json.gz)
- Invalidation, stale-generation, and lifecycle controls.
  [Control results](../research/shared-index/evidence/small/controls-final.json.gz)
- Layouts and encoding measurements.
  [Plain](../research/shared-index/evidence/small/plain-wire.json.gz),
  [dense](../research/shared-index/evidence/small/dense-wire.json.gz),
  [encoded postings](../research/shared-index/evidence/small/postings-wire.json.gz)

The gzip files preserve the original JSON. The
[experiment instructions](shared-index-experiment.md#reproduce-the-experiment)
show the exact preparation and runner commands.
