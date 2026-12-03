# Diverged agent worktree results

## Outcome

The clean identical-worktree result generalizes to ordinary source divergence,
but with a smaller attach lead. Ten linked worktrees were changed before any
measured client connected. Each worktree had four existing Go files modified
in four packages and one new Go file in a fifth package. The inserted content
was unique to that worktree.

Across five rotated runs, goplsd remained faster than both direct gopls
controls in two separate scenarios:

- with one clean base context retained before the ten diverged clients attach;
- after a fresh daemon start with no clean base context.

The fresh-daemon result is the stricter control. Its median aggregate attach
was **48.82 s**, compared with **77.69 s** for retained sessions in one shared
gopls daemon and **106.83 s** for ten independent gopls processes. Its warm
definition-and-references p50 was **160.69 ms**, compared with **235.33 ms**
and **377.59 ms**. Steady process-tree physical footprint was **486 MiB**,
compared with **13,539 MiB** and **23,830 MiB**.

![Diverged worktrees after a cold restart](scale-figures/darwin-diverged-worktrees-cold-restart.svg)

This does not prove that diverged attach already uses a complete base-graph
delta. It does not: every diverged context ran its own metadata job, and the
clean checkout inventory seed was inapplicable. The semantic artifact store
still shared unchanged package work. The cold ten-context process reported
951 type checks in every repetition, only 123 more than the 828 type checks in
the qualified clean ten-context result, rather than multiplying that clean
counter by ten.

The owner-specified condition for implementing another attach optimization was
a loss to gopls in this workload. That condition was not observed, so this
change records the result without adding a new base-graph delta path.

## Workload

The harness created ten disposable linked worktrees from the same frozen
revision. Before connecting any measured client, it made these changes in every
worktree:

- appended a unique package-level constant to four existing Go files in four
  packages;
- added one unique Go file in a fifth package;
- verified the exact four-modified-plus-one-untracked Git status; and
- waited longer than two seconds so the young-file rule was not part of this
  comparison.

Queries target frozen definitions and references that are unaffected by the
markers. Every returned answer is checked against the independent oracle.
Each product observation keeps ten clients active, performs eight warm
definition-and-references batches per client, and samples the complete owned
process tree.

The two scenarios differ only in daemon state:

| Scenario | State before the timed cohort |
| --- | --- |
| Live clean base | A clean linked worktree connects, returns both correct answers, and disconnects before the timer. goplsd retains its indexed context; each direct control follows its normal lifecycle. Ten diverged worktrees then attach under the timer. |
| Cold restart | A fresh product process starts with no retained context. The same ten diverged worktrees attach under the timer. |

Each scenario contains five fresh observations per mode. The starting mode
rotates by repetition. The direct controls use the same backend binary as the
broker. The gopls disk cache is empty for every observation; Go build and
module caches are prepared; the operating-system filesystem cache and unrelated
host load are uncontrolled.

In the live-base scenario, every mode performs the clean seed request outside
the attach wall and CPU interval. An independent gopls seed process exits when
its client disconnects; the retained-daemon and goplsd modes keep only the state
their production architecture normally preserves. The result therefore tests
the practical reconnect state of each mode, not an artificial common cache
abstraction.

## Live clean base

Each value is the median across five runs. Parentheses contain the full observed
range. Lower is better.

| Mode | Attach wall | Attach CPU | Warm p50 | Warm p95 | Warm CPU | Steady footprint |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **goplsd indexed batch** | **49.73 s** (43.08–64.70) | **82.63 s** (77.77–88.65) | **189.42 ms** (149.71–265.14) | **296.44 ms** (228.77–538.32) | **7.83 s** (5.75–9.34) | **492 MiB** (487–509) |
| Shared gopls, retained sessions | 82.37 s (68.55–87.79) | 230.57 s (184.47–247.35) | 254.09 ms (193.48–329.31) | 724.86 ms (562.15–1,410.25) | 10.48 s (7.87–11.72) | 12,094 MiB (11,453–14,304) |
| Independent gopls processes | 73.96 s (65.78–97.36) | 191.94 s (170.06–210.95) | 397.32 ms (338.13–654.45) | 833.10 ms (584.42–1,030.99) | 17.93 s (15.97–22.64) | 23,180 MiB (22,733–23,741) |

Relative to shared gopls, goplsd attached **1.66x faster**, used **64.2% less
attach CPU**, reduced warm p50 by **25.5%**, and used **95.9% less steady
physical footprint**. Relative to independent gopls, the corresponding values
were **1.49x**, **57.0%**, **52.3%**, and **97.9%**.

![Diverged worktrees with a live clean base](scale-figures/darwin-diverged-worktrees-live-base.svg)

The retained clean context did not seed any diverged checkout inventory or
metadata graph. Each repetition reported 11 metadata jobs, zero inventory
seeds, and 955 type checks: one job for the clean base and one for each of the
ten diverged worktrees.

## Cold restart

| Mode | Attach wall | Attach CPU | Warm p50 | Warm p95 | Warm CPU | Steady footprint |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **goplsd indexed batch** | **48.82 s** (34.85–76.29) | **82.02 s** (78.49–86.52) | **160.69 ms** (155.33–282.79) | **235.32 ms** (215.25–465.95) | **6.09 s** (5.72–8.62) | **486 MiB** (477–510) |
| Shared gopls, retained sessions | 77.69 s (67.91–121.08) | 214.59 s (199.91–275.10) | 235.33 ms (217.31–431.65) | 738.03 ms (327.85–888.45) | 9.49 s (6.80–13.56) | 13,539 MiB (10,930–14,187) |
| Independent gopls processes | 106.83 s (63.35–125.93) | 244.72 s (180.06–267.70) | 377.59 ms (237.66–1,115.04) | 853.98 ms (498.96–1,786.49) | 19.03 s (14.11–20.52) | 23,830 MiB (23,483–24,513) |

Relative to shared gopls, goplsd attached **1.59x faster**, used **61.8% less
attach CPU**, reduced warm p50 by **31.7%**, and used **96.4% less steady
physical footprint**. Relative to independent gopls, the corresponding values
were **2.19x**, **66.5%**, **57.4%**, and **98.0%**.

Every cold goplsd repetition reported ten metadata jobs, zero inventory seeds,
951 type checks, one build-profile evidence miss, and nine hits. The result
therefore combines repeated workspace discovery with content-addressed reuse of
unchanged semantic package artifacts. It must not be described as a completed
metadata-graph delta implementation.

## Comparison with clean identical worktrees

The earlier identical-worktree qualification measured 11.57 s aggregate attach,
144.03 ms warm p50, and 452 MiB steady footprint. Divergence increased goplsd
attach by more than four times because the exact checkout inventory and metadata
graph could no longer be borrowed. Direct gopls also slowed, but less
structurally. As a result, the clean **5.18x** attach advantage over shared gopls
became **1.66x** with a live base and **1.59x** after restart.

This is the principal remaining attach opportunity. A future graph-delta path
could remove repeated `go list` and metadata decoding for the common base, but
the measured product already wins the requested comparison, and the next
ordered work is semantic coverage for methods and fields.

## Correctness, resource guards, and limitations

All 30 product observations completed and returned 3,000 verified semantic
pairs across the two scenarios. No wrong answer, admission failure, descriptor
guard failure, or product memory stop occurred. The configured per-process
descriptor limit was 512. The observed goplsd maxima were 215 descriptors with
a live base and 211 after restart. The lowest sampled system-wide free
descriptor counts were 232,516 and 232,854.

The 512 limit is qualification headroom, not measured consumption and not an
optimization applied only to goplsd. An earlier 224-limit attempt failed an MCP
initialize request with JSON-RPC `-32803`; its private cause was `openat go.mod:
too many open files`. The protocol code alone was not diagnostic: it is the
generic request-failed mapping for this broker error.

A follow-up on the exact PR head repeated one cold-restart cell and one
live-base cell at 224. Both admitted all ten clients and returned every checked
answer. The cold cell used 48.38 s aggregate attach and sampled 209 descriptors
in the broker; the live-base cell used 32.97 s and sampled 208. A read-only
`lsof` snapshot taken at 205 descriptors found 186 open directory descriptors,
predominantly the module-cache roots used by overlapping exact inventory
proofs. The five-run qualification had already sampled 208–215 descriptors.
Thus 224 leaves only 9–16 slots for the runtime, control socket, a new
configuration file, and transient proof work. Success at that boundary depends
on sampling and scheduling order; it is not a suitable ceiling for comparing
the products. The same 512 ceiling was inherited by every measured mode, while
the report retains the actual descriptor peaks. The sanitized diagnostic is
recorded in
[`darwin-diverged-worktrees-fd224-diagnostic.json`](../research/performance-evidence/darwin-diverged-worktrees-fd224-diagnostic.json).

The cold run was interrupted after 13 persisted cells while preparing the
fifth independent-gopls cell. The 13 existing observations were retained
unchanged. Disposable orphan worktrees were removed, and the same command,
inputs, binary hashes, and output file resumed only the two missing cells. The
operating-system cache remained uncontrolled before and after the interruption.

The comparison intentionally covers one agent workload: saved files, no editor,
one build profile, and definition plus references sent as one indexed batch.
The changes do not modify imports, build tags, workspace configuration, or
dependencies. Those cases require their own measurements and are not implied by
this result. Native LSP remains responsible for unsupported indexed operations
and unsaved overlays.

The measured broker source revision is `427d6f4ad8f31d01cb495be9d79b8b82816a0acf`.
Its build metadata is marked dirty because the benchmark-harness changes were
present in the worktree when the otherwise unchanged Go binary was built. The
exact broker SHA-256 is
`fca994422a5ee5dcd45af324e4c059553e42020cffdfe115d6d26d33a0d3c066`;
the backend SHA-256 is
`7017c58561fcb352ca992d3fd3a3c477be136781e1c79868e22b6cb2986434f3`.

## Evidence and reproduction

- [Live-base raw observations](../research/performance-evidence/darwin-diverged-worktrees-live-base-five.json.gz)
- [Live-base validated summary](../research/performance-evidence/darwin-diverged-worktrees-live-base-summary.json)
- [Cold-restart raw observations](../research/performance-evidence/darwin-diverged-worktrees-cold-restart-five.json.gz)
- [Cold-restart validated summary](../research/performance-evidence/darwin-diverged-worktrees-cold-restart-summary.json)
- [224-descriptor diagnostic](../research/performance-evidence/darwin-diverged-worktrees-fd224-diagnostic.json)
- Live-base uncompressed SHA-256: `ad9974c28e472ac5bff4d48ead3edaa3818229552725f70a19b911743cf7334a`
- Cold-restart uncompressed SHA-256: `cc1035716f258bc2ea3fa023c3816f4ea76f799b9d0f67b2b1bf1705f3e7c288`

Run the cold-restart scenario with a fresh output path:

```sh
python3 scripts/scale_agent_worktrees_darwin.py corpus \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --arms indexed-batch shared-gopls independent-gopls \
  --worktree-state diverged --repetitions 5 --rounds 8 \
  --fd-limit 512 --output "$cold_raw"
```

Add `--seed-clean-base` and choose another fresh output path for the live-base
scenario. Reduce either file with:

```sh
python3 scripts/scale_agent_worktrees_report.py "$raw" \
  --descriptor-limit 512 --summary "$summary" --figure "$figure"
```

The committed artifacts contain no local paths, login names, hostnames, or
private infrastructure identifiers.
