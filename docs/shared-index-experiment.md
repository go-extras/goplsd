# Shared-index experiment

**Status** — proposed and frozen for review before collecting candidate timings.
This records the decision for [#45](https://github.com/go-extras/goplsd/issues/45).
The [experiment manifest](../research/shared-index/experiment.json) supplies
the machine-readable inputs and gates for [#46–#49](https://github.com/go-extras/goplsd/issues/49).

## Decision and hypotheses

Analyze and index Go package versions. Give each worktree an immutable base
manifest with a bounded delta of package substitutions or deletions. Keep
production routing unchanged. Begin with a saved-file executable and make
the decision from one controlled experiment.

| Hypothesis | Test | Reject if |
| --- | --- | --- |
| Deduplication reduces resident memory. | Compare one binary with package payload sharing on and off at the same admission pace. Track unique payloads, referenced payloads, and natural total PSS. | An identical sibling duplicates an already resident package payload, or the measured total reduction misses the gate. |
| Early reuse reduces CPU. | Decide before parsing or type-checking. Track skipped work and compare 10→11 CPU with matched shared gopls and with reuse off. | An unchanged version reenters the parser or type checker on identical attach, or marginal CPU misses the gate for the identical and local-edit cases. |
| Compact layouts can further reduce memory. | Feed the same facts to a plain control, dense tables, and dense tables with encoded sorted postings. Retain natural resident bytes, peak encoding memory, build/update CPU, and cold/warm full-list latency. | Results differ, the only benefit is disk size, or update/query costs erase the measured benefit. |

A package artifact is the selected representation. An opaque live Go
package graph would couple lifetime and pointer identity to the frontend.
Per-file syntax reuse would address parsing while typed references would
still require package and import information. Portable package artifacts
hold declarations, occurrences and the dependency data needed for later
checks. The representation experiment changes layout while holding those
facts and cache eligibility fixed.

## Research boundary

- A dependency graph makes it possible to decide whether work is necessary
  before running it. Borrow the separation of scheduling and rebuilding
  from [Build Systems à la Carte](https://www.microsoft.com/en-us/research/wp-content/uploads/2018/03/build-systems.pdf).
- Use a complete computation key and distinguish it from the stored payload
  identity, as in [Bazel's action cache and content-addressable store](https://bazel.build/remote/caching).
  The experiment uses a local process and bounded retention.
- Model stable symbol identities, occurrence roles, and spans after
  [SCIP](https://github.com/scip-code/scip). Live snapshot consistency and
  invalidation are the engine's responsibility.
- Reuse the object-path and occurrence approach of gopls
  [xrefs](https://github.com/golang/tools/tree/gopls/v0.24.0/gopls/internal/cache/xrefs).
  [Method sets](https://github.com/golang/tools/tree/gopls/v0.24.0/gopls/internal/cache/methodsets)
  give a separate basis for interface and implementation relationships,
  which the first contract excludes. [Typerefs](https://github.com/golang/tools/tree/gopls/v0.24.0/gopls/internal/cache/typerefs)
  informs future dependency cutoffs. The existing portable typerefs
  experiment shared summaries and measured disk-entry reuse, with a small
  startup effect. [Ptah cache observations](https://github.com/go-extras/goplsd/blob/e999400fced57df6941f76b45692466d3895cb79/docs/ptah-scale.md#startup-and-cache-experiments)

## Semantic contract

The two operations are saved-file go to definition and exact references to
a statically resolved Go declaration, including cross-package references.
The fixture targets ordinary package functions and lexical declarations.
Reference queries include the declaration. Compare sorted, duplicate-free
normalized spans across the selected non-test workspace packages. The
profile declares the module and the selected files. Use test packages,
cgo, generated source maps, interface-related references, and broken or
incomplete graphs only as explicit unsupported or unready cases for this
slice. A different build profile uses a different manifest. Record all
unsupported results in the comparison.

Each request identifies a physical checkout incarnation, effective build
profile, and published snapshot generation. Results also carry those fields
and coverage. Exact answers require complete coverage of the declared scope.
The prototype stores logical file identities and UTF-8 byte intervals
against verified source bytes. The driver converts to LSP UTF-16 and maps
the logical file to the selected checkout URI. Definitions in an indexed
dependency may map to its independently verified dependency root.
References remain scoped to the selected workspace. A definition outside
the admitted source set is explicitly unsupported, and mappings that have
lost their checkout authority are stale. Boundaries for outside roots and
workspace/profile selection are covered by the existing
[workspace contracts](workspace-resolution.md).

Use explicit JSON-lines commands `index`, `attach`, `update`, `definition`,
`references`, `release`, and `stats`. `update` reconciles saved bytes
and atomically publishes a new generation. A request for the current
generation fails stale if its expected generation is superseded. An
explicitly pinned historical generation may still answer from its original
verified bytes with historical provenance. A release invalidates its
unleased generation. No current-state claim relies on file watching in
this slice. The experiment owns each checkout and holds the saved inputs fixed
until the explicit update begins and completes. A production implementation
would need to reconcile concurrent or missed writes before promising a current
snapshot.

## Keys, invalidation, and Go type identity

Use metadata-only package discovery with the pinned Go frontend. Compute
keys before parsing. Include the package instance and build variant, ordered
logical identities and content digests of selected files, import alias
mapping and resolved dependency identities, relevant toolchain and build
inputs, frontend version, and format version. Module/workspace directives,
local replacements, and accepted generated inputs belong to the resolved
manifest. Absolute checkout paths stay in provenance. Environment-sensitive
or incomplete inputs require rejection or context-specific keys. Git
commits and blob IDs help generate candidates. Verify materialized bytes
and the selected file set, including untracked files.

In the first implementation, dependency keys conservatively include the
complete artifact keys. A body edit and an exported API edit can therefore
invalidate dependents. A supported cutoff must prove equality of the
semantic inputs that a dependent consumes. Names alone omit constants,
reachable types, method sets, and the types behind constraints. Cached
locations remain versioned separately where a proven semantic cutoff
can cross a position shift. Recompute the owning artifact for a moved
definition and resolve incoming edges against the selected generation.

Use one checker and import identity universe per construction batch.
Resolve imports into one coherent map and, if imports are rehydrated, use
the same map for every decode in that batch. Emit immutable object identities
and source facts before releasing the AST/type state. Artifact exchange
carries logical identifiers and validated export data, without exchanging
live pointers between independent `packages.Load` worlds. Go's
[`types.Identical`](https://pkg.go.dev/go/types#Identical) requires consistent
package and symbol identities. [`gcexportdata`](https://pkg.go.dev/golang.org/x/tools/go/gcexportdata)
provides a candidate import boundary and its reconstruction cost belongs
to the measured arm.

## Measurement and decision

Charge base creation separately and include discovery, hashing, metadata,
parse/check, index creation, queries, update and release stages. Count
required children and any fallback with the product. Run the independent
oracle outside timed stages. Each arm uses five independent fresh process
runs and the same fixed background request count. The added-CPU denominator
is the paced shared-gopls 10→11 phase. Retain the ten-only background
control separately. Natural steady and peak PSS, delta PSS, heap and disk
bytes are separate values. The manifest caps snapshot metadata at 1 MiB
of fixed state plus 256 bytes per checked package per worktree, with
changed package payloads and checked source bytes reported separately.
A structural estimate charges the Go checkout and snapshot objects, the
length of their strings, and 128 bytes per map header or entry. It charges
the shared base separately and takes the largest estimate among live
checkouts. Whole-process PSS remains the measurement of resident memory.
A shared file string alone does not establish shared semantic payload;
the parse/check counters establish avoided computation.

The experiment retains the parent gates of at least 30% lower ten-worktree
PSS, at least 2× lower incremental CPU for identical and local body edits,
and no more than 10% warm p50/p95 or first-correct-answer regression.
Measure API changes by correctness and the observed dependency closure.
The manifest also freezes controls for same names with different
dependencies and build tags, file deletion, position shifts and stale
generations. The build-tag query targets a declaration with an extra reference
under the new tag. The add/delete/rename query targets the stable declaration and
checks the reference set after each mutation. A missing required answer or
hidden fallback blocks GO.

Apply resource and latency gates to Ptah. For each scenario and metric, take
the median of five paired reuse-on to shared-gopls ratios. Compute per-run
steady PSS medians and nearest-rank warm p50 and p95 before taking ratios.
Report each paired observation and its range. A failed pair or undefined
ratio leaves its gate unproven. A retry can recover a missing observation.
The report retains the earlier failure and leaves the automatic gate
unproven pending review of that failure.
The measured run restarted its isolated benchmark container after the third
repetition. The resume check binds the next two repetitions to the same
inputs, executables, and resource limits. Each cell starts fresh product
processes.

The #49 owner records GO/NO-GO from raw results, reproducible commands,
and an independent check of key completeness, type identity and benchmark
equivalence. At most two changes driven by measured bottlenecks are allowed
before that decision. Work in #50–#53 depends on explicit GO.

## Reproduce the experiment

Use the frozen Linux profile and an isolated process namespace. Start from
primary driver and candidate source at
`acb3297e28a0ef49ab95c0cb96d7a14192264516`. Provide the pinned Go executable
and built private gopls. Build the standalone research worker with that SDK.
Download dependencies during preparation, before isolating the measured
processes.

```bash
small=/tmp/shared-index-small
run=/tmp/shared-index-ptah
go_sdk=/path/to/go
native_backend=/path/to/gopls
index_candidate=/tmp/shared-index

(cd research/shared-index && GOTOOLCHAIN=local "$go_sdk" mod download)
(cd research/shared-index && CGO_ENABLED=0 GOPROXY=off GOSUMDB=off \
  GOTOOLCHAIN=local "$go_sdk" build -trimpath -buildvcs=false \
    -mod=readonly -o "$index_candidate" .)
bash scripts/run_shared_index.sh small "$small" "$go_sdk" "$native_backend" "$index_candidate"
mkdir -p "$run"
python3 scripts/shared_index_oracle.py prepare ptah --go "$go_sdk" --prepared "$run/input"
python3 scripts/shared_index_oracle.py oracle ptah --go "$go_sdk" \
  --backend "$native_backend" --prepared "$run/input" --output "$run/oracle.json"
```

Run the primary and independent cells in the recorded order. The driver
numbers repetitions from zero and selects their arm order from the manifest.

```bash
common=(ptah --go "$go_sdk" --backend "$native_backend" --prepared "$run/input" --oracle "$run/oracle.json")
primary=("${common[@]}" --candidate "$index_candidate" --output "$run/observations.json")
python3 scripts/scale_shared_index.py "${primary[@]}" --repeat 0
python3 scripts/scale_shared_index.py "${common[@]}" --arms independent-gopls \
  --repeat 0 --scenarios identical --output "$run/independent.json"
for repeat in 1 2 3 4; do
  python3 scripts/scale_shared_index.py "${primary[@]}" --repeat "$repeat" --resume
done
```

From the report checkout, reduce the primary series and the supplemental arm.

```bash
python3 scripts/shared_index_report.py "$run/observations.json" \
  --controls "$small/controls.json" --oracle "$run/oracle.json" \
  --independent "$run/independent.json" --prepared "$run/input" \
  --summary "$run/summary.json" --chart "$run/gates.svg"
```

Preparation downloads dependencies and compiles package exports before the
first measured process. It uses one independent direct gopls per oracle
checkout outside the measured windows. A trial starts with an empty semantic
cache and a clone of the prepared Go module/build caches. The small run uses
one repetition, without pacing and with two warm rounds per checkout, to
qualify mechanics. The five paced repetitions and quantitative gates apply
to Ptah. Keep the measured
process namespace offline. The driver records cgroup OOM counts and Linux
PSS for the owned product tree. Product-tree CPU includes live and waited
descendants at the observed boundary and has kernel clock-tick precision.
The incremental CPU sample includes the ten background pairs and both added
checkout pairs. The first-answer timer stops at the first added checkout
pair. Every arm verifies the same requests after sampling.
The raw oracle file preserves the normalized spans. Each verified timed
query records the corresponding result digest. The driver projects native
reference results onto the declared non-test scope and counts excluded
native test references. Foreign locations and unselected non-test files
still fail validation.

The report checks the raw oracle's SHA-256 and replays the expected digest
sequence for each initial, warm, background, and eleventh-worktree answer.
It checks the counterbalanced cell order, OOM accounting, and live product
root counts. It recomputes steady PSS and its change after admission from the
five samples per window, and incremental CPU from the two process-tree
counters.
For identical worktrees it verifies that the live unique payload count
matches the first checkout's published artifacts and that the same payloads
account for all eleven checkouts' bindings.
It reports whole-product CPU through the end of the incremental boundary,
the separate initial and incremental phases, and steady PSS sample ranges.
The cold first-checkout summary adds worker startup, checkout admission, and
the first verified query pair. This sum of recorded phases excludes gaps
between the timers. Cumulative checkout service time sums the same admission
and first-pair durations through each checkout, counting worker startup once
and excluding scheduled pauses. The time to the last checkout's first answer
uses its recorded start offset and includes the wait from the admission
schedule. The ten-checkout startup also includes the full initial probe batch.
With `--prepared`, the report validates the prepared worktrees and records
the exact UTF-8 byte offsets, UTF-16 LSP positions, and query parameters as
checkout-relative data. The first ten use the identical inputs. The
[materialized coordinates](../research/shared-index/evidence/query-coordinates.json)
include both primary probes and the frequent-reference layout probe.
The report accepts the published gzip-compressed inputs directly.
Use `--pilot` to chart the first trial. Pilot mode always leaves the
aggregate decision incomplete.

For layout comparisons, run `scripts/scale_shared_index.py` with the same
prepared and oracle inputs, `--arms prototype-reuse-on`, and a separate output
per `--layout plain`, `--layout dense`, or `--layout postings`. For the layout
comparison, pass `--layout-study` to both the oracle and measurements to add
the [fixed frequent-reference probe](../research/shared-index/layout-probe.json).
Pass `--wire` to serialize each layout into a temporary JSON-lines file after
the timing gates and measure the file size and encoding allocation. The layout
driver records separate definition and references RPC latency, with the returned
reference count. It samples product PSS at 50 ms during warm lookups and
serialization. This peak can miss shorter transients and includes the live
index together with RPC and decoder allocations. Dense layouts
use package-local numeric symbol and file identifiers. The postings layout
encodes sorted reference positions and decodes lists on demand. The
kernel measurements include temporary construction allocations, and both
layouts discard the plain construction tables before publishing an
artifact.

Pass `--layout-oracle` and the three observation files to `--layout` on the
report command to check the matched semantic answers, payload counts, and
input identities. The layout oracle must preserve the primary answers and
source scope while adding the frequent-reference probe. The summary
preserves disk bytes, sampled physical memory,
encode CPU, warm definition latency, and cold and warm full-reference RPCs
for the fixed frequent-reference declaration. Add `--layout-chart "$run/layouts.svg"`
to plot absolute PSS, serialized size, encoding CPU, and warm reference
latency for both scenarios.

The layout study uses the same candidate binary and the instrumented driver
at `dd28d14ec12b93344f7712b018a10aeedfba00bf`. Complete all five primary
repetitions first. From the layout driver checkout, keep the paths and prepared
Ptah directory above and run these cells in order.

```bash
python3 scripts/shared_index_oracle.py oracle ptah --go "$go_sdk" \
  --backend "$native_backend" --prepared "$run/input" \
  --layout-study --output "$run/oracle-layout.json"
for cell in plain:identical dense:identical postings:identical postings:body dense:body plain:body; do
  layout="${cell%:*}"
  scenario="${cell#*:}"
  output="$run/layout-$layout.json"
  resume=()
  if [[ -f "$output" ]]; then resume=(--resume); fi
  python3 scripts/scale_shared_index.py ptah --go "$go_sdk" \
    --backend "$native_backend" --candidate "$index_candidate" \
    --prepared "$run/input" --oracle "$run/oracle-layout.json" \
    --arms prototype-reuse-on --repeat 0 --scenarios "$scenario" \
    --layout "$layout" --layout-study --wire --output "$output" "${resume[@]}"
done
```

For allocator attribution after worktree churn, use `--allocator-probe` with
`scripts/shared_index_retention.py`. It records live heap, idle and released
bytes, product CPU, and sampled PSS after a forced Go GC and scavenging pass.
The probe is explicitly enabled for the short-lived diagnostic process and
runs outside the decision timing samples. Pass both files in baseline then
pruned order as `--allocator "$run/allocator-baseline.json" "$run/allocator-fixed.json"`
to the report command. The report matches the fixture, toolchain, live payload
counts, and oracle digests, then recomputes PSS from the five samples per
window. It reports PSS above the fresh control before and after scavenging,
along with heap counters and diagnostic CPU. The post-release window follows
the earlier scavenging probe on the same process.

### Independent native gopls comparison

The extra `independent-gopls` arm starts one direct stdio gopls process per
checkout and retains all connections. It uses the same frozen binary,
worktrees, non-test query scope, admission schedule, warm concurrency, and
independent oracle. CPU and PSS sum the owned native processes and their Go
descendants. It records OOM or failed admissions and reports the complete
worktree count. The staged reproduction above records its paced identical
trial in a separate file between the first and second primary repetitions.

### Snapshot retention and admission attribution

Run `scripts/shared_index_retention.py ptah` with the same Go, native backend,
and prepared repository as the main study. Supply the measurement build of
the prototype separately. The driver releases the original base owner,
removes a package, shifts definitions, replaces the workspace configuration
generation, and admits a new checkout. It checks current and historical
answers and compares the final live worktrees with a fresh process on the
same inputs. It reports unique reachable artifacts, old retained base
artifacts, export byte counts, and natural PSS samples.

For granular admission attribution, run the identical-worktree cell with
the measurement build in a separate output. It records the subprocess
duration for `go list`, metadata decoding, source reads, and SHA-256.
The measurement adds timers to the same read and hash operations. The
frozen paired timing series uses its previously pinned executable.
