# Saved-file diagnostics feasibility

## Experiment design

The production baseline is `906435a`, using the qualified private gopls
backend and Go 1.27.4. Use the fixed `golang/tools` revision in the
[open-corpus manifest](../research/qualification/open-corpus.json). The
[previous hybrid comparison](unified-mcp-measurements.md) establishes the
cost of borrowing one native keeper for navigation and symbol search. This
experiment measures native diagnostic calls after saves across three linked
worktrees. Each agent uses one `mcp --hybrid` connection and there is no editor.

Run two pairs in opposite order on macOS ARM64. Both arms attach to the same
clean fixture, apply the same saved edits, and check indexed navigation after
each return to valid code. The diagnostics arm also calls native
`go_diagnostics` after each save. The workload covers parser errors, type
errors, a missing import, and recovery to a clean file. Give each worktree
distinct error identifiers and verify that no result contains identifiers
from another tree. Both arms prewarm the Go build and module caches and
give each broker a fresh native disk cache. Keep up to three worktrees and
512 descriptors per process for the experiment.

Measure checkout-level correctness, save-to-answer time, native context and
session counts, and product-tree CPU and physical footprint. Separate the
first call that activates native gopls from subsequent calls. Retain the
backend's own CPU and footprint alongside tree totals. Give both arms the
same 15-second initial phase, six seconds per save, and five seconds of idle
sampling. Record any phase that takes longer than its scheduled duration.
Keep raw samples and failures.

`go_diagnostics` requests diagnostics for all workspace packages before
augmenting the results for the selected files. The selected-file alternative
is `go_file_diagnostics`, enabled through the profile's `mcpTools` settings.
Measure the file-scoped route separately with the same save schedule before
attributing workspace diagnostics costs to file-local type checking.
[Workspace tool](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/workspace_diagnostics.go),
[file tool](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/mcp/file_diagnostics.go)

A single hybrid connection with `mcpTools` enabled entered the native
navigation path. The indexed profile validator treats `mcpTools` as an
unsupported setting. The navigation oracle stopped that trial before edit
timing. The file-scoped comparison uses a default hybrid connection for
navigation and a separate native connection whose profile enables the file
tool. CPU and footprint include both connections and native descendants.
[Indexed profile validator](../internal/service/indexed.go),
[refused trial](../research/qualification/results/indexed-diagnostics-hybrid-file-refusal-darwin-arm64.json)

The initial resource comparison determines whether to prototype. Proceed
only if file-scoped native diagnostics account for at least 20% of combined
CPU or short-idle physical footprint in both pairs, and the saved-file cases
identify a useful parser/type-check subset. Allow four timed cells for each
native tool and four for a subsequent isolated candidate comparison. Report
a failed or inconclusive prerequisite explicitly.

A positive recommendation requires matching the qualified backend for the
declared subset, including file positions, error-to-clean transitions, and
worktree isolation. It also requires at least 20% less product-tree CPU or
short-idle footprint in both paired comparisons, with at most 10% growth in
the other resource and no higher median save-to-answer latency. An
experiment may refuse cases outside the subset only when the normal native
path remains available. The comparison covers saved files and requires
continued access to native analyzers, quick fixes, rename proposals, and
diagnostics for unsaved editor buffers. The deliverable is a feasibility
recommendation with supporting measurements.

## Workspace diagnostics observations

The two `go_diagnostics` pairs ran on macOS ARM64 with 11 logical CPUs, 36 GiB
of RAM, and a 512-FD process limit. The service binary used the tracked sources
at `906435a`. Untracked study files made its VCS build stamp dirty. The private
backend was `v0.24.0-goplsd.4`. All four cells verified 18 edits and nine
indexed navigation answers after recovery. The diagnostics arm also verified
each of the 18 diagnostic responses, including the missing import, clean
recovery, and distinct markers in each linked worktree.
[Workspace raw observations](../research/qualification/results/indexed-diagnostics-workspace-darwin-arm64.json)

| Pair | Workload | Whole-tree CPU through edits, s | Backend self CPU, s | Median short-idle footprint, MiB | Backend portion, MiB | Native sessions |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 1 | Navigation | 95.58 | 0 | 171.7 | 0 | 0 |
| 1 | Navigation and diagnostics | 119.77 | 73.50 | 1,349.6 | 1,152.3 | 3 |
| 2 | Navigation and diagnostics | 114.23 | 71.71 | 1,555.5 | 1,363.2 | 3 |
| 2 | Navigation | 21.33 | 0 | 161.8 | 0 | 0 |

CPU starts after indexed attachment and includes native activation. The idle
footprint is the median of five one-second samples. In the diagnostics cells,
18 save-to-answer times per cell had medians of 978 ms and 1,618 ms and ranged
from 603 to 3,093 ms across the two cells. The first call per agent ranged
from 3.81 to 8.66 s. Each cell ended with its three indexed sessions. The
diagnostics cells retained three native sessions with zero persistent native
client leases.

Another local benchmark overlapped this series. The first navigation-only
cell overran one scheduled save phase by 23.6 s, and its CPU differed from
the second navigation-only cell by 74.3 CPU-s. The direct native footprint
and CPU attribution show substantial native residency and work in this
scenario. Treat comparative latency and the total CPU difference as
observations under host contention.
