# Ten x/tools worktrees on macOS arm64

[Issue #562](https://github.com/go-extras/goplsd/issues/562) tracks slow first
answers. The third recording met the time and memory limits in all four
scenarios. On the two warm runs the first editor still waited longer
in the median pair. Editors 2 through 10 were faster than shared gopls in
each scenario by the same measure.

## Compared programs

- The baseline runs one private gopls v0.24.0-goplsd.4 daemon shared by
  ten clients. Its [manifest](gopls.manifest.json) and the precomputed
  [answers](answer.json) are identical in all twelve recordings.
- The candidate runs ten clients against one standalone goplsd service
  with package sharing. Both arms must return the expected definition
  and references. All clients use saved files.
- Each macOS 15 job used a disposable Apple M1 VM with three logical CPUs
  and 7 GiB of RAM, a 5 GiB footprint guard, Go 1.27.5 and x/tools
  `1f9922d1dcc5836d5c5bcb552c8fed230f885372`. The starting one-minute
  load limit was 1.5. Warm and cold refer to the Go build cache. Each
  trial starts with an empty gopls cache. OS file caches are uncontrolled.

[First run](https://github.com/go-extras/goplsd/actions/runs/50735955696)
used `a0c73030` and the .19 fork preview. The
[second](https://github.com/go-extras/goplsd/actions/runs/50756203193)
used `89ad92e5` and the .20 preview, including its default runtime heap
target on macOS. The
[third](https://github.com/go-extras/goplsd/actions/runs/50787426619)
used `edcf11bf` with the same fork, heap policy and driver as the second.
The change between those last two builds lets session selection and
admission reuse verified Git and Go command inputs. Each session still
checks the checkout, the workspace declarations and the selected SDK.

In the focused admission benchmark with a fresh resolver, the two
routing passes, resolution and three subsequent checks ran eight external
commands instead of 26. The timing gate below measures a different interval.
It starts before each attachment and ends at the first correct pair of
answers, including initialization and the workspace load.

## Results

The memory limit is 70% of shared gopls for the total steady physical
footprint. The time limit is 110% at **every** editor position. Both use
the median of five ratios with alternating arm order. A value below 1.0
favors the engine. A green workflow only means it finished recording.
Each report keeps the five ratios and measurements for each editor,
including misses.

| Build | Checkout | Cache | First editor | Memory | Editors over 1.10 | Report | Recording |
| --- | --- | --- | ---: | ---: | --- | --- | --- |
| `a0c73030` | identical | warm | 1.420 | 34.3% | 1 | [FAIL](a0c73030/mem-x-tools-identical-warm-10-summary.json) | [JSON](a0c73030/mem-x-tools-identical-warm-10.json.gz) |
| `a0c73030` | identical | cold | 1.057 | 35.0% | None | [PASS](a0c73030/mem-x-tools-identical-cold-10-summary.json) | [JSON](a0c73030/mem-x-tools-identical-cold-10.json.gz) |
| `a0c73030` | diverged | warm | 1.506 | 47.8% | 1, 2, 3, 4, 5, 8, 9 | [FAIL](a0c73030/mem-x-tools-diverged-warm-10-summary.json) | [JSON](a0c73030/mem-x-tools-diverged-warm-10.json.gz) |
| `a0c73030` | diverged | cold | 1.447 | 48.2% | 1, 2, 3, 4, 7, 9 | [FAIL](a0c73030/mem-x-tools-diverged-cold-10-summary.json) | [JSON](a0c73030/mem-x-tools-diverged-cold-10.json.gz) |
| `89ad92e5` | identical | warm | 1.286 | 40.1% | 1 | [FAIL](89ad92e5/mem-x-tools-identical-warm-10-summary.json) | [JSON](89ad92e5/mem-x-tools-identical-warm-10.json.gz) |
| `89ad92e5` | identical | cold | 1.062 | 38.1% | None | [PASS](89ad92e5/mem-x-tools-identical-cold-10-summary.json) | [JSON](89ad92e5/mem-x-tools-identical-cold-10.json.gz) |
| `89ad92e5` | diverged | warm | 1.210 | 41.3% | 1, 3 | [FAIL](89ad92e5/mem-x-tools-diverged-warm-10-summary.json) | [JSON](89ad92e5/mem-x-tools-diverged-warm-10.json.gz) |
| `89ad92e5` | diverged | cold | 1.314 | 43.2% | 1, 3, 4 | [FAIL](89ad92e5/mem-x-tools-diverged-cold-10-summary.json) | [JSON](89ad92e5/mem-x-tools-diverged-cold-10.json.gz) |
| `edcf11bf` | identical | warm | 1.041 | 40.4% | None | [PASS](edcf11bf/mem-x-tools-identical-warm-10-summary.json) | [JSON](edcf11bf/mem-x-tools-identical-warm-10.json.gz) |
| `edcf11bf` | identical | cold | 0.975 | 40.8% | None | [PASS](edcf11bf/mem-x-tools-identical-cold-10-summary.json) | [JSON](edcf11bf/mem-x-tools-identical-cold-10.json.gz) |
| `edcf11bf` | diverged | warm | 1.075 | 42.3% | None | [PASS](edcf11bf/mem-x-tools-diverged-warm-10-summary.json) | [JSON](edcf11bf/mem-x-tools-diverged-warm-10.json.gz) |
| `edcf11bf` | diverged | cold | 0.989 | 42.5% | None | [PASS](edcf11bf/mem-x-tools-diverged-cold-10-summary.json) | [JSON](edcf11bf/mem-x-tools-diverged-cold-10.json.gz) |

## First editor on edcf11bf

Each time pair lists engine / shared gopls in milliseconds, in trial
order. Separate medians of the two arms can give a different ratio.

| Checkout | Cache | Pair 1 | Pair 2 | Pair 3 | Pair 4 | Pair 5 |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| identical | warm | 3,964 / 5,112 | 2,308 / 2,217 | 4,400 / 3,246 | 3,899 / 3,862 | 4,121 / 3,342 |
| identical | cold | 3,750 / 4,436 | 1,711 / 3,013 | 3,289 / 2,822 | 2,520 / 2,585 | 3,240 / 2,561 |
| diverged | warm | 2,777 / 3,020 | 2,396 / 2,229 | 3,685 / 3,289 | 2,536 / 2,851 | 3,646 / 3,277 |
| diverged | cold | 3,838 / 3,437 | 2,972 / 3,344 | 3,978 / 4,112 | 3,321 / 3,359 | 4,022 / 4,040 |

## Resource tradeoffs on edcf11bf

These columns give separate medians for the engine and shared gopls.
CPU covers attachment of all ten editors. Memory is the steady process
tree footprint. Neither measurement predicts the cost of the eleventh
worktree.

| Checkout | Cache | CPU seconds, engine / gopls | MiB, engine / gopls | Highest time ratio among editors 2–10 |
| --- | --- | ---: | ---: | ---: |
| identical | warm | 32.48 / 51.28 | 1,089.0 / 2,724.0 | 0.671 |
| identical | cold | 25.81 / 44.07 | 1,092.5 / 2,694.6 | 0.609 |
| diverged | warm | 40.59 / 48.08 | 1,141.0 / 2,681.4 | 0.963 |
| diverged | cold | 46.85 / 62.93 | 1,159.7 / 2,721.7 | 0.918 |

## Recheck

```sh
python3 -B -m unittest discover -s scripts -p 'test_mac_attachments.py'
```

The test rechecks the schedule, process identity samples, load guard,
descriptor guard, answers, and reported pairs from the public recordings.
The report's observation digest covers the decompressed public JSON.
The original digest is in `publication.sourceSHA256`. For instance, the
first warm identical recording starts with `4ac67a1ce7b90242`.

Before publication the complete navigation reducer checked every raw
recording with the corresponding engine ZIP, manifest and oracle from
the workflow artifact. It reproduced every workflow summary, including
the six failures. Running the reducer again on each public copy changed
only the observation digest. Rechecking an archive requires that
specific ZIP and its pinned digest. The offline test does not rebuild or
execute the broker.

The timings above apply to the named builds. Reproduce the final
comparison from the [workflow snapshot](https://github.com/go-extras/goplsd/blob/1b72bb985fd20840d6facd189ecfbba20da148c6/.github/workflows/acceptance-campaign.yml)
with the candidate at [edcf11bf](https://github.com/go-extras/goplsd/commit/edcf11bf1b3c7bd6bbe60458e22f6c28a6ba4940)
and the [fork at 65078cf2](https://github.com/go-extras/golang-tools/commit/65078cf2cb86ed5090c74832e0fb2fd66ec5f2c5).
The focused test covers only this editor workload. See
[A11](https://github.com/go-extras/goplsd/issues/251) for the other
corpora, independent controls, persistence settings and operations.
