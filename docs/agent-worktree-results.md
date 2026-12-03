# Ten-agent linked-worktree results

## Outcome

For the qualified workload, the shared saved-file index is faster and uses
substantially fewer resources than both direct gopls controls. Ten agents attach
to ten linked worktrees created from the same commit, with no editor and no
unsaved overlays. Every agent requests the same application task: a definition
and its exact references in its own worktree.

The production `goplsd_index_batch` path wins all measured primary metrics:

- 4.62x faster aggregate attach than a retained shared gopls daemon and 4.73x
  faster than independent gopls processes;
- 12.6% lower warm median latency than shared gopls and 5.2% lower than
  independent gopls;
- 26.2% and 54.5% less warm process-tree CPU, respectively;
- 96.6% and 98.2% less steady process-tree physical footprint, respectively.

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
| Independent gopls processes | 56.54 s (54.14–56.88) | 156.54 s (152.77–172.88) | 240.39 ms (187.02–293.59) | 470.35 ms (459.41–620.37) | 16.97 s (13.66–20.42) | 24,104 MiB (23,171–24,370) | 24,104 MiB (23,171–24,373) |
| Retained sessions in one shared gopls daemon | 55.14 s (53.47–59.33) | 166.77 s (161.32–171.46) | 260.86 ms (224.35–317.38) | 534.54 ms (505.85–941.56) | 10.46 s (9.47–11.54) | 12,654 MiB (11,866–12,874) | 12,654 MiB (12,002–12,875) |
| goplsd, two indexed calls | 21.32 s (13.11–26.63) | 22.39 s (21.71–27.45) | 492.72 ms (462.12–769.69) | 661.52 ms (613.71–1,062.05) | 16.48 s (15.31–22.66) | 431 MiB (422–467) | 476 MiB (422–501) |
| **goplsd, one indexed batch** | **11.94 s (11.90–12.35)** | **19.19 s (19.05–19.52)** | **227.99 ms (214.92–232.56)** | **339.54 ms (327.14–364.05)** | **7.72 s (7.70–8.34)** | **433 MiB (413–446)** | **454 MiB (419–494)** |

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

## Why the indexed path wins

The measured result comes from deleting repeated work, not from making a full
gopls session marginally faster:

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
peak was 192 descriptors in one process (range 192–193). The measurement process
is excluded from product CPU and memory.

The direct-control series and the batch series were collected consecutively,
not as one four-arm rotation. Each arm still has five fresh observations and the
same frozen fixture, oracle, SDK, backend, caches, limits, and query cohort. Host
load and the OS cache were not controlled. The narrow batch ranges and the size
of the CPU and memory differences make the resource conclusion strong; a fully
interleaved rerun remains the stricter latency confirmation.

## Freshness contract

The indexed result is current under this explicit product contract:

- a stable file is unchanged when modification time and size match;
- files younger than two seconds are read again;
- edits that preserve both an old modification time and size are unsupported;
- each latest request validates its own complete worktree source scope and
  relevant directory membership;
- filesystem notifications only trigger early rebuilding and never prove
  freshness;
- dependencies and the SDK are checked on attach and after `go.mod`, `go.sum`,
  or `go.work` changes.

This contract replaces the earlier research requirement to detect arbitrary
equal-size, equal-mtime content changes. It matches the intended agent workflow,
where tools save ordinary files and goplsd owns the latest-snapshot fence.

## Evidence and reproduction

- [Raw direct and unbatched observations](../research/performance-evidence/darwin-agent-worktrees-five.json.gz)
- [Raw batch observations](../research/performance-evidence/darwin-agent-worktrees-batch-five.json.gz)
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
