# Darwin request-inventory optimization

## Outcome

The exact per-request worktree inventory is no longer the warm p50 disadvantage
for the qualified ten-agent workload. A Darwin APFS bulk verifier reduced the
median indexed-batch request from **222.86 ms to 192.12 ms** across five paired
product runs. All five pairs improved, by 10.2% to 17.4%.

![Request inventory comparison](scale-figures/darwin-request-inventory.svg)

The candidate is 13.8% faster than the preceding production baseline at warm
p50, 15.0% faster at p95, and uses 9.3% less warm process-tree CPU. It preserves
one complete source inventory per worktree and user task. It does not trust
filesystem events as freshness evidence and does not weaken the owner-approved
modification-time and size contract.

## Five paired before-and-after runs

Each run used ten linked worktrees, ten agent clients, no editor, and eight
concurrent definition-plus-references batches per worktree. Every result was
checked against the frozen independent oracle.

| Metric | PR #87 baseline | Candidate | Change |
| --- | ---: | ---: | ---: |
| Warm p50 | 222.86 ms (219.95–229.94) | **192.12 ms (184.16–200.68)** | **−13.8%** |
| Warm p95 | 340.63 ms (333.87–355.32) | **289.51 ms (282.36–299.51)** | **−15.0%** |
| Warm wall time | 1.906 s (1.899–1.918) | **1.680 s (1.677–1.716)** | **−11.9%** |
| Warm process-tree CPU | 7.634 s (7.623–7.682) | **6.922 s (6.912–7.092)** | **−9.3%** |
| Aggregate attach | 11.84 s (11.81–11.89) | 11.83 s (11.76–20.31) | −0.1% |
| Attach process-tree CPU | 18.99 s (18.93–19.07) | 18.76 s (18.65–19.03) | −1.2% |
| Steady physical footprint | 426 MiB (420–444) | 429 MiB (377–441) | +0.6% |
| Sampled peak | 434 MiB (426–444) | 448 MiB (429–487) | +3.1% |

The memory ranges overlap, and the change adds only compact integer lookup
tables. The observed memory medians are reported as a cost, not claimed as a
causal regression or improvement.

| Pair | Run order | Baseline p50 | Candidate p50 | Change |
| ---: | --- | ---: | ---: | ---: |
| 1 | candidate, baseline | 220.06 ms | 191.18 ms | −13.1% |
| 2 | baseline, candidate | 219.95 ms | 192.12 ms | −12.7% |
| 3 | candidate, baseline | 222.86 ms | 184.16 ms | −17.4% |
| 4 | baseline, candidate | 223.35 ms | 200.68 ms | −10.2% |
| 5 | candidate, baseline | 229.94 ms | 197.22 ms | −14.2% |

The candidate and baseline each produced 500 verified query pairs. Every run
completed its descriptor guard. The lowest sampled system-wide free-descriptor
count was 233,164, and the largest product process held 199 descriptors under
the configured limit of 224.

## Comparison with direct gopls controls

The direct controls below are the five-run qualified values from the
[ten-agent report](agent-worktree-results.md). The new measurements used the
same fixture, backend, Go executable, oracle, and harness digests, but they were
not collected in a new common rotation with those controls. This comparison is
therefore cross-series; the before-and-after result above is the paired claim.

| Mode | Attach wall | Warm p50 | Warm p95 | Warm CPU | Steady footprint |
| --- | ---: | ---: | ---: | ---: | ---: |
| Independent gopls processes | 54.94 s | 222.11 ms | 389.76 ms | 13.63 s | 24,043 MiB |
| Retained sessions in one shared gopls daemon | 54.58 s | 209.75 ms | 495.91 ms | 8.46 s | 13,541 MiB |
| **goplsd indexed batch with bulk inventory** | **11.83 s** | **192.12 ms** | **289.51 ms** | **6.92 s** | **429 MiB** |

On these medians, goplsd is 8.4% faster than shared gopls and 13.5% faster than
independent gopls at warm p50. It also retains the prior resource result: 96.8%
less steady footprint than shared gopls and 98.2% less than independent
processes. This is the saved-file agent workload; it is not a claim that the
indexed slice replaces native LSP editor features.

## What changed

The previous verifier opened each directory and then performed scalar metadata
checks for its children. The Darwin candidate keeps the same immutable manifest
but adds child-name offsets and sorted integer child indexes. For an eligible
APFS directory it requests exact direct membership and metadata with
`getattrlistbulk`, resolves returned names with a binary search, and verifies:

- exact membership, excluding only the deliberately omitted `.git` entry;
- type, mode, modification time, and size for stable regular files;
- device and inode for child directories before recursively opening them;
- descriptor identity and directory state before and after each recursive pass;
- the existing root binding, explicit-file, filter, cancellation, and final
  revision checks surrounding the inventory.

Files younger than two seconds make the bulk proof decline. The portable path
then rereads those files. Symlinks, unsupported filesystems, unreturned
attributes, filtered layouts, ambiguous records, and any mismatch also fall
back to the existing verifier. Linux and Windows keep the portable path.

## Rejected alternatives

| Experiment | Isolated result | Decision |
| --- | --- | --- |
| One serial raw Darwin verifier using `openat`, `fstat`, and direct ABI parsing | Allocations fell 28,285→2,501 and allocated bytes 2.46→0.23 MB, but scan time rose about 24.7→32.5 ms | Rejected: fewer Go objects did not compensate for lost directory parallelism |
| A global fixed worker scheduler for ten simultaneous scans | Cohort time increased from about 237–260 ms to 281–298 ms | Rejected: it duplicated scheduling already performed by the Go runtime |
| Bulk verification only for directories with at least five children | Full-product p50 improved about 5% | Expanded to every nonempty eligible directory; the complete candidate produced the paired 13.8% result |

These results narrow the next investigation. Rewriting the hot loop in C or
assembly is not justified while filesystem scheduling and eliminated work have
larger measured effects. The warm built-in Git reader already launches zero
system Git subprocesses on the supported path; future Git work should target
remaining metadata checks or unsupported layouts with separate profiles.

The follow-up [proven revision reuse](revision-digest-reuse.md) removes another
complete-manifest pass after the exact inventory has succeeded. In five longer
paired runs it reduced warm process-tree CPU by 2.0%, wall time by 2.1%, p50 by
1.3%, and p95 by 5.0% without changing the freshness contract.

The subsequent [single-descriptor Darwin walk](darwin-bulk-fd.md) removes the
duplicate nested-directory open exposed by an integrated CPU profile. Across
five 32-round pairs it reduced warm p50 by 28.0%, p95 by 30.0%, process-tree CPU
by 29.1%, and wall time by 31.1%. It retains exact membership and the complete
request-local freshness fence.

## Evidence and reproduction

- [Raw paired runs](../research/performance-evidence/darwin-request-inventory-five.json.gz)
- [Validated summary](../research/performance-evidence/darwin-request-inventory-summary.json)
- Candidate broker SHA-256: `5e6926f03b19f15d1fe366876926b77b4e640fa028a5947e6dcb64dceef3f98e`
- Baseline broker SHA-256: `a29f8d59e9acf47c4ec07f66c8628c4153d577ca9ab5e2babc4b47b0ec152c35`
- Baseline source: `89bf201a610e82876d4bcf71f4578b15b8bdf2a8`

The recorded candidate SHA-256 is the final lint-clean source used in all five
candidate runs. Reproduce one arm with the prepared fixture and a fresh output
path:

```sh
python3 scripts/scale_agent_worktrees_darwin.py ptah \
  --prepared "$fixture" --oracle "$oracle" --output "$raw" \
  --go "$go" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --arms indexed-batch \
  --repetitions 1 --rounds 8 --fd-limit 224 \
  --start-fd-floor 50000 --stop-fd-floor 40000 \
  --maximum-fd-drop 10000 --runtime-parent "$runtime_parent"
```

The raw artifact contains no local paths, login names, hostnames, or private
infrastructure identifiers.
