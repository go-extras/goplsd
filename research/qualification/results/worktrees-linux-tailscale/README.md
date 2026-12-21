# Tailscale memory with ten worktrees on Linux

With ten independently edited checkouts, the shared engine used **55.3%**
of the steady memory of a single shared private gopls daemon. The earlier
build used **92.1%**. The [Tailscale budget](../../engine-budgets/tailscale-linux-amd64.json)
allows up to 70%. All ten clients also met the time limit for the first
correct definition and references pair in each final comparison.

The comparison for [#548](https://github.com/go-extras/goplsd/issues/548)
uses Tailscale `6081a9209617`, Go 1.27.5, warm build caches and ten live
editor connections. Each arm starts a fresh service. Both sides include
their clients, server and other processes in the measured tree. Linux
proportional set size (PSS) divides the cost of a physical page among the
processes that share it. The memory gate uses the median of five paired
ratios. The two arms alternate order. The absolute columns are separate
medians, so their quotient can differ from the paired ratio.

## How closed files affected memory

Every editor needs its own view of the files it is editing. When two
worktrees use the same checked package, a shared record already holds the
syntax needed to bind file positions in each tree. A second reference in
the parse cache could keep a closed file alive after the last user of
that shared record went away.

* `09b45cee` used fork revision .18. The first identical run was
  [blocked](09b45cee/mem-tailscale-identical-warm-10-missing-pss-summary.json).
  A [raw sample](09b45cee/mem-tailscale-identical-warm-10-missing-pss.json.gz)
  from the shared gopls process tree lacked PSS. A complete repeat appears below.
* `76c314f4` used .19 and tried returning heap pages between large
  bursts. Memory on edited trees still exceeded the limit.
* `c2a05cea` used .20 and the original heap policy.
  [The cache change](https://github.com/go-extras/golang-tools/pull/16)
  removes the cache entry for the same disk parse after registering the shared package.
  Open files and private checks keep their usual ownership. Each session
  can still bind positions to its own checkout.

These measurements compare whole builds. They do not isolate the effect
of a single line of code. The pairs below are from the identified
builds. Later revisions of the broker or the fork need their own measurements.


| Source | Trees | First ratio | Worst ratio, 2–10 | Engine MiB | Shared gopls MiB | PSS ratio | Verdict and pairs | Events |
| --- | --- | ---: | ---: | ---: | ---: | ---: | --- | --- |
| `09b45cee` | identical | 0.745 | 0.481 | 3,568.0 | 7,272.0 | 49.1% | [PASS](09b45cee/mem-tailscale-identical-warm-10-summary.json) | [Raw](09b45cee/mem-tailscale-identical-warm-10.json.gz) |
| `09b45cee` | diverged | 0.796 | 0.826 | 6,564.0 | 7,086.0 | 92.1% | [FAIL](09b45cee/mem-tailscale-diverged-warm-10-summary.json) | [Raw](09b45cee/mem-tailscale-diverged-warm-10.json.gz) |
| `76c314f4` | identical | 0.743 | 0.471 | 3,560.2 | 7,239.7 | 49.1% | [PASS](76c314f4/mem-tailscale-identical-warm-10-summary.json) | [Raw](76c314f4/mem-tailscale-identical-warm-10.json.gz) |
| `76c314f4` | diverged | 0.761 | 0.801 | 6,349.6 | 7,063.4 | 90.0% | [FAIL](76c314f4/mem-tailscale-diverged-warm-10-summary.json) | [Raw](76c314f4/mem-tailscale-diverged-warm-10.json.gz) |
| `c2a05cea` | identical | 0.731 | 0.456 | 3,487.8 | 7,752.2 | 48.8% | [PASS](c2a05cea/mem-tailscale-identical-warm-10-summary.json) | [Raw](c2a05cea/mem-tailscale-identical-warm-10.json.gz) |
| `c2a05cea` | diverged | 0.754 | 0.757 | 3,881.1 | 7,041.0 | 55.3% | [PASS](c2a05cea/mem-tailscale-diverged-warm-10-summary.json) | [Raw](c2a05cea/mem-tailscale-diverged-warm-10.json.gz) |

## Time to first answer

The clock runs from opening each connection to the first verified pair.
Service startup and project registration precede the timer. Each of the
ten attachment positions has a median time ratio limit of 1.10. Times
for `c2a05cea` are in milliseconds.

| Client | Identical, engine | Shared gopls | Ratio | Edited, engine | Shared gopls | Ratio |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3,144 | 4,249 | 0.731 | 3,196 | 4,167 | 0.754 |
| 2 | 885 | 2,256 | 0.400 | 1,523 | 2,173 | 0.700 |
| 3 | 1,026 | 2,390 | 0.456 | 1,651 | 2,317 | 0.725 |
| 4 | 1,036 | 2,362 | 0.439 | 1,654 | 2,380 | 0.740 |
| 5 | 1,037 | 2,505 | 0.425 | 1,830 | 2,460 | 0.757 |
| 6 | 1,018 | 2,363 | 0.430 | 1,794 | 2,325 | 0.741 |
| 7 | 1,076 | 2,348 | 0.440 | 1,690 | 2,320 | 0.734 |
| 8 | 1,046 | 2,552 | 0.407 | 1,667 | 2,384 | 0.688 |
| 9 | 1,094 | 2,441 | 0.407 | 1,669 | 2,342 | 0.697 |
| 10 | 1,045 | 2,627 | 0.395 | 1,769 | 2,477 | 0.724 |

## Memory in each pair on the edited trees

| Round | Original MiB | Shared gopls MiB | Ratio | Final MiB | Shared gopls MiB | Ratio |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 6,567.7 | 7,874.2 | 0.834 | 3,881.1 | 7,124.1 | 0.545 |
| 2 | 6,613.1 | 7,013.1 | 0.943 | 3,865.7 | 7,041.0 | 0.549 |
| 3 | 6,550.3 | 7,086.0 | 0.924 | 3,870.9 | 6,998.1 | 0.553 |
| 4 | 6,564.0 | 7,338.9 | 0.894 | 3,990.5 | 7,134.6 | 0.559 |
| 5 | 6,495.0 | 7,050.8 | 0.921 | 3,897.0 | 6,974.2 | 0.559 |

## Recheck the comparison

The [independent oracle](tailscale-oracle.json.gz) gives the expected answers.
The [private gopls manifest](gopls.manifest.json) identifies the baseline.
The summaries link archive digests, fork versions, broker hashes and
decompressed recordings. The recorded builds used local module proxies.
A version in a recording does not guarantee a published Go module tag.

From the repository root, recompute the comparison from the seven
recordings. This checks every answer, each starting load, the alternating
order and every memory sample. It preserves the missing sample in the
blocked attempt. It reads no remote service.

```sh
python3 -B -m unittest discover -s scripts -p test_tailscale_memory.py
```

To repeat the timed comparison, follow the
[worktree protocol](../../../../docs/shared-engine-qualification.md)
with the pinned Tailscale inputs, ten contexts and a reference load
limit of 3.0. Use a fresh results path for each state. The original
ZIPs are needed to repeat archive verification.
