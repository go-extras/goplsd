# Ten-agent linked-worktree results

> **Follow-up:** the [Darwin request-inventory optimization](request-inventory-optimization.md)
> reduces the indexed-batch warm p50 from 222.86 ms to 192.12 ms across five
> paired runs. That candidate is faster than both direct-control medians while
> retaining the resource result below. The subsequent
> [proven-revision optimization](revision-digest-reuse.md) removes one more
> complete-manifest pass and reduces warm p95 by 5.0%, process-tree CPU by
> 2.0%, and wall time by 2.1% across five longer pairs. The following
> [single-descriptor Darwin walk](darwin-bulk-fd.md) removes the largest
> remaining filesystem syscall class and reaches 154.65 ms p50 and 215.63 ms
> p95 across five 32-round pairs. The later
> [Linux production comparison](go-module-index-results.md) measures separate
> definition and references calls against both direct gopls modes. This document
> preserves the original PR #87 qualification as the baseline.

## Outcome

For the qualified workload, the shared saved-file index delivers the intended
resource result and materially better tail latency, but it does not yet beat
both direct gopls controls at warm p50. Ten agents attach to ten linked
worktrees created from the same commit, with no editor and no unsaved overlays.
Every agent requests the same application task: a definition and its exact
references in its own worktree.

The production `goplsd_index_batch` path has a clear but not universal win:

- 4.54x faster aggregate attach than a retained shared gopls daemon and 4.57x
  faster than independent gopls processes;
- 88.0% and 87.5% less attach process-tree CPU, respectively;
- 30.6% and 11.8% lower warm p95 latency, respectively;
- 7.8% and 42.8% less warm process-tree CPU, respectively;
- 96.8% and 98.2% less steady process-tree physical footprint, respectively;
- warm p50 is still 10.0% slower than shared gopls and 3.8% slower than
  independent gopls.

![Ten-agent comparison](scale-figures/darwin-agent-worktrees-final.svg)

This is a result for the saved-file agent workload, not a claim that the index
implements every editor feature of gopls. Native LSP remains responsible for
unsaved overlays, diagnostics, refactoring, and operations outside the indexed
slice.

## Absolute results

Each value is the median across five fresh product runs. Parentheses show the
observed minimum and maximum. Lower is better. Attach wall time is the sum of ten
serial agent attaches. A warm latency sample contains the same definition and
references pair in every arm.

| Mode | Attach wall | Attach CPU | Warm p50 | Warm p95 | Warm CPU | Steady physical footprint | Sampled peak |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Independent gopls processes | 54.94 s (52.72–56.12) | 154.16 s (153.04–155.19) | 222.11 ms (153.05–258.57) | 389.76 ms (295.45–529.81) | 13.63 s (11.15–20.24) | 24,043 MiB (23,412–24,318) | 24,043 MiB (23,412–24,318) |
| Retained sessions in one shared gopls daemon | 54.58 s (52.90–58.24) | 161.04 s (158.65–165.57) | 209.75 ms (140.87–326.17) | 495.91 ms (259.34–647.61) | 8.46 s (4.85–10.86) | 13,541 MiB (11,958–14,816) | 13,549 MiB (12,099–14,816) |
| goplsd, two indexed calls | 20.86 s (14.51–21.46) | 21.85 s (21.76–23.51) | 453.30 ms (449.29–529.52) | 600.13 ms (580.09–659.48) | 15.33 s (15.24–17.67) | 429 MiB (424–438) | 474 MiB (445–499) |
| **goplsd, one indexed batch** | **12.03 s (11.96–21.44)** | **19.26 s (19.09–20.79)** | **230.64 ms (215.60–257.25)** | **343.95 ms (324.11–380.10)** | **7.80 s (7.73–8.96)** | **430 MiB (426–431)** | **439 MiB (436–500)** |

The unbatched indexed row is intentionally retained as a diagnostic control. It
performs two complete latest-snapshot validations for one user task and is not
the production path for a definition-plus-references request. The batch performs
one complete validation, then answers both operations from the same immutable
snapshot. Direct gopls likewise receives two LSP operations for the same task.

Across all four arms, the harness verified 2,000 semantic pairs against the
frozen independent oracle. There were no incorrect answers in the retained
evidence. Every indexed batch run performed exactly 100 worktree inventory
scans, one metadata job, and 828 type checks; adding nine identical siblings did
not repeat workspace loading or analysis.

## Why the indexed resource path wins

The measured attach, CPU, memory, and p95 result comes from deleting repeated
work, not from making a full gopls session marginally faster:

1. The first worktree builds one content-addressed package graph. Identical
   siblings reuse that graph and its immutable semantic artifacts.
2. Each sibling stores only checkout-local replacements and removals. Sharing is
   based on verified source and build inputs, not merely a commit or module path.
3. An identical clean sibling performs no additional `go list`, parsing, or type
   checking. The ten-context cohort reports one metadata job in total.
4. External packages load compiler export data where available. Workspace
   packages retain source-derived positions and exact references.
5. A warm request validates only its worktree source scope. Dependencies and the
   SDK are pinned at attach and rechecked after workspace configuration changes.
6. Stable files use modification time and size. Files younger than two seconds
   are read again. Directory membership remains part of every latest request.
7. Warm Darwin routing uses a built-in Git reader and starts no system Git
   subprocess on the supported path. Related worktrees share one FSEvents stream.

The resource result is therefore not a hidden concurrency limit. All ten agents
remain connected and issue their warm bursts concurrently. The indexed topology
contains ten indexed contexts and no native backend or native session.

The remaining p50 gap is narrower and belongs to a different layer. An indexed
batch must still enumerate and stat the complete source scope of ten worktrees
before it can answer. Direct gopls serves from live sessions and does not provide
the same latest-saved-file fence on each request. The batch reduces that proof to
one scan per worktree and user task; the unbatched diagnostic performs it twice.
Removing or weakening that proof would change the product contract, so the next
latency optimization must make the exact inventory walk cheaper or share its
result within a bounded request cohort.

## Workload and controls

| Property | Qualified value |
| --- | --- |
| Platform | Darwin arm64 |
| Go SDK | Go 1.27.4 |
| Worktrees | 10 linked worktrees from one frozen revision |
| Clients | 10 agent clients, one per worktree |
| Editors | 0 |
| Source scope | Saved, non-test Go packages |
| Warm workload | 8 definition/reference pairs per context |
| Repetitions | 5 fresh product runs per mode |
| gopls disk cache | Empty for every observation |
| Go build/module cache | Frozen prepared cache |
| OS filesystem cache | Uncontrolled |
| Memory | Sum of Darwin physical-footprint counters for the owned product tree |
| CPU | User + system CPU for the owned product tree and reaped descendants |

The driver applies a 224-descriptor per-process limit, refuses to start below
50,000 free system descriptors, interrupts below 40,000 or after a 10,000
descriptor drop, and caps sampled product footprint. The indexed batch median
peak was 192 descriptors in one process (range 192–196). The measurement process
is excluded from product CPU and memory.

All four arms were collected in one rotation. Each repeat advanced the starting
arm, so no mode always inherited the same position. Every arm has five fresh
observations and the same frozen fixture, oracle, SDK, backend, caches, limits,
and query cohort. Host load and the OS cache were not controlled. That noise is
visible in the direct controls, whose p50 ranges overlap the indexed batch.
The batch beat independent gopls p50 in one of five matched repeats and shared
gopls in two of five, so the remaining p50 gap is reported as real rather than
hidden by the earlier consecutive series.

## Freshness contract

The indexed result is current under this explicit product contract:

- a stable file is unchanged when modification time and size match;
- files younger than two seconds are read again;
- edits that preserve both an old modification time and size are unsupported;
- each latest request validates its own complete worktree source scope and
  relevant directory membership;
- macOS and Windows notifications only trigger early rebuilding;
- on ext4, XFS, Btrfs, and tmpfs, a fail-closed Linux `SnapshotJournal` may
  retain the proof from a complete scan and establish that no selected change
  has occurred; unsupported or invalidated journals fall back to a complete
  traversal;
- dependencies and the SDK are checked on attach and after `go.mod`, `go.sum`,
  or `go.work` changes.

This contract replaces the earlier research requirement to detect arbitrary
equal-size, equal-mtime content changes. It matches the intended agent workflow,
where tools save ordinary files and goplsd owns the latest-snapshot fence.

## Evidence and reproduction

- [Raw fully interleaved observations](../research/performance-evidence/darwin-agent-worktrees-interleaved-five.json.gz)
- [Earlier direct and unbatched observations](../research/performance-evidence/darwin-agent-worktrees-five.json.gz)
- [Earlier consecutive batch observations](../research/performance-evidence/darwin-agent-worktrees-batch-five.json.gz)
- [Validated summary](../research/performance-evidence/darwin-agent-worktrees-summary.json)
- [Rendered comparison](scale-figures/darwin-agent-worktrees-final.svg)

Prepare the frozen fixture and oracle as described in
[the shared-index experiment](shared-index-experiment.md), then run:

```sh
python3 scripts/scale_agent_worktrees_darwin.py corpus \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --output "$raw"

python3 scripts/scale_agent_worktrees_report.py "$raw" \
  --summary research/performance-evidence/darwin-agent-worktrees-summary.json \
  --figure docs/scale-figures/darwin-agent-worktrees-final.svg
```

The reducer rejects incomplete topology, missing repetitions, fewer than 100
verified pairs per run, violated descriptor guards, and unexpected native
sessions in an indexed arm. New observations also record tool, harness, oracle,
backend-manifest, and sampler digests without retaining host paths.
