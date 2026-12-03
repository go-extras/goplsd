# Proven revision reuse

## Outcome

An unchanged indexed checkout no longer serializes and hashes every retained
fingerprint after it has already proved that the complete tree is unchanged.
Across five paired ten-agent product runs, preserving the proven revision
reduced warm process-tree CPU by **2.0%**, warm wall time by **2.1%**, p50 by
**1.3%**, and p95 by **5.0%**.

![Proven revision reuse comparison](scale-figures/darwin-revision-digest.svg)

The change is deliberately narrow. A checkout inventory with no out-of-tree Go
package candidates derives its revision only from the entries that the verifier
has just matched. It can therefore return the preceding immutable revision.
Inventories with `GoCandidates` still rediscover provider presence and rebuild
the digest because a provider can affect the revision without being an entry.

## Five paired product runs

Every arm used ten linked worktrees, ten saved-file agent clients, no editor,
and 32 concurrent definition-plus-references batches per worktree. The order
alternated between the exact PR #88 binary and the candidate. Each variant
returned 1,700 query pairs that matched the frozen independent oracle.

| Metric | PR #88 baseline | Candidate | Change |
| --- | ---: | ---: | ---: |
| Warm p50 | 200.16 ms (192.94–202.38) | **197.55 ms (197.25–199.32)** | **−1.3%** |
| Warm p95 | 304.59 ms (299.47–315.11) | **289.48 ms (273.75–301.47)** | **−5.0%** |
| Warm wall time | 6.703 s (6.640–6.804) | **6.559 s (6.550–6.580)** | **−2.1%** |
| Warm process-tree CPU | 27.663 s (27.374–28.259) | **27.112 s (27.060–27.249)** | **−2.0%** |
| Aggregate attach | 11.855 s (11.774–11.944) | 11.813 s (11.713–11.833) | −0.4% |
| Attach process-tree CPU | 18.771 s (18.733–18.882) | 18.735 s (18.615–18.773) | −0.2% |
| Steady physical footprint | 446.82 MiB (443.88–462.26) | 442.66 MiB (433.56–459.15) | −0.9% |
| Sampled peak | 447.52 MiB (443.88–510.25) | 454.59 MiB (440.59–489.74) | +1.6% |

Warm p95, wall time, and CPU improved in all five pairs. Warm p50 improved in
four pairs; the remaining pair regressed by 2.3%. The memory ranges overlap and
the patch adds no retained product data, so neither memory median is claimed as
a causal change.

The longer 32-round series was selected after an eight-round screen exposed
host-load sensitivity in p95. The retained series contains 3,200 warm samples
and keeps every observation. No outlier was removed.

## Removed work and correctness boundary

For the measured 10,611-entry checkout, rebuilding the revision digest alone
cost a median **1.75 ms**. It allocated only 672 bytes, so this was CPU work,
not an allocation or garbage-collector problem. Ten simultaneous worktrees
repeated it after every complete inventory.

The fast path remains fail-closed:

- every selected source file and exact directory membership is checked first;
- stable files use the owner-approved modification-time and size rule;
- files younger than two seconds are reread;
- root binding, explicit-file, cancellation, provider, and before/after fences
  are unchanged;
- any mismatch still rejects reuse and runs the ordinary reconciliation path;
- an inventory with Go package candidates retains the original provider scan
  and complete digest comparison.

The optimization does not trust filesystem events, skip the per-request source
inventory, or weaken the saved-file capability boundary.

## Evidence and reproduction

- [Raw paired runs](../research/performance-evidence/darwin-revision-digest-five.json.gz)
- [Validated summary](../research/performance-evidence/darwin-revision-digest-summary.json)
- Raw artifact SHA-256: `6d109367e94d7ddfe54ec90867646f227216b280c3fd3fa762e38cbfe847c8f5`
- Baseline source: `ac058270db7b55f86f954da11e7d0fb64d4cd2c4`
- Baseline broker SHA-256: `5e6926f03b19f15d1fe366876926b77b4e640fa028a5947e6dcb64dceef3f98e`
- Candidate broker SHA-256: `dc176d6c972665039429f6d05a44adb99f53d9572ccb071440324bad8cd31beb`

Reproduce the isolated upper bound on an owned checkout:

```sh
GOPLSD_WATCH_BENCH_ROOT="$checkout" go test ./internal/watch \
  -run '^$' -bench '^BenchmarkReuseRevisionExistingTree$' \
  -benchtime=100x -count=5
```

Reproduce one product arm with the prepared frozen fixture and the command in
the [Darwin inventory report](request-inventory-optimization.md), changing
`--rounds` to `32`. The raw artifact contains no local paths, login names,
hostnames, or private infrastructure identifiers.

The next [single-descriptor Darwin walk](darwin-bulk-fd.md) eliminates a much
larger syscall hot path exposed after this digest pass was removed. It reduced
warm p50 by 28.0% and process-tree CPU by 29.1% across five paired ten-agent
runs while preserving the same freshness contract.
