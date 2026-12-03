# One descriptor per Darwin bulk directory

## Outcome

The Darwin request verifier no longer opens every nested directory twice. It
keeps one descriptor per active recursion level and uses that descriptor for
the APFS bulk cursor, child `openat` calls, and the final directory fence.
Across five paired ten-agent product runs, warm p50 fell by **28.0%**, p95 by
**30.0%**, process-tree CPU by **29.1%**, and wall time by **31.1%**.

![One descriptor per APFS bulk directory](scale-figures/darwin-bulk-fd.svg)

This changes how the exact inventory is executed, not what it proves. Each
request still checks complete directory membership, modification time and size
for every stable selected file, the two-second young-file boundary, and
before/after directory state. Any unsupported record or failed native check
rejects the native proof and runs the portable verifier for the whole subtree.

## Confirmed hot path

An integrated CPU profile of the exact baseline used the same ten linked
worktrees and 32-round saved-file workload as the product comparison. Of 37.66
sampled CPU-seconds:

| Production path | Sampled CPU | Share |
| --- | ---: | ---: |
| Complete reuse validation | 27.10 s | 72.0% |
| Deep APFS bulk verification | 13.22 s | 35.1% |
| Safe nested directory opens | 12.36 s | 32.8% |
| Deep APFS record reads | 7.93 s | 21.1% |

The fixture contained 1,241 eligible directories, and all 1,241 used the deep
bulk path. The baseline first opened an `os.Root` for a child and then opened a
second stream descriptor solely for `getattrlistbulk`. The profile attributed
11.46 CPU-seconds to the safe open and another 5.23 CPU-seconds to the second
open. MCP framing, JSON, and semantic lookup together consumed less than 0.3
CPU-seconds. This made removing directory operations a substantially larger
opportunity than rewriting protocol or index code.

The profile used temporary instrumentation and is attribution evidence rather
than a control timing run. The paired measurements below contain no profiling.

## Five paired product runs

Every arm used ten linked worktrees, ten saved-file agent clients, no editor,
and 32 concurrent definition-plus-references batches per worktree. Run order
alternated between the exact PR #89 binary and the candidate. Each variant
returned 1,700 query pairs that matched the frozen independent oracle.

| Metric | PR #89 baseline | Candidate | Change |
| --- | ---: | ---: | ---: |
| Warm p50 | 214.74 ms (197.73–227.67) | **154.65 ms (134.36–159.75)** | **−28.0%** |
| Warm p95 | 308.11 ms (301.56–324.63) | **215.63 ms (201.82–219.77)** | **−30.0%** |
| Warm wall time | 7.327 s (6.642–7.419) | **5.052 s (4.557–5.266)** | **−31.1%** |
| Warm process-tree CPU | 31.310 s (27.706–31.891) | **22.202 s (19.341–22.970)** | **−29.1%** |
| Aggregate attach | 12.611 s (11.860–12.863) | 12.606 s (12.360–21.791) | −0.0% |
| Attach process-tree CPU | 19.546 s (18.813–19.816) | **18.769 s (18.649–19.361)** | **−4.0%** |
| Steady physical footprint | 440.99 MiB (388.99–455.40) | 452.63 MiB (446.21–462.29) | +2.6% |
| Sampled peak | 456.58 MiB (417.35–490.00) | 453.10 MiB (450.51–475.33) | −0.8% |

Warm p50, p95, wall time, and CPU improved in all five pairs. Their paired
changes were:

| Pair | Warm p50 | Warm p95 | Warm wall | Warm CPU |
| ---: | ---: | ---: | ---: | ---: |
| 1 | −27.7% | −35.6% | −31.7% | −29.9% |
| 2 | −29.8% | −32.5% | −29.0% | −28.0% |
| 3 | −30.3% | −28.0% | −30.2% | −28.6% |
| 4 | −29.7% | −30.0% | −30.1% | −28.3% |
| 5 | −32.1% | −33.1% | −31.4% | −30.2% |

The first candidate attach took 21.79 seconds while its process-tree CPU still
improved by 1.3%. The observation is retained. Candidate attach CPU improved in
all five pairs; the warm path is the acceptance target for this change. Memory
ranges overlap and the implementation retains no new product data or open
descriptors between requests, so no memory improvement or regression is
claimed.

Every observation completed its descriptor guard. The lowest system-wide free
descriptor count was 232,981 and the largest measured product process held 195
descriptors under the configured limit of 224.

## Isolated scanner result

On the same 10,611-entry checkout, one exact inventory changed as follows:

| Metric | Baseline | Candidate | Change |
| --- | ---: | ---: | ---: |
| Scan time | 22.95 ms | **16.50 ms** | **−28.1%** |
| Allocated bytes | 2.46 MB | **2.17 MB** | **−12.0%** |
| Allocations | 28,280 | **15,900** | **−43.8%** |

The product and isolated effects agree: the win comes from eliminating one
open/close pair and its Go objects for every nested directory, not from stale
answers, reduced membership checks, or lower concurrency.

## Safety and fallback

The portable `os.Root` authority still opens the partition root. On an eligible
APFS subtree the native walker:

1. opens each child with `openat` using `O_DIRECTORY`, `O_NOFOLLOW`, and
   `O_CLOEXEC`;
2. matches the opened device and inode to the parent bulk record;
3. uses the same descriptor for `getattrlistbulk` and recursive child opens;
4. verifies exact membership and stable-file modification time and size;
5. rejects files younger than two seconds;
6. compares the directory identity, mode, size, and modification time after
   all descendants have been checked; and
7. closes every descriptor while unwinding the request-local recursion.

Cancellation, aliases, symlinks, filtered or ambiguous layouts, unsupported
filesystems, invalid attributes, and any open, stat, enumeration, or close
failure reject the native proof. The caller then performs the existing
portable validation from the subtree root. Linux and Windows compile and use
only that portable path.

## Position against direct gopls controls

The direct controls are the qualified medians from the earlier
[ten-agent comparison](agent-worktree-results.md). They use the same frozen
fixture, backend, SDK, oracle, and harness contract, but were not rerun in the
same rotation as this candidate. This is a cross-series position, not a new
paired claim.

| Mode | Warm p50 | Warm p95 | Warm CPU | Steady footprint |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls processes | 222.11 ms | 389.76 ms | 13.63 s | 24,043 MiB |
| Retained sessions in one shared gopls daemon | 209.75 ms | 495.91 ms | 8.46 s | 13,541 MiB |
| **goplsd indexed batch with single-descriptor walk** | **154.65 ms** | **215.63 ms** | 22.20 s | **453 MiB** |

The candidate is 26.3% faster than the shared-daemon median and 30.4% faster
than independent processes at p50, while retaining the prior order-of-magnitude
memory advantage. Its total warm CPU remains higher than the direct shared
daemon. The next performance investigation must therefore continue reducing
the exact freshness proof and repeated cohort work; this PR does not claim a
complete CPU victory.

## Evidence

- [Raw paired runs](../research/performance-evidence/darwin-bulk-fd-five.json.gz)
- [Validated summary](../research/performance-evidence/darwin-bulk-fd-summary.json)
- Raw artifact SHA-256: `e6e22a3894c58250caf66888ee662acb7ed37385e6d4f47ef466de6093f8f0f9`
- Baseline source: `7572526aadefa11dfa1b3290f276c64ac787ae7a`
- Baseline broker SHA-256: `dc176d6c972665039429f6d05a44adb99f53d9572ccb071440324bad8cd31beb`
- Candidate broker SHA-256: `2041f7a27efb7a9a0135dd6c43dd9cd9e98689b6be2baebc229034aacf0be7fa`

Reproduce one product arm with the prepared frozen fixture and the command in
the [Darwin inventory report](request-inventory-optimization.md), changing
`--rounds` to `32`. The raw artifact contains no local paths, login names,
hostnames, or private infrastructure identifiers.
