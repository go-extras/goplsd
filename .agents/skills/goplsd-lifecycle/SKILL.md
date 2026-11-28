---
name: goplsd-lifecycle
description: "Design or review goplsd concurrency, goroutines, leases, queues, resource budgets, backend processes, shutdown, or local IPC ownership. Use for lifecycle and supervision changes, including cancellation and recovery. Skip pure synchronous transformations and protocol schema changes with no ownership or scheduling effect."
---

# Daemon ownership and lifetime

## State who owns every resource

Describe the affected service, backend, keeper, client, and request lifetimes.
For each goroutine, timer, watcher, connection, lease, and subprocess, identify
its owner, stop condition, and completion signal. Acquire and release ownership
on success, failure, cancellation, and abandonment paths.

Model transitions explicitly. Protect invariants spanning several fields as
one transition; independent atomics do not make the combined state coherent.
Deduplicate simultaneous context creation and hold the required lease before
scheduling work. Capture context identity and backend generation in a request
instead of reading mutable global selection later.

Cancellation requests termination; it does not prove completion. Join owned
work before returning its resources to a pool or reusing an identity. Define
bounded cleanup for an unresponsive peer and preserve the original failure
when cleanup also fails. Do not hide unfinished work behind detached contexts.

## Bound admission and retention

Apply count and byte limits before spawning work or allocating buffers.
A semaphore inside one goroutine per incoming request leaves the backlog
unbounded. Remove cancelled queued work promptly; bound indexing concurrency,
queued input, retained responses, and slow-client output.

Keep active requests and explicit pins alive. When capacity is exhausted,
choose the documented bounded queue or structured refusal rather than silently
evicting a live context. Use monotonic deadlines and an injectable clock for
idle expiry. Do not claim that process sharing proves memory sharing.

## Own backend and IPC effects

Capture executable resolution and launch environment deliberately. Do not
assume per-view environment settings can change the executable or inherited
state of an already-running process.

Associate handles with a backend epoch. Invalidate obsolete handles and give
pending calls explicit outcomes after a crash; never replay a possibly
effectful operation blindly. Preserve the specified teardown order and release
registrations as their owners close.

Verify platform-specific ownership of runtime paths, locks, endpoints, and
processes before cleanup. A PID or familiar filename alone is insufficient.
Protection must cover raw backend listeners as well as broker IPC; loopback
binding alone is not per-user authorization.

## Prove termination and isolation

Use deterministic barriers and controlled peers to test cancellation, restart,
simultaneous acquisition, and slow consumers. Assert that leases, queued bytes,
goroutines, and owned descriptors return to their expected state. Avoid sleeps
as the sole synchronization mechanism.

Run focused race coverage for changed shared state and relevant native-platform
tests for process/IPC behavior. Report unsupported or unexecuted cases
explicitly; cross-compilation cannot validate socket permissions or shutdown.

See [architecture](../../../docs/architecture.md),
[verification](../goplsd-verification/SKILL.md), and
[sources](../../SOURCES.md) as needed.
