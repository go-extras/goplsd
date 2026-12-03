# Go module index and Linux ten-agent results

## Outcome

The production saved-file path now leaves Go's module index enabled during
package discovery. The previous `GODEBUG=goindex=0` override protected an older
freshness contract that required detecting content changes with unchanged size
and modification time. The supported contract now uses size and modification
time, with a conservative reread for files younger than two seconds. Go's
module index uses that contract for workspace package directories. Downloaded
module-cache packages are keyed by module root and are not revalidated by file
size or modification time. Disabling the index repeated source traversal
without preserving a supported behavior.

The change has a measurable CPU benefit but is not a latency breakthrough:

- across five order-balanced ten-context pairs, attach CPU fell from 21.33 to
  20.01 CPU-seconds, a 6.0% paired-median reduction;
- under advisory source-page eviction, first-context attach CPU fell from 8.65
  to 7.41 CPU-seconds, a 14.4% paired-median reduction;
- ten-context attach wall time and warm latency were effectively unchanged;
- the advisory-eviction candidate was 4.4% slower at attach wall time, so this
  experiment does not claim a cold-start latency win.

The larger result comes from the shared semantic architecture rather than this
single switch. In the production `goplsd mcp --indexed` comparison on Linux,
ten agents used 96.2% less steady PSS and 93.5% less attach CPU than retained
sessions in one shared gopls daemon. This historical comparison sent definition
and references as two separate indexed calls. It reports the cost of those
individual calls; it is not the issue #44 batch-latency acceptance measurement.

![Linux ten-agent comparison](scale-figures/linux-agent-worktrees-production.svg)

## Production comparison

Ten clients connected to ten clean linked worktrees from the same revision.
Each client made separate definition and references calls through the
production CLI. Every answer was checked against the frozen independent oracle.
There were five fresh-process observations per mode, 400 verified warm
definition/reference pairs per mode, and 2,400 measured operation calls in all.

Attach, CPU, and PSS are medians across the five observations. Parentheses show
the observed run range. Semantic latency pools 200 definition/reference pairs
from the five observations and uses nearest-rank p95. Lower is better.

| Mode | Attach wall | Attach CPU | Definition p50 | References p50 | Pair p50 / p95 | Warm CPU | Steady PSS |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Independent gopls processes | 36.18 s (34.86–37.13) | 311.23 s (306.19–324.52) | **24.69 ms** | **69.37 ms** | **95.18 / 143.04 ms** | **9.77 s** (9.67–11.62) | 23,117 MiB (22,501–23,695) |
| Retained sessions in one shared gopls daemon | 37.21 s (35.74–38.17) | 313.76 s (306.57–326.06) | 39.82 ms | 134.85 ms | 181.63 / 448.16 ms | 21.56 s (10.68–22.56) | 13,235 MiB (11,191–13,789) |
| **goplsd indexed MCP** | **16.09 s (15.75–16.28)** | **20.25 s (19.89–20.50)** | 96.22 ms | 103.27 ms | 192.29 / 390.89 ms | 15.71 s (14.99–15.84) | **503 MiB (498–507)** |

Against the shared daemon, goplsd was 2.31 times faster to attach, used 93.5%
less attach CPU, 27.1% less warm CPU, and 96.2% less steady PSS. Definition p50
was 141.6% slower, references p50 was 23.4% faster, the combined p50 was 5.9%
slower, and combined p95 was 12.8% faster. The combined pair is descriptive: the
frozen acceptance threshold compares one `goplsd_index_batch` call with the two
corresponding gopls calls.

The shared daemon was noisy. Its per-process pair p50 ranged from 104 to 226 ms,
while goplsd ranged from 186 to 202 ms. In matched-repeat analysis, goplsd won
pair p50 in one of five pairs and had a 1.0% median paired increase; when all
400 pairs per arm are pooled, goplsd is 5.9% slower. At p95 goplsd won four of
five matched repeats, with an 11.0% median paired reduction and a 12.8% pooled
reduction. Both estimands are retained because the resource result is stable
while the shared-gopls latency distribution is visibly noisy.

Independent gopls remains the latency leader: goplsd's pooled pair p50 is 102%
higher and its warm CPU is 61% higher. It obtains that result with ten complete
language-server process trees: 23,117 MiB steady PSS and 311 CPU-seconds during
attach. goplsd uses 503 MiB and 20 CPU-seconds. This is the remaining product
tradeoff, not evidence that the shared daemon is universally faster.

This series does not replace the issue #44 10-to-11 admission measurement. It
establishes the matched ten-agent production topology, separate-call latency,
and Linux resource result. The final cross-platform batch, individual-operation,
incremental-CPU, and correctness results are reported in
[the indexed-agent acceptance report](indexed-agent-acceptance.md).

## Module-index A/B

The A/B compares master at `8eabbfca3d28bc837d6f4ae8400b53619eb100b9`
with candidate `ea7cb97d60d189e857797b96498818a1b4f8f436`. Both use the same
prepared Go build cache, module cache, SDK, backend, fixture, oracle, and
production indexed-MCP path. The candidate executable was rebuilt from the
committed tree with identical build settings and reproduced the measured
SHA-256 exactly.

### Ten active contexts, prepared caches

Each cell starts a fresh broker. Five pairs alternate which build runs first.

| Metric | Master | Module index | Paired-median change |
| --- | ---: | ---: | ---: |
| Aggregate attach wall | 15.990 s (15.889–17.561) | **15.868 s (15.814–15.919)** | **−0.8%** |
| Attach CPU | 21.33 s (21.25–21.56) | **20.01 s (19.89–20.07)** | **−6.0%** |
| `go list` stage | 1.012 s (0.998–1.048) | **0.991 s (0.982–0.998)** | **−1.6%** |
| Warm call p50 | 177.76 ms (174.45–182.50) | 176.77 ms (173.26–181.78) | −0.7% |
| Warm call p95 | 367.36 ms (360.75–378.16) | 369.50 ms (361.57–377.56) | −0.3% |
| Warm CPU | 14.49 s (14.43–14.63) | 14.57 s (14.41–14.63) | 0.0% |
| Steady PSS | 505.51 MiB (498.29–511.98) | 501.97 MiB (499.68–509.80) | −0.4% |

The CPU reduction repeats in every pair. Wall time, warm latency, and footprint
move within noise; they are not claimed as improvements.

### One context after advisory source-page eviction

Before each arm, the harness issued `POSIX_FADV_DONTNEED` for 48,248 regular
files totaling 1.512 GB under the owned source and module-cache roots. It did
not drop the host's inode, directory-entry, or unrelated page caches. This is
an advisory source-page experiment, not a claim of a globally cold machine.

| Metric | Master | Module index | Paired-median change |
| --- | ---: | ---: | ---: |
| Attach wall | **4.865 s (4.844–6.122)** | 5.075 s (5.067–5.120) | **+4.4%** |
| Attach CPU | 8.65 s (8.54–11.02) | **7.41 s (7.33–7.45)** | **−14.4%** |
| `go list` stage | 1.063 s (1.052–1.255) | **1.020 s (1.014–1.027)** | **−4.2%** |
| Warm call p50 | **11.84 ms (11.62–15.64)** | 12.00 ms (11.79–12.27) | +1.2% |
| Steady PSS | 415.62 MiB (410.65–420.95) | 416.63 MiB (411.67–419.57) | +0.2% |

The candidate removes CPU work, but the saved CPU does not shorten this
single-context wall-clock path. The earlier large cold-start observation was
confounded by copying prepared caches to new absolute paths, which invalidated
Go build-cache action IDs. It is intentionally excluded from the result.

## Correctness and limitations

- The production comparison completed all 15 cells without timeout, mismatch,
  or OOM and preserved every oracle digest.
- The module-index A/B preserved every verified definition and references
  answer in all 20 cells.
- The candidate does not weaken the request freshness fence. Worktree sources
  are still checked on every latest request, young files are reread, and
  dependencies are requalified after workspace-configuration changes.
- Equal-size edits with a restored old modification time are outside the
  supported contract for both goplsd and the enabled Go module index.
- OS cache and unrelated host activity were not controlled. The order-balanced
  design limits systematic order bias but does not remove scheduler noise.

## Evidence and reproduction

- [Production raw observations](../research/performance-evidence/linux-agent-worktrees-production.json.gz)
- [Validated production summary](../research/performance-evidence/linux-agent-worktrees-production-summary.json)
- [Module-index A/B raw observations](../research/performance-evidence/linux-go-module-index-ab.json.gz)
- [Module-index A/B summary](../research/performance-evidence/linux-go-module-index-summary.json)
- [Rendered production comparison](scale-figures/linux-agent-worktrees-production.svg)

The production series uses the existing harness and the fixed prepared cache
paths; dependency preparation and downloads stay outside the measured phase:

```sh
python3 scripts/scale_indexed_mcp.py ptah \
  --prepared "$fixture" --oracle "$oracle" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --go "$go" --arms indexed-mcp shared-gopls independent-gopls \
  --scenarios saved --contexts 10 --repeats 5 --rounds 8 \
  --extended --pss-by-role --shared-prepared-go-caches --output "$raw"

python3 scripts/scale_indexed_report.py "$raw" \
  --summary "$summary" --figure "$figure"
```

For the advisory source-page check, run
`scripts/advise_page_cache_evict.py` on only the owned fixture source and module
cache before each arm. Do not apply it to shared or system paths.
