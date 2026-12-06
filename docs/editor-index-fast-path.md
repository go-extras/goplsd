# Shared-index fast path for editor lookups

Status: experiment in progress for #125. This page fixed its decision criteria
before any measurement was collected, and results are added below them.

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

Pending.
