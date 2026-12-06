# Indexed vendor profiles

The saved-file index accepts vendor mode, directory exclusions, and a finite set
of gopls settings. The [runtime guide](runtime.md#indexed-saved-file-queries)
lists the supported profile options and refusal conditions.

## Correctness

- `TestIndexedMCPVendorSelection` checks automatic and explicit vendor mode,
  a saved vendor edit, and refusal of missing or inconsistent vendor metadata.
  Definition and references also refuse query positions in vendor files.
- `TestIndexedMCPSymlinkedVendor` checks canonical locations and observes a
  saved change when the selected vendor directory points outside the checkout.
  A changed alias target invalidates the old connection. Reconnecting selects
  the new physical tree.
- `TestIndexedMCPVendoredReplacementWithoutOriginal` resolves a vendored
  dependency after its original local replacement is gone, in both module
  and workspace mode.
- `TestVendorWorkspaceRejectsModuleAliasRetargetDuringPublication` verifies
  that a retargeted main-module alias cannot publish a new generation.
- `TestNativeIndexedVendorMatchesNative` compares exact definition and
  reference locations with the qualified native gopls on a single module and
  a multi-module `go.work`. Each case applies the same vendor mode, settings,
  and directory filter to both products. The comparison covers simultaneous
  live sibling worktrees and a saved edit in one of them.
- `TestIndexedMCPWorkspaceDirectoryExclusions` checks parent exclusion and
  separate selection of an independently registered nested worktree.
- `TestIndexedMCPRejectsUnknownOrInvalidSettings` checks explicit diagnostics
  for unknown source-selection settings and invalid values of supported settings.

The Go SDK validates `vendor/modules.txt` against the effective module graph.
The index binds the inspected manifest bytes and the selected vendored sources
to the input observation before publication. Vendor mode and source-affecting
settings contribute to the profile identity. Package artifacts also key their
selected source and dependency inputs. Paths used by the Go SDK can contain an
alias. Inventories and returned locations use the corresponding physical paths.

## Vendor workspace comparison

This fixed synthetic fixture has two main modules, 24 generated package pairs,
one selected vendored dependency, and two probes. The probes cover a symbol in
another main module and one in vendor. The timing cohort held one or five linked
worktrees concurrently. Each arm ran with a fresh process tree in five paired
rounds. Run order alternated between indexed MCP batch and retained shared gopls.
The native comparison and independent oracle used the same
[`v0.24.0-goplsd.4` backend build](https://github.com/go-extras/goplsd/actions/runs/47620318228/artifacts/15975278203). The indexed arm had no native gopls session.

The measured broker was `27eeb0d` with Go 1.27.4 on macOS arm64, 11 logical CPUs,
and 36 GiB of physical memory. The worktrees and prepared Go caches were on APFS.
The driver used `GOMAXPROCS=4`, a per-process limit of 224 descriptors, and a
3 GiB product-tree footprint stop. It retained the prepared Go build cache and
used a fresh gopls disk cache per cell. OS cache state and host load were
uncontrolled. No editor was running in the measured workload.

All 20 cells completed and all 600 definition/reference pairs matched the
independent oracle, including initial probes. Each worktree then performed
8 warm pairs. The indexed arm made one `goplsd_index_batch` call per pair. The
shared daemon handled one definition call and one references call per pair.
Attach includes initialization and the first two verified pairs per worktree.
Ranges show the observed minimum and maximum across five cells. Warm p50 and
p95 pool the 40 or 200 measured pairs per arm and context count.

| Worktrees | Arm | Total attach median (range), ms | Warm p50 / p95, ms | Steady physical footprint median (range), MiB | Attach / warm CPU, s | Peak sampled product FDs |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 1 | Indexed batch | 820 (725–904) | 101.59 / 176.42 | 21.77 (19.20–22.05) | 0.57 / 0.58 | 48 |
| 1 | Shared gopls | 162 (130–184) | 0.84 / 3.47 | 40.10 (38.67–137.47) | 0.29 / 0.02 | 13 |
| 5 | Indexed batch | 2,890 (2,781–3,156) | 94.71 / 137.08 | 55.33 (54.44–55.69) | 2.23 / 2.76 | 106 |
| 5 | Shared gopls | 572 (546–583) | 1.14 / 2.25 | 71.20 (70.58–166.20) | 1.15 / 0.06 | 35 |

Indexed batch used 46% less median steady physical footprint with one worktree
and 22% less with five. It took more CPU and had higher attach and warm latency
in both cohorts. In every indexed cell there were 10 proof attempts and 10
inventory scans per worktree. Initial type checks stayed at 51 for both context
counts. This fixture measures vendor workspaces. The existing large-corpus Linux
qualification covers the read-only module scope.

The raw files preserve every observation and the tool and manifest identities.
See [one worktree](../research/qualification/results/indexed-vendor-1-v4-darwin-arm64.json.gz),
[five worktrees](../research/qualification/results/indexed-vendor-5-v4-darwin-arm64.json.gz),
and the [independent oracle](../research/qualification/results/indexed-vendor-oracle-v4-darwin-arm64.json).
The earlier `.3` pilot at `5c8efd5` showed the same memory and latency tradeoff.
It also matched all 600 pairs. See the
[one-worktree pilot](../research/qualification/results/indexed-vendor-1-darwin-arm64.json.gz),
[five-worktree pilot](../research/qualification/results/indexed-vendor-5-darwin-arm64.json.gz),
and [pilot oracle](../research/qualification/results/indexed-vendor-oracle-darwin-arm64.json).


## Read-only module regression control

An exploratory control ran five alternating broker-binary pairs with ten linked
worktrees of the original `small` corpus and eight sequential batch pairs per
agent. The binaries were the workspace baseline `06d3271` and vendor candidate
`5c8efd5`. The prepared fixture, backend, and oracle were shared. Both binaries
completed 400 warm and 100 initial pairs, with 80 proof attempts and 80 inventory
scans in each warm cell. The Linux PSS counter is unavailable for this macOS
control. Both arms used the APFS benchmark volume. The raw driver carries a
fixed volume-class label. Its effective warm scheduling is recorded as
`sequential-per-agent`.

| Broker | Median total attach, ms | Pooled warm p50, ms | Pooled warm p95, ms |
| --- | ---: | ---: | ---: |
| Workspace baseline | 6,811 | 185.82 | 257.65 |
| Vendor candidate | 6,543 | 217.96 | 379.41 |

The first comparison recorded a higher warm tail in four of five pairs. The
median paired p95 ratio was 1.27, with a range of 0.85–2.46. See the
[original A/B observations](../research/qualification/results/indexed-vendor-readonly-ab-darwin-arm64.json.gz).

The follow-up used the same fixture, process cap, and work schedule. It used
master `e8fd23b`, candidate `27eeb0d`, and the qualified `.4` backend. The A/A
control ran the exact same master binary in both positions. Each row has 400
warm pairs. Each indexed cell again recorded 80 proof attempts and 80 scans.

| Control | Baseline / second-arm warm p50, ms | Baseline / second-arm warm p95, ms | Median paired p95 ratio (range) |
| --- | ---: | ---: | ---: |
| Master vs. the same master | 188.17 / 187.71 | 265.69 / 247.75 | 0.95 (0.65–1.28) |
| Master vs. vendor candidate | 253.79 / 193.03 | 451.28 / 477.28 | 0.61 (0.58–0.88) |

Every follow-up A/B pair had a lower candidate p95. Pooling all samples across
rounds yielded a candidate p95 5.8% higher. The initial result was sensitive to
round and host conditions. The one-minute load sampled before the follow-up A/B
cells ranged from 11.95 to 30.24 on 11 logical CPUs. These controls describe the
small read-only corpus and leave the large-corpus acceptance measurements scoped
to their original workload. See the
[same-binary observations](../research/qualification/results/indexed-vendor-readonly-aa-v4-darwin-arm64.json.gz)
and [master and candidate observations](../research/qualification/results/indexed-vendor-readonly-ab-v4-darwin-arm64.json.gz).

## Original profile on macOS after vendor support

Five alternating pairs compared indexed MCP batch with retained shared gopls
on ten clean linked worktrees of the original, pinned large corpus. The indexed
arm used `goplsd` from the `v0.1.1-rc.3` qualified package at `ffd3255`. Both arms
used the same `v0.24.0-goplsd.4` backend, Go 1.27.4, and independent oracle. The Go
build and module caches were shared across cells, and each cell started with
a fresh native disk cache. The Apple Silicon host had 11 logical CPUs, and its
one-minute load was 39.38 at the start and 41.83 at the end. [Qualified package
run](https://github.com/go-extras/goplsd/actions/runs/47646486367/attempts/2).

| Arm | Ten initializations and probes, median s | Pooled warm p50 / p95, ms | Steady physical footprint, median MiB | Warm product CPU, median s |
| --- | ---: | ---: | ---: | ---: |
| Indexed batch | 22.09 | 246.38 / 372.08 | 488.79 | 8.19 |
| Retained shared gopls | 90.68 | 381.76 / 862.18 | 13,147.01 | 13.02 |

All ten cells completed. Both arms matched the oracle for all 1,000 pairs,
including 400 warm pairs per arm. The indexed arm used 96.3% less steady
physical footprint, completed the initial probes 4.11 times as fast, and
spent 37.1% less warm CPU. The displayed batch percentiles pool all warm
observations. The standard summary also gives the median and range of the
individual cell percentiles.
[Sanitized raw cells](../research/qualification/results/indexed-vendor-post-clean-darwin-arm64.json.gz)
and [validated summary](../research/qualification/results/indexed-vendor-post-clean-darwin-arm64-summary.json).

![Original-profile clean worktree comparison on macOS](scale-figures/indexed-vendor-post-clean-darwin-arm64.svg)

The corpus and Go caches were on APFS. The benchmark kept its private socket
directory in the system temporary directory. A setup attempt with the socket
directory under a group-writable volume was refused before any measurement.
This series covers the clean part of the frozen workload. Diverged worktree
initialization, individual operation latency, incremental CPU, and Linux
comparisons remain separate parts of the qualification. [Frozen workload and
gates](https://github.com/go-extras/goplsd/issues/44#issuecomment-7385978615).

## Reproduction

Use Go 1.27.4 and the qualified native backend with its matching manifest.
Set the paths to owned fixture and output locations before running these commands.
The fixture records the executable digests used by its oracle. The replay
checks those digests.

```sh
export GOPLSD_QUALIFICATION_MANIFEST=research/qualification/vendor-workspace-corpus.json
python3 scripts/shared_index_oracle.py prepare vendor-workspace --prepared "$prepared" --go "$go"
python3 scripts/shared_index_oracle.py oracle vendor-workspace --prepared "$prepared" --go "$go" \
  --backend "$backend" --output "$oracle"
python3 scripts/scale_agent_worktrees_darwin.py vendor-workspace --prepared "$prepared" \
  --oracle "$oracle" --go "$go" --broker "$broker" --backend "$backend" \
  --manifest "$backend_manifest" --arms indexed-batch shared-gopls --contexts "$count" \
  --repetitions 5 --rounds 8 --fd-limit 224 --maximum-fd-drop 1500 \
  --footprint-limit-gib 3 --output "$raw"
```

Run once with `count=1` and once with `count=5`. Use a separate output per run.

For the read-only control, unset `GOPLSD_QUALIFICATION_MANIFEST` and prepare
the `small` corpus using the same SDK. Pass `--smoke` when creating the native
oracle so it records the current backend's executable digest. The replay still
checks those digests. Both indexed arms run under the same descriptor limit.

```sh
unset GOPLSD_QUALIFICATION_MANIFEST
python3 scripts/shared_index_oracle.py prepare small --prepared "$prepared" --go "$go"
python3 scripts/shared_index_oracle.py oracle small --prepared "$prepared" --go "$go" \
  --backend "$backend" --output "$oracle" --smoke
(
  ulimit -n 224
  python3 scripts/scale_indexed_binary_ab.py small --prepared "$prepared" \
    --oracle "$oracle" --go "$go" --baseline "$baseline" --candidate "$candidate" \
    --backend "$backend" --manifest "$backend_manifest" --operation batch \
    --contexts 10 --requests-per-agent 8 --repeats 5 \
    --start-fd-floor 50000 --stop-fd-floor 40000 --timeout 120 --output "$raw"
)
```

Run the control with `candidate` set to the baseline binary to measure variation
between runs of identical code. Then use the candidate binary and a new output.
