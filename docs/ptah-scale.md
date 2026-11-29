# Memory and startup across active Ptah worktrees

This companion to the [M3 acceptance map](m3-measurements.md) tests cohorts of
simultaneously active worktrees. The M3 portable checks exercise other
platforms. The resource experiment uses Linux amd64 process PSS and cgroup
counters.

## What the cohort comparison established

At ten active worktrees, goplsd used **4.9% less** steady PSS than a single
shared gopls process. Median probe latency rose from **674 ms to 1,516 ms**.
At 50 requested worktrees, goplsd verified **50/50 worktrees and 400/400
requests** at **28.26 GiB** steady PSS, without OOM kills. Median latency
reached **7.41 s** and p95 reached **8.82 s**. Readiness took **537 s**.
Each cell has one run, so these are observed capacities under this budget.
Memory figures from incomplete cells describe the admitted worktrees.
The [admission-rate control](performance-research.md#why-the-initial-shared-process-reached-fewer-worktrees)
held all 50 in a shared gopls process at 25.88 GiB after serial, paced
initialization. See that control before interpreting the partial default
shared row as a capacity advantage.

![Four plots compare steady memory, initialization CPU, readiness, and query latency by requested cohort size.](scale-figures/ptah-worktrees.svg)

Each table cell gives fully verified worktrees and sampled steady PSS.
An asterisk marks a cell that hit a deadline, guarded admission, or saw an
OOM kill. The [CSV](../research/m3-evidence/ptah-scale.csv) includes the
readiness, CPU, latency and OOM counts. The [raw observations](../research/m3-evidence/ptah-scale.json)
include all samples and structured failures.

| Requested | Separate processes | Shared gopls | goplsd |
| ---: | ---: | ---: | ---: |
| 1 | 1 / 3.82 GiB | 1 / 3.80 GiB | 1 / 4.80 GiB |
| 5 | 5 / 14.06 GiB | 5 / 12.47 GiB | 5 / 12.19 GiB |
| 10 | 10 / 36.81 GiB* | 10 / 27.33 GiB | 10 / 26.00 GiB |
| 25 | 11 / 35.35 GiB* | 22 / 42.39 GiB* | 25 / 24.68 GiB |
| 50 | 10 / 32.26 GiB* | 18 / 42.23 GiB* | 50 / 28.26 GiB |

The 50-worktree shared process stopped admitting after 18 under the memory
guard. Separate processes admitted 12 and suffered two OOM kills. Ten
completed every query. All admitted worktrees returned the same normalized
result for the real workspace symbol across the matrix.

The broker used 6,350 CPU seconds during initialization and another 5,960
CPU seconds during the 50-worktree query phase. The editor polling path
[scans the checkout twice](../internal/editor/state.go) under the same
session operation lock used by [request dispatch](../internal/editor/session.go).
This design makes missed disk updates observable, including changes with
preserved metadata. Each connected editor adds a polling loop.

One static-checkout [attribution trial](../research/m3-evidence/ptah-poll.json)
increased `--poll-interval` from one second to one hour. All 80 queries at
ten active worktrees still matched. The longer interval delays background
observation of disk edits, so it changes the editor freshness policy.

| Ten broker worktrees | One-second interval | One-hour interval |
| --- | ---: | ---: |
| Ready wall time | 93.12 s | 60.42 s |
| Ready CPU time | 1,052 s | 604 s |
| Query CPU time | 336 s | 92 s |
| Query p50 | 1,516 ms | 630 ms |
| Query p95 | 3,145 ms | 1,202 ms |
| Steady PSS | 26.00 GiB | 26.51 GiB |

## Reproduce the cohort comparison

The fixture is public Ptah at
[`e4bfb85`](https://github.com/stokaro/ptah/commit/e4bfb85d0da1aa1ca4ab3090301e0517c48b6980).
It contains 8,199 tracked Go files and five module manifests. The measured
broker was built from goplsd `94c9af1`. All three modes use the
same `v0.24.0-goplsd.2` executable with Go 1.27.4. The separate and shared
gopls modes speak stock LSP. The third mode forwards the same LSP workload
through the broker and uses one backend shard. This matches the semantic
operation across modes. MCP concurrency has separate coverage in the [M3
measurements](m3-measurements.md).

Prepare an isolated Linux PID namespace with read access to process
`smaps_rollup` and cgroup v2 counters. Use a new working directory and a
dedicated dependency and build cache. Set its CPU quota to 12 and memory
limit to 44 GiB for the recorded profile. Prepare the pinned project and
dependencies before measurement. Build the goplsd binary and private backend
with `make private-backend build`.

```sh
python3 scripts/scale_worktrees.py prepare --repository /tmp/ptah \
  --worktrees /tmp/ptah-worktrees --maximum 50
python3 scripts/scale_worktrees.py measure --worktrees /tmp/ptah-worktrees \
  --prepared /tmp/ptah-cache --backend .tools/private-gopls/gopls \
  --broker bin/goplsd --manifest .tools/private-gopls/gopls.manifest.json \
  --counts 1 5 10 25 50 --jobs 6 --rounds 8 --output /tmp/ptah-scale.json
python3 scripts/scale_report.py /tmp/ptah-scale.json \
  --chart /tmp/ptah-scale.svg --table /tmp/ptah-scale.csv
```

The preparation cache contains `modcache`, `gocache`, and a writable
`home` directory. Populate the first two with `go mod download` and
`go list -deps ./cmd/...` using the pinned Go SDK. Install Matplotlib in a
separate Python environment for the optional renderer.

Each trial gets an empty per-mode gopls cache and uses the prepared Go module
and build caches offline. The seed shuffles mode order per cohort. Up to six
worktrees initialize concurrently, and earlier clients stay alive while
later ones open. Readiness requires initial workspace loading, a known real
workspace symbol, and each worktree's own unsaved marker. Eight semantic
requests per admitted worktree repeat the overlay isolation check while the
cohort stays connected. The workload raises the broker's context and
initialization limits for the requested cohort.

Steady PSS is the median of three sampled sums of live broker, gopls,
launcher, and Go descendant PSS. Shared pages are apportioned across
processes. Initialization peak PSS is sampled every 500 ms. CPU is cgroup
usage in the initialization window. The cache files themselves are not
process PSS. The runner records admission refusals, timeouts, and cgroup OOM
kills. After an OOM kill or when anonymous memory reaches 85% of the budget,
the guarded runner stops admitting new worktrees. The first small successful
cells were measured before the guard was introduced and did not reach it.
Partial cohorts retain the PSS observed for admitted worktrees. Their
latency is absent from the complete-cohort series.

## Startup and cache experiments

![Startup timing by checkout type and new type dependency records created by the sibling checkout.](scale-figures/ptah-cache.svg)

The rehash variant cut the same-checkout median from **1.88 s to 0.35 s**
(**5.4×**) and CPU time from **7.43 s to 1.42 s**. A sibling checkout
took about **3.56 s** on both variants. The portable type dependency key
eliminated **1,770 duplicate records** in the sibling checkout. Its median
startup moved from **3.59 s to 3.45 s**, and CPU from **27.11 s to 24.75 s**.

| Experiment | Checkout | Baseline | Candidate |
| --- | --- | ---: | ---: |
| Warm load with rehash | Cold | 4.63 s | 4.62 s |
| Warm load with rehash | Same | 1.88 s | 0.35 s |
| Warm load with rehash | Sibling | 3.56 s | 3.57 s |
| Portable type dependency keys | Cold | 4.66 s | 4.62 s |
| Portable type dependency keys | Same | 1.90 s | 1.90 s |
| Portable type dependency keys | Sibling | 3.59 s | 3.45 s |

All 18 observations in each experiment resolved the same relative file and
range. The [warm-load data](../research/m3-evidence/ptah-warm.json) and
[type dependency data](../research/m3-evidence/ptah-typerefs.json) include the
three observations per cell, CPU totals, and record counts.

The [stat validation patch](../research/gopls-patches/warm-load-rehash.patch)
applies to the exact upstream candidate listed in the M3 acceptance map. It
makes the shared validation helper read and verify mutable inputs. The
original stack failed all three saved-file probes after equal-size,
preserved-mtime source changes. The experimental variant passed those tests
alongside the other cases in the same matrix. The [correctness run](../research/m3-evidence/warm-load-rehash.json)
has 90 matches and six expected refusals of damaged cache namespaces.

The [portable typerefs patch](../research/gopls-patches/portable-typerefs.patch)
applies to stock gopls v0.24.0. It only changes keys for the encoded dependency
reachability summaries used during type-checking. Files eligible for reuse use
the ordered selected basenames and content hashes together with the exact
package ID and imported package IDs and names. Open overlays and unavailable
file content use the original URI-bearing key. The payload has declaration
names and package IDs. It carries no checkout positions. A focused upstream
test checked key separation for edited content, changed import metadata,
and open documents. A [native differential](../research/m3-evidence/portable-typerefs-correctness.json)
observed 90 matches and six expected refusals of damaged namespaces across
the same invalidation cases as the warm-load study.

The [Ptah startup probe](../scripts/scale_startup.py) alternates binaries
across trials and restarts each one in a cold checkout, the same checkout
with its warmed cache, then its sibling checkout with that same cache. It
checks a real rooted definition before timing stops. After shutdown it also
counts persistent `-typerefs` index entries. These counts show which keys
were populated. They do not directly count lookup hits or prove heap sharing.
The experimental binaries have separate namespaces from the production
private backend.

To reproduce the Ptah startup cells, build a binary with `go build -trimpath`
for each parent and patched variant. The two upstream revisions for the warm
comparison are pinned in the [M3 warm-load procedure](m3-measurements.md#warm-initial-workspace-load).
Apply the rehash patch from the x/tools repository root. Apply the other two
experimental patches from the gopls v0.24.0 module root. Use a clean copy for
each patch so the effects remain independent.

```sh
python3 scripts/scale_startup.py --worktrees /tmp/ptah-worktrees \
  --prepared /tmp/ptah-cache --baseline /tmp/warm-base/gopls \
  --candidate /tmp/warm-rehash/gopls --kind warm-load --trials 3 \
  --output /tmp/ptah-warm.json
python3 scripts/scale_startup.py --worktrees /tmp/ptah-worktrees \
  --prepared /tmp/ptah-cache --baseline /tmp/stock/gopls \
  --candidate /tmp/portable-typerefs/gopls --kind typerefs --trials 3 \
  --output /tmp/ptah-typerefs.json
```

## Live-heap and on-demand diagnostics experiment

![Physical memory and verified worktree counts with whole-workspace and open-file diagnostics.](scale-figures/ptah-diagnostics.svg)

At ten worktrees, open-file diagnostics cut readiness from **59.93 s to
28.16 s** and CPU time from **611 s to 306 s**. Steady PSS fell from
**27.08 GiB to 23.11 GiB**. The post-GC live heap estimate fell from
**16.84 GiB to 10.10 GiB**. Parsing allocations account for several of
the largest live entries in both profiles, followed by input buffers,
positions, and type-checking structures. [Paired heap samples](../research/m3-evidence/ptah-heap.json)

| Requested, open-file profile | Verified | Steady PSS | Ready wall time |
| ---: | ---: | ---: | ---: |
| 25 | 25 | 28.34 GiB | 74.05 s |
| 50 | 45 | 42.54 GiB | 98.63 s |
| 100 | 43 | 41.19 GiB | 94.19 s |

The guard refused new admissions in both partial cohorts. No OOM kill
occurred. The shared stock process illustrates the effect of the
diagnostics scheduler without the broker's per-editor inventory policy.
Its comparison is separate from the private-runtime architecture matrix.
[Large navigation cohorts](../research/m3-evidence/ptah-ondemand.json)

The [on-demand diagnostics patch](../research/gopls-patches/on-demand-diagnostics.patch)
adds a research-only switch on stock gopls v0.24.0. The default profile
runs whole-workspace diagnostics after loading metadata. The experimental
profile limits push diagnostics to changed open files. Metadata loading,
workspace-symbol search, and request-driven type checking remain available.
The tested semantic paths are the real Ptah symbol, isolated unsaved markers,
and a rooted declaration reached by an actual source import. Workspace-wide
push diagnostics are outside the reduced profile.

The [heap runner](../scripts/scale_heap.py) compares both profiles using
one binary and one shared gopls process. It captures PSS before requesting a
forced Go GC and records the live-heap allocation summary immediately
afterward. Only the numeric summary and function names are retained. The
profiling endpoint stays inside the disposable process namespace. The
experimental cohort runs verify startup, symbol search, worktree isolation,
and a checkout-relative definition. A separate [open-file smoke probe](../research/m3-evidence/open-file-diagnostics.json)
on macOS ARM64 verified that both profiles publish a newly introduced type
error and clear it after the overlay is repaired.
Results from this profile belong to navigation-first agents because the
background diagnostics contract is different.

```sh
python3 scripts/scale_worktrees.py prepare --repository /tmp/ptah \
  --worktrees /tmp/ptah-worktrees --maximum 100
python3 scripts/scale_heap.py --worktrees /tmp/ptah-worktrees \
  --prepared /tmp/ptah-cache --backend /tmp/ondemand/gopls \
  --profiles workspace on-demand --counts 10 --output /tmp/ptah-heap.json
python3 scripts/scale_heap.py --worktrees /tmp/ptah-worktrees \
  --prepared /tmp/ptah-cache --backend /tmp/ondemand/gopls \
  --profiles on-demand --counts 25 50 100 --output /tmp/ptah-ondemand.json
```
