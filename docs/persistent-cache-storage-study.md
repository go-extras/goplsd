# Persistent semantic-cache storage study

## Decision boundary

This document records the issue #55 phase-4 study authorized after the
in-memory gate passed. The study may add isolated benchmark tools, but it does
not add storage to the product, change freshness, or select a format without
evidence. The accepted freshness contract remains modification time plus size,
with a two-second young-file reread window and the existing Linux journal
exception. A persistent digest never proves that current inputs are unchanged.

The product stopping criteria frozen in issue #44 remain the regression
boundary. This study does not change the production request path, so it does
not claim a new #44 performance result.

## Preregistered protocol

The protocol below was fixed before measuring a storage candidate.

### Corpus and semantic model

- The public corpus is `golang/tools` at
  `1f9922d1dcc5836d5c5bcb552c8fed230f885372`, matching the independently
  pinned qualification corpus.
- A research-only build-tagged test attaches three owned checkouts: the base
  revision, the existing pinned body-only edit, and the existing pinned
  exported-API edit.
- It serializes the engine's actual optimized `postings` package artifacts,
  export data, and checkout-to-package manifests. The storage benchmark does
  not generate random values as a substitute.
- Every artifact value has an application-level SHA-256 envelope. Reads reject
  a damaged envelope before decoding it.
- The artifact-oriented model stores immutable package payloads by compute key
  and publishes checkout manifests separately. The structured model stores
  reference coordinates by symbol and artifact. These are distinct workloads;
  the report may recommend different engines for them.

### Required candidates

1. SQLite with inline artifact BLOBs.
2. SQLite metadata and manifests with external content-addressed blobs.
3. DuckDB structured reference rows.
4. DuckDB immutable package-artifact payloads.
5. Pebble.
6. bbolt.
7. BadgerDB.
8. A plain filesystem content-addressed store.

The benchmark pins exact module versions in its own nested Go module. No
candidate becomes a runtime dependency of goplsd.

### Operations

Each candidate receives the same corpus and performs:

1. initial durable write;
2. warm restart without loading the source corpus;
3. cold-cache restart where the platform supports scoped cache eviction;
4. manifest-only restoration of ten worktrees;
5. lazy hydration of a bounded package set;
6. admission of an identical eleventh manifest, then body and API variants;
7. point artifact reads, ordinary reference lookups, and the largest measured
   reference list;
8. readers while a writer publishes new manifest roots;
9. bounded generation churn and eviction;
10. forced termination before root publication, followed by recovery; and
11. injected artifact corruption, which must be detected.

The forced-termination test never treats an orphan immutable blob as a
committed generation. Publication order is payload first and manifest root
last.

### Measurements and ranking

Raw observations retain wall time, process CPU, Go allocations, steady process
memory, disk bytes, logical bytes returned, and correctness counts. A failed
command stops collection instead of being reduced into a successful sample.
Linux records PSS from `/proc`; macOS records resident memory and labels it as
non-PSS. Initial write and restart processes are separate so a loaded corpus
cannot masquerade as cache-engine memory.

The primary ranking is correctness first, then warm first-answer latency and
steady memory, then initial-write/space cost, concurrency, crash behavior,
portability, dependencies, and operational complexity. A faster candidate is
rejected if it returns a partial reference set, publishes an incomplete root,
or accepts a corrupt artifact. Differences within run-to-run noise remain
inconclusive.

The report will distinguish measured results from architectural expectations
and will state cache-state limitations explicitly. No production storage code
is authorized by a favorable result.

## Storage models under test

All candidates receive the same application-level contract. Package artifacts
are immutable values addressed by the semantic compute key; checkout manifests
are the only mutable roots; and encoded artifacts, postings, and manifests have
a versioned envelope and SHA-256 checksum that readers validate before decoding.
Normalized coordinate rows in DuckDB structured storage have a separate
count-and-digest answer boundary and are not covered by the artifact-corruption
injection. The benchmark therefore compares storage behavior without pretending
that two genuinely different representations have identical validation mechanics.

| Candidate | Measured representation | Concurrency and durability boundary | Dependency and portability notes |
| --- | --- | --- | --- |
| SQLite inline | Artifact, reference-posting, and manifest rows in one database | WAL mode, `synchronous=FULL`, transactional root publication | Pure-Go [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) v1.64.0; SQLite documents WAL readers with a concurrent writer but only one writer at a time ([WAL](https://www.sqlite.org/wal.html), [isolation](https://sqlite.org/isolation.html)) |
| SQLite + CAS | SQLite metadata, references, and manifests; external immutable artifact files | Database transaction for roots; individually synced CAS files before the root | Adds two durability and garbage-collection domains to the same SQLite dependency |
| DuckDB structured | One row per reference coordinate plus artifact and manifest tables | In-process connection pool; appender-based bulk load | [`duckdb-go`](https://duckdb.org/docs/current/clients/go/overview) v2.20001.0 brings native DuckDB libraries; DuckDB describes multi-process writes as a secondary pattern requiring application coordination ([concurrency](https://duckdb.org/docs/current/connect/concurrency)) |
| DuckDB artifact | Immutable package payloads plus a symbol-to-artifact table | Same transaction and process boundary as the structured variant | Tests whether columnar storage is competitive when the product preserves package artifacts instead of normalizing every occurrence; ART indexes have documented memory and load cost ([indexing](https://duckdb.org/docs/current/guides/performance/indexing)) |
| Pebble | Ordered artifact, posting, and manifest keys | Synced batch publication and ordered prefix reads | Pure-Go [`pebble`](https://github.com/cockroachdb/pebble/blob/master/README.md) v2.1.7; an LSM engine with compaction and cache tuning that become product operations |
| bbolt | Three B+tree buckets | ACID transactions; multiple readers and one writer | Pure-Go [`bbolt`](https://pkg.go.dev/go.etcd.io/bbolt) v1.5.0; mmap and file-locking behavior require native-platform qualification |
| BadgerDB | Ordered artifact, posting, and manifest keys | Synchronous write batches and transactions | Pure-Go [`badger`](https://github.com/dgraph-io/badger/blob/main/README.md) v4.9.6; value log, compaction, and its own block/value caches add background work |
| Filesystem CAS | One synced file per artifact/posting/manifest | Temporary file, file sync, rename, and parent-directory sync | No database dependency; it is the low-complexity control and exposes small-file and directory-scaling costs directly |

The single research binary links every candidate so each engine pays the same
harness and decoder code. Its absolute process-memory values therefore include
common code that a selected production binary could omit. Relative resident
differences still include each engine's pages and caches. This is an isolated
storage comparison, not an end-to-end daemon speedup claim.

Linux and macOS are measured natively. Windows behavior is researched from the
selected libraries' published support and is deliberately marked unverified by
this benchmark; native Windows locking, crash, and upgrade tests remain a gate
for any later implementation.

## Results

### Executive decision

**Recommend SQLite with inline immutable artifact BLOBs for a separately
authorized product PoC. Do not integrate persistence in this PR.** It is the
only candidate that stayed near the best result across first verified answer,
the complete warm workload, steady memory, durable write, and operational
complexity on both measured platforms.

This is not a claim that persistence already accelerates goplsd. The benchmark
isolates the costs that a future cache would introduce; the product benefit of
avoiding analysis still has to beat those costs end to end. SQLite inline is a
GO for that bounded experiment and a NO-GO for unreviewed production adoption.

![Five-run persistent storage comparison](scale-figures/persistent-storage-study.svg)

### Baseline and evidence

The study is based on goplsd `b361d7d7ab35330669e41950aa108f0795a0fc39`
and Go 1.27.4. The source corpus is public `golang/tools` at
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`. Export data and semantic compute
keys are platform-specific, so the two generated corpus files intentionally
have different bytes while representing the same source revisions and three
variants.

| Environment | Store filesystem | Corpus | Samples | Memory metric |
| --- | --- | --- | ---: | --- |
| Linux x86-64, Debian 12, 6 CPU / 14 GiB quota | ext-family named volume | 19,381,221 bytes; SHA-256 `38a8a58f869b11aef0012be23e16584847f6fcd1cd692dab5a42586131a371b8` | 200 | PSS from `/proc/self/smaps_rollup` |
| macOS 27.2.1 arm64, 11 logical CPUs | APFS | 19,385,516 bytes; SHA-256 `61fba2ae25e97b843945f9f3e3ea3a086af23637efc991c88c10e34d2f7ad28e` | 200 | Current process RSS from `ps` |

Each environment ran five order-alternated rounds. Each engine contributed a
load, warm restart, scoped-eviction restart, crash recovery, and corruption
observation per round. The macOS machine was an interactive shared machine;
the Linux host was also not assumed to be noise-free. Tables therefore show
median and full `[minimum–maximum]` range, not p95 from an underpowered sample.

Raw observations and reduced distributions are in
[`research/storagecache/results`](../research/storagecache/results/README.md).
The harness, reducer, renderer, exact module versions, and commands are in
[`research/storagecache`](../research/storagecache/README.md).

### Primary measurements

`Warm verified` opens the store and verifies selected artifacts plus ordinary
and largest reference answers. `Warm total` additionally restores ten
manifests, lazily hydrates bounded package sets, attaches the identical/body/API
eleventh variants, performs 240 point reads, 100 ordinary and 20 large
reference lookups, runs four readers with a writer, and churns 100 generations.
All durations are milliseconds; lower is better.

#### Linux x86-64

| Engine | Durable write | Warm verified | Warm total | Warm CPU | PSS MiB | Disk MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **SQLite inline** | 785.7 [718.4–830.1] | 21.1 [19.4–22.3] | 460.1 [454.2–498.8] | 435.7 [420.9–455.4] | 46.1 [44.4–46.6] | 44.6 |
| SQLite + CAS | 1,423.0 [1,314.7–1,507.6] | 18.1 [17.5–24.1] | 456.3 [414.6–495.5] | 380.3 [368.5–433.5] | 44.8 [42.2–45.0] | 44.4 |
| BadgerDB | 386.5 [367.7–401.0] | 19.2 [17.3–19.7] | 402.6 [393.3–414.3] | 349.3 [341.9–366.0] | 137.9 [136.5–138.2] | 24.7 |
| Pebble | **313.1 [290.5–340.5]** | 22.3 [20.5–27.7] | 508.7 [476.1–541.7] | 508.2 [503.5–559.4] | 57.3 [56.5–58.3] | 57.4 |
| bbolt | 3,431.5 [3,408.9–3,441.0] | **16.3 [16.0–20.8]** | **385.3 [359.8–434.1]** | **340.7 [306.0–374.6]** | 42.8 [40.8–43.2] | 75.6 |
| Filesystem CAS | 78,630.3 [76,822.5–80,931.2] | 17.4 [17.2–23.9] | 578.2 [504.0–598.2] | 388.4 [382.1–461.4] | **39.1 [37.2–40.0]** | 28.3 |
| DuckDB structured | 688.2 [682.6–764.8] | 171.4 [163.2–202.0] | 5,701.8 [5,457.1–6,611.1] | 6,215.3 [5,836.9–7,051.0] | 153.2 [146.8–158.3] | 13.8 |
| DuckDB artifact | 550.3 [501.5–699.6] | 291.7 [286.8–296.8] | 20,296.8 [19,388.9–20,534.3] | 35,331.5 [33,987.0–36,528.0] | 163.4 [156.6–164.0] | **11.3** |

Warm allocations were 184.0 MiB for SQLite inline, 139.6 MiB for SQLite +
CAS, 288.3 MiB for BadgerDB, 139.5 MiB for Pebble, 117.5 MiB for bbolt,
137.2 MiB for filesystem CAS, 176.7 MiB for structured DuckDB, and
1,352.3 MiB for artifact DuckDB. These include the common verifier and decoder.

#### macOS arm64

| Engine | Durable write | Warm verified | Warm total | Warm CPU | RSS MiB | Disk MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **SQLite inline** | 512.0 [404.5–606.0] | 8.3 [8.2–14.9] | 146.8 [127.6–304.6] | 187.8 [158.0–284.4] | 38.5 [37.6–39.8] | 44.6 |
| SQLite + CAS | 2,205.6 [1,852.7–2,839.8] | 8.0 [7.7–13.6] | 156.3 [123.1–262.7] | 178.7 [151.1–249.5] | 36.9 [36.4–38.4] | 44.5 |
| BadgerDB | 148.6 [131.2–216.7] | 7.9 [7.4–11.7] | **143.0 [137.2–199.8]** | **142.0 [118.0–156.0]** | 131.1 [129.7–211.7] | 25.1 |
| Pebble | **103.0 [90.1–161.7]** | 9.0 [8.4–17.3] | 479.3 [467.3–576.9] | 280.2 [245.3–379.0] | 48.2 [47.0–51.6] | 57.5 |
| bbolt | 1,127.6 [996.2–1,638.5] | **7.1 [6.6–15.7]** | 826.6 [666.4–987.5] | 255.3 [154.9–331.2] | 34.8 [33.5–37.3] | 72.7 |
| Filesystem CAS | 185,687.7 [162,397.9–343,448.5] | 8.3 [7.5–13.1] | 650.1 [561.2–809.0] | 283.4 [208.4–409.9] | **31.0 [30.2–31.5]** | 28.3 |
| DuckDB structured | 283.6 [261.8–630.4] | 138.9 [132.5–235.9] | 4,277.4 [4,106.5–7,586.4] | 4,519.1 [4,364.5–6,710.5] | 94.8 [94.0–98.3] | 13.8 |
| DuckDB artifact | 198.4 [176.2–630.6] | 261.7 [209.6–672.9] | 15,048.0 [13,408.2–25,271.9] | 26,032.7 [23,317.9–31,414.1] | 100.6 [89.4–102.5] | **11.3** |

Warm allocations were 183.8 MiB for SQLite inline, 139.4 MiB for SQLite +
CAS, 288.6 MiB for BadgerDB, 140.6 MiB for Pebble, 122.2 MiB for bbolt,
137.8 MiB for filesystem CAS, 175.6 MiB for structured DuckDB, and
1,351.3 MiB for artifact DuckDB.

### Cache state, concurrency, and lifecycle

Linux scoped `FADV_DONTNEED` was applied only to files owned by each store. It
does not claim a globally cold OS, module cache, or executable. The verified
first-answer medians after that scoped eviction were:

| Engine | Scoped-eviction verified answer, ms |
| --- | ---: |
| SQLite inline | 26.8 [24.3–28.9] |
| SQLite + CAS | 23.4 [22.8–25.0] |
| BadgerDB | **22.2 [20.8–24.0]** |
| Pebble | 25.1 [23.1–26.4] |
| bbolt | 38.5 [34.2–46.8] |
| Filesystem CAS | 23.5 [22.8–24.2] |
| DuckDB structured | 182.0 [167.2–257.0] |
| DuckDB artifact | 308.4 [305.5–319.4] |

macOS has no corresponding cold-cache claim. Its second restart is retained as
another warm observation with `coldCacheEvicted=false`; it is not used as a
cold result.

The write-heavy stages explain several otherwise attractive point results. On
macOS bbolt had the fastest verified answer, but 50 concurrent manifest
publications took 162.1 ms and 100-generation churn took 544.4 ms. SQLite
inline took 14.9 and 34.7 ms respectively. On Linux bbolt instead won the warm
total and concurrent-publication stages at 385.3 and 38.9 ms, versus 460.1 and
59.6 ms for SQLite inline; its churn was slightly slower at 137.6 versus 125.6
ms. That platform reversal counts against selecting bbolt as the default.
Pebble's fastest initial build likewise did not translate to the best mixed
workload: its macOS concurrent and churn stages were 80.1 and 259.3 ms.

All **400/400 recorded observations were correct**. Across both platforms all
80 forced exits after successfully staging but before committing a manifest
recovered without publishing the uncommitted root, and all 80 injected artifact
corruptions were rejected by the application checksum. Structured DuckDB
coordinate rows were verified by expected answer count and digest, not injected
corruption. This proves the exercised publication protocol and artifact envelope.
It is not a substitute for future power-loss, disk-full,
filesystem-corruption, or cross-version migration qualification.

### Candidate assessment

1. **SQLite inline — recommended for the bounded PoC.** It did not win every
   cell: bbolt and BadgerDB were faster on Linux, and BadgerDB was 3.8 ms faster
   on the macOS warm total. SQLite stayed within 19.4% of the best complete warm
   workload on Linux and 2.7% on macOS, held 38.5–46.1 MiB of measured process
   memory, built in 0.5–0.8 seconds, and uses one transactional durability
   domain. Its WAL writer limit matches the intended single-daemon model.
2. **SQLite + CAS — reject as the default.** It saved only 0.1–0.2 MiB of disk,
   made durable load 1.8–4.3 times slower, and did not improve the complete
   warm workload consistently. The small memory difference does not justify
   orphan cleanup and atomicity across database and filesystem domains.
3. **BadgerDB — reject for this resource-saving objective.** It won the macOS
   total and stayed within 4.5% of the Linux winner while writing quickly, but
   steady memory was about three times SQLite inline on both platforms and warm
   allocations were materially higher.
4. **Pebble — keep only as a write-throughput alternative.** It had the fastest
   durable build, but used more memory and disk and lost the complete warm
   workload. Its compaction/cache tuning is operational cost without a measured
   user-path win here.
5. **bbolt — reject as the balanced default.** It won the Linux warm workload
   and point reads, but its macOS warm total was 5.6 times SQLite inline, its
   durable build and space amplification were worse, and macOS publication and
   churn were costly. It remains a useful lower-bound check for a read-mostly
   store.
6. **Filesystem CAS — reject the one-file-per-value layout.** Correct point reads
   do not compensate for 78.6–185.7 seconds median initial publication. Batched
   pack files would be a different design and need a new experiment.
7. **DuckDB structured and artifact — reject for the hot semantic cache.** They
   achieved the smallest disk image, but point hydration, verified answer, CPU,
   and resident memory were all substantially worse. Structured DuckDB may fit
   offline analytics; that is not this product path. Artifact DuckDB repeatedly
   decoded package payloads for symbol lookup and was the clear latency and
   allocation loser.

### Freshness, portability, and uncertainties

Persistence does not alter freshness. A future reader may use a manifest only
after the supported current-input identity is established: modification time
plus size, a reread inside the two-second young-file window, per-request source
reconciliation, and the accepted fail-closed Linux journal exception. Cache
keys must also include the build profile, toolchain, dependencies, workspace
configuration, and platform. Corruption or uncertainty falls back to in-memory
recomputation; it never produces a partial answer.

The selected SQLite driver is pure Go and avoids a new C toolchain/runtime
dependency. Linux x86-64 and macOS arm64 are measured. Windows, Linux arm64,
macOS x86-64, network filesystems, multiple daemon processes, disk pressure,
and upgrades remain unverified. Any implementation decision requires native
locking/crash tests on every shipped platform. DuckDB's native libraries and
cross-platform packaging cost count against it even before its measured hot
path results.

This study also has deliberate limits:

- it compares isolated storage backends, not daemon restart versus reanalysis;
- it uses one fixed public source corpus, although the payloads are actual
  optimized package artifacts rather than random KV values;
- the common binary links all engines, so absolute process memory includes
  common code that a selected build could omit;
- scoped Linux page eviction is not a machine-wide cold boot, and macOS has no
  cold-cache cell;
- the finite churn test does not establish long-term compaction or disk-full
  behavior; and
- five samples justify medians and ranges, not percentile claims.

### Separately authorized implementation plan

No step below is implemented by this PR.

| Priority | Later change | Scope | Automatic acceptance |
| --- | --- | --- | --- |
| P0 | Canonical artifact format | Versioned immutable package payload, semantic/build identity, checksum, checkout manifest, and format-independent golden vectors | Round-trip and corruption vectors pass on Linux, macOS, and Windows; unknown versions fail closed |
| P0 | Experimental SQLite-inline store | One daemon-owned WAL database behind an opt-in experimental switch; payload transaction before manifest publication; no eager whole-index load | Crash-before-root, corrupt row, disk-full, cancellation, concurrent readers, and reopen tests return complete answers or explicit fallback |
| P0 | Lazy restore integration | Establish current source identity first, restore graph/manifests, hydrate package artifacts on demand, and rebuild missing or invalid packages | Independent gopls oracle passes base/body/API, dependency, profile, worktree divergence, young-file, and missed-event cases |
| P1 | Lifecycle and limits | Size/age budget, pinned-generation accounting, orphan cleanup, WAL checkpoint policy, permission checks, and explicit cache reset | Repeated churn/restart remains bounded; pinned generations survive; eviction never removes a live root |
| P1 | Migration and rollback | Schema/version namespace, atomic new namespace, rollback to the previous binary, and deletion of unsupported cache versions | Upgrade/downgrade matrix never opens an incompatible database and always has a recomputation path |
| P1 | Native qualification | Linux amd64/arm64, macOS amd64/arm64, Windows amd64; local filesystems and installed-service ownership | Exact-head CI plus forced termination and lock-contention tests pass on every shipped platform |
| P1 | End-to-end decision | Five order-balanced pairs on both pinned corpora: persistence disabled versus enabled, through `goplsd mcp --indexed` | Cold restart wall and owned-tree CPU each improve by at least 30%; steady memory and all six #44 criteria do not regress beyond 110%; otherwise remove the experiment |

The end-to-end gate is intentionally stronger than this isolated winner. If
analysis avoided by persistence does not exceed SQLite validation, freshness,
and hydration costs by the stated margin, persistent storage should not ship.
