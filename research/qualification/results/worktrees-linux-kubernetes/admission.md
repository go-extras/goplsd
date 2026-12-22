# Adding an eleventh Kubernetes worktree on Linux

In [#559](https://github.com/go-extras/goplsd/issues/559), ten clients
already have the Kubernetes workspace open. An eleventh client opens a
separate checkout. On the final trial build, the shared engine needed
**35–41% of the additional CPU time** used by one private gopls daemon
serving the same clients. Its first correct definition and references
took **4.4–5.0 seconds**. The gopls daemon took 14.1–14.5 seconds.

The [first ten attachments](README.md) start with an empty service in
a separate experiment. This page measures the cost of the next client.
Both experiments use a prepared Go build cache.

## Where the time went

The initial checkouts have the same committed vendor graph. In each
trial the eleventh checkout is either identical, has a local edit to a
function body or changes an exported API. Both services answer the same
ten background query pairs during admission. Each has its own control
run that does just that work with ten clients.

For each service, subtract the CPU time of the ten-client control from
the CPU time with the eleventh client. The clock for the new client stops
after **both** answers match the pinned oracle. Wall time has no subtraction.
Values on each side of the slash are medians, engine first and shared
gopls second. Percentages are medians of the five individual ratios with
alternating service order. They can differ from the ratio of the two medians.

| Build and results | Checkout | Additional CPU seconds | CPU ratio | First correct pair in ms | Time ratio |
| --- | --- | ---: | ---: | ---: | ---: |
| [Original](09b45cee/boundary-kubernetes-summary.json) | identical | 179.51 / 90.27 | 196.45% | 17,398 / 14,400 | 115.78% |
| [Original](09b45cee/boundary-kubernetes-summary.json) | body edit | 187.55 / 90.36 | 213.88% | 17,922 / 14,223 | 127.07% |
| [Original](09b45cee/boundary-kubernetes-summary.json) | API edit | 175.76 / 93.66 | 185.16% | 17,114 / 14,174 | 120.52% |
| [Faster scan](625a0b9b/boundary-kubernetes-summary.json) | identical | 51.28 / 84.86 | 55.27% | 8,099 / 13,354 | 58.79% |
| [Faster scan](625a0b9b/boundary-kubernetes-summary.json) | body edit | 58.25 / 86.77 | 67.72% | 8,781 / 13,845 | 63.42% |
| [Faster scan](625a0b9b/boundary-kubernetes-summary.json) | API edit | 54.97 / 96.32 | 60.30% | 8,386 / 14,475 | 59.03% |
| [Workspace reuse](07d6af99/boundary-kubernetes-summary.json) | identical | 34.75 / 97.86 | 34.85% | 4,413 / 14,292 | 30.71% |
| [Workspace reuse](07d6af99/boundary-kubernetes-summary.json) | body edit | 40.58 / 98.04 | 40.52% | 5,010 / 14,520 | 34.16% |
| [Workspace reuse](07d6af99/boundary-kubernetes-summary.json) | API edit | 36.12 / 92.56 | 39.02% | 4,474 / 14,108 | 31.60% |

The CPU ceiling is 50% for the identical and body cases and 100% for
the API edit. Each time ceiling is 110%. Every run passed the starting
load and answer checks. The faster scan cleared the time ceilings but
still missed two CPU limits. Workspace reuse cleared all six limits.
A single pair can still exceed a limit. For example, the first identical
pair used 55.6% of the reference CPU time.

## What changed

The earlier two builds each ran one additional package load covering
6,573 packages for **every** new checkout. The final build reused the
existing package list in all 15 admissions. A full checkout inventory
must match the source, module declarations, vendor metadata, SDK and
cache inputs. Only the supported source differences can cross that check.
The local session parses and checks changes. When the evidence is
incomplete, the ordinary package driver runs.

Reusing the list does not eliminate parsing. Median parse counts went
from 3,258 to 3,816 on identical trees, from 3,819 to 4,538 on body
edits and from 3,840 to 4,527 on API edits. Median syntax checks stayed
at 427 for identical trees and between 563 and 564 for the edits.
The builds also differ in session setup and their engine dependencies.
These comparisons measure the combined builds.

## Evidence and reproduction

The Linux amd64 host reported 16 logical CPUs. The process group had a
44 GiB memory limit. All runs used Go 1.27.5, the pinned Kubernetes
checkout `1713caffe1c7`, the [same oracle](kubernetes-oracle.json.gz)
and the [same private gopls](gopls.manifest.json). Each recording
contains 40 observations across five rounds, two services and four
cases including the control. The original observation digest is in
`publication.sourceSHA256`. Each summary also identifies the original
archive and executable.

- [Original recording](09b45cee/boundary-kubernetes.json.gz) and [scan update](625a0b9b/boundary-kubernetes.json.gz) use the sources described in the [attachment report](README.md#recheck-the-results).
- [Workspace recording](07d6af99/boundary-kubernetes.json.gz) used `07d6af9915f9ea39e2c76789429ae767e9670556` with both fork modules built locally at [d4d1683e](https://github.com/go-extras/golang-tools/commit/d4d1683e60e68c10205b18a4bd449578c2f0ae64) as preview `.21`.

The following check rebuilds the last trial's source tree excluding
`docs/`. Use a clone with this report's history, including [edcf11bf](https://github.com/go-extras/goplsd/commit/edcf11bf1b3c7bd6bbe60458e22f6c28a6ba4940)
and [c2ac9396](https://github.com/go-extras/goplsd/commit/c2ac939655128e3c8c3cade8602e4aa7c41a93d9).
The temporary index leaves the checkout unchanged. The trial predates
the later MCP startup and workspace fixes in the integration branch.
A new build has its own revision and requires its own measurements.

The trial used the dependency layout of `edcf11bf` with both fork versions
set to `.21`. Rebuild `go.mod` from that base so later changes to direct
dependencies do not affect the checksum. The report commit supplies
`go.sum` and the six engine files.

```sh
(
  set -eu
  scratch=$(mktemp -d)
  trap 'rm -f "$scratch/index" && rmdir "$scratch"' EXIT
  export GIT_INDEX_FILE="$scratch/index"
  result=research/qualification/results/worktrees-linux-kubernetes/07d6af99/boundary-kubernetes.json.gz
  revision=$(git log -1 --diff-filter=A --format=%H -- "$result")
  test -n "$revision"
  git read-tree edcf11bf1b3c7bd6bbe60458e22f6c28a6ba4940
  git restore --staged --source=c2ac939655128e3c8c3cade8602e4aa7c41a93d9 -- internal/watch
  module=$(git show :go.mod | sed 's/-goplsd\.20$/-goplsd.21/' | git hash-object -w --stdin)
  git update-index --cacheinfo "100644,$module,go.mod"
  git restore --staged --source="$revision" -- go.sum \
    internal/engine/sibling_source_linux_test.go \
    internal/engine/source_branches_unix.go \
    internal/engine/source_verifier_linux.go \
    internal/engine/source_verifier_unix.go \
    internal/engine/source_workspace_linux_test.go \
    internal/engine/source_workspace_unix.go
  git ls-files -z docs/ | git update-index --force-remove -z --stdin
  test "$(git write-tree)" = 379e34f3bd50cec3c97426c89ac40450da159457
)
```

From the repository root, replay the 120 Kubernetes observations and
the corresponding x/tools checks without starting a service.

```sh
python3 -B -m unittest discover -s scripts -p 'test_linux_worktree_admission.py'
```

Before publication we also checked the three original ZIPs, recomputed
the gates and compared the public results to the originals. The offline
test does not require the ZIPs. For a new measurement, use the same
[preparation and cache rules](../../../../docs/shared-engine-qualification.md)
as the [ten-worktree run](README.md#recheck-the-results). Set `work` to an
empty directory. Set `revision`, `archive` and `sha256` to the full Git
revision, original package path and archive SHA-256 for the candidate.
Use the broker extracted from that archive.

```sh
(
  set -eu
  python3 scripts/scale_steady_mix.py manifest kubernetes --output "$work/kubernetes.json"
  export GOPLSD_QUALIFICATION_MANIFEST="$work/kubernetes.json"
  python3 scripts/scale_indexed_boundary.py kubernetes --go "$sdk_go" \
    --prepared "$fixture" --broker "$broker" --backend "$backend" \
    --manifest "$backend_manifest" --oracle "$oracle" \
    --arms shared-gopls shared-engine --repeats 5 --max-reference-load1 3 \
    --output "$work/boundary.json"
  python3 scripts/scale_indexed_boundary_report.py "$work/boundary.json" \
    --candidate "$revision" --oracle "$oracle" --backend-manifest "$backend_manifest" \
    --archive "$archive" --sha256 "$sha256" --output "$work/boundary-summary.json"
)
```
