# Content-equivalent worktree inventory seeds

## Outcome

goplsd now treats a clean linked worktree as a verified view of an already
observed content base. It reuses the loaded package graph and semantic analysis,
but it still reads the target checkout once and proves that every regular
file's bytes match the source inventory. This final content proof is required
because Git object IDs do not describe working-tree transformations such as
clean/smudge filters, EOL conversion, or working-tree encoding.

The original five-run candidate initialized all ten worktrees **5.18x faster**
than both direct gopls controls, used **96.6% less steady physical footprint**
than the retained shared daemon, and reduced warm p50 by **41.4%**. That
candidate borrowed digests after metadata verification and is retained below
as historical evidence, not as the performance qualification of the hardened
implementation.

A one-observation screen of the review-hardened implementation measured
**17.820 s** aggregate attach and **160.2 ms** warm p50. Against the historical
control medians from the same frozen fixture, that screen was **3.36x** faster
to attach than the retained shared daemon. It is a regression screen, not a
replacement five-run qualification; full ranges and relative claims must be
resampled on the final revision.

This is a result for the saved-file agent task exercised by the indexed MCP
definition-and-references tools. It does not claim that goplsd implements or
outperforms every native LSP operation.

## What changed

The first indexed context still scans its complete checkout, qualifies its
external inputs, loads package metadata, and builds the semantic graph. For a
later linked worktree with the same build profile, goplsd now:

1. reads both ordinary Git index files with a narrow built-in Go reader;
2. compares path, mode, and object ID, so sharing follows content rather than
   commit identity;
3. checks that the source inventory still matches its index stat data;
4. enumerates the complete target tree with the APFS bulk verifier;
5. checks target-local size, modification time, mode, membership, and Git index
   stat data; and
6. hashes the target regular files and requires every digest to match before
   retaining the source digest with target-local identities.

No system Git process is started by this path. The other nine contexts can use
verified inventory seeds and the existing content-equivalent graph reuse, but
each target checkout still performs its own exact membership, metadata, and
content proof.

The optimization fails closed. Files younger than two seconds in either the
source or target, content mismatches, dirty or untracked files, aliases, merge
stages, split or sparse indexes, symlinks, submodules, SHA-256 repositories,
non-v2 indexes, filtered scopes, and unsupported filesystems use the existing
full scan. Every latest request still verifies its own worktree. The accepted
size-plus-modification-time freshness contract is unchanged for subsequent
request validation; attach seeding uses the stronger exact-content proof.

## Historical five-run direct comparison

The data in this section were recorded before exact target-content validation
was added during review. They establish the value of graph and analysis reuse
and remain useful direct-control evidence, but the attach measurements do not
qualify the hardened implementation.

The comparison used ten simultaneously active linked worktrees from one frozen
large repository revision, ten agent clients, no editor, and eight concurrent
saved-file definition-and-references pairs per context. Dependencies were
prepared before measurement. Each observation used an empty gopls disk cache;
the Go build and module caches were prepared; the operating-system cache was
uncontrolled. Run order rotated across the three modes.

The direct controls used the same private backend binary directly and through
goplsd. Each mode returned 500 query pairs matching the independent oracle.
The table reports the median and the complete five-observation range.

| Metric | goplsd indexed batch | Shared gopls, retained sessions | Independent gopls processes |
| --- | ---: | ---: | ---: |
| Aggregate attach | **11.565 s** (11.144–13.934) | 59.908 s (57.711–68.515) | 59.950 s (56.691–80.999) |
| Attach process-tree CPU | **15.972 s** (15.722–17.301) | 171.677 s (167.294–210.847) | 165.835 s (159.503–211.150) |
| Warm p50 | **144.03 ms** (142.68–212.69) | 245.80 ms (139.45–398.44) | 245.81 ms (205.10–320.26) |
| Warm p95 | **220.69 ms** (215.56–304.52) | 643.32 ms (280.55–932.82) | 543.14 ms (428.95–836.60) |
| Warm process-tree CPU | **5.702 s** (5.567–8.849) | 10.280 s (5.609–13.307) | 15.543 s (13.251–19.882) |
| Steady physical footprint | **452 MiB** (409–455) | 13,354 MiB (12,759–14,168) | 23,925 MiB (23,553–24,515) |
| Sampled peak footprint | **499 MiB** (441–516) | 13,354 MiB (12,759–14,168) | 23,925 MiB (23,569–24,571) |

Relative to the retained shared daemon, goplsd achieved:

- **5.18x** faster aggregate attach;
- **90.7%** less attach CPU;
- **41.4%** lower warm p50 and **65.7%** lower warm p95;
- **44.5%** less warm CPU; and
- **96.6%** less steady physical footprint.

Relative to ten independent gopls processes, it achieved 5.18x faster attach,
41.4% lower warm p50, 59.4% lower warm p95, 63.3% less warm CPU, and 98.1% less
steady physical footprint.

The host was also running unrelated work. That interference is visible in the
retained ranges: the slowest independent attach was 81.0 seconds, and one
goplsd warm p50 reached 212.7 ms. These observations remain in the raw data.
The medians are therefore more representative than any single best run.

## Resource and correctness guards

All 15 product observations completed. The lowest system-wide free descriptor
sample was 232,827. The largest goplsd process held 193 descriptors under the
configured per-process limit of 224. No observation reached the descriptor or
32 GiB product-footprint stop condition.

Automated regressions cover the narrow Git index parser, invalid and corrupt
indexes, exact seeded-vs-full inventory equality, the two-second young-file
rule, manager selection of a clean sibling, and fallback for an equal-size file
whose modification time changed. The complete affected-package suite, full
repository unit suite, focused race suite, formatter, lint, module, and
repository-policy gates passed on the implementation revision.

## Scope and next bottleneck

The hardened implementation deliberately restores target checkout hashing to
bind the borrowed semantic state to exact working-tree bytes. The one-run screen
shows that graph and analysis reuse still provides a large attach advantage,
but target hashing is again material and the final five-run comparison remains
to be resampled. Warm requests still enumerate and validate their own selected
source trees by design; later work must not replace that proof with event trust
or stale snapshots.

## Evidence

- [Raw five-run observations](../research/performance-evidence/equivalent-worktree-seed-five.json.gz)
- [Validated summary](../research/performance-evidence/equivalent-worktree-seed-summary.json)
- Raw uncompressed artifact SHA-256: `8b5ccb8abf1e7dc2bf61a6ac29ebaa83b88af7d36a16af493ebfa841bb9d3653`
- Implementation source: `61bb75a75b8972339f765c40bc6b9378036c37ab`
- Candidate broker SHA-256: `bdb1e23f6252bdebc9566a1d5b0722271d716af2dba60541d398f511517ebe06`
- Backend SHA-256: `7017c58561fcb352ca992d3fd3a3c477be136781e1c79868e22b6cb2986434f3`

Reproduce the comparison with the prepared fixture, frozen oracle, and matched
toolchain:

```sh
python3 scripts/scale_agent_worktrees_darwin.py corpus \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --arms indexed-batch shared-gopls independent-gopls \
  --repetitions 5 --rounds 8 --output "$raw"
python3 scripts/scale_agent_worktrees_report.py "$raw" \
  --summary "$summary" --figure "$figure"
```

The committed raw artifact contains no local paths, login names, hostnames, or
private infrastructure identifiers.
