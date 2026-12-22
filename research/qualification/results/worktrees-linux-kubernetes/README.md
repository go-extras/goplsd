# Kubernetes worktree attachments on Linux

This checks [#550](https://github.com/go-extras/goplsd/issues/550). The comparison
is one goplsd with its embedded engine and shared packages against one private
gopls daemon shared by all clients. Each run starts a fresh service, with a
prepared Go build cache. Each client opens its own editor connection to a
different checkout of Kubernetes `1713caffe1c7`. All ten stay attached.

The clock starts before the client's connection opens and stops at the first
correct definition and references. The one-time service start and project
registration happen before this clock starts. The ratio at each position
must be at most **1.10**. Total steady process-tree PSS with the ten clients
must be at most **70%** of shared gopls. Each ratio is the median of five
paired ratios. The absolute medians use the same five rounds, so their
quotient can differ. The order of the two arms alternates.

| Source | Trees | First ratio | Worst ratio, 2–10 | Engine MiB | Shared gopls MiB | PSS ratio | Verdict and pairs | Events |
| --- | --- | ---: | ---: | ---: | ---: | ---: | --- | --- |
| `09b45cee` | identical | 1.119 | 1.009 | 10,221.5 | 27,103.4 | 37.9% | [FAIL](09b45cee/mem-kubernetes-identical-warm-10-summary.json) | [Raw](09b45cee/mem-kubernetes-identical-warm-10.json.gz) |
| `09b45cee` | diverged | 1.075 | 1.052 | 10,746.7 | 27,230.7 | 39.4% | [PASS](09b45cee/mem-kubernetes-diverged-warm-10-summary.json) | [Raw](09b45cee/mem-kubernetes-diverged-warm-10.json.gz) |
| `625a0b9b` | identical | 0.926 | 0.632 | 9,662.9 | 26,616.5 | 39.1% | [PASS](625a0b9b/mem-kubernetes-identical-warm-10-summary.json) | [Raw](625a0b9b/mem-kubernetes-identical-warm-10.json.gz) |
| `625a0b9b` | diverged | 0.924 | 0.659 | 10,835.0 | 28,241.4 | 38.2% | [PASS](625a0b9b/mem-kubernetes-diverged-warm-10-summary.json) | [Raw](625a0b9b/mem-kubernetes-diverged-warm-10.json.gz) |
| `07d6af99` | identical | 0.952 | 0.326 | 7,103.2 | 27,728.7 | 25.7% | [PASS](07d6af99/mem-kubernetes-identical-warm-10-summary.json) | [Raw](07d6af99/mem-kubernetes-identical-warm-10.json.gz) |
| `07d6af99` | diverged | 0.960 | 0.350 | 6,703.5 | 26,270.5 | 25.5% | [PASS](07d6af99/mem-kubernetes-diverged-warm-10-summary.json) | [Raw](07d6af99/mem-kubernetes-diverged-warm-10.json.gz) |

The original miss was the first connection with identical trees.
The scanner build (`625a0b9b`) and the workspace reuse build
(`07d6af99`) met the median limit at every position. An individual
round can still run slower than the comparison daemon. See the
[eleventh-worktree results](admission.md) for the separate CPU and time
limits in [#559](https://github.com/go-extras/goplsd/issues/559).

## Time to first answer

These are the medians in milliseconds for the scanner build (`625a0b9b`).
Each position is a new client. The right half of the table uses independently
edited trees.

| Client | Identical, engine | Shared gopls | Ratio | Edited, engine | Shared gopls | Ratio |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 11,498 | 12,413 | 0.926 | 11,236 | 12,699 | 0.924 |
| 2 | 7,075 | 12,436 | 0.579 | 7,254 | 12,640 | 0.575 |
| 3 | 7,097 | 12,439 | 0.559 | 7,617 | 13,055 | 0.589 |
| 4 | 7,499 | 13,771 | 0.575 | 7,777 | 13,261 | 0.586 |
| 5 | 7,253 | 13,756 | 0.530 | 7,825 | 13,988 | 0.557 |
| 6 | 7,329 | 14,249 | 0.522 | 7,799 | 14,345 | 0.537 |
| 7 | 7,377 | 14,061 | 0.537 | 7,962 | 13,371 | 0.595 |
| 8 | 7,763 | 13,741 | 0.575 | 7,936 | 13,439 | 0.594 |
| 9 | 8,106 | 13,493 | 0.603 | 8,072 | 12,711 | 0.648 |
| 10 | 8,416 | 13,715 | 0.632 | 8,568 | 12,958 | 0.659 |

For the first client on identical trees, these are all five rounds
before and after the scanner change.

| Pair | Original engine | Shared gopls | Ratio | Scanner build | Shared gopls | Ratio |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 14,531 | 11,531 | 1.260 | 11,498 | 12,413 | 0.926 |
| 2 | 12,800 | 11,661 | 1.098 | 11,543 | 11,910 | 0.969 |
| 3 | 15,069 | 13,466 | 1.119 | 11,308 | 15,309 | 0.739 |
| 4 | 13,960 | 12,230 | 1.142 | 11,146 | 12,026 | 0.927 |
| 5 | 14,361 | 13,292 | 1.080 | 11,874 | 13,052 | 0.910 |

The workspace reuse build (`07d6af99`) used the same schedule. Compare
the first attachment, which loads the graph, with positions 2–10,
where the broker can validate the existing graph.

| Client | Identical, engine | Shared gopls | Ratio | Edited, engine | Shared gopls | Ratio |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 12,163 | 12,421 | 0.952 | 12,045 | 13,023 | 0.960 |
| 2 | 3,486 | 12,831 | 0.270 | 4,032 | 13,390 | 0.313 |
| 3 | 3,602 | 13,025 | 0.271 | 4,018 | 13,433 | 0.306 |
| 4 | 3,661 | 12,966 | 0.274 | 4,195 | 13,671 | 0.308 |
| 5 | 3,819 | 13,833 | 0.277 | 4,287 | 14,023 | 0.302 |
| 6 | 4,054 | 14,224 | 0.268 | 4,306 | 15,336 | 0.281 |
| 7 | 3,828 | 13,302 | 0.291 | 4,562 | 14,498 | 0.316 |
| 8 | 4,056 | 13,632 | 0.297 | 4,452 | 13,473 | 0.342 |
| 9 | 4,289 | 12,486 | 0.326 | 4,576 | 13,261 | 0.345 |
| 10 | 4,295 | 13,029 | 0.326 | 4,790 | 13,851 | 0.350 |

## Scope of the change

The Linux scanner can read siblings concurrently on the first pass through
a workspace. On subsequent scans, it can compare names and metadata in
ordinary subtrees even if another subtree has symbolic links. The root
binding, checkout boundaries, filter and freshness checks still apply.
An inconclusive check takes the ordinary path.

All three campaigns used Linux amd64, Go 1.27.5, ext4, a 12-CPU quota and a
44 GiB memory limit. They used the committed workspace, vendored packages,
CGO_ENABLED=0, an empty gopls disk cache per cell and an uncontrolled OS
cache. The load limit for a reference run was 3.0. The comparison server
is [the pinned private gopls](gopls.manifest.json). The engine used local
fork builds. The earlier broker used [b7e31ca3](https://github.com/go-extras/golang-tools/commit/b7e31ca36071c7798ecb161ab7c28e275d062f9c)
(.18), the scanner build [45c186f7](https://github.com/go-extras/golang-tools/commit/45c186f717a81e8cc383e8e782dcdbbe187e5936)
(.19) and the workspace build [d4d1683e](https://github.com/go-extras/golang-tools/commit/d4d1683e60e68c10205b18a4bd449578c2f0ae64)
(.21). The scanner build also reused the broker identity and backed off
watch installation after quota exhaustion. The differences measure
those builds together. They cannot isolate the speedup of one patch.

## Recheck the results

Run from the repository root.

```sh
python3 -B -m unittest discover -s scripts -p 'test_linux_attachments.py'
```

The offline test reads all 60 observations and the [pinned answers](kubernetes-oracle.json.gz).
It checks the schedule, answer digests, PSS samples and all ten latency
ratios for each row, including the first miss. The full reducer also used
all three original ZIPs before publication. It matched each original
summary, then reproduced the same gates from the public observations.
The public JSON includes the original digest in `publication.sourceSHA256`.
The original ZIPs are required to repeat the executable checks.

The original tree was [09b45cee](https://github.com/go-extras/goplsd/commit/09b45cee29c6afce0ebc5de28224d33707103bb8).
For the workspace reuse trial, see the [source reconstruction](admission.md).
The scanner measurement used `625a0b9bb67139c6d02fac52c3c52f3a9c38f365`.
To reconstruct its source tree from the public commits, run in a clone
containing [504aa301](https://github.com/go-extras/goplsd/commit/504aa3019f2a0e519fbc04d98ccf21f25944862e)
and [844cb648](https://github.com/go-extras/goplsd/commit/844cb64849bcc4137e355eec13f62a8988ff40b3).
This uses a temporary index and leaves the checkout unchanged.

```sh
(
  set -eu
  scratch=$(mktemp -d)
  trap 'rm -f "$scratch/index" && rmdir "$scratch"' EXIT
  export GIT_INDEX_FILE="$scratch/index"
  git read-tree 504aa3019f2a0e519fbc04d98ccf21f25944862e
  git diff dbf2bd48ff4152fa91793d8c2dafe5dc8c7f19ec 844cb64849bcc4137e355eec13f62a8988ff40b3 |
    git apply --cached -
  test "$(git write-tree)" = e510a679645bb401a26c6bcac53fc8bc67d1cb98
)
```

The watch package in that tree has Git tree ID
`289c3e145d74bf9368f146d174bded170d0a3f16`. The repository can update
its dependencies independently of these recordings.

To repeat the workload, use the [#544](https://github.com/go-extras/goplsd/pull/544)
workspace selection and [#546](https://github.com/go-extras/goplsd/pull/546)
PSS sampler with the prepared oracle, package and SDK inputs in
[the qualification protocol](../../../../docs/shared-engine-qualification.md).
Set `work` to an empty output directory. Select the same Kubernetes
manifest used to prepare the fixture and oracle. Without it, the driver
only offers the two base corpora. Run both states from the repository root.

```sh
(
  set -eu
  python3 scripts/scale_steady_mix.py manifest kubernetes --output "$work/kubernetes.json"
  export GOPLSD_QUALIFICATION_MANIFEST="$work/kubernetes.json"
  for state in identical diverged; do
    python3 scripts/scale_indexed_mcp.py kubernetes --go "$sdk_go" --prepared "$fixture" \
      --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
      --oracle "$oracle" --arms shared-gopls shared-engine --contexts 10 --rounds 8 \
      --extended --scenarios saved --repeats 5 --worktree-state "$state" \
      --max-reference-load1 3 --output "$work/navigation-$state.json"
  done
)
```

A later review change skips another bulk check of each directory on the
path of a failed check during that scan. The failed path still goes
through the ordinary walker. The Linux tests cover this fallback. The
first two campaigns predate that change. The workspace reuse build includes it.
