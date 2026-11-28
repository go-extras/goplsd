---
name: goplsd-go
description: "Design, implement, or review nontrivial Go APIs, error handling, data ownership, and package boundaries in goplsd. Use for behavioral Go changes or meaningful refactoring. Skip prose, formatting, dependency-only updates, and obvious mechanical fixes; use the domain skill for protocol, lifecycle, or workspace-specific contracts."
---

# Go implementation

## Establish the owning boundary

Read the affected implementation, callers, and existing tests. Identify the
observable behavior and the package responsible for enforcing it. Check the
module's Go directive before introducing language or standard-library features;
a newer installed compiler does not raise the compatibility floor.

Prefer concrete types and standard-library facilities. Introduce an interface
where an actual consumer needs substitution or a boundary needs isolation.
Keep it limited to that consumer's operations. Avoid a parallel registry,
wrapper layer, or general framework for hypothetical future backends.

## Make state and errors explicit

Document whether retained maps, slices, buffers, and configuration belong to
the caller or callee. Copy mutable inputs when retention would violate that
contract. Keep transport objects separate from persistent configuration and
context identity; accidental sharing must not couple independent clients.

Return errors with useful operation context and preserve their causes with
wrapping where callers need classification. Use `errors.Is` or `errors.As`
for semantic decisions. Do not turn cancellation, an invalid workspace, an
incomplete load, or a backend failure into an empty successful result.
Avoid logging the same failure at every layer.

For request work, pass the caller's context through blocking operations. Give any cleanup that
must survive cancellation its own finite lifetime and owner. Do not detach
ordinary work from the request to suppress cancellation. Apply the
[lifecycle guidance](../goplsd-lifecycle/SKILL.md) when resource ownership or
concurrency changes.

## Verify the behavior that matters

Use the repository's existing test style and Go testing facilities. Add
dependencies only for a demonstrated gap. Register cleanup beside acquisition;
isolate filesystem, environment, and subprocess state. Prefer synchronization
and controlled inputs over timing assumptions.

A regression should exercise the production entry point and fail for the
reported defect. Tests of a new helper alone do not prove that callers use it.
Cover an adjacent refusal or failure path when the change alters acceptance.
Preserve intentional ordering; sort only outputs whose contract permits it.

Measure performance changes against a reproducible workload before introducing
pooling, caching, or complex allocation tricks. A passing race run covers only
the executions it observed.

For semantic navigation, confirm the selected checkout, module/workspace,
build profile, and disk or editor state. Check a known caller before trusting
an unexpectedly short reference list. Use scoped text search when semantic
loading is incomplete; do not install tools or warm every project merely to
inspect a symbol.

See the [development guide](../../../docs/development.md) for current commands
and [sources](../../SOURCES.md) for the rationale behind this guidance.
