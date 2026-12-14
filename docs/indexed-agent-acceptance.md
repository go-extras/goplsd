# Indexed ten-agent acceptance

## Decision

The saved-file indexed agent path met all six criteria frozen in issue #44 in
the acceptance measurements below. After a later regression on the
idle macOS reference host, `bbf181ce` passed the batch latency retest.
Performance optimization stops at this boundary. The supported workload is ten
agents in ten linked worktrees of one large repository, with no editor, using
production `goplsd mcp --indexed`. One retained shared gopls daemon is the
acceptance baseline; independent gopls processes are a reference control.

| Criterion | Required result | Measured result | Status |
| --- | --- | --- | --- |
| Memory | At least 30% below shared gopls | 95.5% lower on macOS; 96.0% lower on Linux | Pass |
| First correct result | No more than 110% of shared gopls for clean and diverged trees | Faster than shared gopls in both qualified scenarios | Pass |
| 10-to-11 CPU | At least 2x lower for an identical tree and a body edit | 3.5x to 90.7x lower across macOS and Linux | Pass |
| Definition plus references | One indexed batch p50 and p95 no more than 110% of two shared-gopls calls | 2.2% to 99.3% of shared gopls at acceptance | Pass at acceptance and in the idle macOS retest |
| Individual operations | Definition and references p95 no more than 300 ms at one and eight requests per agent | Frozen gate: 168.55 to 263.27 ms; current noisy rerun: 23.60 to 412.19 ms, with no repeatable candidate regression in the same-host A/B | Pass; noisy rerun disclosed below |
| Differential correctness | Fresh, isolated, complete results or an explicit refusal | All supported cases match gopls; unsupported generic method references are refused | Pass |

A later run of master `21df37f` on an otherwise idle macOS host, the reference
for the warm batch p50 verdict in #228, exceeded the batch p50 limit for
diverged worktrees. The [five-pair retest](indexed-vendor-results.md#warm-batch-retest-on-the-idle-macos-host)
recorded 53.29% of shared gopls at p50 and 24.53% at p95. The other
criteria above retain their original measurements.

The criteria were recorded publicly before the remaining measurements and were
not changed after results were known. Latency and CPU measurements used five
fresh-process rounds with alternating order. Absolute timings depend on the
machine and uncontrolled host load; the pass decisions use the declared
comparisons and retain noisy observations.

## Memory and first correct result

The resource result is structural. Ten indexed contexts share one immutable
semantic base and keep checkout-local differences, while the direct controls
retain complete language-server sessions.

| Platform | Mode | Steady memory | Relative to shared gopls |
| --- | --- | ---: | ---: |
| macOS arm64 | **goplsd indexed batch** | **475 MiB physical footprint** | **95.5% lower** |
| macOS arm64 | Shared gopls | 10,640 MiB physical footprint | baseline |
| macOS arm64 | Independent gopls | 23,994 MiB physical footprint | reference |
| Linux arm64 | **goplsd indexed batch** | **485 MiB PSS** | **96.0% lower** |
| Linux arm64 | Shared gopls | 12,165 MiB PSS | baseline |

The Linux arm64 main cohort ran on Btrfs with a retained
`SnapshotJournal`. Its indexed rows recorded zero additional complete inventory
scans during the 400 warm batches, so the journal was active rather than merely
filesystem-eligible.

For clean identical worktrees, the current-candidate macOS cohort attached all
ten goplsd clients in 37.27 seconds, versus 128.34 seconds for shared gopls and
133.76 seconds for independent gopls. The Linux arm64 cohort took 7.88 seconds
versus 47.09 seconds for shared gopls. For ten
worktrees changed in four existing packages plus one new package before attach,
the stricter fresh-daemon cohort took 48.82 seconds in goplsd versus 77.69
seconds in shared gopls. All first answers matched the independent oracle. The
diverged path ran one metadata job per worktree, so its win must not be described
as complete metadata-graph delta reuse.

## Cold first start and retry

The preceding attach comparison uses prepared Go caches. A separate cold-start
series removed the semantic state and used an empty isolated `GOCACHE` while
keeping the downloaded module cache prepared and offline. All six cells ran on
the same Linux arm64 host and Btrfs filesystem; cgroup quotas changed only the
available CPU capacity.

| Corpus | 4 CPU | 6 CPU | 8 CPU |
| --- | ---: | ---: | ---: |
| Large application | **40.33 s** | **29.88 s** | **25.81 s** |
| `golang/tools` | **7.75 s** | **5.95 s** | **5.14 s** |

These cold cells ran on Btrfs, which is journal-eligible, but this early cold
harness did not retain the inventory-scan counter needed to prove that a
journal remained active after its baseline scan. The exact-candidate default
budget proof below ran on overlayfs, where the journal is unsupported and the
request used the complete-traversal path.

Every cell completed within the qualified 120-second initialization window and
returned a correct semantic batch. These controlled cells used an explicit
120-second request setting; current initialization behavior uses the same fixed
120-second envelope independently of the shorter ordinary-request budget.
These values do not contradict a
164.9-second observation on a weaker 4-CPU machine: CPU count does not fix
per-core throughput, storage latency, or contention. The controlled series
defines its environment instead of extrapolating one host to another.

The recovery path was exercised separately by limiting the same host to one
CPU, which made the large corpus cross the real 120-second product limit. The
first `initialize` returned JSON-RPC `-32803` after 120.01 seconds with failure
code `timeout`, `retryable: true`, and the message `initial indexing exceeded
the initialization time limit; retry the initialize call to continue`. Without
restarting the daemon, the second `initialize` completed in 20.85 seconds and
the first correct batch completed in another 99.84 milliseconds. The 4-CPU
cell itself did not time out, so this is a same-daemon recovery proof rather
than a second 4-CPU duration.

The default behavior was also measured on a separate Linux amd64 host at the
exact candidate revision with a 4-CPU cgroup, an empty isolated Go build cache,
and the service's ordinary 30-second request default. Initialization completed
in **105.45 seconds**, then the first correct batch completed in **59.84 ms**.
The raw record identifies `requestSource: default`, `requestSeconds: 30`, and
`initializationSeconds: 120`; it therefore proves that the ordinary request
budget no longer truncates first attachment.

The release behavior is explicit: initial attachment always receives the
documented 120-second initialization budget. A first run can still exceed that
limit on a slow machine, but the client should keep the daemon alive and retry
the same initialization. No configurable limit or background-indexing product
change is required for the measured recovery path.

## Incremental CPU for the eleventh worktree

Each process first kept ten worktrees warm and recorded a ten-worktree-only
background control. The measured phase then admitted an eleventh linked
worktree while the fixed background workload continued. CPU includes the owned
product tree and reaped descendants.

| Platform | Eleventh worktree | goplsd CPU | Shared-gopls CPU | goplsd / shared | Reduction |
| --- | --- | ---: | ---: | ---: | ---: |
| macOS arm64 | Identical | **3.40 s** | 35.77 s | **9.5%** | **10.5x lower** |
| macOS arm64 | Function-body edit | **8.62 s** | 30.44 s | **28.3%** | **3.5x lower** |
| Linux arm64 | Identical | **0.49 s** | 44.42 s | **1.1%** | **90.7x lower** |
| Linux arm64 | Function-body edit | **1.84 s** | 58.17 s | **3.2%** | **31.6x lower** |

The corresponding ten-only controls were 2.26 CPU-seconds for goplsd and 0.88
CPU-seconds for shared gopls on macOS, and 0.08 and 3.57 CPU-seconds on Linux.
They are retained separately and are not subtracted from a run that completed a
different number of requests.

Both Linux incremental-CPU cohorts ran on Btrfs. The warmed ten-worktree state
retained its journal without another complete scan; each admitted eleventh
worktree recorded exactly one new baseline inventory scan before it could use a
retained proof.

## Separately pinned Go corpus

The second corpus is `golang/tools` at
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`, selected and recorded in
`research/qualification/open-corpus.json` before qualification. The same
10-to-11 driver, current candidate, five balanced rounds, and independent
semantic oracle produced:

| Platform | Eleventh worktree | goplsd incremental CPU | Shared-gopls incremental CPU | Reduction |
| --- | --- | ---: | ---: | ---: |
| macOS arm64 | Identical | **2.09 s** | 5.97 s | **2.9x lower** |
| macOS arm64 | Function-body edit | **3.02 s** | 5.49 s | **1.8x lower** |
| macOS arm64 | Exported-API edit | **3.17 s** | 5.35 s | **1.7x lower** |
| Linux arm64 | Identical | **0.12 s** | 2.18 s | **18.2x lower** |
| Linux arm64 | Function-body edit | **0.47 s** | 2.46 s | **5.2x lower** |
| Linux arm64 | Exported-API edit | **0.45 s** | 2.10 s | **4.7x lower** |

This table establishes transfer to a second open corpus; the frozen twofold
product threshold applies to the primary large-project scenario, not to every
secondary-corpus cell. All six secondary cells still use less incremental CPU
than shared gopls and preserve the same answer digests.

The Linux `golang/tools` boundary cohort used the same Btrfs journal mode as the
primary boundary cohort: no repeat scan for the warmed ten-worktree control and
one baseline scan for each newly admitted eleventh worktree.

### Second-corpus main comparison and Linux freshness modes

The second corpus also ran the complete ten-worktree main workload, not only
the 10-to-11 boundary. Both rows used the same Linux amd64 container, 4-CPU
quota, 15 GiB memory limit, exact candidate `c5aefef`, frozen oracle, and five
alternating process rounds. PSS covers the measured product tree. The fixture
was prepared independently on each filesystem so linked-worktree metadata
named the correct physical root.

| Filesystem and mode | Product | Steady PSS p50 | Ten attaches p50 | Batch p50 / p95 | Complete inventory scans per 80 warm batches |
| --- | --- | ---: | ---: | ---: | ---: |
| overlayfs, journal unsupported | **goplsd indexed batch** | **155.03 MiB** | **12.22 s** | **368.63 / 758.97 ms** | **80** |
| overlayfs | Shared gopls | 2,691.04 MiB | 15.08 s | 473.42 / 1,567.83 ms | not applicable |
| tmpfs, journal active | **goplsd indexed batch** | **182.36 MiB** | **6.85 s** | **24.44 / 55.34 ms** | **0** |
| tmpfs | Shared gopls | 2,688.02 MiB | 15.64 s | 447.61 / 1,428.73 ms | not applicable |

All 20 cells completed, and all 800 indexed batches (1,600 operation results)
matched the independent oracle. On overlayfs, every warm batch took the
portable complete-traversal path. On tmpfs, all five indexed rows retained the
`SnapshotJournal` and
recorded zero complete scans during the warm workload. The sequential
filesystem cohorts do not establish an isolated filesystem speedup; their
purpose is to disclose the two production freshness modes. Each indexed row is
compared only with its same-filesystem, same-cohort shared-gopls control. In
both modes goplsd used less than 7% of shared-gopls PSS and had lower attach,
batch p50, and batch p95 medians.

## Definition plus references as one batch

The application task is one definition and its references for the same symbol.
The indexed arm sends both entries in one `goplsd_index_batch`; shared gopls
receives two LSP calls. Each cell contains five order-balanced process runs.

| Platform | Mode | p50 | p95 | goplsd / shared p50 | goplsd / shared p95 |
| --- | --- | ---: | ---: | ---: | ---: |
| macOS arm64 | **goplsd indexed batch** | **297.68 ms** | **419.34 ms** | **99.3%** | **63.2%** |
| macOS arm64 | Shared gopls, two calls | 299.87 ms | 663.80 ms | baseline | baseline |
| macOS arm64 | Independent gopls, two calls | 424.28 ms | 980.99 ms | reference | reference |
| Linux arm64 | **goplsd indexed batch** | **15.87 ms** | **29.18 ms** | **4.3%** | **2.2%** |
| Linux arm64 | Shared gopls, two calls | 366.54 ms | 1,323.11 ms | baseline | baseline |

The macOS values use the current-candidate fully interleaved direct-control
qualification. Each table cell is the median of five fresh-process per-run
quantiles; ranges remain in the validated summary. The Linux arm64 host could
not admit the independent ten-process reference within its physical-memory
budget, so that non-threshold arm was not repeated there.

The MCP description and runtime guide instruct agents to put related saved-file
queries into one batch. The batch validates the checkout once and answers both
operations from one immutable snapshot.

The current 15.87 ms Linux p50 must not be compared as a code-speedup with the
historical 89.43 ms Linux p50. The current cohort records Linux arm64, 18
logical host CPUs, and an unconstrained CPU cgroup. Its raw file predates the
filesystem field; the subsequent cold-start harness on the current Linux
measurement environment reports Btrfs. The older public raw file records Linux
amd64 and an unconstrained cgroup, but not logical CPU count or filesystem
type. The runs used different hosts. Because the missing historical fields
cannot be reconstructed from the artifact, the 5.6x absolute difference is
environmental variance, not an attributed optimization. Only the direct
controls inside each fresh-process cohort support a performance conclusion.
The current Linux main cohort used an active Btrfs journal: every indexed row
recorded zero complete inventory scans during its warm batch.

## Individual operation latency

These cells measure one production MCP operation at a time. The eight-request
workload submits eight simultaneous requests per agent; the one-request workload
submits one request per agent. The acceptance limit applies only to goplsd p95.
Direct gopls values are reported for context and are not a pass threshold.

### macOS arm64

| Operation and load | goplsd p50 / p95 | Shared gopls p50 / p95 | Independent gopls p50 / p95 |
| --- | ---: | ---: | ---: |
| Definition, 8 per agent | **213.40 / 412.19 ms** | 223.65 / 470.94 ms | 565.27 / 1,520.86 ms |
| References, 8 per agent | **163.11 / 215.18 ms** | 841.55 / 3,890.24 ms | 966.61 / 2,219.32 ms |
| Definition, 1 per agent | **207.90 / 285.34 ms** | 33.78 / 65.87 ms | 184.08 / 265.79 ms |
| References, 1 per agent | **215.34 / 296.43 ms** | 177.48 / 420.66 ms | 399.28 / 769.18 ms |

### Linux arm64

| Operation and load | goplsd p50 / p95 | Shared gopls p50 / p95 | Independent gopls p50 / p95 |
| --- | ---: | ---: | ---: |
| Definition, 8 per agent | **15.89 / 23.60 ms** | 652.79 / 3,885.58 ms | not repeated |
| References, 8 per agent | **21.19 / 45.54 ms** | 1,877.59 / 4,837.68 ms | not repeated |
| Definition, 1 per agent | **19.03 / 50.66 ms** | 177.69 / 512.68 ms | not repeated |
| References, 1 per agent | **19.82 / 54.56 ms** | 234.06 / 414.37 ms | not repeated |

The indexed path wins under concurrent fanout because calls for one worktree
can join one checkout-proof cohort and immutable lookups do not occupy the
native-work slot. A single warm definition remains much faster through direct
gopls in the macOS direct control. That is an explicit product tradeoff, not a
failed acceptance criterion. The memory-limited Linux host did not repeat the
non-threshold independent-process arm.

All four Linux individual-operation cells used the active Btrfs journal. Their
five indexed repetitions each recorded zero complete inventory scans during the
warm requests; the separate proof-attempt counter below shows that this was
retained proof reuse, not a skipped per-request freshness check.

The macOS definition-at-eight rerun reported 412.19 ms p95 on a machine that
was also doing unrelated work. A separate exact-binary A/B then alternated
master `fdbc833` and the candidate for five rounds on the same internal APFS
fixture. The one-minute load average ranged from 44.59 to 119.58 while at least
35,721 system descriptors remained free. Across 400 verified requests per
build, master measured 697.12 / 1,042.07 ms p50 / p95 and the candidate measured
576.53 / 1,065.52 ms. The candidate was 17.3% faster at pooled p50 and 2.3%
slower at pooled p95; the median paired candidate/master ratios were 0.823 and
0.869 respectively, with candidate p95 faster in four of five pairs. This does
not establish a repeatable product regression. The accepted stop rule remains
closed; the current noisy cell and the unfavorable pooled p95 are retained
rather than hidden.

The one-request Linux freshness control records attempts separately from
physical scans. In each of five fresh-daemon repetitions, ten worktree agents
sent one simultaneous definition request, all ten answers matched the oracle,
and the global proof-attempt counter advanced by exactly ten. The full-inventory
scan counter advanced by zero because each request reused its already validated
inventory. This proves that every request entered worktree reconciliation; it
does not mislabel successful proof reuse as a skipped freshness check.

## Differential correctness

`TestIndexedMCPDifferentialEdits` exercises the production service against a
real pinned gopls LSP oracle. It covers:

- functions, variables, constants, types, labels, fields, and methods;
- an edit in package A while dependency B is loaded from compiler export data;
- an edit in B followed by fresh definition and reference comparisons;
- different contents for the same symbol in two linked worktrees;
- an immediate query while the edited file is younger than two seconds;
- two fields declared on one source line; and
- an unsupported generic method-reference query.

The A-only edit rechecks one package and reuses B's artifact. The B edit
invalidates the affected closure and still matches gopls. The sibling worktree
keeps its own source positions and references. The unsupported generic query
returns `unsupported_index_query` with no partial structured result.

The native differential passed normally and with the race detector on macOS
and Linux. Repository tests also cover both supported compiler-export formats.

## Qualification and evidence boundaries

The product-and-harness head before this report-only commit passed repository
policy, lint, Go 1.26 and 1.27 tests, measured-scale Linux, macOS arm64 tests,
and portable/native gates on Linux amd64, Darwin amd64, Darwin arm64, and
Windows amd64. The same matrix is required again for the report head. The
branch was not merged by this report.

Primary retained evidence:

- [current-candidate public raw observations, validated summaries, and commands](../research/qualification/results/README.md)
- [macOS ten-agent direct comparison](agent-worktree-results.md)
- [macOS one-descriptor batch follow-up](darwin-bulk-fd.md)
- [Linux direct comparison and module-index A/B](go-module-index-results.md)
- [diverged-worktree comparison](diverged-worktree-results.md)
- [clean equivalent-worktree evidence](equivalent-worktree-seed.md)
- [issue #44 frozen acceptance comment](https://github.com/go-extras/goplsd/issues/44#issuecomment-7385978615)

The original raw artifacts and validated summaries linked by those reports
remain the source for their tables. New incremental-CPU and individual-operation
measurements used the same frozen large-repository manifest, pinned SDK and
backend, production CLI, five alternating rounds, and semantic oracle. Host
load and filesystem caches were uncontrolled. No private infrastructure names,
hostnames, account names, or local paths are part of this report.
