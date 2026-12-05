# Indexed Go test variants

**Status: PASS for the explicit test-inclusive saved-file profile.** The default
indexed profile remains the frozen non-test workload. A profile with
`"indexTests": true` adds ordinary tests, augmented internal-test packages, and
external test packages without changing native editor sessions or executing
tests.

## Product contract

Every indexed result now declares its scope. `coverage: "complete"` is paired
with `scope.tests`, the single-main-module count, target, cgo state, build tags,
and saved-file state. A successful production lookup therefore cannot be
mistaken for evidence that tests were indexed. Test-inclusive and non-test
profiles have different fingerprints and index shards.

The test-inclusive loader uses `go list -test` and retains three distinct
identities where they exist:

1. the ordinary package;
2. the augmented package containing ordinary and internal test files;
3. the external `foo_test` package.

The generated test-main package is excluded because it has no user-owned
navigation locations. Semantic keys canonicalize an augmented package back to
its ordinary package only after type checking. This preserves independent
package and export identities while deduplicating production definitions and
references repeated by the augmented graph. Fields and methods use object-path
identity, not source columns, so export-data rehydration and declarations such
as `X, Y int` remain exact.

## Correctness evidence

The focused engine and production-MCP tests cover:

| Case | Expected result |
| --- | --- |
| Definition in an internal or external test | Returned only by the test-inclusive profile |
| References from tests to production | Included, with one production declaration |
| Test-only import | Definition resolves into the imported package |
| Build-tagged test, example, benchmark, and fuzz target | Included when selected by the profile |
| Added, renamed, or deleted test file | A successor generation returns the exact new scope |
| Test-only dependency API change | Importers loaded from retained export data still match production symbols |
| Linked worktrees with different test bytes | Positions remain isolated by checkout |
| Field and method across export boundaries | Matches native gopls, including two fields on one line |

`TestIndexedMCPDifferentialTestVariants` compares the production indexed MCP
tools with the pinned native gopls after each edit. Unsupported profiles and
queries return an explicit indexed error; they do not return a partial list.

## Ten-worktree comparison

The main measurement used ten clean linked worktrees of the pinned open
`golang/tools` corpus on Linux amd64. Both products saw the same test-inclusive
physical source set and the same prepared offline Go caches. The indexed arm
used one production daemon plus ten MCP launchers. The control used ten direct,
independent native gopls processes. Five rounds alternated arm order; each round
sent eight definition-plus-references batches per agent. Overlayfs did not
qualify for the Linux snapshot journal, so the indexed arm performed 80 complete
worktree checks per round.

| Metric | goplsd indexed batch | Ten direct gopls | Result |
| --- | ---: | ---: | ---: |
| Aggregate attach wall, median (range) | **7.57 s** (7.13–9.18) | 15.27 s (13.04–40.07) | 52.8% lower paired median |
| Attach CPU, median (range) | **8.62 s** (8.49–9.33) | 43.51 s (41.53–60.06) | 79.4% lower paired median |
| Steady PSS, median (range) | **192.92 MiB** (188.55–197.67) | 4,326.94 MiB (4,164.71–4,427.31) | 95.6% lower paired median |
| Peak PSS, median (range) | **192.92 MiB** (188.55–197.67) | 4,576.09 MiB (4,374.70–4,683.27) | 95.8% lower paired median |
| Warm batch p50, 400 calls | **61.70 ms** | 74.47 ms | 17.1% lower |
| Warm batch p95, 400 calls | **213.48 ms** | 224.73 ms | 5.0% lower |
| Warm CPU per round, median | **5.42 s** | 7.51 s | 26.6% lower paired median |
| Correct cells | 5/5 | 5/5 | PASS |

PSS is the sum for each owned product tree and accounts for shared pages. The
sampler ran in a separate container PID namespace with only the process-inspection
permission needed to read its own descendants' `smaps_rollup`; it did not use the
host PID namespace. Absolute values apply to this corpus and host class. The
paired ratios are the stronger result because gopls attach time varied notably.

The public [raw observations](../research/qualification/results/indexed-test-scope-linux-amd64.json)
and [validated summary](../research/qualification/results/indexed-test-scope-linux-amd64-summary.json)
pin executable, harness, oracle, manifest, source revision, filesystem, cache,
and workload identities.

## Observable test-file edit

The ordinary body-edit variant does not change either measured semantic answer,
so it cannot prove that a response came from the successor generation. The
separate frozen test-scope manifest instead adds one `packages.Load` reference
inside a `_test.go` file. The oracle changes by exactly one location. Five
alternating pairs start from a fresh single-context process, apply that edit,
and wait for the first exact successor answer.

| Metric | goplsd indexed batch | Direct gopls | Result |
| --- | ---: | ---: | ---: |
| Save to first correct answer, median (range) | 229.89 ms (212.83–289.94) | **127.80 ms** (109.95–336.20) | goplsd 2.04× slower by paired median |
| Post-save CPU, median (range) | **0.27 s** (0.26–0.30) | 0.33 s (0.31–0.49) | 18.2% lower paired median |
| Failed attempts | 0 | 0 | PASS |
| Indexed epoch retained | 5/5 | n/a | PASS |
| Metadata jobs after save | 0 | n/a | PASS |

This is not a wall-latency win: goplsd spends less CPU but takes longer to
publish and verify the successor. The result is retained as a measured cost,
not hidden behind the favorable ten-worktree table. It remains below the frozen
300 ms individual-operation p95 boundary, but that boundary is not used to call
the edit comparison faster.

The public [edit observations](../research/qualification/results/indexed-test-edit-linux-amd64.json)
and [edit summary](../research/qualification/results/indexed-test-edit-linux-amd64-summary.json)
retain every sample. The edit manifest is
[`test-scope-corpus.json`](../research/qualification/test-scope-corpus.json).

## Scope and reproduction

This feature remains an explicit saved-file navigation profile: one main module,
Linux/amd64 target semantics, cgo disabled, `GOWORK=off`, and read-only module
resolution. Native gopls remains the fallback for unsaved editor buffers,
diagnostics, refactoring, unsupported method correspondence, and other tools.

Prepare the ordinary open corpus and its test-inclusive oracle, then run the
ten-worktree comparison:

```sh
export GOPLSD_QUALIFICATION_MANIFEST=research/qualification/open-corpus.json
python3 scripts/shared_index_oracle.py prepare x-tools --index-tests \
  --prepared "$fixture" --go "$go"
python3 scripts/shared_index_oracle.py oracle x-tools --index-tests \
  --prepared "$fixture" --go "$go" --backend "$backend" --output "$oracle"
python3 scripts/scale_indexed_mcp.py x-tools --index-tests \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --arms indexed-batch independent-gopls --scenarios saved --contexts 10 \
  --repeats 5 --rounds 8 --extended --shared-prepared-go-caches \
  --output "$private_raw"
```

For the edit series, select `research/qualification/test-scope-corpus.json`,
use corpus `x-tools-test-scope`, and add
`--save-variant testReference --contexts 1` to the driver. Publish private raw
data with `scripts/publish_qualification_evidence.py` before committing it.
