# Indexed navigation across Go workspace modules

Issue #114 adds workspace-wide saved-file definitions and references to the
indexed MCP connection. The workspace resolver selects the `go.work`, main
modules, local replacements, and allowed source roots. The index loads that
selection with the configured target and reports its main-module count in
`scope.mainModules`.

## Correctness evidence

| Check | Evidence |
| --- | --- |
| Workspace selection and isolation | `TestIndexedMCPWorkspaceNavigation` exercises discovered and explicit `go.work`, exact intermodule lookups, reuse across linked checkouts, a divergent function signature, module addition and removal, and an explicit refusal for sibling-worktree membership. |
| External source paths and saves | `TestIndexedMCPWorkspaceExternalMainModule` exercises a selected main module outside the checkout with spaces in its path. Queries return the correct absolute locations before and after a save made outside the client. |
| Directory boundaries | `TestIndexedMCPWorkspaceDirectoryExclusions` exercises filters, reinclusion, physical nested-checkout exclusions, and a load error when a permitted package imports an excluded package. |
| Read-only loading | `TestIndexedMCPWorkspaceChecksumGuard` checks the same `workspace_checksum_missing` classification as native workspace validation. It verifies the absent checksum stays absent and compares the bytes after a later successful load. |
| Native navigation | `TestNativeIndexedGoWorkMatchesNative` compares exact definition and reference spans with qualified gopls for cross-module calls and a local replacement, after an unannounced save, after a `replace` change, and after enabling a build-tagged use. |

The local macOS arm64 race runs used Go 1.27.4 and the qualified
`v0.24.0-goplsd.3` backend. The preexisting five-target native comparison also
passed on the rebased code. Worktree freshness, edit permissions, and ordinary
single-module profile restrictions continue through their existing paths.

## Workspace comparison

The [separate fixture](../research/qualification/go-work-corpus.json) is a
synthetic repository with a two-module baseline and a third module available
to the membership variant. The baseline has 24 additional pairs of packages
with cross-module imports. The extra module adds a reference to the same
symbol. The independent oracle includes that reference only in the membership
variant. In a mixed cell, the last of the linked worktrees uses the membership
variant. For one worktree, the membership variant is the only selection.

The indexed binary was built from `3cbd7e620d6c5a28b3c2601c91c0c26e9e19243f`
and the generated fixture was pinned to `4408ba76ca4e7ae4b4a7c552058578cb4760fb5a`.
The replay uses three rounds at 1, 5, and 10 simultaneously active worktrees
for each variant. Within each variant, indexed batch and retained shared gopls
alternate starting order. Each client verifies two initial probes and runs
eight warm definition/reference pairs. Both arms use the same Go SDK, backend,
worktree paths, and answers. The process-tree PSS includes active launchers and
excludes the harness. Each cell has its own copies of the prepared Go build
and module caches and a fresh gopls disk cache. Cache preparation and oracle
creation take place before timing. The measured Linux amd64 run was offline
with 12 CPUs, 44 GiB of memory, no swap, and a 4,096-descriptor process limit.
The worktrees were on overlayfs. The Linux snapshot journal was unavailable,
and every indexed warm batch performed one inventory scan for its worktree.

All 36 measured cells completed. The two arms matched the independent oracle
for all 1,536 warm definition/reference pairs. Only the last worktree's answer
changed between variants, as specified by the fixture.

The table shows indexed batch / retained shared gopls. Attach time is the
median cell total for initialization and two verified pairs per worktree. PSS
is the median of three steady cell medians. Warm latency is the pooled
median for a verified definition/reference pair.

| Workspace graph | Active worktrees | Attach total, s | Steady PSS, MiB | Warm pair p50, ms |
| --- | ---: | ---: | ---: | ---: |
| Identical | 1 | 0.237 / 0.063 | 23.3 / 53.6 | 36.93 / 0.48 |
| Identical | 5 | 1.181 / 0.298 | 43.9 / 83.1 | 34.50 / 0.76 |
| Identical | 10 | 2.353 / 0.585 | 70.8 / 119.8 | 35.04 / 1.08 |
| Extra member in the last worktree | 1 | 0.199 / 0.065 | 23.3 / 53.8 | 37.21 / 0.50 |
| Extra member in the last worktree | 5 | 1.133 / 0.296 | 44.7 / 83.2 | 34.98 / 0.82 |
| Extra member in the last worktree | 10 | 2.313 / 0.592 | 70.0 / 119.9 | 35.04 / 1.04 |

At ten worktrees, indexed PSS was 41% lower with identical graphs and 42%
lower with the extra member. The three indexed cell medians ranged from
69.1 to 71.0 MiB for identical graphs and from 67.6 to 72.0 MiB for mixed
membership. Shared gopls ranged from 119.2 to 119.8 MiB and from 119.1 to
214.7 MiB, respectively. Shared gopls attached and answered faster in every
cohort on this small fixture.

| Active worktrees | Indexed metadata jobs | Type checks, identical / extra member | Artifact hits in either variant |
| ---: | ---: | ---: | ---: |
| 1 | 1 | 50 / 51 | 0 |
| 5 | 5 | 50 / 51 | 200 |
| 10 | 10 | 50 / 51 | 450 |

The indexed process kept one profile group throughout. Its artifact store
held 50 entries for identical worktrees and 51 when the extra member was
present. The additional module therefore added one artifact while the common
packages reused their analysis. Metadata was loaded separately for each
worktree in every cell. That remaining work is part of the measured attach
time.

The raw observations include executable and fixture digests, PSS by process
role, timing ranges, and per-context proof counters. [Identical worktrees](../research/qualification/results/indexed-go-work-identical-linux-amd64.json),
[mixed membership](../research/qualification/results/indexed-go-work-membership-linux-amd64.json),
[independent oracle](../research/qualification/results/indexed-go-work-oracle-linux-amd64.json).

## Reproduction

Use Go 1.27.4 and the qualified `v0.24.0-goplsd.3` backend with its manifest.
Set the paths below to the two binaries and owned fixture/output paths. Use
an output path that does not exist for each run.

```sh
export GOPLSD_QUALIFICATION_MANIFEST=research/qualification/go-work-corpus.json
python3 scripts/shared_index_oracle.py prepare go-work --prepared "$prepared" --go "$go"
python3 scripts/shared_index_oracle.py oracle go-work --prepared "$prepared" --go "$go" \
  --backend "$backend" --output "$oracle"
python3 scripts/scale_indexed_mcp.py go-work --prepared "$prepared" --oracle "$oracle" \
  --go "$go" --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --scenarios saved --arms indexed-batch shared-gopls --contexts 1 5 10 \
  --variant "$variant" --repeats 3 --rounds 8 --extended --pss-by-role \
  --memory-settle-seconds 1 --timeout 120 --output "$raw"
```

Run the replay once with `variant=identical` and once with
`variant=membership`. The workspace driver lets the registered broker discover
each worktree's own `go.work`. Native LSP sessions receive the corresponding
workspace file in their environment. The default benchmark manifest retains
the original single-module qualification.
