# Experimental semantic artifact store

Status: experimental, and nothing in the service uses it yet. It is the second
step of the #122 prototype, the SQLite-inline store in the
[storage study's implementation plan](persistent-cache-storage-study.md#separately-authorized-implementation-plan).
Restore integration, lifecycle limits, and the end-to-end decision are later
steps.

[`internal/artifactstore`](../internal/artifactstore) keeps immutable package
payloads and checkout roots in one SQLite database owned by one daemon. It
stores bytes: it does not interpret payloads and does not prove that they are
current. The semantic artifact format checks each payload, and the caller's
freshness checks decide whether a root may be used.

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

One open store owns a database. It holds an exclusive advisory lock on the
lock file for as long as it is open, through `flock` on Unix and `LockFileEx`
on Windows. Another `Open`, in the same process or another, returns
`ErrOwned`. The operating system releases the lock when the owner exits, so a
killed daemon does not leave a stale owner.

## Publication and recovery

The database uses WAL mode with `synchronous=FULL` and foreign keys, as the
storage study measured it. It has four tables: the metadata, payloads by
artifact key, roots by name with their generation and manifest, and the
payload keys each root needs.

- `PutArtifacts` commits a set of payloads in one transaction. A payload is
  immutable: an existing key keeps its first payload.
- `PublishRoot` replaces a root and its key set in one transaction and
  increments its generation. It first checks that every key is committed;
  otherwise it returns `ErrMissingArtifact` and the previous root stays.
- `Root` reads a root and its keys in one read transaction. `Artifact` returns
  a copy of one payload.

Payloads are committed before the root that names them, so a crash between
the two transactions leaves the previous root and some unreferenced payloads.
A canceled context aborts the transaction and leaves nothing. Write
transactions are serialized inside the process and take the SQLite write lock
when they begin, so they wait for another connection's lock instead of failing
with `SQLITE_BUSY`. Reads use read-only transactions and run concurrently with
writes.

## Tests

The tests in `internal/artifactstore` cover publication order and immutable
payloads, a root with a missing payload, the single owner, reopening and
namespace separation, another schema, a database file that is not SQLite,
cancellation, readers concurrent with a writer, a write that waits for
another connection's write lock, and a public directory on Unix. A child process that writes roots in a loop is killed three times at
different points. After each kill the database opens, `PRAGMA
integrity_check` reports `ok`, and every payload of the published root is
intact.

The following are not covered yet and belong to later steps of #122: disk
full, size and age limits, orphan cleanup, WAL checkpoint policy, rollback to
an older binary, and native qualification of locking and crash recovery on
every shipped platform. CI runs the tests on Linux, macOS, and Windows.

## Driver version

The store uses the pure-Go `modernc.org/sqlite` driver that the storage study
selected. The study measured v1.64.0. This store pins v1.60.1, the newest
release whose `modernc.org/libc` does not require newer `golang.org/x/tools`,
`x/sys`, and `x/mod` than this module uses. Those modules are updated through
Renovate, not as a side effect of a feature. The end-to-end decision
measures the driver version the product links.
