---
name: goplsd-debugging
description: "Investigate a goplsd failure whose cause remains unclear after initial inspection, a nondeterministic defect, or a bug that persists after a fix. Use for root-cause work across daemon, workspace, protocol, and backend boundaries. Skip obvious syntax errors, mechanical corrections, planned feature work, and failures with an already-established cause."
---

# Find a cause before expanding a fix

## Capture one falsifiable failure

Record the observed result, expected contract, smallest reproducer, revision,
backend/toolchain versions, and relevant environment. Distinguish a product
failure from unavailable tooling, an invalid fixture, an incomplete load, or
a test that never ran. Reduce private project data to an owned fixture where
possible.

Identify the first boundary where observations diverge: caller selection,
context resolution, admission, wire exchange, backend state, filesystem events,
or response delivery. Inspect the producing code and its caller before
changing a downstream symptom. Use the relevant domain skill for that boundary.

## Test one explanation at a time

State a hypothesis with an observation that would disprove it. Choose the
cheapest experiment that separates it from alternatives. Keep complete raw
evidence, then inspect bounded excerpts; preserve command and process exit
status. Add temporary instrumentation only where it distinguishes causes.

For routing defects, capture request admission identity, backend epoch,
session/context generation, and response destination. For stale results,
record disk versus editor state, the relevant change, watcher delivery, and the
freshness barrier. These are observations to correlate, not an assumption that
every failure is a workspace bug.

Use a controllable peer, event barrier, or injected clock to expose ordering.
An arbitrary sleep may hide a race. A retry may change the symptoms without
explaining the cause; do not promote it to a fix until its contract is justified.

After two unsuccessful fix attempts, reassess the boundary and competing
hypotheses. Rebuild the reproducer from raw evidence or request an independent
diagnosis with the failure artifacts. Continue authorized investigation; ask
for user input only when access or a real product decision blocks it.

## Fix the violated contract

Make the smallest change at the responsible boundary, including required
caller changes. Add a regression through the affected production path and a
nearby counterexample when it prevents an overbroad fix. Demonstrate that the
test detects the original fault rather than a missing dependency or fixture.

Remove temporary instrumentation and keep useful bounded diagnostics free of
secrets. Run the focused regression and the checks required for the remaining
risk. Do not rerun unrelated suites solely because the investigation was long.

Report the established cause, supporting experiment, changed behavior, and any
unresolved uncertainty. A failed reproduction or an upstream issue is useful
evidence, but it is not proof that the user's failure was reproduced.

Use [verification](../goplsd-verification/SKILL.md) for evidence selection and
[sources](../../SOURCES.md) when revising this workflow.
