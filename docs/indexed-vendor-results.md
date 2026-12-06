# Indexed vendor profiles

The saved-file index accepts vendor mode, directory exclusions, and a finite set
of gopls settings. The [runtime guide](runtime.md#indexed-saved-file-queries)
lists the supported profile options and refusal conditions.

## Correctness

- `TestIndexedMCPVendorSelection` checks automatic and explicit vendor mode,
  a saved vendor edit, and refusal of missing or inconsistent vendor metadata.
  The failing cases leave the checkout as written by the test.
- `TestIndexedMCPSymlinkedVendor` checks canonical locations and observes a
  saved change when the selected vendor directory points outside the checkout.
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
Both arms used the same `v0.24.0-goplsd.3` backend build for the native comparison
and the independent oracle. The indexed arm had no native gopls session.

The measured broker was `5c8efd5` with Go 1.27.4 on macOS arm64, 11 logical CPUs,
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
| 1 | Indexed batch | 691 (656–903) | 98.98 / 144.51 | 19.80 (17.89–21.00) | 0.53 / 0.60 | 48 |
| 1 | Shared gopls | 148 (130–200) | 0.81 / 1.42 | 39.67 (38.41–134.02) | 0.31 / 0.02 | 13 |
| 5 | Indexed batch | 2,952 (2,787–4,291) | 103.12 / 146.04 | 54.61 (53.68–56.29) | 2.32 / 2.86 | 126 |
| 5 | Shared gopls | 646 (585–1,102) | 1.73 / 4.24 | 70.80 (69.88–168.85) | 1.26 / 0.09 | 37 |

Indexed batch used 50% less median steady physical footprint with one worktree
and 23% less with five. It took more CPU and had higher attach and warm latency
in both cohorts. In every indexed cell there were 10 proof attempts and 10
inventory scans per worktree. Initial type checks stayed at 51 for both context
counts. This fixture measures the vendor workspace scope. It does not extend
the existing large-corpus Linux qualification to vendor mode.

The raw files preserve every observation and the tool and manifest identities.
See [one worktree](../research/qualification/results/indexed-vendor-1-darwin-arm64.json),
[five worktrees](../research/qualification/results/indexed-vendor-5-darwin-arm64.json),
and the [independent oracle](../research/qualification/results/indexed-vendor-oracle-darwin-arm64.json).


## Read-only module regression control

An exploratory control ran five alternating broker-binary pairs with ten linked
worktrees of the original `small` corpus and eight sequential batch pairs per
agent. The binaries were the workspace baseline `06d3271` and vendor candidate
`5c8efd5`. The prepared fixture, backend, and oracle were shared. Both binaries
completed 400 warm and 100 initial pairs, with 80 proof attempts and 80 inventory
scans in each warm cell. The Linux PSS counter is unavailable for this macOS
control. The raw driver's volume-class label is fixed; both arms used the APFS
benchmark volume. The driver's effective warm scheduling is recorded as
`sequential-per-agent`.

| Broker | Median total attach, ms | Pooled warm p50, ms | Pooled warm p95, ms |
| --- | ---: | ---: | ---: |
| Workspace baseline | 6,811 | 185.82 | 257.65 |
| Vendor candidate | 6,543 | 217.96 | 379.41 |

The first comparison recorded a higher warm tail in four of five pairs. The
median paired p95 ratio was 1.27, with a range of 0.85–2.46. This result is an
open regression check on the small control. Retain the
[raw A/B file](../research/qualification/results/indexed-vendor-readonly-ab-darwin-arm64.json).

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
