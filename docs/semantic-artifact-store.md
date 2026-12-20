# Persistent semantic artifact store

Indexed and hybrid sessions on macOS and Linux reuse package artifacts across
daemon restarts through a local SQLite database. The
[restart measurements](persistent-index-restart.md#end-to-end-decision-so-far)
record the time, CPU, and memory effects on both platforms.

[`internal/artifactstore`](../internal/artifactstore) keeps immutable package
payloads and checkout roots in one SQLite database owned by one daemon. It
stores bytes: it does not interpret payloads and does not prove that they are
current. The semantic artifact format checks each payload, and the caller's
freshness checks decide whether a root may be used.

<a id="enabling-the-experiment"></a>

## Default location and overrides

Both `goplsd serve` and the installed user daemon open the store under
`<runtime-dir>/artifacts` on macOS and Linux. The service creates that private
directory if needed. If it cannot safely open the default store, it logs a
warning, continues with memory-only analysis, and reports the reason under
`artifactStoreUnavailable` in `goplsd status --json`. The next start retries it.

Use `goplsd serve --no-artifact-store` for memory-only analysis. An installed
service accepts `--no-artifact-store` on `daemon install` or `daemon update`.
The installed setting stays in effect on subsequent updates, and
`daemon update --no-artifact-store=false` restores the platform default.
The `GOPLSD_ARTIFACT_STORE=off` environment setting also disables the default
for a foreground service and lets benchmark harnesses run older brokers
with the same environment.

In memory-only mode an index engine with package reuse keeps a short history
of checked packages after their last snapshot goes away. On a branch switch
the engine computes the full package key again. A match can save a type check
for the changed package and for each importer that returns to the same inputs.
The engine keeps the most recently dropped artifacts, up to the number of
live artifact entries or 4,096 per engine, whichever is smaller. This limits
the entry count. The bytes depend on package size. The last checkout release
clears the history. Engines with a store continue to restore from disk.

In the index section of `goplsd status --json`, `artifactEntries` counts live
entries and `recentArtifacts` counts additional entries in this history.
`recentHits` counts reuses from the history and is included in `artifactHits`.
A hit still requires the usual checkout and dependency checks before publication.

The existing custom-directory flag overrides the default location. Windows
supports this explicit setting on a best-effort basis.

```sh
mkdir -m 700 ~/.cache/goplsd/artifacts
goplsd serve --backend /path/to/gopls --backend-manifest /path/to/gopls.manifest.json \
  --experimental-artifact-store ~/.cache/goplsd/artifacts
```

The flag takes an existing private directory and can be used with the
benchmark environment setting. An explicitly configured ownership or path
failure stops startup. A full file system leaves the service operating
with memory-only analysis and an `artifactStoreUnavailable` reason. The
namespace is the SHA-256 of the running executable, so each goplsd build
gets its own database.

An upgrade can replace the executable's path while an older service still
runs, and that service must not save under the new build's namespace. On
Linux the service digests `/proc/self/exe`, which is the running image even
after its path changed. On macOS it digests the file at the executable's path
only if that file has the device and inode of the file mapping the program
text. An unidentifiable image cannot open the store. Windows does not let an upgrade overwrite
a running executable, only rename it, and `os.Executable` keeps reporting the
old path. There the service asks `GetMappedFileNameW` for the name of the file
that maps the program text, which follows the rename, and digests the file it
opens through that name. It keeps the file open without delete sharing, so
the file cannot be renamed again meanwhile, and reads the name a second time
to confirm that the open file is the image. On other platforms the flag is
refused, because the service cannot tell whether the file at that path is the
running program.

`TestExecutableNamespaceFollowsTheRunningImage` replaces the path of a
running copy of the test binary: on Linux and Windows the copy keeps its
namespace, and on macOS it refuses. On Windows the test first renames the
running copy, as an upgrade must. The packaged Windows smoke verifies
foreground restart and rollback. Restart latency and CPU on Windows remain
unmeasured.

All index engines of the service share one persister: they restore
a package from the store when it is missing from memory and save the packages
they type-check, as the [artifact format notes](semantic-artifact-format.md#restoring-in-the-engine)
describe. When the service stops, the persister keeps saving queued payloads
for up to 10 seconds. Then it cancels: the payload being encoded finishes, the
open transaction rolls back, the rest are counted as failed, and the store
closes after the last engine.

The persister commits a batch in chunks of at most 256 payloads and 16 MiB,
a larger payload alone, each with its own `PutArtifacts` transaction. It
commits each chunk before it adds a payload to the next, so it holds at most
one chunk of encoded payloads and the payload that starts the next chunk. A
corpus's first load is one batch, 3197 payloads and about 216 MB on Ptah.
Each payload is restored by its own key, so nothing depends on a whole batch
being committed together. When the store refuses a chunk, for example
because the file system is full, the chunks committed before it stay. The
persister keeps up to 4096 refused artifacts, as immutable values rather
than payloads, and commits them once more after a later commit of artifacts
succeeds, such as the batch of the next edit after space was freed. A store
that keeps refusing gets no retries, and the persister runs no timer for
them. Kept artifacts stay in memory until their retry or the end of the
lifetime, unless their index engine is dropped first, for example when the
last context of its profile shard is evicted while the disk stays full. The
service then closes the engine, and the persister releases the artifacts it
kept for that engine and keeps none of its later refusals. Closing an engine
never waits for the writer or the store; a retry already being written
finishes, and what the store refuses again is released. Refused artifacts
beyond that bound, artifacts released with their engine, artifacts still
kept when the service stops, and artifacts the store never accepts again in
that lifetime are type-checked after the next restart.

`goplsd status --json` reports `storeHits`, `storeMisses`, and `storeErrors`
for resident index groups, and `artifactStore` with the saved, dropped, and
failed payload counts, `pending`, the payloads queued or being written, and
`encodeNanos` and `writeNanos`, the writer's total time encoding payloads and
committing them, and `discarded`, the damaged payloads removed on restore.
`retried` counts the payloads committed again after a refusal,
`retryDropped` the refused payloads not kept because 4096 were kept
already, and `retryReleased` the refused payloads released, or not kept,
because their engine was dropped. `failed` counts every attempt the store
refused, so a payload saved by its retry counts as both failed and saved,
and each refusal other than at shutdown ends in `retried`, `retryDropped`,
or `retryReleased` unless its payload is still kept. `pending` includes a
retry only while it is being written. All counters are read in one state,
so whenever `pending` is zero, `saved + failed + dropped - retried` is the
number of payloads the engines handed to the persister. Other builds' databases and unused payloads are removed
as described below; to reset the store, delete the directory while the
service is stopped.

`TestIndexedMCPRestoresArtifactsAfterRestart` stops and reopens the service
over one store. An intact store restores answers without any type checks.
Tightening the payload budget while the service is stopped exercises each
of the two package evictions in turn and retains the saved package graph.
Each restart returns the same answers with one cache miss, one type check,
and one new save. A damaged package payload
likewise causes one rebuild and one discard. The next restart restores the
repaired payload without a type check. With the
qualified backend selected through `GOPLSD_TEST_PRIVATE_GOPLS`,
`TestIndexedMCPDifferentialEditsAfterStoreRestore` restarts the native
differential fixture over a filled store, compares the restored answers of two
linked worktrees with gopls, and then repeats the package-body and dependency
API edits of `TestIndexedMCPDifferentialEdits`.

## Files and ownership

`Open` takes an absolute directory that must already be private to the
current user: on Unix owned by the effective user with no group or other
permissions, and on Windows with an owner-only protected DACL. Every
namespace gets its own `artifacts-<hash>.db` and `artifacts-<hash>.lock`,
created private before SQLite opens them. SQLite gives its `-wal` and `-shm`
files the permissions of the database file.

The namespace must identify the build that writes the payloads, because a
payload's key does not cover the goplsd build that extracted its facts. A
store therefore never reads payloads that another build wrote. The namespace
and the schema version are also recorded in the database; a database of
another schema or namespace is refused with `ErrIncompatible`, never
migrated in place.

Because every build has its own database, each upgrade would otherwise
leave one behind. Opening a store records the time in its namespace's lock
file, and the service then calls `PruneNamespaces`, which keeps the two most
recently opened databases of other builds and removes the rest. A database
whose lock another open store holds is never removed and does not count
toward the two, and one opened again since it was listed is kept until the
next start. Before removing a database, the service checkpoints its WAL
under the namespace's lock: a WAL left by a killed owner holds committed
transactions, and after an interrupted checkpoint the database is
incomplete without it. If the checkpoint fails, the namespace stays whole.
The journal files then go before the database, so SQLite cannot replay a
stale WAL into a new database at the same path. Lock files stay,
because removing one that another process has open but not yet locked could
give two processes the same database. A removal that fails is logged and
tried again at the next start.

Builds from before [#192](https://github.com/go-extras/goplsd/pull/192)
neither update the opening time nor prune other databases. A rollback to
one of those builds can still restore its database. At the next upgrade,
the older timestamp can put that database outside the two retained slots.
If it was evicted, the old build recomputes when started again. The directory
can then contain an extra database until a newer build prunes it.
[Legacy rollback smoke](https://github.com/go-extras/goplsd/actions/runs/47702575285/job/146249752946).

One open store owns a database. It holds an exclusive advisory lock on the
lock file for as long as it is open, through `flock` on Unix and `LockFileEx`
on Windows. Another `Open`, in the same process or another, returns
`ErrOwned`. The operating system releases the lock when the owner exits, so a
killed daemon does not leave a stale owner.

## Publication and recovery

The database uses WAL mode with `synchronous=FULL` and foreign keys, as the
storage study measured it, and `journal_size_limit` truncates the WAL to
64 MiB when SQLite resets it. Schema 2 has five tables: the metadata, payloads
by artifact key, each payload's size and last use, roots by name with their
generation and manifest, and the payload keys each root needs. Size and use
are a table of their own because SQLite rewrites a whole row on update,
payload included.

- `PutArtifacts` commits a set of payloads in one transaction. A payload is
  immutable: an existing key keeps its first payload.
- `PublishRoot` replaces a root and its key set in one transaction and
  increments its generation. It first checks that every key is committed;
  otherwise it returns `ErrMissingArtifact` and the previous root stays.
- `Root` reads a root and its keys in one read transaction. `Artifact` returns
  a copy of one payload.

## Size and age bounds

Each changed package leaves its previous payload behind, so a build's
database would otherwise grow with every edit. A payload's last use is the
time it was last saved or read, in seconds. Reads do not write: they are
kept in memory and recorded by the next write transaction or by `Close`, so
a killed daemon loses the reads since its last save, and those payloads
look older than they are.

- With `SetMaxBytes`, `PutArtifacts` first removes the payloads used longest
  ago, other than those it writes, until the new payloads fit. If they still
  do not fit, it writes nothing and returns `ErrFull`; the persister counts
  that chunk's payloads as failed and keeps them for a retry. Each commit
  protects only the payloads it writes, so a later chunk can remove payloads
  that an earlier chunk of the same batch wrote, whatever the batch's size.
  Removal goes by last use in whole seconds and then by key, so an earlier
  chunk's payloads can come before others used in the same second, or
  before payloads used later by a clock that was then set back.
- `PrunePayloads` removes the payloads not used within an age, and then the
  ones used longest ago until the rest fit a byte limit.
- Neither removes a payload a root names. The service publishes no roots, so
  this is an invariant of the store, not a pin the product uses.

The service sets 1 GiB and runs `PrunePayloads` with 14 days and 1 GiB when
it opens the store, and logs what was removed with the payload bytes kept
and the size of the database and WAL at that moment. The limit counts
payload bytes. SQLite reuses freed pages without shrinking the database
file. Its physical size also includes page overhead and free pages from
previous writes. A large transaction can grow the WAL before SQLite can
reset it. A pinned read snapshot can delay the reset across multiple
saves. The 64 MiB retained-size setting applies at reset.
[SQLite WAL documentation](https://sqlite.org/wal.html#avoiding_excessively_large_wal_files).

Payloads are committed before the root that names them, so a crash between
the two transactions leaves the previous root and some unreferenced payloads.
A canceled context aborts the transaction and leaves nothing. Write
transactions are serialized inside the process and take the SQLite write lock
when they begin, so they wait for another connection's lock instead of failing
with `SQLITE_BUSY`. Reads use read-only transactions and run concurrently with
writes.

After pruning, the directory holds the current database, up to two inactive
databases, and any databases other running services hold open. With one
service and three databases at the current budget, their payloads can total
3 GiB. If the retained stores closed cleanly and the database files are
close to their payload sizes, that is roughly 3 GiB of database files plus
SQLite page overhead. A single fill near the payload limit can use about
another GiB for its WAL.

The byte limit covers payloads. WAL frames can also contain index, usage,
and eviction changes. A retained database can still have a WAL after its
owner exits without closing it, and an older build without the byte limit
can leave a larger file. In the schema 2 fill measured on Ptah, the database
reached 51.9 MB and the WAL peaked at 52.3 MB.

## Tests

The tests in `internal/artifactstore` cover publication order and immutable
payloads, a root with a missing payload, the single owner, reopening and
namespace separation, another schema, a database file that is not SQLite,
cancellation, readers concurrent with a writer, a write that waits for
another connection's write lock, and a public directory on Unix. A child process that writes roots in a loop is killed three times at
different points. After each kill the database opens, `PRAGMA
integrity_check` reports `ok`, and every payload of the published root is
intact.

The tests also cover removing other builds' databases: an open one is kept
and does not use a slot, the most recent of the rest is kept, the others go
with their journal files, and lock files and unrelated files stay. A
database whose only copy of a committed transaction is in its WAL keeps it
when the checkpoint fails.

For the bounds, the tests cover removal by age and then by size with a
root's payload kept, reads counted from when they happened in a store open
for weeks, a write that first removes the least recently used payload, and
a write refused with `ErrFull` when a root's payloads leave no room. Over
24 restarts that each write twice the limit, the database and WAL measured
at each opening stay below twice the limit, and grow to more than three
times it without the limit on saves. In the initial store fill on Ptah,
almost every payload was saved in one transaction. The WAL reached 52.3 MB
beside a 51.9 MB database and was removed when the service stopped.
That fill predates chunked saves, which limit one transaction to 16 MiB
of payloads.
[Restart report](persistent-index-restart.md#the-restored-store-run-with-schema-2).

When SQLite reaches its page limit, a write fails with `SQLITE_FULL` and
rolls back whole: its payloads, their use rows, and the eviction it made
room with. The previous root and the evicted payload's last use survive a
reopen, and a pending read is recorded by the next successful write. This
uses SQLite's page quota.

On a full file system, a write that needs more space fails and rolls
back. Reads of committed data continue, and `Close` releases the lock
even if recording those reads fails. An open NTFS store accepted a 64-byte
payload in already allocated space and rejected a 1 MiB payload. After
freeing space, the test verified the previous root, the committed small
payload, and the absence of the failed payload.

The persister tests in `internal/semanticindex` use a store with a byte
quota. A batch larger than the quota saves the chunks that fit. After the
quota grows, the next successful save also saves the refused artifacts, once.
A store that keeps refusing gets one commit per chunk and no retry, the
retry bound counts the excess in `retryDropped`, and `Close` cancels a
running retry without keeping its artifacts. Closing one engine releases
only its kept artifacts, whether the writer is idle, in another engine's
commit, or in a retry of those artifacts, and with a full queue; the other
engine's artifacts are retried after the next success. `pending` returns
to zero in each case, and the counters agree with `pending` in every
commit and for a reader running beside the writer. In `internal/service`,
closing the last session of a profile shard drops its engine, and the
persister releases what it kept for it.

After a clean close, SQLite has to recreate its WAL index. On a
dedicated Linux tmpfs this failed with `SQLITE_IOERR_SHMSIZE` (4874).
On a 64 MiB NTFS disk image it failed with `SQLITE_IOERR_TRUNCATE`
(1546). On Windows, `Open` classifies that error as a capacity failure
only if `GetDiskFreeSpaceEx` reports zero bytes available to the
service account. The startup path then logs the reason and runs
without the optional store. Other truncate errors still surface as
startup failures.
[SQLite result codes](https://sqlite.org/rescode.html#ioerr_truncate) ·
[Windows baseline](https://github.com/go-extras/goplsd/actions/runs/47707244570/job/146264528830) ·
[Windows regression run](https://github.com/go-extras/goplsd/actions/runs/47707851060/job/146266403943).

With SQLite 3.53 (`modernc.org/sqlite` v1.60.1), a separate Windows test
produced the same truncate error on a volume with space available by
holding the WAL index mapped in memory. The startup path returned the
error. After the test released the mapping, the store opened on the same
volume.
[Mapped-index test](https://github.com/go-extras/goplsd/actions/runs/47710788482/job/146275711486).
SQLite 3.54 (`modernc.org/sqlite` v1.64.0) writes zeros over the index
header when Windows refuses that truncate, so a mapped index no longer
stops the store. `TestStartPersisterWithAMappedWALIndex` checks that
behavior. It also locks the header against that write: the open then fails
with `SQLITE_IOERR_WRITE` (778), and startup reports the error instead of
running without the store, because the volume has space.

A separate 64 MiB image on macOS ARM64 reproduced
`SQLITE_IOERR_SHMOPEN` (4618) when reopening the store and
`SQLITE_CANTOPEN` (14) when starting the service. APFS still reported
442 available blocks. In both cases creating a file in the same store
directory returned `ENOSPC`. The open path uses this direct check for
those two SQLite codes on macOS and removes the probe if creation
succeeds. The four targeted tests passed on the same APFS fixture after
the change. They covered startup without the store and recovery of the
committed root after freeing space.

`StorageFailure` also recognizes `SQLITE_FULL` and the platform's
disk-full and quota errors from file operations. Linux and macOS use
`ENOSPC` or `EDQUOT`. Windows uses `ERROR_DISK_FULL`,
`ERROR_HANDLE_DISK_FULL`, or `ERROR_DISK_QUOTA_EXCEEDED`. SQLite
maps the first two to `SQLITE_FULL` in writes. Creating a database or
lock file goes through Go, which preserves the Windows error code.

The tests for a full file system need a small one they may fill and skip
without it. `GOPLSD_TEST_SMALL_FILESYSTEM` names a directory on it, for
example in a Linux container started with `--tmpfs /small:size=4m`:

```sh
GOPLSD_TEST_SMALL_FILESYSTEM=/small go test -p=1 -count=1 ./internal/artifactstore ./internal/service \
  -run 'FileSystemIsFull|StorageFailure'
```

Run the packages sequentially because each fills the same file system.
Linux CI with the current Go SDK runs these tests on a dedicated 4 MiB
tmpfs. Windows and macOS used disposable NTFS and APFS images,
respectively. The normal Windows and macOS jobs skip tests that need a
full volume.

Payloads left by a root that was never published age out like any other.
The interrupted-publication test kills a writer after its payload commit
and before it publishes a root. Reopening retains the previous root, and
age-based pruning removes the unpublished payload while keeping the
payload referenced by that root.
Packaged foreground tests verified a return to the older cache after a
schema 1 to schema 2 upgrade on Linux AMD64 and ARM64. Both builds restored
their own cached artifacts after the switch back. Windows AMD64 passed the
same build-switch check with two schema 2 builds and rejected a second
process attempting to own the live store.
[Linux AMD64](https://github.com/go-extras/goplsd/actions/runs/47698399057/job/146236562606) ·
[Linux ARM64](https://github.com/go-extras/goplsd/actions/runs/47698836419/job/146237953343) ·
[Windows AMD64](https://github.com/go-extras/goplsd/actions/runs/47700955355/job/146244677770).

A local macOS ARM64 check ran the same four lifetimes with the packaged
builds at `b840f95` (schema 1) and `68e8122` (schema 2), Go 1.27.4, and the same
private backend. The test used the Linux fixture and checker with the target
set to `darwin/arm64`. In each lifetime, a second foreground `serve` using a
different runtime directory and the same store had to report that another
process owned the store. All four refused the second owner. First use of
each schema performed one type check and saved one payload. Each return
restored one payload with zero type checks, misses, errors, or saves.
Both databases passed SQLite `quick_check` after every stop, and every
indexed definition and reference matched direct gopls.
[Fixture and checker](https://github.com/go-extras/goplsd/blob/183590c/scripts/check_artifact_store_roundtrip.py) ·
[Schema 1 package](https://github.com/go-extras/goplsd/actions/runs/47685582987/artifacts/16002827166) ·
[Schema 2 package](https://github.com/go-extras/goplsd/actions/runs/47696227452/artifacts/16007259475) ·
[Raw counters](../research/qualification/results/store-rollback-darwin-arm64.json).

A separate macOS ARM64 run killed the foreground schema 2 broker after it had
saved one package. The 61,832-byte WAL remained on disk. A new process
answered status on the same runtime directory, acquired the store, and
restored that package with one hit and zero type checks, misses, errors,
or saves. The restarted service matched direct gopls again. Its clean
shutdown removed the WAL, and the database passed `quick_check`.

Remaining #122 coverage includes live file sizes under sustained edits
and native installed-service qualification, including locking, rollback,
and crash recovery. CI runs
the store package tests on Linux, macOS, and Windows.

## Driver version

The store uses the pure-Go `modernc.org/sqlite` driver that the storage study
selected. The study measured v1.64.0. This store pins v1.60.1, the newest
release whose `modernc.org/libc` does not require newer `golang.org/x/tools`,
`x/sys`, and `x/mod` than this module uses. Those modules are updated through
Renovate, not as a side effect of a feature. The end-to-end decision
measures the driver version the product links.
