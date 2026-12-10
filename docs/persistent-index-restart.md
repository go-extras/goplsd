# Persistent semantic artifacts: the restart floor

Status: the floor passes for #122 and a prototype is authorized. On Linux
the prototype store also passes the 30% end-to-end restart criterion on both
corpora; macOS and the memory and #44 criteria are still open. This page fixed
its decision criteria before any measurement was collected; the results and
the decision are added below them.

## Question

Can a persistent store of semantic artifacts make a daemon restart cheap
enough to justify it? #122 requires the complete restart through
`goplsd mcp --indexed` to improve by at least 30% in wall time and by at least
30% in owned-process-tree CPU on both pinned corpora. The
[storage study](persistent-cache-storage-study.md) selected SQLite inline for
that experiment, but it timed the stores in isolation, not a daemon restart.

## Upper bound before a prototype

After a restart, a store still has to start the service, discover the
checkout, and establish the current identity of every input under the
accepted freshness contract: modification time and size, a reread inside the
young-file window, and per-request reconciliation. Only then may it read,
check, and decode the artifacts it saved. It can skip only the work whose
result it stored, such as metadata decoding, type checking, and fact
extraction.

A second clean worktree with the same content, attached to a live service that
has just indexed the first one, skips that work without any of the store's
costs. Its artifacts are already in memory: there is no disk read, checksum,
or decoding. It may also borrow the first worktree's metadata graph and
module-cache proof, which a restarted service would have to establish again.
The service still discovers the second worktree and proves its inputs.

Its attach cost is therefore a lower bound on a restart that restores from
disk, and the difference from the first attach is an upper bound on the saving
a store can give. The experiment measures that floor first. A store is built
only if the floor passes every criterion below, and the store must then pass
#122's end-to-end criteria with its own costs included.

## Workload

- Corpora: Ptah and `golang/tools` at the revisions pinned by the qualification
  manifests, each prepared with the oracle's `prepare` step. That gives clean
  worktrees `w01` and `w02` of one repository, prepared Go build and module
  caches, and the independent gopls answers for the corpus probes.
- Each round starts from its own copy of the prepared Go build cache and
  reads the prepared module cache, which the service only reads. An
  unmeasured service first attaches to `w01` and stops, as the daemon before
  a restart would. The measured service then starts with a new runtime
  directory and the same Go build cache. This is a daemon restart with warm Go
  caches and lost semantic state, not a cold machine; the OS file cache is not
  controlled.
- Restart cost: the interval from starting the service, through registering
  the repository, to the first indexed MCP attach to `w01` that returns
  oracle-verified definition and references answers for every probe. It is
  measured as wall time and as CPU time of the service process tree,
  including Go command children and the MCP launcher.
- Floor: in the same service, after the `w01` client has closed, an indexed
  MCP client attaches to `w02` and is measured over the same steps. The
  service start interval is added to both.
- Rounds: at least five per corpus and platform. The order within a round is
  fixed, because the floor depends on the first attach.

## Criteria

For each round, the floor saving is
`1 - (start + w02 attach) / (start + w01 attach)`, computed for wall time and
for CPU.

1. Validity: every answer matches the oracle, and the `w02` attach performs no
   type check. Otherwise `w02` does not bound a restore, and the experiment
   needs a different floor before any decision.
2. On a platform, a corpus passes if the median floor saving over its rounds is
   at least 30% for wall time and at least 30% for CPU.
3. If a corpus fails on every measured platform, the result is NO-GO: no store
   is built and the implementation criteria of #122 are not started. A pass on
   both corpora authorizes only the prototype. It is not a product decision.

The thresholds come from #122 and were committed before any measurement for
this experiment. They are not changed after results are known; a later change
needs a new experiment with its own record.

## Results

The harness is `scripts/scale_index_restart_floor.py`. Every answer in every
round matched the oracle. In every round the `w02` attach performed no type
check and no `go list`: it reused the `w01` metadata graph and every package
artifact. The floor is therefore valid on both corpora.

The Ptah oracle was recorded with `--smoke`. The frozen base manifest pins the
`v0.24.0-goplsd.2` backend executable, while the measured service and the
oracle use the current `v0.24.0-goplsd.4` build. Both record the same exact
executable digests, and the harness refuses a mismatch.

A first Linux run used only a copy of the prepared Go build cache. That cache
lacked export data for the service's build configuration: one
`go list -deps -export` over `golang/tools` took 5.2 s on that copy and 0.44 s
when repeated. The first attach therefore rebuilt export data that a restarted
daemon would find in its cache, which overstated the saving. That run was
discarded and is not published. The workload above describes the corrected
procedure, which runs one unmeasured service before each restart.

### Linux amd64

A container on a 6-CPU host. The prepared worktrees are on tmpfs, so the event
journal applies; the runtime directories and the Go build cache copy are on
the container's disk. Medians of five rounds:

| Corpus | Start | First attach | `w02` attach | Floor saving, wall / CPU |
| --- | --- | --- | --- | --- |
| `golang/tools` | 0.24 s, 0.22 s CPU | 2.50 s, 2.99 s CPU | 0.58 s, 0.58 s CPU | 67% / 72% |
| Ptah | 0.24 s, 0.22 s CPU | 9.54 s, 11.7 s CPU | 1.50 s, 1.48 s CPU | 82% / 86% |

The first attach type-checked 215 packages on `golang/tools` and 828 on Ptah,
and ran one `go list -deps -export`. Its largest recorded stages were type
checking, fact indexing, `go list`, and the module-cache inventory. The `w02`
attach spent its time on rebasing the retained graph, re-observing the
module-cache proof, and hashing its own inputs.

Raw rounds and the reduced summaries are in
[research/qualification/results](../research/qualification/results/README.md).

### macOS arm64

Pending. Under criterion 3 a macOS result cannot reverse the decision below,
because neither corpus can now fail on every measured platform. It shows the
margin on a platform without the event journal.

## Decision

The floor passes on both corpora, so a store is not ruled out and the
prototype is authorized. This is not a product decision.

The margin bounds what the prototype may spend. On Linux, a restored restart
must stay at or below 70% of the measured restart: 1.92 s wall and 2.25 s
CPU on `golang/tools`, and 6.85 s wall and 8.35 s CPU on Ptah. The floor
already uses 0.82 s and 0.80 s, and 1.75 s and 1.70 s. What remains, 1.10 s
wall and 1.45 s CPU on `golang/tools`, must cover opening the store, validating the
manifest and the module-cache proof, and reading, checking, and decoding the
artifacts the first answers need. `golang/tools` is the tighter corpus.

## End-to-end restart with the prototype store

The [artifact store](semantic-artifact-store.md) was selected with
`serve --experimental-artifact-store` for these measurements. After a
restart the service runs discovery and the full input proof. When a
package's key is missing from memory, the engine reads and decodes it
from the store. A miss or error triggers a type check.

### Method

The [storage study](persistent-cache-storage-study.md#separately-authorized-implementation-plan)
fixed the criterion before the prototype existed: five order-balanced pairs
on both pinned corpora, persistence disabled versus enabled, through
`goplsd mcp --indexed`. Cold restart wall time and owned-tree CPU must each
improve by at least 30%. `scripts/scale_index_restart_store.py` implements
it with the fixture, oracle, and binaries of the floor.

A pair runs both arms; the first arm alternates between pairs. Each arm copies
the prepared Go build cache and runs one unmeasured service over `w01`, which
with the store enabled also fills the store. A fresh service then starts in
the same runtime directory with the same caches and store, and the arm times
its start and the first indexed attach to `w01` with all probes. The runtime
directory stays the same because a restarted daemon keeps it, and the index
profile includes the environment that points into it. The saving of a pair is
`1 - (start + attach with the store) / (start + attach without it)`, and the
verdict uses the median of five pairs. A run is invalid unless every enabled
attach restored packages from the store without a store error.

### Linux amd64

A container with 6 CPUs and 12 GiB of memory on a shared host. Unlike the
floor run, the prepared worktrees, caches, and runtime directories are all on
the container's disk, so absolute times differ from the floor table; each pair
compares arms on the same disk. Runs 1 to 3 used the same fixtures and Go
code; runs 2 and 3 rebuilt the broker from a later commit that changed only
the harness. Run 4 measured the schema 2 store with its size and age bounds
(#192) and the replacement of damaged payloads (#194), with a broker built
from 1ecbb19. Every answer in every pair matched the oracle. Medians of five
pairs, service start plus first attach:

| Corpus | Run | Disabled | Enabled | Saving, wall / CPU | Steady memory, disabled / enabled |
| --- | --- | --- | --- | --- | --- |
| `golang/tools` | 1 | 0.23 + 2.05 s | 0.29 + 1.16 s | 40% / 37% | not measured |
| `golang/tools` | 2 | 0.29 + 2.22 s | 0.34 + 1.44 s | 31% / 33% | not recorded |
| `golang/tools` | 3 | 0.24 + 2.15 s | 0.30 + 1.35 s | 33% / 35% | 117 / 69 MiB |
| `golang/tools` | 4 | 0.23 + 2.22 s | 0.28 + 1.09 s | 41% / 35% | 115 / 65 MiB |
| Ptah | 1 | 0.29 + 8.21 s | 0.29 + 4.09 s | 48% / 45% | not measured |
| Ptah | 2 | 0.24 + 8.60 s | 0.31 + 4.77 s | 42% / 42% | not recorded |
| Ptah | 3 | 0.41 + 15.78 s | 0.52 + 10.50 s | 45% / 42% | 445 / 203 MiB |
| Ptah | 4 | 0.23 + 7.91 s | 0.29 + 4.01 s | 48% / 43% | 440 / 196 MiB |

All four runs meet the wall and CPU criteria on both corpora, but the margin
on `golang/tools` is small: runs 2 and 3 saved 31% and 33% of wall time
against the 30% threshold. Run 1 passed the timing criteria before memory
sampling was added. Run 3 passed both timing and memory. Run 2's summary is
invalid, because it recorded no memory (see below).
Single pairs vary more than the medians. In run 3 one `golang/tools` pair
saved nothing, and one Ptah pair was 33% slower with the store. Other
workloads started on the host during run 3: its disabled Ptah attach ranged
from 9.2 s to 25.8 s, and discovery with `go list` varied by a similar factor
in both arms. The store does not change discovery, so this points to host
load.

With the store, the first attach type-checked no package in any pair of any
run. It restored 216 packages on `golang/tools` and 829 on Ptah, one more than
the disabled arm counted as type checks. The store held about 10.7 MB and
51.7 MB. Starting with the store adds hashing the executable and opening the
database, 2 to 118 ms in the start medians. In the first pair of run 1 the
store lookups took 77 ms and 374 ms in total. 276 of the 492 lookups on
`golang/tools` and 1,216 of the 2,045 on Ptah were for packages that reference
compiler export data, which the engine never saves, so they could not hit.
Most of the remaining time is discovery with `go list` and the module-cache
inventory, which the store does not replace: 1.78 s and 0.97 s of Ptah's
4.09 s in the first pair of run 1.

Steady memory follows the #44 method: 3 s after the first attach, the median
of five PSS samples of the product tree, one second apart. Run 1 predates it.
Run 2 recorded no memory, because the container's default AppArmor profile
denied reading `/proc/<pid>/smaps_rollup` of the product processes. The
harness now stops in that case, and the report marks a current-format run with
any missing memory sample invalid; run 1's format did not sample memory. Run 3 used a container started with
`--security-opt apparmor=unconfined`. With the store, steady memory was 59%
of the disabled arm on `golang/tools` and 46% on Ptah. The sample does not
separate live heap from heap that the Go runtime has not yet returned after
type checking, so part of that difference may be timing. The criterion only
requires the enabled arm to stay within 110%.

Run 4, with schema 2, passed timing and memory on both corpora. Its pairs
saved 36% to 60% of wall time and 33% to 46% of CPU on `golang/tools`, and
45% to 52% and 42% to 47% on Ptah. The disabled Ptah attach ranged from
7.8 s to 8.7 s, so the host was quieter than in run 3. Every enabled attach
restored 216 and 829 packages without a type check. The store held 10.7 MB
and 51.9 MB, about 0.2 MB more on Ptah than with schema 1, which is the use
table. Starting with the store took 50 to 60 ms longer than without it in
the medians; besides hashing the executable and opening the database, the
start now prunes other builds' databases and unused payloads, of which this
run had none.

Raw pairs and the reduced summaries of all four runs are in
[research/qualification/results](../research/qualification/results/README.md).

### macOS arm64 harness check

One synthetic pair exercised the packaged broker from `7b77ef8` with its
`v0.24.0-goplsd.4` backend, separate APFS Go build caches, and SQLite under the
private system runtime directory. Both arms matched the native definition
and references oracle at both probes and reported product-tree physical
footprint. The disabled arm type-checked five packages. The enabled arm
restored five packages with zero type checks and zero store errors.

The pair used `GOMAXPROCS=2` and reduced process priority under
high host load. It checks the harness and restore path.

### macOS arm64 restart pairs

Five alternating pairs per corpus ran on a Mac with 18 logical CPUs, 48 GiB
of RAM, and APFS. The run used broker `7b77ef8`, harness `5da2f49`, Go
1.27.4, Python 3.13.17, and the packaged `v0.24.0-goplsd.4` backend. Each
process had a 224-descriptor limit. Worktrees, runtime files, and per-arm
Go build-cache copies shared the APFS filesystem. Each arm's unmeasured
first attach succeeded on its first attempt. The Go module cache was
prepared before measurement. The operating system's file cache was
uncontrolled. Recorded one-minute loads at arm boundaries ranged from
3.8 to 8.5.

| Corpus | Wall off / on | CPU off / on | Paired saving, wall / CPU | Steady physical footprint off / on | Verdict |
| --- | ---: | ---: | ---: | ---: | --- |
| `golang/tools` | 2.15 / 1.78 s | 2.17 / 1.60 CPU-s | 15.8% / 24.6% | 113.7 / 57.7 MiB | FAIL |
| Ptah | 8.24 / 6.68 s | 6.90 / 4.70 CPU-s | 19.0% / 31.6% | 454.0 / 185.0 MiB | FAIL |

The off/on columns show medians. Saving is the median of the five
within-pair savings. Every probe matched the native oracle. The enabled
arms restored 216 and 829 packages respectively, with zero store errors
and zero type checks. All five wall savings for each corpus fell below
30%. Their ranges were 15.7–21.1% and 18.6–19.2%. CPU savings were
23.2–28.9% and 31.2–32.9%.

The remaining costs are discovery and external input validation. With the
store, median `go list` and external inventory wall times were 768 and
372 ms on `golang/tools` and 3.75 and 1.57 s on Ptah. The corresponding
disabled-arm values were 767 and 374 ms and 3.76 and 1.57 s. The median
`store-restore` stage took 18 and 84 ms. The median remaining wall-time
gap to the 30% target was 301 and 905 ms across the paired observations.
The lookup stage is smaller than the gap on both corpora. A further
restart experiment would need to remove discovery or validation work
while preserving the accepted source and profile checks.

The [raw pairs and summaries](../research/qualification/results/README.md)
record the tool digests and each observation. The unchanged
`scale_index_restart_store.py report` command reproduces both verdicts.

### The #44 criteria with the store enabled

The end-to-end gate also requires the six #44 criteria to stay within 110%
with the store enabled. These runs used the published #44 harnesses on Ptah
with ten contexts, in the Linux amd64 container of the restart runs (6 CPUs,
12 GiB, overlay filesystem without a snapshot journal, shared host). Every
cell starts a new service with an empty store, so the store arms pay for
saving each type-checked package and never restore; the restart runs above
measure restoring. The two arms alternate their order between repeats.

The batch cohort ran `scripts/scale_indexed_mcp.py` with the arms
`indexed-batch` and `indexed-batch-store`, `--shared-prepared-go-caches
--rounds 8 --pss-by-role --memory-settle-seconds 3 --extended`, and five
repeats. The single-operation cohorts ran the arms `indexed-mcp` and
`indexed-mcp-store` with `--operation definition` or `references` at 1 and 8
requests per agent. The 10-to-11 cohort ran `scripts/scale_indexed_boundary.py`
five times without and five times with `--experimental-artifact-store`,
interleaved. Pass 1 used a broker built from the production sources of
73b1510. Pass 2 used 27111eb, which also skips store lookups for packages
loaded from compiler export (#187), names the store after the running image,
and reports the persister's pending saves and its encode and store times.

| Criterion | Store off | Store on | Ratio |
| --- | ---: | ---: | ---: |
| Steady memory, PSS median of five | 418 MiB | 428 MiB | 102% |
| First correct result, ten attaches, median of five | 15.96 s | 16.00 s | 100% |
| 10-to-11 CPU, identical worktree, median of five | 3.64 s | 3.66 s | 101% |
| 10-to-11 CPU, function-body edit, median of five | 7.53 s | 7.78 s | 103% |
| 10-to-11 CPU minus each pair's ten-only control, identical | 1.53 s | 1.50 s | 98% |
| 10-to-11 CPU minus each pair's ten-only control, body edit | 5.42 s | 5.67 s | 105% |
| Batch pair latency p50 / p95 | 194.7 / 245.3 ms | 196.4 / 261.3 ms | 101% / 107% |
| Differential correctness | | | see below |

`TestIndexedMCPDifferentialEditsAfterStoreRestore` covers differential
correctness: it compares answers restored from the store with gopls across
two worktrees and edits, and requires zero type checks after the restore.

Single operations, p95 over 50 or 400 requests per arm:

| Operation | Requests per agent | Run | p50 off / on | p95 off / on | p95 ratio |
| --- | ---: | --- | ---: | ---: | ---: |
| `definition` | 1 | pass 1 | 236 / 221 ms | 346 / 671 ms | 194% |
| `definition` | 1 | repeat | 209 / 210 ms | 338 / 262 ms | 78% |
| `definition` | 1 | pass 2 | 207 / 231 ms | 239 / 259 ms | 108% |
| `definition` | 8 | pass 1 | 246 / 256 ms | 448 / 442 ms | 99% |
| `definition` | 8 | pass 2 | 236 / 225 ms | 361 / 386 ms | 107% |
| `references` | 1 | pass 1 | 211 / 255 ms | 400 / 709 ms | 177% |
| `references` | 1 | pass 2 | 206 / 211 ms | 306 / 233 ms | 76% |
| `references` | 8 | pass 1 | 290 / 403 ms | 492 / 652 ms | 132% |
| `references` | 8 | repeat | 294 / 333 ms | 462 / 506 ms | 110% |
| `references` | 8 | pass 2 | 279 / 259 ms | 374 / 382 ms | 102% |

Single pairs of 10-to-11 cells vary more: 83% to 148% for the identical
worktree and 74% to 110% for the body edit.

Pass 1 failed three of the four cohorts. The two repeats ran on the pass 1
broker because of those failures, so they are not a balanced sample. Pass 2
then ran all four cohorts again and all four stayed within 110%. In its
`definition` cohort with one request per agent, though, the store cell's p95
was higher in all five pairs, by 2% to 30%.

The instrumented runs show no overlap between saving and queries. In each of
the 20 store cells of pass 2, and in the 10 store cells of the repeats, all
829 payloads were saved before the queries started; pass 2 also recorded no
pending save at that point. Pass 1 predates these counters. Saving the 829 payloads, 52 MB, took 179 to 251 ms of encoding and
253 to 306 ms in SQLite per cell. No query path reads the store: it is used
only when a package is built.

The tails come from whole cells. In a single-request cohort every agent
queries at once, so the ten requests of a cell are slow or fast together, and
the p95 over five cells is the slowest cell. The slow cells had elevated
attach CPU in the same cell, which is consistent with other load on the
shared host but does not prove it, and they occurred in both arms. In the pass 1 `definition` cohort the slow repeat was
slow without the store too: attach took 32.8 CPU-seconds without the store
and 39.0 with it, against about 24 elsewhere. In the pass 2 `references`
cohort with one request per agent the slow cell was the one without the store
(33.5 CPU-seconds). Pooling the passes does not help, because they used
different brokers and host states.

On this host the single-operation criterion is therefore not decided. Pass 1
and pass 2 disagree by more than the 10% margin, and no mechanism ties the
store to query latency.

### Decision rule for the single-operation criterion

This rule was fixed before the run that decides the criterion, after the
passes above. It treats the cell, not the request, as the sample, because the
requests of a cell are not independent.

- Workload: Ptah, ten contexts, the arms `indexed-mcp` and
  `indexed-mcp-store`, `--operation definition` and `references` at
  `--rounds 1` and `8`, `--extended --shared-prepared-go-caches`, and
  `--repeats 10`, so ten cells per arm and cohort with alternating order.
- Statistic: for every cell, the nearest-rank p95 of its requests, which is
  its slowest request at one request per agent; for each arm, the median of
  these cell values.
- Criterion: in each of the four cohorts, the store arm's statistic is at most
  110% of the other arm's. All four must pass.
- Validity: both arms complete all ten cells without a failure, and no cell is
  excluded. `scripts/scale_indexed_report.py` computes the statistic and the
  verdict as `artifactStoreComparison`.
- Host: a Linux amd64 container with 6 CPUs and 12 GiB on a host without
  other measurement work, recording the host's load average every 30
  seconds. If the 1-minute load average exceeds 10 during a cohort, that whole
  cohort runs again, and both runs are published.
- Broker: built from the commit that adds this rule.

The median ignores the slower half of the cells, so a slowdown confined to a
few cells could pass. Added after the run had started and before its results
were read, two more measures are reported for every cohort but do not change
the verdict: how many cells of each arm have a p95 above 110% of the
store-disabled arm's median, and how many store cells still had saves
pending when their queries started.

### The deciding run

The run used a broker built from bd816ff, which adds the rule, in a Linux
amd64 container with 6 CPUs and 12 GiB on a 16-CPU host. The usual shared host
had other measurement work at the time, so this ran on the fallback host,
whose other containers were idle. The 1-minute load average, sampled every 30
seconds, peaked at 2.58, below the limit of 10, so no cohort ran again.
Every cell of both arms completed, and in every store cell all 829 payloads
were saved, with none pending, before the queries started.

| Operation | Requests per agent | Median cell p95, off / on | Ratio | Cells above 110%, off / on | Pooled p95 off / on, for reference |
| --- | ---: | ---: | ---: | ---: | ---: |
| `definition` | 1 | 141 / 141 ms | 99.9% | 0 / 1 | 146 / 143 ms |
| `definition` | 8 | 134 / 130 ms | 97.5% | 3 / 2 | 139 / 141 ms |
| `references` | 1 | 139 / 140 ms | 100.4% | 0 / 0 | 139 / 140 ms |
| `references` | 8 | 145 / 135 ms | 92.7% | 1 / 2 | 148 / 158 ms |

All four cohorts are within 110%, so the single-operation criterion passes.
The slowest cell p95 values were 151 / 161 ms, 167 / 165 ms, 151 / 148 ms,
and 164 / 180 ms without and with the store. On this host the pooled p95 of
#44 also stays within 110% in every cohort.


### Decision rule for queries on a restored store

Every cell above started with an empty store, so those runs price the saves
but not queries answered from restored artifacts. This rule was committed
before the run that applies it.

- Workload: in every cell an unmeasured service attaches and queries all ten
  worktrees, waits until its saves finish, and stops. A new service with the
  same runtime directory, caches, and store is then measured as in the #44
  harness (`scale_indexed_mcp.py --after-restart`). Both arms run the
  previous life, so only the store differs. Cohorts: single `definition` and
  `references` requests at 1 and 8 per agent, and the batch workload at 8
  rounds per agent, ten cells per arm each.
- Statistic: per-cell nearest-rank p95, then the median per arm, as in the
  single-operation rule. Batch cells also compare the median of per-cell p50.
- Criterion: every ratio at most 110%, and the median steady memory with the
  store at most 110% of the median without it.
- Validity: all ten cells of both arms complete without a failed attempt
  and with a steady memory sample, and every store cell reopens a filled
  store: its previous life saved artifacts and stopped with none pending,
  failed, or dropped, and the measured service read from the store without
  an error. The reducer computes this, and the memory criterion, as
  `artifactStoreComparison` with `afterRestart`; the conditions on the
  previous life and memory were made explicit while the run was being set
  up, before any result was read.
- Host and load: as in the single-operation rule.
- Broker: built from the commit that adds this rule.

Cells above 110% of the store-disabled median and per-cell p95 values are
reported beside the verdict, as before, with store hits, misses, and type
checks per cell.

### The restored-store run

The run used a broker built from ddbb0e6, the commit that adds the rule. Its
digest matches the deciding run's broker, since only scripts and documents
changed between the two commits. It ran in the same container shape on the
same fallback host, because the shared hosts were running other work. The
reducer is the one from 3fd0bd5, which applies the memory criterion and the
conditions on the previous life. The 1-minute load average peaked at 2.93.
Every cell of both arms completed. In every store cell, the previous life
saved all 829 payloads with none failed or dropped, and the measured service
restored all 829, with no store miss, no type check, and no new save.

| Cohort | Median cell p95, off / on | Ratio | Median cell p50, off / on | Ratio | Steady memory, off / on | Ratio | Cells above 110%, off / on |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `definition`, 1 per agent | 138 / 139 ms | 101.2% | | | 380 / 347 MiB | 91.3% | 0 / 0 |
| `definition`, 8 per agent | 137 / 134 ms | 97.5% | | | 380 / 347 MiB | 91.3% | 3 / 0 |
| `references`, 1 per agent | 141 / 139 ms | 98.2% | | | 377 / 348 MiB | 92.2% | 0 / 0 |
| `references`, 8 per agent | 138 / 137 ms | 98.8% | | | 379 / 348 MiB | 91.8% | 0 / 2 |
| Batch, 8 rounds per agent | 166 / 166 ms | 100.2% | 122 / 118 ms | 97.1% | 412 / 376 MiB | 91.3% | 0 / 0 |

Every ratio is within 110%, so queries on a restored store pass. The slowest
cells of `references` at 8 per agent were 173 and 186 ms with the store and
143 ms without it; the rule reports them but does not decide on them. With
the store, the ten attaches took 7.3 to 7.4 seconds in total instead of 10.0,
and 10.7 CPU seconds instead of 14.2, for the single-request cohorts; the
batch cohort took 6.7 instead of 9.3 seconds. These totals add up the ten
sequential attaches and their first oracle queries; they exclude the
service's start and registration and the previous life. Steady memory is
the median of five samples taken one second apart, starting three seconds
after the warm query burst. Clients remain connected during sampling.

This run used the schema 1 store; the next section repeats it with schema 2.

### The restored-store run with schema 2

The same rule, harness, container shape, and host, with a broker built from
1ecbb19: the schema 2 store with its use table and its size and age bounds
(#192), and the replacement of damaged payloads (#194). The reducer is the
one from 833fe85, which also requires every store cell to have run with its
store. The 1-minute load average peaked at 2.49. Every cell of both arms
completed, every store cell's previous life saved all 829 payloads with none
failed or dropped, and every measured store cell restored all 829 with no
store miss, no type check, and no new save.

| Cohort | Median cell p95, off / on | Ratio | Median cell p50, off / on | Ratio | Steady memory, off / on | Ratio | Cells above 110%, off / on |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `definition`, 1 per agent | 141 / 141 ms | 99.8% | | | 380 / 347 MiB | 91.3% | 0 / 0 |
| `definition`, 8 per agent | 128 / 134 ms | 104.9% | | | 381 / 348 MiB | 91.5% | 1 / 2 |
| `references`, 1 per agent | 140 / 141 ms | 100.9% | | | 382 / 348 MiB | 91.3% | 0 / 0 |
| `references`, 8 per agent | 140 / 134 ms | 95.9% | | | 382 / 347 MiB | 90.8% | 0 / 2 |
| Batch, 8 rounds per agent | 172 / 166 ms | 96.7% | 120 / 116 ms | 97.0% | 410 / 376 MiB | 91.6% | 0 / 0 |

Every ratio is within 110%, so queries on a restored schema 2 store pass,
and the attach totals match the schema 1 run: 7.3 to 7.4 s and 10.7 CPU
seconds with the store against 9.9 to 10.0 s and 14.2 to 14.3 CPU seconds
without it. Reported beside the verdict: at 8 requests per agent the
slowest cells were store cells, 186 ms for `definition` and 161 and 249 ms
for `references`, against at most 143 and 148 ms without the store. Across
both runs, 6 of the 40 store cells at 8 requests per agent and 2 of the 40
at 1 request per agent were slower than every disabled cell of their
cohort. The cause of the slow cells remains undetermined. The decision
rule uses the median cell p95 for each arm.

The previous life's store files were sampled every 50 ms in one further
store cell with the harness of 94cfea1. While the life filled the store,
the WAL reached 52.3 MB beside a 51.9 MB database, 104 MB in all, because
the first attach saves almost every payload in one transaction and SQLite
keeps a transaction's pages in the WAL until a checkpoint copies them.
After the service stopped, the WAL had been checkpointed and removed, and
51.9 MB remained.
The persister now commits a batch in chunks of at most 16 MiB of payloads,
so a first attach no longer writes one transaction of that size; this
cell has not been measured again.

### Decision rule for the #44 gates with the schema 2 store

The empty-store runs above used schema 1. Schema 2 records each payload's
use and may evict on every save, so the costs of saving can differ, and
#122 also asks that the frozen #44 gates against shared gopls still hold
with the store. This rule was committed before the run that applies it.

- Workload: Ptah with ten contexts, the pass 2 harnesses and flags, and a
  broker from 697e5c2 (schema 2). The batch cohort runs the arms
  `shared-gopls`, `indexed-batch`, and `indexed-batch-store` with
  `--scenarios saved --contexts 10 --repeats 5 --rounds 8 --extended
  --pss-by-role --memory-settle-seconds 3 --shared-prepared-go-caches`;
  the harness rotates their order. The 10-to-11 cohort runs five repeats
  of `scale_indexed_boundary.py --scenarios ten-only identical body`, each
  with one invocation of `indexed-mcp` and `shared-gopls` without the store
  and one of `indexed-mcp` with it, alternating which goes first. The
  single-operation cohorts run `indexed-mcp` and `indexed-mcp-store` with
  `definition` and `references` at 1 and 8 requests per agent, five
  repeats each. One Linux amd64 container with 6 CPUs and 24 GiB for every
  arm, because shared gopls on Ptah needs more than 12 GiB, on a shared
  host. The shared arm runs the same pinned private gopls binary that backs
  the indexed arms, as one shared daemon, not an unpatched upstream build.
- Diverged trees: #44 decides the first correct result for clean and for
  diverged trees. A diverged cohort therefore runs the batch arms again
  with `--worktree-state diverged` (four existing files in different
  packages and one new file, unique in each worktree) and otherwise the
  batch flags, five repeats, after the other cohorts, in a new container
  from the same image with the same limits. It was added on review while
  the batch cohort ran, before any diverged cell and before the batch
  results were read.
- Store criteria, each with the store at most 110% of the run without
  it: steady PSS, first correct result for the ten attaches, 10-to-11 CPU
  totals for the identical and body scenarios, and batch p50 and p95.
- The registered #44 gates compare the store arm with shared gopls. They
  require at least 30% lower steady PSS, first correct result within 110%
  for clean and diverged trees, 10-to-11 CPU at most half for identical
  and body edits, batch p50 and p95 within 110%, pooled individual p95 at
  most 300 ms at both concurrency levels, and oracle agreement. The run
  measures only a store that is empty at start; the restored store's
  latency is in the run above.
- Statistics, each for its own criterion; p50 and p95 by nearest rank.
  Store against no store: the median over the five cells of each arm and
  the ratio of these medians, as pass 2 reduced it, with batch latency per
  cell over its 80 warm pairs. The recorded rule for shared gopls uses
  the median of five per-repeat ratios. For steady PSS, the memory
  reduction is one minus that median. The 300 ms gate uses
  the pooled p95 over all 50 or 400 requests of the store arm
  (`warmOperationMs.p95`), as #44 published it. This bullet was made exact
  on review after the batch cohort and two 10-to-11 repeats ran, before any
  single-operation cell and without reading results.
- Validity: every cell completes and passes its harness checks, every
  store cell saves with no failed or dropped save, and the shared arm keeps
  its steady memory sample. A cell that the kernel stops for memory is
  reported as censored, and no ratio is computed from its cohort. Each
  10-to-11 invocation keeps its own ten-only control for every arm, and the
  raw results stay paired.
- Single-operation latency with the store against without it is reported
  here but decided by the restored-store rule above, which needs ten cells
  per arm.
- The verdict is reduced from the raw results with the published reducers,
  `scale_indexed_report.py` and the boundary harness's report, with the
  ratios computed from their summaries.

### The #44 gates with the schema 2 store

The broker was built from source archive `2f4100b`, which adds the
registered rule to `697e5c2`. The raw data records its binary SHA-256 and
the empty VCS stamp. Every cell completed and passed its harness checks.
The store saved 829 payloads per clean cell,
837 in the boundary body-edit cells, and 952 in the diverged batch cells.
No saves failed, dropped, or stayed pending. Shared gopls reached 12.8 GiB
steady PSS in the clean batch cohort. All cells completed within the
24 GiB container limit.

| Criterion | Shared gopls | Store off | Store on | On / off | On / shared | Gate |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Steady memory, PSS | 13,078 MiB | 411 MiB | 422 MiB | 102% | 3.2% | at most 70% |
| First correct result, ten clean attaches | 42.75 s | 9.26 s | 9.29 s | 100% | 21.7% | at most 110% |
| First correct result, ten diverged attaches | 44.60 s | 23.09 s | 23.13 s | 100% | 52.9% | at most 110% |
| Batch pair p50 | 270.6 ms | 121.5 ms | 119.4 ms | 98% | 43% | at most 110% |
| Batch pair p95 | 634.9 ms | 161.1 ms | 166.7 ms | 104% | 26% | at most 110% |
| Total CPU, identical eleventh worktree | 18.42 s | 2.27 s | 2.28 s | 100% | 12% | at most 50% |
| Total CPU, eleventh worktree with a body edit | 21.27 s | 4.79 s | 4.72 s | 99% | 22% | at most 50% |
| Incremental CPU, identical eleventh worktree | 16.35 s | 0.81 s | 0.80 s | 99% | 4.9% | at most 50% |
| Incremental CPU, eleventh worktree with a body edit | 19.08 s | 3.29 s | 3.23 s | 98% | 16.9% | at most 50% |

The values are medians of five repeats. On / off is the ratio of these
medians. For batch results and CPU totals, on / shared is the median of
the five per-repeat ratios. The registered store-on/off CPU comparison
uses the totals. The [#44 owner criteria](https://github.com/go-extras/goplsd/issues/44#issuecomment-7385978615)
specify incremental CPU, and the [frozen protocol](../research/shared-index/experiment.json)
specifies total CPU with a ten-only control reported alongside it.

The registration left the CPU interpretation unresolved. After the run,
we also subtracted the same-round ten-only control. The table shows the
ratio of the median increments. The median of the five paired incremental
ratios is 4.53% for the identical worktree and 16.40% for the body edit.
All three calculations meet the 50% limit. The pre-run calculations and
post-run incremental calculations are both retained in the summary.

The batch p50
ratios against shared gopls range from 0.36 to 0.98, because in one repeat
shared gopls answered at a p50 of 122 ms instead of 255 to 339 ms. Each
10-to-11 invocation's ten-only control took a median of 1.45 s without the
store, 1.49 s with it, and 1.93 s in shared gopls. With diverged trees, steady
PSS was 506 MiB with the store, 103% of the run without it and 3.9% of
shared gopls, and the batch p50 and p95 with the store were 99% and 101%
of the run without it.

| Operation | Requests per agent | Requests per arm | Pooled p95 with the store | Median cell p95, off / on | On / off |
| --- | ---: | ---: | ---: | ---: | ---: |
| `definition` | 1 | 50 | 150.0 ms | 153.1 / 150.0 ms | 98% |
| `definition` | 8 | 400 | 137.3 ms | 142.3 / 129.6 ms | 91% |
| `references` | 1 | 50 | 142.0 ms | 136.4 / 142.0 ms | 104% |
| `references` | 8 | 400 | 138.4 ms | 131.7 / 130.1 ms | 99% |

All four pooled p95 values are below the 300 ms gate; without the store
they were 136.4 to 153.7 ms. Pass 2 measured 361 to 386 ms at 8 requests
per agent in both arms, in a container of the same size on another shared
host, so this absolute gate depends on the host as well as on the product.
The cell ratios are reported, not decided; the restored-store rule decides
single-operation latency with the store.

The batch and individual-query cohorts used overlayfs with the snapshot
journal unsupported. During warm requests, each single-request store cell
recorded 10 proof attempts and 10 inventory scans. With eight concurrent
requests per agent, 80 warm proof attempts shared 10 to 13 scans. Warm batch
cells recorded 80 attempts and 80 scans. Including attach, the respective
cell totals were 50/50, 120/50–53, and 100/100. The separate
[restored differential tests](semantic-artifact-store.md#default-location-and-overrides)
cover semantic results after edits. The timing cohorts verified their
answers against the independent oracle.

With a store that is empty at start, schema 2 meets the measured #44
performance gates on Linux amd64 and stays within 110% on the registered
store-on/off comparisons. The macOS qualification is pending. Raw
results, the reducer summaries, and the verdict are in
[research/qualification/results](../research/qualification/results/README.md);
`research/qualification/store_44_gates.py` computes the verdict from the
raw results.

### Decision rule for sustained edits with the store

The runs above measure attaches and queries. None keeps a service saving
while files change, so the bounds of schema 2 have not been watched under
edits. This rule was committed before the runs that apply it.

- Workload: the sustained churn harness on `golang/tools`
  (`scale_indexed_churn.py`) with ten indexed worktrees, ten agents, and
  one editor. Every second it edits `go/packages/visit.go` in the next
  worktree and verifies the answer against the oracle, for two hours, then
  idles for 15 minutes. Each worktree alternates between its original file
  and one with a comment that carries the edit's iteration, so every other
  edit gives the package new content and a new artifact key, and the edits
  between restore content the store already holds. The store arm adds
  `--experimental-artifact-store` with a new store; the other arm runs
  without it. Both run one after the other, the store arm first, in one
  Linux amd64 container with 6 CPUs and 12 GiB.
- Bound: the store's files (database, WAL, and shared memory) stay below
  2 GiB, twice the limit, in every 50 ms sample, and the writer ends with
  no failed or pending save. The reducer takes the largest directory total
  it has: the samples' peak, the memory phases, the idle samples, and the
  files after the stop.
- Costs: churn CPU per verified edit, median and nearest-rank p95 edit
  time, and the median memory at the end of churn and after idle, each at
  most 110% of the run without the store.
- Validity: both runs complete under the harness's own checks: every edit
  and post-idle query matches the oracle, generations increase, and the
  topology holds.
- One pair only: the cost ratios screen for a regression. If one exceeds
  110%, the pair is repeated in the reverse order before anything is
  concluded from it.
- Broker and harness: from 5dfa705. [The registered rule](https://github.com/go-extras/goplsd/commit/738d475)
  predates the paired runs.
  `scale_indexed_churn_report.py --baseline` computes the verdict and
  refuses two runs that differ in anything but the store: corpus, fixture,
  tools, binaries, harness, platform, workload, or memory metric.

Dropped saves, saves per edit, the database's growth rate, and the WAL
peak are reported beside the verdict. The 5dfa705 harness does not check
the broker's exit status after the stop. File samples can show whether a
WAL remained after the process exited. Later harnesses require a zero exit
status and mark the run complete only after the stop.

A comment leaves the package's export data unchanged, so an edit checks
and saves only `go/packages` itself, about 1.6 saves per edit in the smoke
run. An edit that changes a signature or a type checks and saves every
package that imports the edited one, so the store grows many times faster
per edit, and that is where the limit and eviction act. This pair does not
cover such edits. The harness also supports `--edit-kind api`, which
appends an exported function named `GoplsdSustainedEdit<n>` to the marked
file. That workload changes the API of `go/packages` and needs a separate
pair under the same criteria.

### Hosted Linux control with an initially empty store

A four-CPU GitHub Actions runner used the archived Linux amd64 broker from
`cdf7b57`, harness `bd9fdba`, Go 1.27.4, and the pinned `golang/tools`
fixture. The store started empty. Ten indexed agents
and one editor completed 6,440 oracle-verified comment edits over two
hours. Every worktree received 644 edits. Every agent and the editor overlay
were verified again after 15 minutes of idle. The writer saved 3,254
payloads during edits and ended with zero failed, dropped, or pending saves.

| Observation | Result |
| --- | ---: |
| Store files at the start of edits | 20.6 MiB |
| Peak observed store files, 162,200 samples | 453.5 MiB |
| Peak observed WAL length | 10.3 MiB |
| Store files after shutdown | 443.7 MiB |
| Product-tree PSS at start / end / after idle | 1,035 / 922 / 639 MiB |
| Peak observed product-tree PSS | 1,116 MiB |

The database grew at 217 MiB/h over the full window and in the second half.
PSS had a positive second-half fitted slope of
57 MiB/h and fell after idle. The surviving database and the sampled WAL
lengths describe this two-hour run below the payload ceiling. The paired
comment run measures overhead against a disabled store, and the separate
full-store API pair exercises eviction at the ceiling.

The Linux snapshot journal was active. During edits the service recorded
6,440 proof attempts and 6,440 inventory scans. After idle, the ten agent
requests added ten proof attempts and one inventory scan, with zero cohort
joins. The runner's filesystem type was not recorded.

The [Actions artifact](https://github.com/go-extras/goplsd/actions/runs/47702159788/artifacts/16015891135)
and the [archived raw observation and reduction](../research/qualification/results/README.md)
cover this single enabled arm. The archived reduction adds the store
summary to the same correctness, CPU, and memory results from Actions.

### Paired comment edits on Linux

This pair ran the enabled arm followed by the disabled arm in a Linux
amd64 container with six CPUs and 12 GiB. Both used the same broker and
harness from `5dfa705`, Go 1.27.4, and `golang/tools` at `1f9922d`.
Ten agents and one editor completed the two-hour edit window and 15-minute idle. The
enabled arm verified 6,433 edits and the disabled arm verified 6,428.
Both verified all ten agents and the editor overlay again after idle.

| Metric | Store off | Store on | On / off |
| --- | ---: | ---: | ---: |
| Churn CPU per verified edit | 0.3987 CPU-s | 0.3878 CPU-s | 97.2% |
| Median edit cycle | 201.4 ms | 197.4 ms | 98.0% |
| Nearest-rank p95 edit cycle | 342.1 ms | 289.3 ms | 84.6% |
| Product-tree PSS at the end of edits | 725.7 MiB | 701.0 MiB | 96.6% |
| Product-tree PSS after 15 minutes idle | 445.7 MiB | 552.8 MiB | **124.0%** |

The registered comparison returns **FAIL** on post-idle PSS. All other
cost, file-size, and writer checks pass. The original rule calls for a
reverse-order pair before drawing a conclusion from a cost above 110%.

The medians of the five post-idle samples by process role put the broker
at 114.1 MiB with the store off and 123.3 MiB with it on. The broker's
descendants account for 95.8 MiB of the 107.0 MiB whole-tree gap, with
299.8 MiB off and 395.6 MiB on. At the end of edits the descendants
instead used 580.5 MiB off and 543.3 MiB on. Both arms had one native
backend at both phases. The role split shows where the gap appeared.
Its cause remains open, and the decision still uses whole-tree PSS.

The [load trace](../research/qualification/results/store-churn-comment-first-linux-amd64-load.json)
contains 272 samples per arm at 30-second intervals, including setup
and shutdown. The reported one-minute load median, nearest-rank p95, and
peak were 1.92, 5.59, and 11.03 with the store on and 2.23, 7.18,
and 9.65 with it off. This describes the surrounding system load across
each arm. The registered comparison keeps all observations.

The enabled writer saved 3,254 payloads during edits and ended with zero
failed, dropped, or pending saves. Store files peaked at 452.6 MiB and
settled at 443.6 MiB after shutdown. The database grew by 216.3 MiB/h,
and peak WAL length was 10.3 MiB. Both arms recorded one inventory scan
per proof attempt during churn (6,440 with the store on and 6,436 with
it off). The run's raw data omits filesystem type and the Linux snapshot
journal status.

The [public raw files and registered reduction](../research/qualification/results/README.md)
retain the first pair and its failed check. The reverse-order comment
pair and the API pair with an initially empty store remain outstanding.

### Cross-package API visibility smoke

A separate in-memory indexed probe adds an exported function to
`go/packages/visit.go` and a reference to it from
`go/ssa/ssautil/load.go`. The same indexed context advances from
generation 1 to 2. Definition resolves to the new declaration, and
references return both the declaration and dependent-package use. This
probe checks cross-package visibility outside the timed experiments.
The [recorded locations and checks](../research/qualification/results/store-churn-api-visibility-linux-amd64.json)
use source-relative paths and zero-based line numbers.

### Decision rule for sustained edits with a full store

The smoke run saves about 240 MB of payloads an hour with comment edits. At
that rate the two-hour comment pair would stay below the 1 GiB limit.
An insert that crosses the limit also removes the least recently used
payloads, adding work for the writer. This third pair measures that path
with API edits. The rule was committed before any run with a filled store.

- Workload: the API-edit pair above, unchanged except that the store arm's
  store holds 1 GiB of payload bytes before the service starts.
  `research/storefill` writes them under the broker's own namespace, as
  random 64 KiB payloads under keys no engine asks for, and closes the
  store cleanly. The run without the store is the same as in the API pair.
- The fill is outside the measurement: its process is not part of the
  product tree, and it ends before the service starts and before the store
  files are sampled. Its physical database, WAL, and shared-memory sizes
  after the close are recorded separately from the peaks of the working
  window.
- A short smoke run with the fill comes first. The pair runs only if the
  smoke shows all of these: the store directory holds only the database
  named after the broker's namespace; exactly 1 GiB of filler payload bytes
  after the fill's close; filler last used within 14 days and no later than
  any payload of the run; and fewer filler payloads, and fewer filler
  bytes, at the end of the edits than at their start, after the agents
  attached. A save that adds a payload does not by itself show a removal,
  because a small payload can fit the room left. If the filler does not
  shrink during the edits, the pair is not run and the report says so.
- The harness waits for pending saves to reach zero before reading both
  filler inventories. The first wait isolates the initial attach's writes
  from those caused by edits. The second runs after the edit window and
  before idle sampling. Its wall time and product-tree CPU are reported
  separately from the registered edit costs. Each inventory uses a short
  read-only SQLite connection that closes before the next phase. The
  reducer requires these checks and observed eviction for a valid pair.
- Criteria, statistics, and validity: those of the first pair, unchanged.
  The 2 GiB limit is the criterion of this observation, not a bound on the
  files in general; the store's documentation states what bounds them.
- One pair, with the reverse-order repeat of the first pair's rule.

### Full-store API smoke on Linux

The five-minute preflight on `golang/tools` at `1f9922d` verified 261 API
edits across ten linked worktrees with ten indexed agents and one editor.
The stopped store held exactly 1 GiB of filler in the expected database
before attach. After the initial writes drained, the store held 16,224
filler payloads. That fell to 14,418 by the end of the edits, after pending
saves drained again. The edit window therefore evicted 1,806 filler
payloads, or 112.9 MiB. The writer reported zero failed or dropped saves.

The sampled peak of the database, WAL, and shared-memory files was
1.022 GiB. After shutdown the WAL and shared-memory file were gone and
the database occupied 1.012 GiB. The preflight met the condition for
running the two-hour pair reported below. [Sanitized raw data](../research/qualification/results/store-churn-full-smoke-linux-amd64.json.gz)
and [summary](../research/qualification/results/store-churn-full-smoke-linux-amd64-summary.json).

### Sustained API edits with a prefilled store on Linux

The pair ran the prefilled store first and the disabled store second on
`golang/tools` at `1f9922d` in the same six-CPU, 12 GiB Linux amd64 container.
Both arms used the broker from `5dfa705`, the full-store harness from
`08ca2a8`, and Go 1.27.4. Ten agents and one editor verified 6,325 API
edits with the store enabled and 6,427 with it disabled over two hours.
Each arm exited successfully and verified all ten agents and the editor
overlay again after 15 minutes of idle.

The stopped store held exactly 1 GiB of filler before attach. There were
16,224 filler payloads at the start of edits and zero after the writer
drained at the end. Filler was younger than the expiry limit and older
than the run's payloads. The store held 1,023.94 MiB of run payloads at the
end of edits, so the trial exercised eviction at the payload ceiling.

| Observation | Enabled arm |
| --- | ---: |
| Peak observed store files, 159,961 periodic samples | 1,123,555,112 bytes (1.046 GiB) |
| Store files after shutdown | 1.036 GiB |
| Database growth over the entire / second half of the edit window | 11.80 / 0.056 MiB/h |
| Payloads saved during edits | 110,775 |
| Failed / dropped / pending saves at the end | 0 / 0 / 0 |

The WAL and shared-memory files were gone after shutdown. The observed
file total stayed below 2 GiB and the writer drained cleanly. The registered
comparison returns **FAIL** on all five cost checks.

| Metric | Store off | Prefilled store | On / off |
| --- | ---: | ---: | ---: |
| Churn CPU per verified edit | 0.4385 CPU-s | 0.5442 CPU-s | 124.1% |
| Median edit cycle | 261.4 ms | 329.2 ms | 125.9% |
| Nearest-rank p95 edit cycle | 376.4 ms | 945.5 ms | 251.2% |
| Product-tree PSS at the end of edits | 709.6 MiB | 781.6 MiB | 110.1% |
| Product-tree PSS after 15 minutes idle | 422.5 MiB | 490.8 MiB | 116.1% |

Before edits, product-tree PSS was 1,074.4 MiB with the store off and
1,007.5 MiB with it on. After idle, median PSS by role was 117.1 MiB off and
127.7 MiB with it on for the broker, and 272.7 MiB off and 329.5 MiB on
for its descendants. Each arm still had one native backend.

The one-minute reported system load had a median, nearest-rank p95, and
peak of 6.25, 18.39, and 25.96 with the store on and 1.90, 7.07, and 11.90
with it off. The trace starts the first arm at the smoke exit marker and
includes each arm's setup and shutdown. Load includes the measured
processes and the surrounding system. The registered rule requires a
reverse-order pair before drawing a conclusion from a cost above 110%.
That repeat, the initially empty API pair, and the reverse-order comment
pair remain outstanding.
[Store-on raw](../research/qualification/results/store-churn-full-store-linux-amd64.json.gz),
[store-off raw](../research/qualification/results/store-churn-full-off-linux-amd64.json.gz),
[load trace](../research/qualification/results/store-churn-full-linux-amd64-load.json),
and [summary](../research/qualification/results/store-churn-full-store-linux-amd64-summary.json).

### Time-boxed API edit controls on Linux

Three diagnostic pairs used `golang/tools` at `1f9922d`, broker `5dfa705`,
Go 1.27.4, and the same ten-worktree, ten-agent and one-editor workload on
six-CPU Linux amd64 with 12 GiB. The prefilled pairs used harness `08ca2a8`
and ran four minutes of edits and one minute of idle per arm. The
initially empty pair used `9c99928` and ran three minutes of edits and one
minute of idle per arm. The `--smoke` reducer applies the 110% cost screen
and records `qualified: false` for each pair.

| Pair and order | Verified edits, off / on | Edit p95, off / on | CPU per edit, on / off | Median edit, on / off | End PSS, on / off | Idle PSS, on / off | Median load, off / on |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Prefilled, off then on | 208 / 214 | 1114.8 / 372.0 ms | 73.0% | 55.8% | 118.6% | 120.4% | 14.91 / 1.48 |
| Prefilled, on then off | 214 / 214 | 361.0 / 342.5 ms | 99.4% | 98.3% | 104.5% | 104.2% | 2.15 / 1.32 |
| Initially empty, on then off | 161 / 161 | 321.3 / 352.7 ms | 103.8% | 101.1% | 99.6% | 100.6% | 2.19 / 3.23 |

Each prefilled run evicted 1,517 filler payloads. All three pairs passed
the file-size and writer checks. The first pair exceeded both PSS limits
under unequal load. The other two passed the short cost screen, with the
initially empty p95 at 109.8% of its control.

The short prefilled pairs both had lower p95 with SQLite. The earlier
two-hour comparison measured 376.4 ms with the store disabled and 945.5 ms
with it enabled. Each short p95 is governed by about ten of the slowest
edits, and the one-minute idle samples cannot establish the registered
15-minute memory result. The sustained p95 and memory comparisons
remain unresolved under the registered rule.

- Prefilled, off then on. [Off raw](../research/qualification/results/store-churn-short-full-ab-off-linux-amd64.json.gz), [on raw](../research/qualification/results/store-churn-short-full-ab-store-linux-amd64.json.gz), [load](../research/qualification/results/store-churn-short-full-ab-linux-amd64-load.json), [summary](../research/qualification/results/store-churn-short-full-ab-linux-amd64-summary.json).
- Prefilled, on then off. [Off raw](../research/qualification/results/store-churn-short-full-ba-off-linux-amd64.json.gz), [on raw](../research/qualification/results/store-churn-short-full-ba-store-linux-amd64.json.gz), [load](../research/qualification/results/store-churn-short-full-ba-linux-amd64-load.json), [summary](../research/qualification/results/store-churn-short-full-ba-linux-amd64-summary.json).
- Initially empty, on then off. [Off raw](../research/qualification/results/store-churn-short-empty-api-off-linux-amd64.json.gz), [on raw](../research/qualification/results/store-churn-short-empty-api-store-linux-amd64.json.gz), [load](../research/qualification/results/store-churn-short-empty-api-linux-amd64-load.json), [summary](../research/qualification/results/store-churn-short-empty-api-linux-amd64-summary.json).

### Linux Ptah restart after the outside-export change

The Linux amd64 repeat ran five order-balanced SQLite-off/on pairs per
build on the same prepared Ptah fixture, backend, and Go 1.27.4. Each
measurement includes service startup and the first verified indexed
answer. The published median savings use the sum of those two phases in
each cell.

| Broker | Wall, off / on | CPU, off / on | Steady PSS, on / off | Wall / CPU savings |
| --- | ---: | ---: | ---: | ---: |
| `9022ab0` | 4.859 / 1.840 s | 9.39 / 4.13 CPU-s | 44.2% | 62.0% / 55.9% |
| `21df37f` | 4.805 / 1.971 s | 10.12 / 4.82 CPU-s | 44.8% | 59.1% / 52.4% |

Both builds pass the restart rule. Every enabled observation recorded
829 payload hits, one accepted stored graph, zero store errors, and
zero type checks. The builds ran sequentially. The median one-minute
load, from the `before` and `after` samples of each arm in the restart
records, was 9.21 for `9022ab0` and 3.05 for `21df37f`. The absolute
cross-build timings are descriptive.

- `9022ab0` [raw](../research/qualification/results/restart-store-ptah-linux-amd64-9022ab0.json) and [summary](../research/qualification/results/restart-store-ptah-linux-amd64-9022ab0-summary.json).
- `21df37f` [raw](../research/qualification/results/restart-store-ptah-linux-amd64-21df37f.json) and [summary](../research/qualification/results/restart-store-ptah-linux-amd64-21df37f-summary.json).

### macOS Ptah restart after the outside-export change

The macOS arm64 repeat used the same five-pair restart rule and measured
owned process-tree physical footprint. It kept the prepared fixture, Go
1.27.4, and backend fixed across both builds. As on Linux, wall and CPU
include service startup and the first verified indexed answer.

| Broker | Wall, off / on | CPU, off / on | Steady footprint, on / off | Wall / CPU savings |
| --- | ---: | ---: | ---: | ---: |
| `9022ab0` | 10.299 / 8.141 s | 9.57 / 5.54 CPU-s | 39.4% | 21.7% / 42.6% |
| `21df37f` | 11.095 / 8.811 s | 10.58 / 6.30 CPU-s | 43.2% | 21.1% / 40.4% |

Both builds miss the 30% wall-time threshold and pass the CPU and memory
checks. All enabled runs restored 829 payloads with zero store errors and
zero type checks. The builds ran sequentially. Median one-minute load
including the measured work was 19.77 for the baseline and 16.59 for
`21df37f`. The timing between builds is descriptive.

- `9022ab0` [raw](../research/qualification/results/restart-store-ptah-darwin-arm64-9022ab0.json) and [summary](../research/qualification/results/restart-store-ptah-darwin-arm64-9022ab0-summary.json).
- `21df37f` [raw](../research/qualification/results/restart-store-ptah-darwin-arm64-21df37f.json) and [summary](../research/qualification/results/restart-store-ptah-darwin-arm64-21df37f-summary.json).

### macOS Ptah restart after the external input proof reuse

The verified dependency inputs from #230 added a full rehash of every
external input to the first proof after the export listing. The fix for
#233 lets that proof reuse the inventory. The same five-pair rule ran on
the same host, fixture, Go 1.27.4, and backend for master `78646a1` and
the fix at `9c641a9`. Wall and CPU include service startup and the first
verified indexed answer.

| Broker | Wall, off / on | CPU, off / on | Steady footprint, on / off | Wall / CPU savings |
| --- | ---: | ---: | ---: | ---: |
| `78646a1` | 15.066 / 11.018 s | 10.47 / 6.89 CPU-s | 40.3% | 26.9% / 34.6% |
| `9c641a9` | 13.610 / 9.317 s | 10.18 / 6.44 CPU-s | 40.0% | 31.5% / 36.7% |

The fix lowered the median proof time with the store enabled from 1,994 ms
to 262 ms. Every pair of the fix was faster than every pair of master in
both arms. All enabled runs restored 829 payloads from one stored graph
with zero store errors and zero type checks. The builds ran sequentially,
master first. Median one-minute load including the measured work was 13.31
and 13.46.

The fix passes the 30% wall-time threshold in this run, but not because
restart is back to its earlier speed. Both arms are still slower than
`21df37f` in the section above, and the store-off arm more so: its checkers
wait about 5.6 s for the export listing, which #230 runs only after the
external inventory. #234 tracks that remainder. Until it is resolved, this
pass reflects a slower baseline and does not change the restart decision
below.

- `78646a1` [raw](../research/qualification/results/restart-store-ptah-darwin-arm64-78646a1.json) and [summary](../research/qualification/results/restart-store-ptah-darwin-arm64-78646a1-summary.json).
- `9c641a9` [raw](../research/qualification/results/restart-store-ptah-darwin-arm64-9c641a9.json) and [summary](../research/qualification/results/restart-store-ptah-darwin-arm64-9c641a9-summary.json).

### End-to-end decision so far

The qualification decision covers macOS and Linux. Windows functional
checks are informational.

| Gate | Evidence to date | Decision or remaining evidence |
| --- | --- | --- |
| Cold daemon restart | Linux schema 2 passed on both pinned corpora. Wall time fell by 41% and 48%, CPU by 35% and 43%, with steady PSS within the 110% limit. macOS arm64 saved 15.8% and 19.0% wall time, below the 30% gate. Both macOS memory comparisons passed. | The current design fails the macOS restart gate. |
| Store on/off costs | The Linux schema 2 empty-store comparison stayed within 110% for steady PSS, first result on both tree states, total 10-to-11 CPU, and batch latency. Schema 2 restored-store queries and PSS passed their own rule. | Sustained-write costs are reported separately below. |
| Frozen #44 product gates | Linux amd64 with an initially empty schema 2 store passed the shared-gopls comparisons, including incremental CPU and diverged first results, and the 300 ms pooled single-operation p95 gate. | macOS qualification with the store enabled. |
| Sustained writes | Both pairs passed the file and writer checks. The first comment pair failed post-idle PSS at 124.0%. The prefilled API pair exercised eviction at the payload ceiling, peaked at 1.046 GiB, and failed all five cost checks. | [Short controls](#time-boxed-api-edit-controls-on-linux) leave the sustained reverse-order repeats and initially empty API pair outstanding. |
| Native recovery and compatibility | The packaged lifecycle matrix and installed rollback with two distinct broker builds passed on Linux amd64 and arm64 and on macOS amd64 and arm64. Each build checked a package on first use. Rollback, return to the newer build, and restart restored the expected artifacts with zero type checks. [Packaged lifecycle](https://github.com/go-extras/goplsd/pull/211) and [installed rollback matrix](https://github.com/go-extras/goplsd/actions/runs/47730556288). | Passed for the default-enabled targets. |

#### Workspace-root publication and pinning

The proposed disposition for [#122](https://github.com/go-extras/goplsd/issues/122)
is to use SQLite as a package cache. The engine serves each live generation
from its in-memory snapshot. On restart it checks the current inputs,
derives each package key, and rebuilds any missing or invalid artifact
before publishing the new in-memory snapshot. A saved package graph can
start external inventory earlier. The current `go list` must agree with
that graph before the engine keeps the guessed inventory. A workspace root
in SQLite would protect some cache entries from eviction. It would provide no
additional freshness evidence or guarantee for a live query.

The [store API](semantic-artifact-store.md#publication-and-recovery)
can publish a root and its committed payload keys atomically. Its tests
show that a failed publication leaves the previous root intact. They also
show two costs of applying its current semantics to the service. When
roots fill the payload budget, further writes return `ErrFull`. When a
root names a corrupt payload, `RemoveArtifact` cannot discard it, and
`PutArtifacts` retains the bytes already stored for the key. Service-level
pinning would therefore require a bounded root lifetime and a repair path
for pinned payloads. The current service restart test verifies that it can
repair a corrupt payload and restore it on the next restart.

This proposal keeps the store-level transaction tests as evidence for that
API. The product-level acceptance is a correct rebuild on cache misses,
including after eviction or corruption. The maintainer's disposition of
the checklist item remains open.

**Release decision: enable the store by default on macOS and Linux.** The
maintainer accepted the measured restart and memory gains. The macOS
restart verdicts remain FAIL under the original 30% timing criterion.
The remaining measurements cover Linux sustained-write costs and the macOS
#44 comparison. The
[store settings](semantic-artifact-store.md#default-location-and-overrides)
cover the option to disable persistence and the memory-only fallback.

### Running the macOS #44 comparison

On macOS, use the same pinned Ptah fixture, oracle, Go SDK, and broker
and backend binaries throughout. Place worktrees and runtime files on
the acceptance filesystem and reuse the prepared Go caches. The Darwin
driver records physical footprint for the owned process tree and keeps
the existing descriptor and memory guards. Apply the same #44 limits
as in the [registered comparison](#decision-rule-for-the-44-gates-with-the-schema-2-store).

```sh
python3 scripts/scale_agent_worktrees_darwin.py ptah \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$manifest" \
  --arms shared-gopls indexed-batch indexed-batch-store \
  --worktree-state "$worktree_state" --contexts 10 --repetitions 5 \
  --rounds 8 --output "$raw"
```

Run the batch command for `identical` and `diverged` worktrees. For
each individual-operation cohort, use `identical` worktrees,
`--arms shared-gopls indexed-mcp indexed-mcp-store`, and
`--operation definition` or `--operation references` with
`--rounds 1` or `--rounds 8`. The warm phase uses concurrent requests
from all ten agents. Every store arm begins with an empty store.
The driver records the writer around the warm burst. When saves are still
pending after the five footprint samples, it waits for them after measurement
and records the final writer status. A drain failure retains the cell's
observations and marks the cell incomplete.

Use `scripts/scale_indexed_boundary.py` for the CPU cohorts. Run the
`ten-only`, `identical`, and `body` scenarios together with
`--repeats 1`. For each of the five repeats, run `indexed-mcp` and
`shared-gopls` without the store and run `indexed-mcp` with
`--experimental-artifact-store`. Alternate the paired invocation order
and retain each arm's own ten-only control. Run with the same
224-descriptor limit as the Darwin batch driver. The boundary driver uses
the same system headroom and process-tree footprint guard on macOS and
stops the run after recording a resource-guard failure. For store-enabled
cells, it records a final writer snapshot after the timed boundary. The
reducer requires completed saves and zero pending, failed, or dropped saves.

Publish the raw observations through `scripts/publish_qualification_evidence.py`
under these names, where `$target` is `darwin-arm64` or `darwin-amd64`.

| Cohort | Published filename pattern |
| --- | --- |
| Identical worktree batch | `store-s2-batch-ptah-$target.json` |
| Diverged worktree batch | `store-s2-batch-diverged-ptah-$target.json` |
| CPU boundary and ten-only controls | `store-s2-boundary-{off,on}-{1..5}-ptah-$target.json` |
| Single operations | `store-s2-{definition,references}-{1,8}-ptah-$target.json` |

Reduce the complete set with
`python3 research/qualification/store_44_gates.py "$results" --target "$target"`.
