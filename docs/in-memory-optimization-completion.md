# In-memory optimization completion

**Gate status: PASS for the supported in-memory indexed agent slice.**
Persistent-cache storage research and implementation have not started. This
report does not claim native gopls feature parity, a theoretical optimum, or a
mathematical proof that memory can never grow.

## Decision boundary

Issue #44 fixes the product stopping rule. The qualified task is ten agents in
ten linked worktrees of one large repository, no editor, production
`goplsd mcp --indexed`, and a retained shared-gopls daemon as the primary
control. Its six memory, first-answer, incremental-CPU, batched-latency,
individual-operation, and correctness criteria pass in the
[indexed agent acceptance report](indexed-agent-acceptance.md). Further product
optimization is out of scope unless the product returns a wrong answer, shows
unbounded memory growth, or regresses one of those six criteria.

The original issue #55 text predates the accepted freshness contract. A stable
file is unchanged when its modification time and size match; files younger than
two seconds are read again; restoring both old values is unsupported. Every
latest request reconciles its own worktree. macOS and Windows filesystem events
only start eager work. On supported Linux filesystems, the fail-closed
`SnapshotJournal` may retain the proof established by a complete scan; any
coverage loss or invalidation falls back to another complete traversal.
Dependencies and the SDK are observed on attach and after a `go.mod`, `go.sum`,
or `go.work` change. This report does not reopen those decisions.
The corresponding owner-policy wording has been proposed in
[#51](https://github.com/go-extras/goplsd/issues/51#issuecomment-7399717871)
and
[#55](https://github.com/go-extras/goplsd/issues/55#issuecomment-7399717355)
without editing either issue.

## Causal and integrated results

The frozen #49 experiment established causality using the same prototype with
sharing disabled and enabled. Across five pairs, sharing reduced ten-worktree
PSS by 85.7–86.3% and incremental 10-to-11 CPU by 86.9–87.0%. An identical
eleventh worktree skipped 9,222 parses and 2,044 type checks. Function-body and
API edits rebuilt the justified package closure rather than the complete graph.
The [shared-index report](shared-index-results.md#reuse-on-and-off-in-the-same-binary)
retains raw observations and exact commands.

The integrated production path then passed the direct controls below. Memory is
the natural total product tree: physical footprint on macOS and PSS on Linux.
CPU includes owned descendants. Every latency cell is semantically verified.

| Dimension | macOS arm64 | Linux | Direct-control interpretation |
| --- | ---: | ---: | --- |
| Ten-context steady memory | 475 MiB | 485 MiB | 95.5% and 96.0% below shared gopls |
| Clean ten-context first results | 37.27 s | 7.88 s | 3.44x and 5.98x faster than shared gopls |
| Diverged ten-context first results | 48.82 s | retained in platform report | Faster than shared gopls; one metadata job per tree |
| Identical 10-to-11 CPU | 3.40 s | 0.49 s | 10.5x and 90.7x below shared gopls |
| Body-edit 10-to-11 CPU | 8.62 s | 1.84 s | 3.5x and 31.6x below shared gopls |
| Definition + references batch p50 / p95 | 297.68 / 419.34 ms | 15.87 / 29.18 ms | 99.3% / 63.2% and 4.3% / 2.2% of shared gopls |
| Individual indexed operation p95 | 215.18–412.19 ms in the current noisy rerun | 23.60–54.56 ms | Frozen gate passed; exact same-host A/B found no repeatable candidate regression |

The accepted task-level result does not hide the single-call tradeoff. In the
current macOS direct control, one definition per agent was 207.90 ms p50 through
the indexed path versus 33.78 ms through shared gopls. In the current Linux
arm64 cohort the direction reversed: 19.03 ms versus 177.69 ms. Users needing
one native lookup, predictable native semantics, or broader features should
choose ordinary `goplsd mcp`; related definition/reference work should be sent
in one indexed batch. Absolute cross-host latency is not a product comparison.

The current macOS definition-at-eight cell exceeded the frozen absolute gate
at 412.19 ms p95. The required same-host control alternated exact master
`fdbc833` and candidate binaries on the same internal APFS fixture for five
rounds. Candidate pooled p50 was 17.3% faster and pooled p95 was 2.3% slower;
the median paired candidate/master p50 and p95 ratios were 0.823 and 0.869, and
candidate p95 was faster in four of five pairs. Host load ranged from 44.59 to
119.58. That mixed result does not establish a product regression, so the
owner's stopping rule does not authorize another optimization cycle. The raw
A/B and the unfavorable pooled p95 are retained in the evidence map.

## Cold first-run boundary

The semantic index is not persistent, so cold initialization is part of the
release behavior rather than an excluded benchmark. With an empty isolated Go
build cache and a prepared offline module cache on one Linux arm64/Btrfs host,
the large corpus initialized in 40.33, 29.88, and 25.81 seconds at 4, 6, and 8
CPU. `golang/tools` initialized in 7.75, 5.95, and 5.14 seconds. A separate
weak 4-CPU observation of 164.9 seconds establishes that core count alone does
not predict the result.

Current initial attachment uses the fixed 120-second initialization envelope
independently of the default 30-second budget for ordinary requests. The real
120-second limit was crossed under a 1-CPU quota on the measured host.
The first request returned a structured retryable timeout at 120.01 seconds;
the same-daemon retry initialized in 20.85 seconds and returned its first
verified batch in another 99.84 milliseconds. The controlled 4-CPU cell itself
finished inside the limit. The supported recovery is therefore to keep the
daemon alive and retry `initialize`, not to restart or to claim that every
4-CPU machine fits the budget. The public raw cells and exact commands are in
the [qualification evidence map](../research/qualification/results/README.md).

## Second corpus and service lifecycle

The second corpus was frozen before qualification in
`research/qualification/open-corpus.json`: `golang/tools` at
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`, BSD-3-Clause, using a cross-package
`packages.Load` definition/reference query. It includes identical,
function-body, and exported-API variants.

Five order-balanced rounds on each measured platform preserved ten active
contexts and a ten-context background control while adding the eleventh. The
macOS indexed incremental medians were 2.09 CPU-seconds for an identical
worktree, 3.02 for a body edit, and 3.17 for an API edit, versus 5.97, 5.49, and
5.35 CPU-seconds through shared gopls. The Linux arm64 medians were 0.12, 0.47,
and 0.45 CPU-seconds versus 2.18, 2.46, and 2.10 CPU-seconds. The indexed
structural graph estimate increased by 64 KiB in each macOS scenario. An
identical add performed no metadata job or type check. The selected edits each
ran one metadata job and 35 type checks. The macOS first-correct medians were
1.20, 3.24, and 3.62 seconds respectively. The raw observations retain every
range, background request, semantic digest, and service counter.

The sustained current-candidate workload opens ten agents and one editor,
closes every agent, reopens them, continuously changes all ten worktrees, checks
every answer and generation, samples natural memory, idles for 15 minutes, and
then verifies all agents and the unsaved editor overlay again.

Published-version coverage is independent of event delivery. The
[indexed read tests](../internal/manager/indexed_read_test.go) prove that a
pinned immutable snapshot performs no latest-input observation, remains
stable while owned, and is refused after retirement. The native editor/indexed
[integration test](../internal/service/editor_native_test.go) verifies the same
transition through the public tool while an unsaved editor overlay remains
isolated.

Both current-candidate sustained runs completed the same lifecycle and
correctness checks:

| Platform | Edit phase | Correct edits | Natural memory at start | At edit-phase end | After 15-minute idle | Retained graph, start / end | Result |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| macOS arm64 | 7,201.08 s | 6,359 | 1,087.42 MiB physical footprint | 831.01 MiB | 749.11 MiB | 640 / 640 KiB | Pass |
| Linux arm64 | 7,200.76 s | 6,427 | 1,015.45 MiB PSS | 567.45 MiB | 432.94 MiB | 640 / 640 KiB | Pass |

Every edit was distributed across the ten linked worktrees and followed by a
correct indexed answer at the accepted generation. Both runs retained the
unsaved editor overlay, closed all ten agents without closing the editor,
reopened all ten agents, and verified the same topology after idle. The late
linear fits were positive (56.58 MiB/hour on macOS and 48.92 MiB/hour on
Linux), while the whole-run macOS fit was negative and both end and post-idle
measurements were substantially below their starts. Together with the flat
retained-graph counter, this is oscillation rather than a reproducible
monotonic retention signal in the measured window. The raw samples and reducer
outputs are retained under `research/qualification/results`; a finite run does
not prove that growth is impossible outside its observed workload.

During sustained edits, one eager editor filesystem reconciliation exceeded
the normal 30-second request budget. The editor session and unsaved overlay
survived, the subsequent checks remained correct, and the retry is now visible
as an `editor_reconciliation_timeout` warning instead of being silent. The
production-stage attribution is reported in
[Editor reconciliation stage attribution](editor-reconciliation-investigation.md):
the native synchronization fence after `workspace/didChangeWatchedFiles`
dominates every observed timeout on macOS and Linux. This qualification does
not weaken per-request freshness or claim that the slow advisory poll was
fixed.

## Freshness recovery, cache format, and rollback

The saved-file request remains the recovery boundary when eager filesystem
notifications are missing. A Linux journal that loses coverage, overflows, or
observes an invalidation fails closed to a complete scan rather than accepting
the retained proof. The [indexed polling tests](../internal/manager/indexed_poll_test.go)
change a file without publishing an idle-poll update, confirm that status still
exposes the last accepted generation, and then prove that the next indexed
request discovers the bytes and advances the generation. The companion
pinned-read test proves that a historical request does not reinterpret newer
dependency state.

There is no persistent semantic-index format in this release. Semantic
generations and their package artifacts are process-owned memory, so a process
restart cannot load stale index bytes from an older binary; it reconstructs the
index from the accepted source and profile inputs. This is deliberate and does
not start the phase-4 storage work excluded by issue #55.

The user-facing registry and installed daemon versions do persist. The focused
[lifecycle](../internal/userdaemon/lifecycle_test.go) and
[recovery](../internal/userdaemon/recovery_test.go) tests prove that an
immutable update can roll back while preserving the registry, a failed
activation restores the previous working version, and an interrupted activation
recovers the last valid installation. The [registry migration
tests](../internal/project/registry_test.go) also prove that corrupt or
future-format input is rejected without rewriting its accepted bytes. These
tests cover recoverable user state; they do not imply persistence of the
in-memory semantic index.

## Attribution by subsystem

| Area | Completed result | Remaining cost or boundary |
| --- | --- | --- |
| Metadata and freshness | Clean siblings reuse the verified graph; diverged trees load independently; latest requests reconcile their own source scope; dependencies and SDK are pinned between configuration changes. | The required worktree inventory remains on every latest request. It is product policy, not event trust or a persistence candidate. |
| Incremental computation | Unchanged package artifacts skip parse/type-check; body edits retain importers when export data is unchanged; changed dependencies rebuild the affected closure. | A diverged initial attach still performs metadata discovery for that tree. |
| Representation and lookup | Dense symbol IDs, compact occurrences/postings, immutable package artifacts, fields and methods, and checkout-local rebinding are in production. | Generic method reference sets that cannot be proven complete fail explicitly. |
| Ownership and retention | Generations are immutable, readers pin delivery, replacements are pruned, contexts close/reopen, and service counters expose artifacts, retained graph bytes, queues, and clients. | The two-hour natural-memory observations passed; their finite duration remains the evidence boundary. |
| Concurrency | Related batch entries share one generation and one checkout proof; simultaneous requests for one worktree join a proof cohort; independent worktrees remain isolated. Five Linux controls each recorded ten proof attempts for ten one-request agents while reusing the validated inventories. | Direct gopls can still win a single warm request. |
| Full daemon | Production MCP IPC, the broker, launchers, editor LSP, native backend, children, cancellation, and cleanup are included where applicable. | Native tools outside the indexed slice intentionally retain native sessions and their resource cost. |

## Completion questions

1. **What unnecessary computation remains?** No reproducible high-impact work
   remains inside the accepted task. The source reconciliation on each latest
   request is required by the owner policy. Unsupported operations use native
   gopls instead of duplicating its full feature set in the index.
2. **What memory is duplicated across related worktrees?** Checkout inventories,
   generation metadata, client state, and changed package deltas are local.
   Immutable package artifacts, export data, and the base semantic graph are
   shared by verified content.
3. **What does the eleventh worktree cost?** The direct CPU figures are above.
   On the second corpus the retained graph estimate grew by 64 KiB; the natural
   ten-context memory result is reported separately because the boundary CPU
   series did not manufacture a marginal RSS subtraction. The identical add
   used no metadata/type-check work; body/API variants ran one metadata job and
   35 type checks. Its first verified pair took 1.20, 3.24, and 3.62 seconds
   respectively on the current macOS series.
4. **Which bottlenecks dominate?** Required checkout reconciliation dominates a
   warm indexed call; metadata and affected-package analysis dominate diverged
   attach. The semantic lookup itself is small. A native single request avoids
   the index's validation trade-off and can be faster.
5. **Why is more in-memory optimization not justified now?** The frozen product
   gates pass, remaining limitations are explicit, and further work would
   optimize outside the accepted user task or weaken freshness. The stopping
   rule permits reopening only for wrong results, unbounded retention, or a
   measured regression.
6. **Is the daemon ready to add persistence without preserving known waste?**
   Yes for the supported in-memory slice: both current-candidate sustained runs
   passed correctness, lifecycle, idle-retention, and natural-memory checks.
   This establishes the in-memory gate; it does not authorize persistent
   storage work.
7. **What could persistence eliminate that memory work cannot?** Only rebuild
   and rehydration after complete daemon termination, subject to independently
   proving the same source/profile/dependency identity. It cannot remove the
   per-request worktree reconciliation contract or make unsupported semantics
   complete.

## Gate conclusion

**PASS.** The current candidate completed the required sustained macOS and
Linux observations without a reproducible unbounded-memory signal, retained
correct answers through continuous edits in all ten worktrees, preserved the
editor overlay through agent close/reopen, and recovered the full topology
after idle. The public raw observations and summaries make the finite
measurement boundary explicit.

Phase 4 storage evaluation is deliberately not started. This PASS means that
the supported in-memory slice is ready for an independently authorized storage
study; it does not select a database or approve production persistence.
