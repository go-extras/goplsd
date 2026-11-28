---
name: goplsd-verification
description: "Choose, run, or interpret validation for substantive goplsd code, protocol, configuration, tooling, and CI changes, or assess pull-request readiness. Use when evidence must support a behavior or compatibility claim. Skip tiny prose or formatting changes unless links, generated content, or an enforced documentation contract changed."
---

# Verification with a defined budget

## Match checks to the claim

Read the current commands and required gates in the
[development guide](../../../docs/development.md). Identify the changed
production boundary and the behavior that could regress. Start with the
smallest check that exercises it; add broader checks for a concrete uncovered
risk, changed dependency, or required gate.

For a bug fix, establish that the regression fails for the intended defect
before the fix and passes afterward. Confirm that a test selector actually
matched tests. Do not substitute a helper-only assertion, compilation, lint,
or a source inspection for an executed behavior claim.

Use controllable peers for protocol faults and scheduling, and pinned real
gopls fixtures for upstream semantics. Use owned temporary paths and processes;
tests must not discover or interfere with the developer's real service.

## Keep iteration bounded

Set a wall-time budget appropriate to the check before starting it. A test
timeout does not necessarily bound downloads or compilation. If a check stalls,
inspect its stage and evidence, then narrow or repair the cause; do not repeat
an unchanged expensive command without a diagnostic reason.

Reuse successful results while their relevant source, inputs, dependencies,
build flags, and environment remain unchanged. Use an uncached test run when
proving a regression or testing external state that the cache may not track.
Do not disable caching for every iteration.

Avoid competing full suites or lint jobs in the same working tree. A focused
local pass can precede existing CI coverage; it does not waive a required gate.
Use a bounded watch for a known CI run where available, or recheck after a
meaningful event. Retain full logs and print the failure with enough surrounding
context to diagnose it, preserving the original exit status.

## Report the limits of evidence

Record the command, result, source revision or tested diff, toolchain/backend
version, and relevant platform/profile. Tie CI results to the current commit
and run attempt. Distinguish passed, failed, skipped, cancelled, pending, and
unavailable checks; none is interchangeable with another.

Focused race tests only cover exercised interleavings. Cross-compilation does
not prove native IPC behavior. Lower process count does not establish memory
or latency improvement. Label estimates and require a reproducible baseline
for performance claims.

For substantial boundary changes, use an independent review when available,
with the request, raw diff, and evidence rather than the intended conclusion.
Follow up on concrete findings; do not repeat review merely for a fresh verdict.

When changing skills, validate metadata, routes, links, and budgets, then
exercise realistic tasks separately. Report whether live client discovery and
behavior were tested. See [sources](../../SOURCES.md) for provenance.
