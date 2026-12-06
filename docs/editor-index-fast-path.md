# Shared-index fast path for editor lookups

Status: NO-GO for #125. This page fixed its decision criteria before any
measurement was collected; the results and the decision are added below them.

## Question

Can saved-file `textDocument/definition` and `textDocument/references`
requests from an editor be answered by the shared index instead of the
editor's native gopls session, with a justified benefit to the complete
service?

An editor attachment always opens a native session
([internal/service/editor.go](../internal/service/editor.go)). That session
stays resident for completion, hover, diagnostics, code actions and every
other LSP feature. A fast path therefore cannot reduce native residency: it
adds index state for the editor's checkout and can only improve latency or
CPU for the two lookups it serves.

## Upper bound before a prototype

A fast path answers a request from the same index, after the same per-request
freshness validation, that an indexed MCP session uses. It also has to prove
that the editor's open buffers match the saved files the index read. Its
latency therefore cannot be lower than an indexed MCP lookup of the same
position on the same checkout, and its memory cannot be lower than the native
editor session plus the attached index.

The experiment first measures that floor. A prototype is built only if the
floor passes every criterion below, and it must then pass the same criteria
again with its own overhead included.

## Workload

- Corpus: `golang/tools` at the revision in
  `research/qualification/open-corpus.json`, with its independent gopls oracle
  and the definition and references probes it records.
- Service: one goplsd service on one host, with the pinned private backend.
- Native arm: one editor attached through goplsd. It opens each probe file with
  its saved text and sends `textDocument/definition` and
  `textDocument/references` for every probe.
- Index arm: the same editor session plus one indexed MCP session on the same
  checkout and profile. The index answers the same probes through
  `goplsd_index_definition` and `goplsd_index_references`.
- Conditions: warm and idle, and the first lookup after a verified saved
  function-body edit in another file of the checkout.
- Order: arms alternate across at least five rounds per platform.

## Criteria

All of the following must hold on a platform for a GO there:

1. Every index answer equals the native editor answer for the same probe after
   the oracle's normalization. Any difference is a NO-GO for that platform.
2. For each operation and each condition, the index median latency is at most
   70% of the native median, and the index p95 is not higher than the native
   p95.
3. The complete-service memory of the index arm, measured after the warm round
   as summed physical footprint on Darwin and summed PSS on Linux over the
   service process tree, is at most 125% of the native arm.
4. The CPU time of the service process tree over the measured rounds is not
   higher in the index arm than in the native arm.

If any criterion fails on every measured platform, the result is NO-GO and
editors keep native routing without a prototype. A GO on the floor authorizes
only a prototype. It is not a product decision.

These thresholds were committed before any measurement for this experiment.
They are not changed after results are known; a later change needs a new
experiment with its own record.

## Results

The harness is `scripts/scale_editor_index_lookup.py`. Each round measures
both arms in alternating order on a fresh clone of the prepared corpus, with
20 warm queries per probe and operation, then one saved edit. Every answer in
both arms matched the oracle on every platform, so criterion 1 holds.

The corpus's function-body edit in `go/packages/visit.go` does not change the
probe answers. The harness therefore proves freshness after the edit by
provenance instead of by a changed answer. The index arm must answer from a
newer generation of the same context. The native arm relies on LSP order: the
editor sends `workspace/didChangeWatchedFiles` before the request on the same
connection. Both arms send the notification, because a fast path would run
beside the editor's native session.

### Linux amd64

A container on a 6-CPU host, the checkout on tmpfs so the event journal
applies, the service tree measured by PSS. Raw cells and the reduced summary
are in [research/qualification/results](../research/qualification/results/README.md).

| Measure | Native editor | Index floor | Criterion |
| --- | --- | --- | --- |
| Warm definition, median / p95 | 1.14 / 13.5 ms | 16.1 / 17.6 ms | fails |
| Warm references, median / p95 | 2.23 / 17.7 ms | 15.7 / 16.7 ms | fails |
| First lookup after the edit, median / p95 | 230 / 290 ms | 531 / 899 ms | fails |
| Service memory, median of rounds | 972 MiB | 956 MiB | holds |
| Service CPU over the warm queries, median of rounds | 3.68 s | 1.12 s | holds |

The memory difference is smaller than the spread between native rounds
(867 to 1064 MiB). The index floor uses less CPU because in the native arm
gopls computes 40 definition and 40 reference queries per round, but it answers 7 to 14 times slower in
the warm median and more than twice as slowly after an edit.

### macOS arm64

The host, no container, the service tree measured by physical footprint. The
host was not idle: builds from unrelated work kept the load average between
182 at the start and 110 at the end. The tail latencies of both arms carry
that load. The medians separate by more than an order of magnitude, which the
load does not explain.

| Measure | Native editor | Index floor | Criterion |
| --- | --- | --- | --- |
| Warm definition, median / p95 | 0.83 / 25.2 ms | 51.6 / 135 ms | fails |
| Warm references, median / p95 | 2.35 / 31.5 ms | 48.3 / 175 ms | fails |
| First lookup after the edit, median / p95 | 211 / 489 ms | 703 / 1656 ms | fails |
| Service memory, median of rounds | 965 MiB | 1073 MiB | holds |
| Service CPU over the warm queries, median of rounds | 3.10 s | 5.15 s | fails |

Unlike Linux, the index arm also uses more CPU than the native arm. macOS has
no event journal, so freshness validation is the likely cause, but this
experiment did not attribute the CPU to individual stages.

The Linux run used the harness at commit `19b972c`, the macOS run used it at
`1eadbe9`. The two revisions differ only in a comment.

## Decision

NO-GO. Criterion 2 fails for every operation and condition on both platforms,
and criterion 4 also fails on macOS. Under the rule above, editors keep native
routing and no prototype is built.

The margin matters more than the exact numbers. A warm native session answers
a saved-file lookup from state it already holds, with a median of one to two
milliseconds on both platforms. The indexed lookup, including its transport
and per-request freshness validation, has a median of 16 to 52 ms. A fast path
would add its own routing and overlay checks on top. This experiment did not
split the indexed cost between transport, validation and lookup. A future
attempt would first need to show a full indexed request, freshness proof
included, well below the native median.
