# Shared semantic index results

**Status** — the synthetic qualification passed. The Ptah timing and decision
remain open in [#49](https://github.com/go-extras/goplsd/issues/49).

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
