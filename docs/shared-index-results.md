# Shared semantic index results

**Status** — the synthetic qualification and first Ptah comparison passed.
The full paired timings and decision remain open in [#49](https://github.com/go-extras/goplsd/issues/49).

The candidate builds immutable Go package artifacts. A worktree binds to a
common package map and stores its own replacements and removals. The Go
frontend discovers the package graph and validates input bytes before the
candidate looks up an artifact. A reused package skips parsing and type
checking.

## Synthetic qualification

The Linux run used the exact Go SDK and private gopls digests in the
[frozen manifest](../research/shared-index/experiment.json). The harness kept
ten actual Git worktrees active, ran saved-file definitions and references,
then attached the eleventh and verified every required answer against an
independent gopls process.

| Eleventh worktree | Sharing | Parse actions on attach | Type-check actions on attach | Unique artifacts after attach | Delta entries across live snapshots |
| --- | --- | ---: | ---: | ---: | ---: |
| Identical | On | 0 | 0 | 5 | 0 |
| Local function body edit | On | 2 | 2 | 7 | 2 |
| Exported API edit | On | 2 | 2 | 7 | 2 |
| Each case | Off | 5 | 5 | 55 | 55 |

The identical attach still ran one metadata job, read 568 bytes of inputs,
and hashed 4,312 bytes including keys. A local edit invalidated the package
and its consumer. The prototype uses package dependency keys conservatively.

All six correctness controls passed. Closing the edited worktree returned
the unique payload count to five while the sibling remained pinned. Closing
the last checkout reduced the count to zero. The re-opened checkout
received a new generation and its saved edit remained visible.

| Representation | Temporary encoded file | Same reference results |
| --- | ---: | --- |
| Plain table | 4,712 B | Yes |
| Dense numeric tables | 2,711 B | Yes |
| Dense tables with encoded postings | 2,686 B | Yes |

The layout table is from the identical case and uses the same JSON-lines
writer for every representation. The file includes type export bytes. The
small qualification uses one repetition without the large-suite pacing.
Natural memory, wall time, and CPU are retained as raw observations. The
Ptah suite determines the performance gates and layout choice.

## Ptah identical-worktree pilot

The first paired trial kept ten Ptah worktrees live and admitted an identical
eleventh. Each arm finished the same queued workload and matched the
independent gopls oracle. Both native variants ran their normal diagnostics.
The direct comparison started one independent stdio gopls process per
checkout at the same admission pace. Both prototype arms served the same
saved-file definitions and references.

![Three bar charts show steady physical memory, CPU to add an identical worktree, and time to its first correct answer.](scale-figures/shared-index-identical-pilot.svg)

| Variant | Ten-worktree steady PSS | 10→11 CPU | Attach and both verified pairs | Warm p50 / p95 |
| --- | ---: | ---: | ---: | ---: |
| Independent gopls processes | 23.41 GiB | 29.77 s | 4.16 s | 68.66 / 104.20 ms |
| Shared gopls | 10.48 GiB | 34.11 s | 4.42 s | 70.76 / 134.59 ms |
| Prototype, reuse off | 4.58 GiB | 15.92 s | 13.45 s | 1.31 / 2.86 ms |
| Prototype, reuse on | 0.62 GiB | 2.19 s | 1.45 s | 0.70 / 1.23 ms |

The independent comparison held ten native processes during all five steady
samples and eleven during all five samples after the attach. Its sampled
peak was 25.63 GiB and it completed without an OOM kill. The scoped prototype
with reuse used 37.7 times less steady physical memory in this sample.

With reuse on, 2,045 package artifacts supplied 22,495 live bindings. The
eleventh attach added zero artifacts, zero parses and zero type checks.
With reuse off, it added 2,045 artifacts, parsed 9,222 inputs and checked
2,044 packages. The two prototype modes differed by 3.96 GiB of steady PSS,
13.73 CPU seconds and 12.00 seconds to complete both qualifying probe pairs in this trial. Admission with reuse still ran one metadata job and read 125,072,396
bytes of inputs. Metadata discovery took 1.20 seconds of the 1.45-second
user-visible cycle.

Building the first cold prototype snapshot took 14.22 seconds to readiness.
The first shared-gopls workspace took 5.58 seconds. The first independent gopls workspace took
5.62 seconds. Across the ten paced admissions, the prototype with reuse used
39.77 CPU seconds, the same prototype without reuse used 167.61 seconds,
shared gopls used 300.62 seconds, and independent gopls processes used
299.04 seconds. The initial full index has an upfront cost even when the subsequent
checkouts avoid repeating it.

The reuse-on PSS change from ten to eleven was minus 9 MiB in this sample.
The artifact and parse counters show avoided allocation and work directly.
The full series will show the range of the physical-memory change. This
pilot covers identical inputs and the two named saved-file operations.
Review found two measurement limitations. The original timer ended after
both probe pairs. The process CPU sampler could miss a child reaped during
collection. The pilot remains available for mechanism and PSS evidence.
The decision series measures the first verified pair and rejects CPU samples
that overlap a reap.

### Base retention after worktree churn

The first prototype kept the original base alive when its owner closed and
the surviving checkouts replaced that generation. In two runs, 2,046 base
payloads with no remaining snapshot references stayed resident. Their export
data alone occupied 55.4 MiB. Whole-process PSS exceeded a fresh process with
the same two active worktrees by 397.7 and 398.8 MiB. Both processes returned
the same independently verified definitions and references.

Releasing a generation now prunes base bindings overridden in every surviving
snapshot. Full turnover promotes the oldest surviving snapshot to the base.
The implementation publishes replacement views so a reader can finish on its
original snapshot. The same churn workload measures the result of the fix.

[Raw pre-fix observations](../research/shared-index/evidence/retention-baseline.json.gz)

[Raw pilot observations](../research/shared-index/evidence/ptah-pilot/observations.json.gz) ·
[first full paired repetition](../research/shared-index/evidence/ptah-pilot/first-repeat.json.gz) ·
[independent gopls observations](../research/shared-index/evidence/ptah-pilot/independent.json.gz) ·
[oracle answers](../research/shared-index/evidence/ptah-pilot/oracle.json.gz) ·
[controls on the same binary](../research/shared-index/evidence/ptah-pilot/controls.json.gz)

## Evidence and reproduction

- Full comparison and oracle answers.
  [Paired observations](../research/shared-index/evidence/small/paired-final.json.gz),
  [oracle answers](../research/shared-index/evidence/small/oracle.json.gz)
- Invalidation, stale-generation, and lifecycle controls.
  [Control results](../research/shared-index/evidence/small/controls-final.json.gz)
- Layouts and encoding measurements.
  [Plain](../research/shared-index/evidence/small/plain-wire.json.gz),
  [dense](../research/shared-index/evidence/small/dense-wire.json.gz),
  [encoded postings](../research/shared-index/evidence/small/postings-wire.json.gz)

The gzip files preserve the original JSON. The
[experiment instructions](shared-index-experiment.md#reproduce-the-experiment)
show the exact preparation and runner commands.
