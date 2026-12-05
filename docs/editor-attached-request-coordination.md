# Editor-attached request coordination

## Outcome

Editor-attached MCP requests no longer hold the editor semantic lane while the
coordinated observation traverses the checkout before dispatch or after the
native result. Concurrent callers share the physical freshness observation that
starts after they enroll. A detected disk change is still synchronized with the
native session and verified by a final scan while the lane is held. Result
publication compares the current editor and disk sequences, so a save or
overlay mutation rejects an older result.

On the pinned `golang/tools` corpus, five order-balanced Linux pairs reduced
the per-query p50 by **75.6%**, p95 by **82.3%**, concurrent-burst p50 by
**83.9%**, and measured phase CPU by **45.4%** by paired median. All 320 native
answers were correct. The candidate's median process-tree PSS was 1.3% higher
when pooled and 7.5% higher by paired median; this noisy editor-plus-backend
footprint is reported as a cost, not a memory improvement.

The required ten-agent non-editor regression gate also passed. Against current
master, the candidate was 5.3% slower at batch p50 and 1.4% faster at p95 by
paired median. Against shared gopls in the same five-round cohort, it used
94.1% less steady PSS, attached 49.6% faster, and answered the definition plus
references batch 2.5% faster at p50 and 60.6% faster at p95. The change stays
inside the frozen issue #44 limits.

## Root cause and production change

Before this change, `Binding.begin` entered the editor's semantic lane and then
performed a complete refresh observation. `Binding.accept` performed the final
checkout observation while still holding the same lane. Eight requests arriving
together therefore serialized native dispatch behind filesystem I/O even when
the requests selected one editor session and one unchanged checkout.

The retained path now uses one session-owned
`watch.Observation[watch.Snapshot]`:

1. A request enrolls in a checkout observation before entering the semantic
   lane. Callers in the same cohort share its physical scan. A caller arriving
   after a scan starts waits for the next scan instead of borrowing earlier
   evidence.
2. The request enters the lane and commits the observation only if the captured
   disk sequence and inventory still match. When disk state changed, this
   commit performs native synchronization and its final verification scan in
   the lane. One bounded retry handles a race with a concurrent publication.
3. After the native result, the request releases the lane, takes a new
   observation, and then reacquires the lane.
4. The existing metadata fence compares context, backend generation, native
   session, disk sequence, document sequence, and document versions before the
   result is returned.
5. Session shutdown closes the coordinator and joins active I/O. Status records
   logical proofs, physical scans, hashed bytes, and reused bytes.

No notification is accepted as proof by this change. The freshness contract is
unchanged: stable modification time plus size, a conservative reread for files
younger than two seconds, complete tracked membership, and the accepted Linux
event-journal exception. Restoring both an old modification time and size is
unsupported and was not reintroduced as an acceptance requirement.

## Editor-attached A/B

The target workload used one live editor with an unsaved overlay, eight MCP
agents explicitly attached to that editor, and four bursts in which every agent
called the same native semantic tool simultaneously. Each cell started fresh.
Five pairs alternated master and candidate order. The pinned checkout was
`golang/tools` at `1f9922d1dcc5836d5c5bcb552c8fed230f885372`; the host exposed
six logical CPUs and a 20 GiB cgroup memory limit. The filesystem was overlayfs,
so this result does not rely on the Linux event journal.

| Metric | Master | Candidate | Paired-median change |
| --- | ---: | ---: | ---: |
| Query p50 | 1,021.30 ms | **249.19 ms** | **−75.6%** |
| Query p95 | 1,729.69 ms | **346.26 ms** | **−82.3%** |
| Eight-request burst p50 | 1,673.18 ms | **279.27 ms** | **−83.9%** |
| Eight-request burst p95 | 1,849.91 ms | **347.96 ms** | **−82.7%** |
| Phase CPU | 21.47 s | **12.06 s** | **−45.4%** |
| Process-tree PSS | 1,131.41 MiB | 1,146.29 MiB | +7.5% |

The candidate recorded a median 82 logical disk proofs and 47 physical scans
per cell. It hashed 899.48 MiB and recorded no reused bytes in the measured
phase. The improvement therefore comes from sharing and scheduling current
work, not from treating a cached snapshot as fresh or omitting the post-result
check. The master binary predates these counters, so its counter columns remain
zero and are not used as a before value.

Every paired cell improved query p50, query p95, burst p50, burst p95, and CPU.
PSS moved in both directions. The raw artifact retains every query, counter,
process sample, and run order.

## Non-editor regression and direct control

The mandatory main-table A/B used ten linked worktrees, ten production
`goplsd mcp --indexed` clients, and eight definition-plus-references batches per
client. All 800 master/candidate answers matched the independent oracle. Both
builds made 80 freshness-proof attempts and 80 complete inventory scans per
cell; overlayfs does not support the retained journal.

| Metric | Master | Candidate | Paired-median change |
| --- | ---: | ---: | ---: |
| Ten attaches | 5.164 s | **5.043 s** | **−2.4%** |
| Attach CPU | 6.86 s | **6.73 s** | **−2.5%** |
| Batch p50 | **112.36 ms** | 115.39 ms | +5.3% |
| Batch p95 | 148.00 ms | 159.58 ms | **−1.4%** |
| Warm wall | **0.992 s** | 1.054 s | +2.5% |
| Warm CPU | **4.84 s** | 4.88 s | +1.5% |
| Steady PSS | 155.51 MiB | **155.08 MiB** | +0.3% |

The pooled candidate-to-master ratios were 102.7% at p50 and 107.8% at p95.
The fifth pair was unfavorable at both quantiles, including 122.3% at p95;
other pairs moved in both directions. This noise is retained rather than
discarded. The direct shared-gopls cohort establishes the applicable product
gate on the exact candidate:

| Metric | Candidate indexed batch | Shared gopls | Candidate / shared |
| --- | ---: | ---: | ---: |
| Ten attaches | **5.041 s** | 9.999 s | **50.4%** |
| Attach CPU | **6.73 s** | 38.17 s | **17.6%** |
| Batch p50 | **109.72 ms** | 112.54 ms | **97.5%** |
| Batch p95 | **150.80 ms** | 383.00 ms | **39.4%** |
| Warm CPU | **4.83 s** | 8.15 s | **59.3%** |
| Steady PSS | **155.41 MiB** | 2,621.07 MiB | **5.9%** |

All 800 candidate/shared answers were correct. The direct indexed rows again
recorded 80 scans for 80 warm requests, proving that the full-traversal Linux
mode checked the worktree on every request.

## Native saved-file keeper retention

The editor-attached path already reconciled source-only saves on its live LSP
session, but the disk-only native path did not implement the manager's snapshot
reconciler. A real source revision therefore closed every client transport,
delivered watched-file notifications, and then rebuilt the native keeper even
when only ordinary Go sources had changed.

The native session now sends the negotiated notifications, waits for a
`gopls/sessions` acknowledgement on the same LSP connection, validates that the
acknowledgement names the expected keeper, repeats the manager's final inventory
check, and publishes the successor generation on that keeper. Client MCP
transports are still reconnected so they cannot return a result from the old
generation. Changes to `go.mod`, `go.sum`, `go.work`, `go.work.sum`, selected
vendor trees, or local replacement configuration still take the full rebuild
and initial-load path.

A native integration test demonstrates the regression on the parent revision:
an ordinary saved source edit returns the right answer but replaces the keeper.
On the candidate, the same edit and creation of a new Go file return the right
answers while preserving the exact keeper object and advancing its generation.
Creating `go.sum` then proves the conservative boundary by replacing the
keeper. The test runs for sibling, ignored nested, and visible nested linked
worktrees.

The mandatory Linux main-table control used the production
`goplsd mcp --indexed` command, ten linked worktrees, eight simultaneous
definition-plus-references batches per agent, and five order-balanced pairs.
It compared exact master `6fc7079e433cc9ea0aca77928216caf91fe516ef` with the
candidate on overlayfs. The measured candidate binary was rebuilt from the
final product sources with the same SDK and flags and matched byte for byte.

| Metric | Master | Candidate | Paired-median change |
| --- | ---: | ---: | ---: |
| Ten attaches | **5.024 s** | 5.065 s | **-0.6%** |
| Attach CPU | **6.65 s** | 6.71 s | +0.5% |
| Batch p50 | 117.73 ms | **113.43 ms** | **-1.0%** |
| Batch p95 | 182.00 ms | **153.67 ms** | +2.7% |
| Warm wall | 1.063 s | **1.037 s** | **-2.6%** |
| Warm CPU | 5.03 s | **5.00 s** | 0.0% |
| Steady PSS | **154.19 MiB** | 155.71 MiB | +1.4% |

All 800 answers matched the independent oracle. Every cell recorded 80
checkout-proof attempts and 80 complete inventory scans, so the control did
not rely on the Linux event journal or omit per-request freshness checks. The
largest relevant paired-median ratio was 102.7%, below the frozen 110% issue
#44 regression ceiling. A first infrastructure attempt could not read natural
PSS through the container process-inspection policy; it was discarded before
reduction. The published series enabled the required narrow process-inspection
capability and contains complete PSS samples.

## Correctness and issue boundaries

Focused deterministic tests prove that the initial observation completes while
the semantic lane is occupied elsewhere, eight simultaneous callers share one
physical observation, and a document mutation during post-result I/O causes an
explicit `not_ready` response. The existing editor integration suite continues
to cover ordinary disk saves, missed notifications, disk changes during the
native fence, cancellation, reversion after a canceled fence, unsaved overlay
isolation, pinned sessions, and backend restart.

The module/profile coordinator and indexed path already implement the other
retained issue #52 responsibilities. The native keeper change does not add a
competing cache or scanner: it reuses the existing watch coordinator and the
qualified backend's ordering fence. Same-size writes with restored old
modification time are excluded by the owner-approved contract.

## Evidence and reproduction

- [Editor-attached raw observations](../research/qualification/results/editor-attached-agents-linux-amd64.json)
  and [validated summary](../research/qualification/results/editor-attached-agents-linux-amd64-summary.json)
- [Master/candidate main-table raw observations](../research/qualification/results/issue52-main-ab-linux-amd64.json)
  and [validated summary](../research/qualification/results/issue52-main-ab-linux-amd64-summary.json)
- [Candidate/shared-gopls raw observations](../research/qualification/results/issue52-main-direct-linux-amd64.json)
  and [validated summary](../research/qualification/results/issue52-main-direct-linux-amd64-summary.json)
- [Native keeper master/candidate raw observations](../research/qualification/results/issue52-native-keeper-ab-linux-amd64.json)
  and [validated summary](../research/qualification/results/issue52-native-keeper-ab-linux-amd64-summary.json)

The artifacts contain no local paths, login names, hostnames, Docker context,
or remote endpoint identifiers. Reproduce the target workload with
`scripts/scale_editor_attached_ab.py` and reduce it with
`scripts/scale_editor_attached_ab_report.py`. Reproduce the main A/B with
`scripts/scale_indexed_binary_ab.py --operation batch`, then run
`scripts/scale_indexed_binary_ab_report.py`. The direct control uses
`scripts/scale_indexed_mcp.py` with `--arms indexed-batch shared-gopls`, followed
by `scripts/scale_indexed_report.py`. For `golang/tools`, export
`GOPLSD_QUALIFICATION_MANIFEST=research/qualification/open-corpus.json` for each
driver and reducer invocation.
