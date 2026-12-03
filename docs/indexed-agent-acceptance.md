# Indexed ten-agent acceptance

## Decision

The saved-file indexed agent path meets all six criteria frozen in issue #44.
Performance optimization stops at this boundary. The supported workload is ten
agents in ten linked worktrees of one large repository, with no editor, using
production `goplsd mcp --indexed`. One retained shared gopls daemon is the
acceptance baseline; independent gopls processes are a reference control.

| Criterion | Required result | Measured result | Status |
| --- | --- | --- | --- |
| Memory | At least 30% below shared gopls | 96.8% lower on macOS; 96.2% lower on Linux | Pass |
| First correct result | No more than 110% of shared gopls for clean and diverged trees | Faster than shared gopls in both qualified scenarios | Pass |
| 10-to-11 CPU | At least 2x lower for an identical tree and a body edit | 4.6x to 8.5x lower across macOS and Linux | Pass |
| Definition plus references | One indexed batch p50 and p95 no more than 110% of two shared-gopls calls | 42.3% to 110.0% of shared gopls | Pass |
| Individual operations | Definition and references p95 no more than 300 ms at one and eight requests per agent | 168.55 to 263.27 ms across all eight cells | Pass |
| Differential correctness | Fresh, isolated, complete results or an explicit refusal | All supported cases match gopls; unsupported generic method references are refused | Pass |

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
| macOS arm64 | **goplsd indexed batch** | **430 MiB physical footprint** | **96.8% lower** |
| macOS arm64 | Shared gopls | 13,541 MiB physical footprint | baseline |
| macOS arm64 | Independent gopls | 24,043 MiB physical footprint | reference |
| Linux amd64 | **goplsd indexed MCP** | **503 MiB PSS** | **96.2% lower** |
| Linux amd64 | Shared gopls | 13,235 MiB PSS | baseline |
| Linux amd64 | Independent gopls | 23,117 MiB PSS | reference |

For clean identical worktrees, the qualified macOS cohort attached all ten
goplsd clients in 12.03 seconds, versus 54.58 seconds for shared gopls. For ten
worktrees changed in four existing packages plus one new package before attach,
the stricter fresh-daemon cohort took 48.82 seconds in goplsd versus 77.69
seconds in shared gopls. All first answers matched the independent oracle. The
diverged path ran one metadata job per worktree, so its win must not be described
as complete metadata-graph delta reuse.

## Incremental CPU for the eleventh worktree

Each process first kept ten worktrees warm and recorded a ten-worktree-only
background control. The measured phase then admitted an eleventh linked
worktree while the fixed background workload continued. CPU includes the owned
product tree and reaped descendants.

| Platform | Eleventh worktree | goplsd CPU | Shared-gopls CPU | goplsd / shared | Reduction |
| --- | --- | ---: | ---: | ---: | ---: |
| macOS arm64 | Identical | **5.33 s** | 40.68 s | **13.1%** | **7.6x lower** |
| macOS arm64 | Function-body edit | **8.50 s** | 40.97 s | **20.8%** | **4.8x lower** |
| Linux amd64 | Identical | **3.81 s** | 32.31 s | **11.8%** | **8.5x lower** |
| Linux amd64 | Function-body edit | **6.57 s** | 30.47 s | **21.6%** | **4.6x lower** |

The corresponding ten-only controls were 3.17 CPU-seconds for goplsd and 2.35
CPU-seconds for shared gopls on macOS, and 1.82 and 1.69 CPU-seconds on Linux.
They are retained separately and are not subtracted from a run that completed a
different number of requests.

## Definition plus references as one batch

The application task is one definition and its references for the same symbol.
The indexed arm sends both entries in one `goplsd_index_batch`; shared gopls
receives two LSP calls. Each cell contains five order-balanced process runs.

| Platform | Mode | p50 | p95 | goplsd / shared p50 | goplsd / shared p95 |
| --- | --- | ---: | ---: | ---: | ---: |
| macOS arm64 | **goplsd indexed batch** | **230.64 ms** | **343.95 ms** | **110.0%** | **69.4%** |
| macOS arm64 | Shared gopls, two calls | 209.75 ms | 495.91 ms | baseline | baseline |
| macOS arm64 | Independent gopls, two calls | 222.11 ms | 389.76 ms | reference | reference |
| Linux amd64 | **goplsd indexed batch** | **89.43 ms** | **192.59 ms** | **48.9%** | **42.3%** |
| Linux amd64 | Shared gopls, two calls | 182.89 ms | 455.47 ms | baseline | baseline |

The macOS values use the fully interleaved direct-control qualification. A
later five-pair indexed-only optimization reduced that indexed batch to 154.65
ms p50 and 215.63 ms p95, but it is not substituted into the acceptance ratio
because its direct controls were from a separate series.

The MCP description and runtime guide instruct agents to put related saved-file
queries into one batch. The batch validates the checkout once and answers both
operations from one immutable snapshot.

## Individual operation latency

These cells measure one production MCP operation at a time. The eight-request
workload submits eight simultaneous requests per agent; the one-request workload
submits one request per agent. The acceptance limit applies only to goplsd p95.
Direct gopls values are reported for context and are not a pass threshold.

### macOS arm64

| Operation and load | goplsd p50 / p95 | Shared gopls p50 / p95 | Independent gopls p50 / p95 |
| --- | ---: | ---: | ---: |
| Definition, 8 per agent | **157.08 / 216.68 ms** | 311.10 / 597.18 ms | 316.04 / 781.10 ms |
| References, 8 per agent | **163.11 / 215.18 ms** | 841.55 / 3,890.24 ms | 966.61 / 2,219.32 ms |
| Definition, 1 per agent | **162.50 / 168.55 ms** | 26.14 / 41.44 ms | 131.37 / 152.09 ms |
| References, 1 per agent | **165.91 / 191.17 ms** | 131.76 / 216.96 ms | 234.29 / 405.33 ms |

### Linux amd64

| Operation and load | goplsd p50 / p95 | Shared gopls p50 / p95 | Independent gopls p50 / p95 |
| --- | ---: | ---: | ---: |
| Definition, 8 per agent | **109.04 / 193.86 ms** | 390.69 / 641.35 ms | 103.73 / 183.46 ms |
| References, 8 per agent | **116.17 / 206.99 ms** | 777.68 / 1,623.43 ms | 327.89 / 608.50 ms |
| Definition, 1 per agent | **147.72 / 252.71 ms** | 31.29 / 60.78 ms | 21.15 / 31.46 ms |
| References, 1 per agent | **156.80 / 263.27 ms** | 144.41 / 225.49 ms | 62.81 / 77.09 ms |

The indexed path wins under concurrent fanout because calls for one worktree
can join one checkout-proof cohort and immutable lookups do not occupy the
native-work slot. A single warm definition remains much faster through direct
gopls. That is an explicit product tradeoff, not a failed acceptance criterion.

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
