# Go resolution during MCP and LSP attachment

MCP and LSP use the same project, canonical root, and profile gate. The broker selects the target before acquiring the gate and selects it again under the gate. It runs the full Go resolution once, using the target selected under the gate. Context replacement and admission still use the existing generation checks.

A queued request observes the current `go.mod` when it acquires the gate. If selection moves to a different project, root, or profile, the request returns a stale generation. An explicit context ID whose registration revision is already stale fails before waiting. A root lookup can refresh the stored record while preserving its ID, so the first revision check matters independently of the second selection.

## Product measurements

Five fresh paired processes per broker build used the same pinned Go 1.27.4 and backend on macOS arm64 APFS. The baseline runtime source was `fd9b044` and the candidate was `2486c67`. Each process used five real worktrees with distinct source positions, the same 205-package graph, 512 unused checksum entries, and one editor with an independent unsaved overlay. The Go build cache was warm. Worktrees were registered explicitly for these comparisons.

MCP startup runs from client launch through the first correct reference response. The additional-attachments column totals worktrees two through five. LSP startup runs from editor launch through the first exact overlay reference response. MCP attach CPU covers the five agent attachments and excludes editor setup. Warm p50 uses the median of 40 saved-file query times per process. All index and editor replies were checked. Each direct gopls arm ran once.

| Mode | First MCP, s | Additional four MCP, s | First LSP, s | MCP attach tree CPU, s | Warm MCP p50, ms | Settled footprint, MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Ordinary goplsd | 1.103 | 1.848 | 0.697 | 8.19 | 38.8 | 670.0 |
| Single full Go resolution | 1.053 | 1.636 | 0.642 | 8.17 | 37.1 | 710.5 |
| Retained shared gopls | 0.204 | 0.902 | 0.392 | 3.77 | 36.5 | 589.4 |
| Separate gopls processes | 0.234 | 0.889 | 0.417 | 4.30 | 25.2 | 1,078.6 |

All five pairs improved on the two MCP startup metrics and on first LSP response. Median paired changes were **−5.8%**, **−11.5%**, and **−6.6%**, respectively. The five individual first-MCP changes ranged from −14.7% to −3.8%. Warm latency and settled footprint moved in both directions. The median paired MCP attach CPU change was −0.8%. The indexed product still ran ten package metadata loads over the five worktrees. A separate oracle run matched five fresh independent native sessions on their first answers after an equal-size, equal-mtime edit to an external module.

## Compiler export experiment

Two additional paired runs added the same routing change to the experimental
[verified compiler export reuse](https://github.com/go-extras/goplsd/pull/85)
build. The first correct MCP answer went from 0.801 to 0.672 s (median paired
change −14.9%, with individual changes of −24.0% and −5.8%). The other four
attachments went from 1.036 to 0.837 s (−19.2% paired), and the first correct LSP
answer went from 0.676 to 0.617 s (−8.7% paired). Warm latency moved in both
directions. The export path remains experimental, and these two pairs have no
separate direct gopls controls.

## Correctness and replay

The original implementation started three Go commands while a test held the attach gate. The new path starts none while waiting. The native race suite covers changes to `go.mod`, default profiles, stale explicit IDs, cancellation, editor admission, and MCP/LSP isolation across real worktrees. A regression reproduced stale admission in the intermediate candidate before the early registration-revision check.

The [replay archive](../research/performance-evidence/darwin-attach-scope-resolution.json.gz) contains each process, the SDK and backend binary identities, build flags, exact measurement order, and the timing driver. The final and intermediate process series are separate. The driver caps product processes at 224 descriptors and monitors system headroom throughout the run.
