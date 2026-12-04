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
memory, disk bytes, logical bytes returned, correctness counts, and errors.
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
are the only mutable roots; every value has a versioned envelope and SHA-256
checksum; and readers validate the envelope before decoding it. The benchmark
therefore compares storage behavior, not eight different correctness policies.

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
| Linux x86-64, Debian 12, 6 CPU quota | ext-family named volume | 19,381,221 bytes; SHA-256 `38a8a58f869b11aef0012be23e16584847f6fcd1cd692dab5a42586131a371b8` | 200 | PSS from `/proc/self/smaps_rollup` |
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
| **SQLite inline** | 1,318.0 [870.9–3,263.7] | **22.8 [20.3–59.8]** | **473.5 [451.0–1,525.4]** | 443.3 [420.6–875.7] | 43.2 [42.6–47.1] | 44.6 |
| SQLite + CAS | 1,592.8 [1,302.8–3,774.2] | 24.1 [17.5–54.4] | 633.1 [445.8–1,170.5] | 424.2 [405.8–647.8] | 43.9 [41.7–44.8] | 44.4–44.5 |
| BadgerDB | 560.3 [388.0–936.4] | 25.3 [18.6–44.7] | 540.9 [402.8–932.0] | 398.7 [356.3–611.8] | 136.1 [129.2–138.9] | 24.7 |
| Pebble | **366.1 [329.7–686.4]** | 28.9 [23.7–52.7] | 625.1 [480.9–1,593.5] | 627.6 [513.2–850.3] | 51.2 [49.9–54.4] | 57.4 |
| bbolt | 4,127.1 [3,385.9–5,291.3] | 26.0 [16.6–48.7] | 729.5 [376.7–1,118.6] | 511.0 [321.5–720.3] | **37.9 [35.7–39.4]** | 75.6 |
| Filesystem CAS | 136,692.4 [65,649.4–159,906.4] | 31.1 [17.0–38.8] | 1,016.1 [553.6–1,708.1] | 613.4 [413.2–673.2] | 38.9 [36.5–39.3] | 28.3 |
| DuckDB structured | 922.7 [716.8–1,824.5] | 194.8 [174.5–444.9] | 5,835.1 [5,653.6–15,810.5] | 6,199.4 [6,080.6–11,978.2] | 106.9 [101.1–111.7] | 13.8 |
| DuckDB artifact | 577.5 [486.8–1,160.0] | 320.0 [292.2–1,494.3] | 25,260.5 [20,519.5–73,856.4] | 44,196.5 [35,417.0–72,569.0] | 120.2 [112.0–123.1] | **11.3** |

Warm allocations were 183.7 MiB for SQLite inline, 139.4 MiB for SQLite +
CAS, 288.1 MiB for BadgerDB, 139.2 MiB for Pebble, 117.9 MiB for bbolt,
137.3 MiB for filesystem CAS, 176.0 MiB for structured DuckDB, and
1,351.9 MiB for artifact DuckDB. These include the common verifier and decoder.

#### macOS arm64

| Engine | Durable write | Warm verified | Warm total | Warm CPU | RSS MiB | Disk MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **SQLite inline** | 624.7 [445.1–826.8] | 9.1 [8.9–22.9] | 221.3 [134.6–245.0] | 251.5 [175.0–268.3] | 38.4 [37.3–40.0] | 44.6 |
| SQLite + CAS | 1,526.0 [1,186.6–2,303.6] | 11.0 [8.5–15.1] | 156.3 [138.3–222.7] | 192.5 [179.8–248.6] | 36.3 [35.2–37.2] | 44.4–44.5 |
| BadgerDB | 212.6 [150.6–279.1] | 9.8 [7.7–12.6] | **154.6 [117.7–164.9]** | **145.2 [121.2–167.2]** | 131.3 [121.1–137.9] | 25.1 |
| Pebble | **117.9 [91.6–202.7]** | 10.1 [9.8–18.8] | 455.1 [400.8–505.1] | 287.4 [272.5–388.5] | 50.3 [49.8–51.6] | 57.4 |
| bbolt | 1,403.3 [1,053.6–1,823.0] | **7.7 [7.3–10.1]** | 580.9 [522.9–765.6] | 180.7 [150.9–237.5] | **31.0 [31.0–32.1]** | 72.6 |
| Filesystem CAS | 126,279.5 [114,228.3–207,054.9] | 11.1 [9.5–15.2] | 558.1 [505.0–589.4] | 313.2 [282.7–358.7] | 31.5 [30.7–31.8] | 28.3 |
| DuckDB structured | 359.6 [282.7–455.8] | 159.9 [123.7–185.9] | 5,775.6 [3,872.3–6,830.9] | 5,557.7 [4,128.9–6,076.5] | 94.9 [88.0–96.2] | 13.8 |
| DuckDB artifact | 223.1 [195.5–429.3] | 243.3 [205.2–390.6] | 16,214.5 [12,862.4–23,746.8] | 27,542.9 [21,950.5–33,333.2] | 101.2 [92.2–103.1] | **11.3** |

Warm allocations had the same ordering as Linux: 183.3 MiB for SQLite inline,
139.2 MiB for SQLite + CAS, 287.6 MiB for BadgerDB, 140.9 MiB for Pebble,
122.3 MiB for bbolt, 137.3 MiB for filesystem CAS, 176.0 MiB for structured
DuckDB, and 1,352.0 MiB for artifact DuckDB.

### Cache state, concurrency, and lifecycle

Linux scoped `FADV_DONTNEED` was applied only to files owned by each store. It
does not claim a globally cold OS, module cache, or executable. The verified
first-answer medians after that scoped eviction were:

| Engine | Scoped-eviction verified answer, ms |
| --- | ---: |
| SQLite inline | 29.0 [25.5–97.3] |
| SQLite + CAS | **25.4 [23.4–77.2]** |
| BadgerDB | 32.9 [22.6–48.0] |
| Pebble | 25.9 [24.7–45.8] |
| bbolt | 50.7 [40.5–89.6] |
| Filesystem CAS | 39.0 [21.9–50.9] |
| DuckDB structured | 191.0 [187.7–687.5] |
| DuckDB artifact | 517.1 [324.6–1,074.8] |

macOS has no corresponding cold-cache claim. Its second restart is retained as
another warm observation with `coldCacheEvicted=false`; it is not used as a
cold result.

The write-heavy stages explain several otherwise attractive point results. On
macOS bbolt had the fastest verified answer and lowest RSS, but 50 concurrent
manifest publications took 133.4 ms and 100-generation churn took 361.6 ms.
SQLite inline took 18.1 and 38.3 ms respectively. On Linux the corresponding
SQLite inline medians were 57.6 and 151.5 ms, versus 81.6 and 219.5 ms for
bbolt. Pebble's very fast initial build likewise did not translate to the best
mixed workload: its macOS concurrent and churn stages were 69.8 and 180.0 ms.

All **400/400 recorded observations were correct**. Across both platforms all
80 forced exits before manifest commit recovered without publishing the
uncommitted root, and all 80 injected corruptions were rejected by the
application checksum. This proves the exercised publication protocol and
application envelope. It is not a substitute for future power-loss, disk-full,
filesystem-corruption, or cross-version migration qualification.

### Candidate assessment

1. **SQLite inline — recommended for the bounded PoC.** It won both Linux warm
   primary latencies, stayed close to the macOS winners, held 38–43 MiB of
   measured process memory, and uses one transactional durability domain. Its
   WAL writer limit matches the intended single-daemon ownership model.
2. **SQLite + CAS — reject as the default.** It saved only 0.1–0.2 MiB of disk,
   made durable load slower on both platforms, and made Linux warm total slower.
   Its macOS total was better, but not enough to justify orphan cleanup and
   atomicity across database and filesystem domains.
3. **BadgerDB — reject for this resource-saving objective.** It matched the best
   macOS total and wrote quickly, but steady memory was about three times SQLite
   inline on both platforms and warm allocations were materially higher.
4. **Pebble — keep only as a write-throughput alternative.** It had the fastest
   durable build, but used more memory and disk and lost the complete warm
   workload. Its compaction/cache tuning is operational cost without a measured
   user-path win here.
5. **bbolt — reject as the balanced default.** Its point-read and memory result
   is excellent, but durable build, space amplification, serialized publication,
   and churn were worse. It remains a useful lower-bound check for a read-mostly
   store.
6. **Filesystem CAS — reject the one-file-per-value layout.** Correct point reads
   do not compensate for 126–137 seconds median initial publication. Batched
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
