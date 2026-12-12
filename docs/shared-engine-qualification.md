# Shared engine qualification schedule and budgets

Status: frozen before any candidate timing (#341). Changing a workload,
count, patch or budget below requires a recorded revision of this page in
the same change that explains why, before the affected cell is measured.

This page fixes what the shared engine must be measured on and the numbers
it must meet before it becomes the default. It does not report results. The
procedure, hosts and evidence rules are those of #251 and #240; the corpora
and scenarios come from #251 and the ten-repository matrix of #239. The
[boundary results](shared-engine-boundary-results.md) record measured cohorts.

## Arms

| Arm | Process tree | Role |
| --- | --- | --- |
| Candidate | `goplsd serve --engine --share-packages` with default retention | Measured |
| Baseline | `goplsd serve` with one retained shared private gopls daemon (`v0.24.0-goplsd.4`) | Gate denominator, as in #251 |
| Reference | One independent gopls process per worktree | Reported separately; not a gate |

Both measured arms use the same SDK, profiles, test scope, module selection and
cache state. For the original #251 navigation comparison,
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

```sh
export GOPLSD_QUALIFICATION_MANIFEST="$PWD/research/qualification/shared-engine-ptah.json"
export GOTOOLCHAIN=local GOENV=off
python3 scripts/shared_index_oracle.py prepare ptah --go "$sdk_go" --prepared "$fixture"
python3 scripts/shared_index_oracle.py oracle ptah --go "$sdk_go" --prepared "$fixture" \
  --backend "$backend" --backend-manifest "$backend_manifest" --output "$oracle"
python3 scripts/scale_indexed_boundary.py ptah --go "$sdk_go" --prepared "$fixture" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --oracle "$oracle" --arms shared-gopls shared-engine --repeats 5 --output "$result"
python3 scripts/scale_indexed_boundary_report.py "$result" --candidate "$commit" \
  --oracle "$oracle" --backend-manifest "$backend_manifest" --output "$report"
```

The report verifies the frozen schedule, build revision, oracle, and backend
manifest. It checks every completed observation's returned answer hashes
against the oracle in query order. Each scenario reports a paired verdict for
incremental CPU and for time to the eleventh worktree's first correct answer,
retaining all five pairs, including invalid or missing denominators.

For saved-file navigation and process-tree footprint on macOS, use the same
fixture and oracle with `scripts/scale_agent_worktrees_darwin.py ptah`.
Keep the tool arguments and select `--arms shared-gopls shared-engine
--repetitions 5`. Run each required context count with both
`--worktree-state identical` and `--worktree-state diverged`, and repeat with
`--cold-build-cache`. Each arm starts from a separate copy of the prepared
module cache. The warm run copies the prepared build cache and the cold
run starts with an empty build cache. Each observation records time to the
first verified query pair and physical footprint and descriptors for the
owned process tree. The paired footprint median requires all repetitions
from both arms.

## Corpora

- Ptah at `e4bfb85d0da1aa1ca4ab3090301e0517c48b6980` with the profiles of
  `research/shared-index/experiment.json`: the original #44 denominator.
- golang/tools at `1f9922d1dcc5836d5c5bcb552c8fed230f885372` from
  `research/qualification/open-corpus.json`.
- The #239 snapshots for the scenarios that their child issues assign to
  #251, each as a separate cell. A new corpus never replaces the Ptah
  denominator.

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
