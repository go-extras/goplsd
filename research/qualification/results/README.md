# Indexed agent qualification evidence

This directory contains the public raw observations and reducer outputs used by
the indexed-agent acceptance and in-memory completion reports. The raw files
were produced by the production CLI, copied through
`scripts/publish_qualification_evidence.py`, and reduced again from that public
copy. The publication step records a source digest, removes redundant local
build paths and kernel-release fields, and rejects local paths, endpoints, and
machine identifiers.
An output name ending in `.gz` is written compressed; `gzip -dc` restores the
JSON text.

The JSON records pin the broker, backend, Go executable, harness, oracle,
manifest, corpus revision, cache policy, workload, and platform identities.
Filesystem caches are uncontrolled. The idle macOS batch retest enforces
a starting load limit before each observation. Other workloads may run
without a load limit. Raw files retain incomplete and failed observations.

## Mixed-project soak for #256

The [A16 report](soak/README.md) covers ten agents and a live editor
working on Kubernetes, Ptah, etcd and Tailscale. Each Linux amd64 and
macOS arm64 store mode has its own reference, limits and verification.
The report includes the two earlier incomplete or failed attempts and
the start delays observed during the Linux runs.

The [Ptah follow-up](soak-start-lag/README.md) compares the original
Linux schedule with two more runs after changing directory selection.
It tracks how long a busy client waited to begin each operation.

## Shared-engine baseline calibrations for #251

The [eight compressed recordings](calibration-251/) support the four
[Tailscale and Kubernetes budgets](../engine-budgets/) on Linux amd64 and
macOS arm64. They come from `3fab2a94` and contain only `shared-gopls`
observations. Each pair covers five navigation rounds and five sets of four
boundary scenarios. These files preserve the original bytes after decompression,
including the Go module build information and macOS kernel version recorded
by the harness. See the [reproduction steps](../../../docs/shared-engine-qualification.md#corpora).
The paired candidate measurements are separate.

The [four-project comparison](worktrees-07d6af99/) pairs goplsd with
one shared gopls daemon and reports independent gopls processes separately.
It covers the ten-worktree footprint, the cost of adding an eleventh tree
and selected warm requests. The [package replay](worktrees-07d6af99/rebuild.md)
pins the original engine and the macOS Kubernetes rerun. Interrupted
comparisons remain in the record. See [#251](https://github.com/go-extras/goplsd/issues/251)
for the remaining measurements.

The [x/tools editor comparison on macOS](worktrees-macos-x-tools/README.md)
retains the original and revised ten-worktree trials under both build
cache conditions, with timings for every attachment and memory for both
programs.

## Kubernetes on Linux

The [ten-worktree comparison](worktrees-linux-kubernetes/) includes the
original first-client miss, both follow-up recordings and the time and
memory limits for #550. The [eleventh-worktree comparison](worktrees-linux-kubernetes/admission.md)
shows both earlier CPU misses and the effect of reusing a verified
workspace package list in #559.

## Evidence map

| Workload | Platform | Raw observations | Validated reducer output |
| --- | --- | --- | --- |
| Tailscale, ten worktrees (#548) | Linux amd64 | [All seven recordings](worktrees-linux-tailscale/README.md) | [Paired memory and time measurements](worktrees-linux-tailscale/README.md#time-to-first-answer) |
| Ptah, editor completion and first-minute timing on ten worktrees (#492, #536) | Linux amd64 | [Operation ledgers and load samples](ptah-completion/) | [Recheck the observations](ptah-completion/README.md#recheck-the-observations) |
| x/tools, adding worktree 11 (#519) | Linux amd64 | [Original](worktrees-022ce56c/x-tools-linux.md) and [follow-up](worktrees-5d6e02e4/x-tools-linux.md) | [Paired CPU and time ratios](worktrees-5d6e02e4/linux-amd64/boundary-x-tools-summary.json) |
| x/tools, ten clients (#526) | Linux amd64 | [All four builds](worktrees-a0c73030/x-tools-attach.md) | [First answers](worktrees-a0c73030/x-tools-attach.md#independent-edits) and [worktree 11](worktrees-a0c73030/x-tools-boundary.md) |
| Ptah, ten clients (#551) | Linux amd64 | [Original and follow-up pairs](worktrees-a0c73030/ptah-attach.md) | [Time and memory by attachment](worktrees-a0c73030/ptah-attach.md) |
| Ptah, ten diverged worktrees, idle host retest of #228 | macOS arm64 | [JSON](ptah-batch-bbf181ce-darwin-arm64.json.gz), [oracle](ptah-batch-bbf181ce-darwin-arm64-oracle.json.gz), [backend](ptah-batch-bbf181ce-darwin-arm64-backend.json) | [Paired results](../../../docs/indexed-vendor-results.md#warm-batch-retest-on-the-idle-macos-host), [calculation](#reproduce-the-idle-macos-batch-result) |
| Ptah, ten clean worktrees, indexed batch versus shared and independent gopls | macOS arm64 | [JSON](ptah-direct-darwin-arm64.json) | [JSON](ptah-direct-darwin-arm64-summary.json), [SVG](ptah-direct-darwin-arm64.svg) |
| Ptah, ten clean worktrees, indexed batch versus shared gopls | Linux arm64 | [JSON](ptah-main-linux-arm64.json) | [JSON](ptah-main-linux-arm64-summary.json) |
| `golang/tools`, ten clean worktrees, full-traversal overlayfs | Linux amd64 | [JSON](x-tools-main-overlay-linux-amd64.json) | [JSON](x-tools-main-overlay-linux-amd64-summary.json) |
| `golang/tools`, ten clean worktrees, retained-journal tmpfs | Linux amd64 | [JSON](x-tools-main-tmpfs-linux-amd64.json) | [JSON](x-tools-main-tmpfs-linux-amd64-summary.json) |
| `golang/tools`, eight agents attached to one editor, issue #52 master/candidate A/B | Linux amd64 | [JSON](editor-attached-agents-linux-amd64.json) | [JSON](editor-attached-agents-linux-amd64-summary.json) |
| `golang/tools`, ten clean worktrees, issue #52 master/candidate batch A/B | Linux amd64 | [JSON](issue52-main-ab-linux-amd64.json) | [JSON](issue52-main-ab-linux-amd64-summary.json) |
| `golang/tools`, issue #52 candidate batch versus shared gopls | Linux amd64 | [JSON](issue52-main-direct-linux-amd64.json) | [JSON](issue52-main-direct-linux-amd64-summary.json) |
| `golang/tools`, ten clean worktrees, native saved-file keeper master/candidate A/B | Linux amd64 | [JSON](issue52-native-keeper-ab-linux-amd64.json) | [JSON](issue52-native-keeper-ab-linux-amd64-summary.json) |
| `golang/tools`, ten clean worktrees, test-inclusive indexed batch versus ten direct gopls processes | Linux amd64 | [JSON](indexed-test-scope-linux-amd64.json) | [JSON](indexed-test-scope-linux-amd64-summary.json) |
| `golang/tools`, observable test-file edit, test-inclusive indexed batch versus direct gopls | Linux amd64 | [JSON](indexed-test-edit-linux-amd64.json) | [JSON](indexed-test-edit-linux-amd64-summary.json) |
| Fixed exact method-reference corpus, five paired representation/query/update rounds | macOS arm64 | [Corpus](../method-reference-corpus.json) | [JSON](method-reference-study-darwin-arm64.json), [report](../../../docs/indexed-method-reference-results.md) |
| `golang/tools`, ten clean worktrees, exact method-reference candidate versus shared gopls | Linux amd64 | [JSON](method-reference-main-linux-amd64.json) | [JSON](method-reference-main-linux-amd64-summary.json), [report](../../../docs/indexed-method-reference-results.md) |
| Ptah, 10-to-11 incremental CPU | macOS arm64 | [JSON](boundary-ptah-darwin-arm64.json) | [JSON](boundary-ptah-darwin-arm64-summary.json) |
| Ptah, 10-to-11 incremental CPU | Linux arm64 | [JSON](boundary-ptah-linux-arm64.json) | [JSON](boundary-ptah-linux-arm64-summary.json) |
| `golang/tools`, 10-to-11 incremental CPU | macOS arm64 | [JSON](boundary-x-tools-darwin-arm64.json) | [JSON](boundary-x-tools-darwin-arm64-summary.json) |
| `golang/tools`, 10-to-11 incremental CPU | Linux arm64 | [JSON](boundary-x-tools-linux-arm64.json) | [JSON](boundary-x-tools-linux-arm64-summary.json) |
| Frozen large fixture, ten clean worktrees, indexed target candidate versus master | Linux amd64 | [JSON](index-target-primary-ab-linux-amd64.json) | [JSON](index-target-primary-ab-linux-amd64-summary.json), [report](../../../docs/indexed-target-measurements.md) |
| Frozen large fixture, ten clean worktrees, indexed target candidate versus retained shared gopls | Linux amd64 | [JSON](index-target-primary-direct-linux-amd64.json) | [JSON](index-target-primary-direct-linux-amd64-summary.json), [report](../../../docs/indexed-target-measurements.md) |
| Frozen large fixture, ten independently diverged worktrees, indexed target candidate versus retained shared gopls | Linux amd64 | [JSON](index-target-primary-diverged-linux-amd64.json) | [JSON](index-target-primary-diverged-linux-amd64-summary.json), [report](../../../docs/indexed-target-measurements.md) |
| Frozen large fixture, two warmed-cache indexed master controls on diverged worktrees | Linux amd64 | [JSON](index-target-primary-diverged-master-linux-amd64.json) | [report](../../../docs/indexed-target-measurements.md) |
| Frozen large fixture, ten diverged worktrees with per-cell copies of the prepared Go build and module caches | Linux amd64 | [Candidate](index-target-isolated-export-candidate-linux-amd64.json), [Shared gopls](index-target-isolated-export-shared-linux-amd64.json), [Master](index-target-isolated-export-master-linux-amd64.json) | [Report](../../../docs/indexed-target-measurements.md#diverged-worktree-attachment-with-isolated-go-build-caches) |
| Multi-module workspace, 1, 5, and 10 linked worktrees with identical or mixed membership | Linux amd64 | [Identical](indexed-go-work-identical-linux-amd64.json), [Mixed](indexed-go-work-membership-linux-amd64.json), [Oracle](indexed-go-work-oracle-linux-amd64.json) | [Report](../../../docs/indexed-go-work-results.md#workspace-comparison) |
| Vendor workspace, 1 and 5 linked worktrees | macOS arm64 | [One](indexed-vendor-1-v4-darwin-arm64.json.gz), [Five](indexed-vendor-5-v4-darwin-arm64.json.gz), [Oracle](indexed-vendor-oracle-v4-darwin-arm64.json) | [Report](../../../docs/indexed-vendor-results.md) |
| Vendor profile read-only controls, 10 small linked worktrees | macOS arm64 | [Same binary](indexed-vendor-readonly-aa-v4-darwin-arm64.json.gz), [Master and candidate](indexed-vendor-readonly-ab-v4-darwin-arm64.json.gz) | [Report](../../../docs/indexed-vendor-results.md#read-only-module-regression-control) |
| Original profile after vendor support, 10 clean linked worktrees | macOS arm64 | [Raw pairs](indexed-vendor-post-clean-darwin-arm64.json.gz), [Summary](indexed-vendor-post-clean-darwin-arm64-summary.json) | [Report](../../../docs/indexed-vendor-results.md#original-profile-on-macos-after-vendor-support) |
| Frozen large single-module fixture, five master and workspace-candidate pairs at ten worktrees | Linux amd64 | [Raw A/B](indexed-go-work-single-ab-linux-amd64.json), [Summary](indexed-go-work-single-ab-linux-amd64-summary.json) | [Report](../../../docs/indexed-go-work-results.md#single-module-regression-control) |
| Frozen large fixture, 10-to-11 CPU with same-round background controls | Linux amd64 | [JSON](index-target-primary-boundary-linux-amd64.json) | [JSON](index-target-primary-boundary-linux-amd64-summary.json), [report](../../../docs/indexed-target-measurements.md) |
| Original profile after vendor support, 10-to-11 incremental CPU | macOS ARM64 | [JSON](indexed-vendor-post-boundary-darwin-arm64.json) | [JSON](indexed-vendor-post-boundary-darwin-arm64-summary.json), [report](../../../docs/indexed-vendor-results.md#cpu-for-the-eleventh-worktree-on-macos) |
| Original profile after vendor support, definition at one request per agent | macOS ARM64 | [JSON](indexed-vendor-post-definition-r1-darwin-arm64.json) | [JSON](indexed-vendor-post-definition-r1-darwin-arm64-summary.json), [report](../../../docs/indexed-vendor-results.md#individual-operation-latency-on-macos) |
| Original profile after vendor support, definition at eight requests per agent | macOS ARM64 | [JSON](indexed-vendor-post-definition-r8-darwin-arm64.json) | [JSON](indexed-vendor-post-definition-r8-darwin-arm64-summary.json), [report](../../../docs/indexed-vendor-results.md#individual-operation-latency-on-macos) |
| Original profile after vendor support, references at one request per agent | macOS ARM64 | [JSON](indexed-vendor-post-references-r1-darwin-arm64.json) | [JSON](indexed-vendor-post-references-r1-darwin-arm64-summary.json), [report](../../../docs/indexed-vendor-results.md#individual-operation-latency-on-macos) |
| Original profile after vendor support, references at eight requests per agent | macOS ARM64 | [JSON](indexed-vendor-post-references-r8-darwin-arm64.json) | [JSON](indexed-vendor-post-references-r8-darwin-arm64-summary.json), [report](../../../docs/indexed-vendor-results.md#individual-operation-latency-on-macos) |
| Original profile after vendor support, ten clean worktrees on tmpfs | Linux AMD64 | [JSON](indexed-vendor-post-clean-linux-amd64.json) | [JSON](indexed-vendor-post-clean-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#ten-clean-worktrees-on-tmpfs) |
| Original profile after vendor support, ten diverged worktrees on tmpfs | Linux AMD64 | [JSON](indexed-vendor-post-diverged-linux-amd64.json) | [JSON](indexed-vendor-post-diverged-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#ten-diverged-worktrees-on-tmpfs) |
| Original profile after vendor support, 10-to-11 incremental CPU on tmpfs | Linux AMD64 | [JSON](indexed-vendor-post-boundary-linux-amd64.json) | [JSON](indexed-vendor-post-boundary-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#cpu-for-the-eleventh-worktree-on-linux) |
| Original profile after vendor support, definition at one request per agent on tmpfs | Linux AMD64 | [JSON](indexed-vendor-post-definition-r1-linux-amd64.json) | [JSON](indexed-vendor-post-definition-r1-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#individual-operation-latency-on-linux) |
| Original profile after vendor support, definition at eight requests per agent on tmpfs | Linux AMD64 | [JSON](indexed-vendor-post-definition-r8-linux-amd64.json) | [JSON](indexed-vendor-post-definition-r8-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#individual-operation-latency-on-linux) |
| Original profile after vendor support, references at one request per agent on tmpfs | Linux AMD64 | [JSON](indexed-vendor-post-references-r1-linux-amd64.json) | [JSON](indexed-vendor-post-references-r1-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#individual-operation-latency-on-linux) |
| Original profile after vendor support, references at eight requests per agent on tmpfs | Linux AMD64 | [JSON](indexed-vendor-post-references-r8-linux-amd64.json) | [JSON](indexed-vendor-post-references-r8-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#individual-operation-latency-on-linux) |
| Original profile after vendor support, ten clean worktrees on overlayfs | Linux AMD64 | [JSON](indexed-vendor-post-clean-overlay-linux-amd64.json) | [JSON](indexed-vendor-post-clean-overlay-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#ten-clean-worktrees-on-overlayfs) |
| Original profile after vendor support, ten diverged worktrees on overlayfs | Linux AMD64 | [JSON](indexed-vendor-post-diverged-overlay-linux-amd64.json) | [JSON](indexed-vendor-post-diverged-overlay-linux-amd64-summary.json), [report](../../../docs/indexed-vendor-results.md#ten-diverged-worktrees-on-overlayfs) |
| Frozen large fixture, individual definitions and references, one and eight concurrent requests | Linux amd64 | [Definition 1](index-target-primary-definition-r1-linux-amd64.json), [Definition 8](index-target-primary-definition-r8-linux-amd64.json), [References 1](index-target-primary-references-r1-linux-amd64.json), [References 8](index-target-primary-references-r8-linux-amd64.json) | [Tables and summaries](../../../docs/indexed-target-measurements.md#individual-definition-and-references-requests) |
| Frozen large fixture, Go export command at a fresh checkout path | Linux amd64 | [JSON](index-target-export-path-control-linux-amd64.json) | [report](../../../docs/indexed-target-measurements.md) |
| Frozen large fixture, constrained ten-worktree capacity probe at 6 GiB | Linux amd64 | [JSON](index-target-primary-6g-linux-amd64.json) | [report](../../../docs/indexed-target-measurements.md) |
| Small fixture, five analyzed targets, indexed batch versus retained shared gopls | Linux amd64 | [JSON](index-target-cost-linux-amd64.json) | [report](../../../docs/indexed-target-measurements.md) |
| Definition, one request per agent | macOS arm64 | [JSON](operation-definition-r1-darwin-arm64.json) | [JSON](operation-definition-r1-darwin-arm64-summary.json) |
| Definition, one request per agent | Linux arm64 | [JSON](operation-definition-r1-linux-arm64.json) | [JSON](operation-definition-r1-linux-arm64-summary.json) |
| Definition, eight simultaneous requests per agent | macOS arm64 | [JSON](operation-definition-r8-darwin-arm64.json) | [JSON](operation-definition-r8-darwin-arm64-summary.json) |
| Definition, eight simultaneous requests per agent, exact master-to-candidate A/B | macOS arm64 | [JSON](operation-definition-r8-master-ab-darwin-arm64.json) | [JSON](operation-definition-r8-master-ab-darwin-arm64-summary.json) |
| Definition, eight simultaneous requests per agent | Linux arm64 | [JSON](operation-definition-r8-linux-arm64.json) | [JSON](operation-definition-r8-linux-arm64-summary.json) |
| References, one request per agent | macOS arm64 | [JSON](operation-references-r1-darwin-arm64.json) | [JSON](operation-references-r1-darwin-arm64-summary.json) |
| References, one request per agent | Linux arm64 | [JSON](operation-references-r1-linux-arm64.json) | [JSON](operation-references-r1-linux-arm64-summary.json) |
| References, eight simultaneous requests per agent | macOS arm64 | [JSON](operation-references-r8-darwin-arm64.json) | [JSON](operation-references-r8-darwin-arm64-summary.json) |
| References, eight simultaneous requests per agent | Linux arm64 | [JSON](operation-references-r8-linux-arm64.json) | [JSON](operation-references-r8-linux-arm64-summary.json) |
| Definition, one request per agent, checkout-proof counter | Linux amd64 | [JSON](proof-definition-r1-linux-amd64.json) | self-validating raw: five complete rows, ten proofs each |
| Cold first attach, large application, 4/6/8 CPU | Linux arm64 | [4 CPU](cold-start-ptah-4cpu-linux-arm64.json), [6 CPU](cold-start-ptah-6cpu-linux-arm64.json), [8 CPU](cold-start-ptah-8cpu-linux-arm64.json) | self-validating raw: ready state and semantic digest |
| Cold first attach, `golang/tools`, 4/6/8 CPU | Linux arm64 | [4 CPU](cold-start-x-tools-4cpu-linux-arm64.json), [6 CPU](cold-start-x-tools-6cpu-linux-arm64.json), [8 CPU](cold-start-x-tools-8cpu-linux-arm64.json) | self-validating raw: ready state and semantic digest |
| Initialization timeout and same-daemon retry | Linux arm64 | [JSON](cold-start-ptah-timeout-probe-linux-arm64.json) | self-validating raw: retryable error and correct retry |
| Default request budget with a cold 4-CPU initialization | Linux amd64 | [JSON](cold-start-ptah-default-4cpu-linux-amd64.json) | self-validating raw: 30-second request budget, 120-second initialization budget, and correct first batch |
| Editor reconciliation stage attribution under continuous edits | macOS arm64 and Linux amd64 | [JSON](editor-reconciliation-stages.json) | reduced timeout and completion samples; editor overlay survival verified |
| Watched-file progress fix, paired editor churn | macOS arm64 | [JSON gzip](editor-progress-fence-darwin-arm64.json.gz) | [Report](../../../docs/editor-reconciliation-investigation.md#macos-physical-footprint-pair) |
| Watched-file progress fix, paired edit churn and acknowledgment control | Linux amd64 | [JSON](editor-progress-fence-linux-amd64.json) | per-edit timings, process-tree RSS and PSS in separate pairs, editor latency, callback replies, and per-role CPU |
| `golang/tools`, native saved-file diagnostics across three linked worktrees | macOS arm64 | [Workspace](indexed-diagnostics-workspace-darwin-arm64.json), [File](indexed-diagnostics-file-darwin-arm64.json), [Hybrid profile refusal](indexed-diagnostics-hybrid-file-refusal-darwin-arm64.json) | [Report](../../../docs/indexed-diagnostics-feasibility.md) |
| `golang/tools`, saved-file diagnostic prototype versus native file diagnostics, including both timed-out cells | macOS arm64 | [Forward](indexed-diagnostics-candidate-forward-darwin-arm64.json), [Reverse](indexed-diagnostics-candidate-reverse-darwin-arm64.json) | [NO-GO and paired comparison](../../../docs/indexed-diagnostics-feasibility.md#paired-candidate-comparison) |
| `golang/tools`, two-hour edit churn, close/reopen, mixed editor, and idle | macOS arm64 | [JSON](churn-darwin-arm64.json) | [JSON](churn-darwin-arm64-summary.json) |
| `golang/tools`, two-hour edit churn, close/reopen, mixed editor, and idle | Linux arm64 | [JSON](churn-linux-arm64.json) | [JSON](churn-linux-arm64-summary.json) |
| `golang/tools`, two-hour comment churn with an initially empty artifact store, hosted control | Linux amd64 | [JSON gzip](store-churn-hosted-linux-amd64.json.gz) | [JSON](store-churn-hosted-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#hosted-linux-control-with-an-initially-empty-store) |
| `golang/tools`, paired two-hour comment churn, store on first | Linux amd64 | [Store on JSON gzip](store-churn-comment-first-store-linux-amd64.json.gz), [store off JSON gzip](store-churn-comment-first-off-linux-amd64.json.gz), [load trace](store-churn-comment-first-linux-amd64-load.json) | [JSON](store-churn-comment-first-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#paired-comment-edits-on-linux) |
| `golang/tools`, cross-package API visibility in an in-memory indexed context | Linux amd64 | [Checked locations](store-churn-api-visibility-linux-amd64.json) | [Report](../../../docs/persistent-index-restart.md#cross-package-api-visibility-smoke) |
| `golang/tools`, API-edit smoke with a store prefilled to 1 GiB | Linux amd64 | [JSON gzip](store-churn-full-smoke-linux-amd64.json.gz) | [JSON](store-churn-full-smoke-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#full-store-api-smoke-on-linux) |
| `golang/tools`, paired two-hour API edits, store prefilled to 1 GiB in the enabled arm | Linux amd64 | [Store on JSON gzip](store-churn-full-store-linux-amd64.json.gz), [store off JSON gzip](store-churn-full-off-linux-amd64.json.gz), [load trace](store-churn-full-linux-amd64-load.json) | [JSON](store-churn-full-store-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#sustained-api-edits-with-a-prefilled-store-on-linux) |
| `golang/tools`, editor lookups through goplsd versus the indexed MCP floor, warm and after a saved edit | Linux amd64 | [JSON](editor-index-floor-linux-amd64.json) | [JSON](editor-index-floor-linux-amd64-summary.json), [report](../../../docs/editor-index-fast-path.md) |
| `golang/tools`, editor lookups through goplsd versus the indexed MCP floor, warm and after a saved edit, host under unrelated load | macOS arm64 | [JSON](editor-index-floor-darwin-arm64.json) | [JSON](editor-index-floor-darwin-arm64-summary.json), [report](../../../docs/editor-index-fast-path.md) |
| `golang/tools`, daemon restart floor for a persistent store: first attach versus an identical sibling | Linux amd64 | [JSON](restart-floor-x-tools-linux-amd64.json) | [JSON](restart-floor-x-tools-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md) |
| Ptah, daemon restart floor for a persistent store: first attach versus an identical sibling | Linux amd64 | [JSON](restart-floor-ptah-linux-amd64.json) | [JSON](restart-floor-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md) |
| `golang/tools`, daemon restart with the experimental artifact store disabled versus enabled, five pairs | Linux amd64 | [JSON](restart-store-x-tools-linux-amd64.json) | [JSON](restart-store-x-tools-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#end-to-end-restart-with-the-prototype-store) |
| `golang/tools`, daemon restart with the experimental artifact store disabled versus enabled, five pairs, run 2 | Linux amd64 | [JSON](restart-store-x-tools-linux-amd64-run2.json) | [JSON](restart-store-x-tools-linux-amd64-run2-summary.json), [report](../../../docs/persistent-index-restart.md#end-to-end-restart-with-the-prototype-store) |
| `golang/tools`, daemon restart with the experimental artifact store disabled versus enabled, five pairs, run 3 | Linux amd64 | [JSON](restart-store-x-tools-linux-amd64-run3.json) | [JSON](restart-store-x-tools-linux-amd64-run3-summary.json), [report](../../../docs/persistent-index-restart.md#end-to-end-restart-with-the-prototype-store) |
| `golang/tools`, daemon restart with the experimental artifact store disabled versus enabled, five pairs, run 4 with schema 2 | Linux amd64 | [JSON](restart-store-x-tools-linux-amd64-run4.json) | [JSON](restart-store-x-tools-linux-amd64-run4-summary.json), [report](../../../docs/persistent-index-restart.md#end-to-end-restart-with-the-prototype-store) |
| Ptah, daemon restart with the experimental artifact store disabled versus enabled, five pairs | Linux amd64 | [JSON](restart-store-ptah-linux-amd64.json) | [JSON](restart-store-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#end-to-end-restart-with-the-prototype-store) |
| Ptah, daemon restart with the experimental artifact store disabled versus enabled, five pairs, run 2 | Linux amd64 | [JSON](restart-store-ptah-linux-amd64-run2.json) | [JSON](restart-store-ptah-linux-amd64-run2-summary.json), [report](../../../docs/persistent-index-restart.md#end-to-end-restart-with-the-prototype-store) |
| Ptah, daemon restart with the experimental artifact store disabled versus enabled, five pairs, run 3 | Linux amd64 | [JSON](restart-store-ptah-linux-amd64-run3.json) | [JSON](restart-store-ptah-linux-amd64-run3-summary.json), [report](../../../docs/persistent-index-restart.md#end-to-end-restart-with-the-prototype-store) |
| Ptah, daemon restart with the experimental artifact store disabled versus enabled, five pairs, run 4 with schema 2 | Linux amd64 | [JSON](restart-store-ptah-linux-amd64-run4.json) | [JSON](restart-store-ptah-linux-amd64-run4-summary.json), [report](../../../docs/persistent-index-restart.md#end-to-end-restart-with-the-prototype-store) |
| `golang/tools`, daemon restart with schema 2 store disabled versus enabled, five pairs | macOS arm64 | [JSON](restart-store-x-tools-darwin-arm64.json) | [JSON](restart-store-x-tools-darwin-arm64-summary.json), [report](../../../docs/persistent-index-restart.md#macos-arm64-restart-pairs) |
| Ptah, daemon restart with schema 2 store disabled versus enabled, five pairs | macOS arm64 | [JSON](restart-store-ptah-darwin-arm64.json) | [JSON](restart-store-ptah-darwin-arm64-summary.json), [report](../../../docs/persistent-index-restart.md#macos-arm64-restart-pairs) |
| Ptah, ten contexts, indexed batch with the experimental artifact store disabled versus enabled | Linux amd64 | [JSON](store-ab-batch-ptah-linux-amd64.json) | [JSON](store-ab-batch-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `definition` requests at 1 per agent, artifact store disabled versus enabled, pass 1 | Linux amd64 | [JSON](store-ab-definition-1-pass1-ptah-linux-amd64.json) | [JSON](store-ab-definition-1-pass1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `definition` requests at 1 per agent, artifact store disabled versus enabled, repeat | Linux amd64 | [JSON](store-ab-definition-1-repeat-ptah-linux-amd64.json) | [JSON](store-ab-definition-1-repeat-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `definition` requests at 1 per agent, artifact store disabled versus enabled, pass 2 | Linux amd64 | [JSON](store-ab-definition-1-pass2-ptah-linux-amd64.json) | [JSON](store-ab-definition-1-pass2-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `definition` requests at 8 per agent, artifact store disabled versus enabled, pass 1 | Linux amd64 | [JSON](store-ab-definition-8-pass1-ptah-linux-amd64.json) | [JSON](store-ab-definition-8-pass1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `definition` requests at 8 per agent, artifact store disabled versus enabled, pass 2 | Linux amd64 | [JSON](store-ab-definition-8-pass2-ptah-linux-amd64.json) | [JSON](store-ab-definition-8-pass2-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `references` requests at 1 per agent, artifact store disabled versus enabled, pass 1 | Linux amd64 | [JSON](store-ab-references-1-pass1-ptah-linux-amd64.json) | [JSON](store-ab-references-1-pass1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `references` requests at 1 per agent, artifact store disabled versus enabled, pass 2 | Linux amd64 | [JSON](store-ab-references-1-pass2-ptah-linux-amd64.json) | [JSON](store-ab-references-1-pass2-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `references` requests at 8 per agent, artifact store disabled versus enabled, pass 1 | Linux amd64 | [JSON](store-ab-references-8-pass1-ptah-linux-amd64.json) | [JSON](store-ab-references-8-pass1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `references` requests at 8 per agent, artifact store disabled versus enabled, repeat | Linux amd64 | [JSON](store-ab-references-8-repeat-ptah-linux-amd64.json) | [JSON](store-ab-references-8-repeat-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, single `references` requests at 8 per agent, artifact store disabled versus enabled, pass 2 | Linux amd64 | [JSON](store-ab-references-8-pass2-ptah-linux-amd64.json) | [JSON](store-ab-references-8-pass2-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, 10-to-11 CPU, artifact store disabled versus enabled, five interleaved pairs | Linux amd64 | [off 1](store-ab-boundary-off-1-ptah-linux-amd64.json), [on 1](store-ab-boundary-on-1-ptah-linux-amd64.json), [off 2](store-ab-boundary-off-2-ptah-linux-amd64.json), [on 2](store-ab-boundary-on-2-ptah-linux-amd64.json), [off 3](store-ab-boundary-off-3-ptah-linux-amd64.json), [on 3](store-ab-boundary-on-3-ptah-linux-amd64.json), [off 4](store-ab-boundary-off-4-ptah-linux-amd64.json), [on 4](store-ab-boundary-on-4-ptah-linux-amd64.json), [off 5](store-ab-boundary-off-5-ptah-linux-amd64.json), [on 5](store-ab-boundary-on-5-ptah-linux-amd64.json) | embedded `summary`, [report](../../../docs/persistent-index-restart.md#the-44-criteria-with-the-store-enabled) |
| Ptah, ten contexts, shared gopls and indexed batch with the schema 2 store disabled versus enabled, clean worktrees | Linux amd64 | [JSON](store-s2-batch-ptah-linux-amd64.json) | [JSON](store-s2-batch-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-gates-with-the-schema-2-store) |
| Ptah, ten contexts, shared gopls and indexed batch with the schema 2 store disabled versus enabled, diverged worktrees | Linux amd64 | [JSON](store-s2-batch-diverged-ptah-linux-amd64.json) | [JSON](store-s2-batch-diverged-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-gates-with-the-schema-2-store) |
| Ptah, 10-to-11 CPU, shared gopls and indexed without the schema 2 store (off) and indexed with it (on), five interleaved pairs | Linux amd64 | [off 1](store-s2-boundary-off-1-ptah-linux-amd64.json), [on 1](store-s2-boundary-on-1-ptah-linux-amd64.json), [off 2](store-s2-boundary-off-2-ptah-linux-amd64.json), [on 2](store-s2-boundary-on-2-ptah-linux-amd64.json), [off 3](store-s2-boundary-off-3-ptah-linux-amd64.json), [on 3](store-s2-boundary-on-3-ptah-linux-amd64.json), [off 4](store-s2-boundary-off-4-ptah-linux-amd64.json), [on 4](store-s2-boundary-on-4-ptah-linux-amd64.json), [off 5](store-s2-boundary-off-5-ptah-linux-amd64.json), [on 5](store-s2-boundary-on-5-ptah-linux-amd64.json) | embedded `summary`, [report](../../../docs/persistent-index-restart.md#the-44-gates-with-the-schema-2-store) |
| Ptah, ten contexts, single `definition` requests at 1 per agent, schema 2 store disabled versus enabled | Linux amd64 | [JSON](store-s2-definition-1-ptah-linux-amd64.json) | [JSON](store-s2-definition-1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-gates-with-the-schema-2-store) |
| Ptah, ten contexts, single `definition` requests at 8 per agent, schema 2 store disabled versus enabled | Linux amd64 | [JSON](store-s2-definition-8-ptah-linux-amd64.json) | [JSON](store-s2-definition-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-gates-with-the-schema-2-store) |
| Ptah, ten contexts, single `references` requests at 1 per agent, schema 2 store disabled versus enabled | Linux amd64 | [JSON](store-s2-references-1-ptah-linux-amd64.json) | [JSON](store-s2-references-1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-gates-with-the-schema-2-store) |
| Ptah, ten contexts, single `references` requests at 8 per agent, schema 2 store disabled versus enabled | Linux amd64 | [JSON](store-s2-references-8-ptah-linux-amd64.json) | [JSON](store-s2-references-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-44-gates-with-the-schema-2-store) |
| Ptah, verdict of the schema 2 #44 rule from the raw results above, by `research/qualification/store_44_gates.py` | Linux amd64 | the rows above | [JSON](store-s2-gates-ptah-linux-amd64.json), [report](../../../docs/persistent-index-restart.md#the-44-gates-with-the-schema-2-store) |
| Ptah, ten contexts, single `definition` requests at 1 per agent, artifact store disabled versus enabled, ten cells per arm, deciding run | Linux amd64 | [JSON](store-cell-definition-1-ptah-linux-amd64.json) | [JSON](store-cell-definition-1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-deciding-run) |
| Ptah, ten contexts, single `definition` requests at 8 per agent, artifact store disabled versus enabled, ten cells per arm, deciding run | Linux amd64 | [JSON](store-cell-definition-8-ptah-linux-amd64.json) | [JSON](store-cell-definition-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-deciding-run) |
| Ptah, ten contexts, single `references` requests at 1 per agent, artifact store disabled versus enabled, ten cells per arm, deciding run | Linux amd64 | [JSON](store-cell-references-1-ptah-linux-amd64.json) | [JSON](store-cell-references-1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-deciding-run) |
| Ptah, ten contexts, single `references` requests at 8 per agent, artifact store disabled versus enabled, ten cells per arm, deciding run | Linux amd64 | [JSON](store-cell-references-8-ptah-linux-amd64.json) | [JSON](store-cell-references-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-deciding-run) |
| Host load average during the deciding run | Linux amd64 | [JSON](store-cell-host-load-linux-amd64.json) | [report](../../../docs/persistent-index-restart.md#the-deciding-run) |
| Ptah, ten contexts, single `definition` requests at 1 per agent, after a restart, artifact store disabled versus restored, ten cells per arm | Linux amd64 | [JSON](store-restored-definition-1-ptah-linux-amd64.json) | [JSON](store-restored-definition-1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run) |
| Ptah, ten contexts, single `definition` requests at 8 per agent, after a restart, artifact store disabled versus restored, ten cells per arm | Linux amd64 | [JSON](store-restored-definition-8-ptah-linux-amd64.json) | [JSON](store-restored-definition-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run) |
| Ptah, ten contexts, single `references` requests at 1 per agent, after a restart, artifact store disabled versus restored, ten cells per arm | Linux amd64 | [JSON](store-restored-references-1-ptah-linux-amd64.json) | [JSON](store-restored-references-1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run) |
| Ptah, ten contexts, single `references` requests at 8 per agent, after a restart, artifact store disabled versus restored, ten cells per arm | Linux amd64 | [JSON](store-restored-references-8-ptah-linux-amd64.json) | [JSON](store-restored-references-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run) |
| Ptah, ten contexts, batch requests at 8 rounds per agent, after a restart, artifact store disabled versus restored, ten cells per arm | Linux amd64 | [JSON](store-restored-batch-8-ptah-linux-amd64.json) | [JSON](store-restored-batch-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run) |
| Host load average during the restored-store run | Linux amd64 | [JSON](store-restored-host-load-linux-amd64.json) | [report](../../../docs/persistent-index-restart.md#the-restored-store-run) |
| Ptah, ten contexts, single `definition` requests at 1 per agent, after a restart, artifact store disabled versus restored with schema 2, ten cells per arm | Linux amd64 | [JSON](store-restored-schema2-definition-1-ptah-linux-amd64.json) | [JSON](store-restored-schema2-definition-1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run-with-schema-2) |
| Ptah, ten contexts, single `definition` requests at 8 per agent, after a restart, artifact store disabled versus restored with schema 2, ten cells per arm | Linux amd64 | [JSON](store-restored-schema2-definition-8-ptah-linux-amd64.json) | [JSON](store-restored-schema2-definition-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run-with-schema-2) |
| Ptah, ten contexts, single `references` requests at 1 per agent, after a restart, artifact store disabled versus restored with schema 2, ten cells per arm | Linux amd64 | [JSON](store-restored-schema2-references-1-ptah-linux-amd64.json) | [JSON](store-restored-schema2-references-1-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run-with-schema-2) |
| Ptah, ten contexts, single `references` requests at 8 per agent, after a restart, artifact store disabled versus restored with schema 2, ten cells per arm | Linux amd64 | [JSON](store-restored-schema2-references-8-ptah-linux-amd64.json) | [JSON](store-restored-schema2-references-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run-with-schema-2) |
| Ptah, ten contexts, batch requests at 8 rounds per agent, after a restart, artifact store disabled versus restored with schema 2, ten cells per arm | Linux amd64 | [JSON](store-restored-schema2-batch-8-ptah-linux-amd64.json) | [JSON](store-restored-schema2-batch-8-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run-with-schema-2) |
| Host load average during the schema 2 restored-store run | Linux amd64 | [JSON](store-restored-schema2-host-load-linux-amd64.json) | [report](../../../docs/persistent-index-restart.md#the-restored-store-run-with-schema-2) |
| Ptah, ten contexts, one restored cell per arm with the store's file sizes sampled during the previous life | Linux amd64 | [JSON](store-peak-ptah-linux-amd64.json) | [JSON](store-peak-ptah-linux-amd64-summary.json), [report](../../../docs/persistent-index-restart.md#the-restored-store-run-with-schema-2) |
| Ptah A01 (#241), released dependencies versus a generated provider-sdk and sqlsyntax workspace through one daemon, with a sibling worktree, nested modules, frozen edits, workspace removal and an artifact-store restart | Linux amd64 | [JSON](ptah-workspace-linux-amd64.json) | self-validating raw: PASS record from `scripts/acceptance_ptah.py` with the driver, fixture, oracle, scope and manifest digests, for a candidate built from master 474fdd6 |
| etcd A03 (#243), nested roots, go.work membership and local replacements through one daemon: root workspace, client and server lanes, an external API replacement, workspace use changes, a sibling module and a restart | Linux amd64 | [budget](etcd-workspace-budget-linux-amd64.json), [calibration](etcd-workspace-calibration-linux-amd64.json), [run 1](etcd-workspace-linux-amd64-run1.json), [run 2](etcd-workspace-linux-amd64-run2.json), [run 3](etcd-workspace-linux-amd64-run3.json) | self-validating raw: one oracle-only calibration froze the budget, then three PASS records under that budget. Both the [measured driver](https://github.com/go-extras/goplsd/blob/d8b0f0779a78e59ecee2258ed0ee641d0e4dc35a/scripts/acceptance_etcd.py) and the candidate came from d8b0f07 (archive 8fa96216, goplsd 7b8cc777, backend ddb19e95). The measured driver used `go list -deps -test -e`, so these records alone cannot rule out package errors outside the selected graph. The current driver rejects such errors, validates fixture paths across platforms and handles newlines during worktree cleanup. |
| golang/tools A05 (#245), the root module with and without tests, the nested gopls module with its parent replaced, a generated workspace of both, UTF-8/CRLF and `//line` patches, parent edits and an artifact-store restart | Linux amd64 | [JSON, gzip](x-tools-nested-linux-amd64.json.gz) | self-validating raw: PASS record from `scripts/acceptance_x_tools.py`; the [budget](x-tools-nested-linux-amd64-budget.json) was frozen from this [calibration](x-tools-nested-linux-amd64-calibration.json.gz) before the run. This run did not compare the module cache of the profile without tests |
| Kubernetes A02 (#242), 36 staging modules with workspace vendoring, with and without tests, one narrowed module, a broken vendor manifest, live edits and an artifact-store restart | Linux amd64 | [JSON, gzip](kubernetes-staging-linux-amd64.json.gz) | self-validating raw: PASS record from `scripts/acceptance_kubernetes.py`; the [recovery plan](kubernetes-staging-linux-amd64-recovery-plan.json) was frozen from this [calibration](kubernetes-staging-linux-amd64-recovery-baseline.json.gz) before the run. In this run `moduleCacheUnchanged` compared entry names only |
| Tailscale A08 (#248), platform and feature-profile isolation through one daemon: Linux, Darwin and Windows profiles on amd64 and arm64 and a `ts_omit_ssh` profile on the same checkout and on worktrees, an alternate SDK, feature levels, an unsupported target, a profile change, a platform edit, an intentional type error and an artifact-store restart | Linux amd64 | [budget](tailscale-profiles-budget-linux-amd64.json), [calibration](tailscale-profiles-calibration-linux-amd64.json), [run 1, gzip](tailscale-profiles-linux-amd64-run1.json.gz), [run 2, gzip](tailscale-profiles-linux-amd64-run2.json.gz), [run 3, gzip](tailscale-profiles-linux-amd64-run3.json.gz) | self-validating raw: one oracle-only calibration froze the budget, then three PASS records under that budget. The candidate was built with Go 1.27.5 and `scripts/release.py` from 3327d5b: this PR's product commits on 7ba8246, the head of #388 before its squash merge. Its archive is 3dbadb20, and the budget's `candidateSHA256` names the goplsd binary in it (903a47cf); the backend is ddb19e95. The driver came from ccf80e0. Both were later rebased onto master, which adds #387, and the build stamps the revision into the binary, so a build of this checkout has another digest: it needs a fresh calibration and cannot reuse this budget. The SDK and module cache directories are published as `<analysis-sdk>`, `<alternate-sdk>` and `<work>`. |
| go-ethereum A09 (#249), pure Go, native cgo and ckzg, including wrapper repair, header reload, compiler refusal and restart | Linux amd64 | [budget](go-ethereum-cgo-budget-linux-amd64.json), [calibration](go-ethereum-cgo-calibration-linux-amd64.json), [run, gzip](go-ethereum-cgo-result-linux-amd64.json.gz), [module boundaries](go-ethereum-cgo-boundaries-linux-amd64.json) | [14 cells and 9 criteria passed](#go-ethereum-cgo) on f02a6156 |
| Cilium A07 (#247), pure-Go vendored graph and generated code | Linux arm64, Btrfs | [blocked calibration](cilium-blocked-vendor-path-linux-arm64.json.gz), [calibration](cilium-calibration-linux-arm64.json.gz), [budget](cilium-budget-bd9470a-linux-arm64.json.gz), [first verdict](cilium-verdict-bd9470a-linux-arm64.json.gz), [final calibration](cilium-calibration-7df41bf-linux-arm64.json.gz), [final budget](cilium-budget-7df41bf-linux-arm64.json.gz), [final verdict](cilium-verdict-7df41bf-linux-arm64.json.gz) | [15 cells and 8 criteria passed](#cilium-vendored-graph) on 7df41bf |
| Grafana A04 (#244), 44 modules, frontend watcher noise, generated-file recovery and filtered worktrees | Linux amd64 | [overlayfs budget](grafana-initial-budget-linux-amd64.json), [overlayfs calibration](grafana-initial-calibration-linux-amd64.json.gz), [initial run](grafana-initial-linux-amd64.json.gz), [file diagnostics run](grafana-lsp-linux-amd64.json.gz), [Btrfs calibration](grafana-btrfs-calibration-linux-amd64.json.gz), [Btrfs budget](grafana-btrfs-initial-budget-linux-amd64.json), [first Btrfs run](grafana-btrfs-initial-linux-amd64.json.gz), [original driver budget](grafana-btrfs-final-budget-linux-amd64.json), [original driver verdict](grafana-btrfs-final-linux-amd64.json.gz), [review calibration](grafana-review-calibration-linux-amd64.json.gz), [review budget](grafana-review-budget-linux-amd64.json), [first strict verdict](grafana-review-verdict-linux-amd64.json.gz), [final budget](grafana-checkout-budget-linux-amd64.json), [final verdict](grafana-checkout-verdict-linux-amd64.json.gz) | [Grafana watcher-noise results](#grafana-watcher-noise) |

## Reproduction

### Go-ethereum cgo

One oracle-only calibration and one run used go-ethereum
`849a9dfaabc9875c506b10bde7d0c64a3bfa26af`. The broker, timed driver and
product code came from `f02a6156378e851c19430993a54699fb5faa34d1`, which
includes #403, #411 and master at `f57af589`. Earlier attempts on
`76b4b43f`, `c66c626a` and `6e2d9f78` failed the performance criterion.
The final run passed all 14 cells and all 9 criteria. It ran as Linux amd64
under vcluster emulation with a six-CPU quota, 16 GiB limit and a 4096-file
descriptor limit. The results below use the original factors of 2 for time
and 1.5 for peak memory. The oracle and the limits are separate columns
because passing allows some overhead.

| Worst measurement | Private gopls | Limit | Candidate |
| --- | ---: | ---: | ---: |
| First correct answer (ms) | 23,747.5 | 47,496 | 25,848.4 |
| Warm definition p95 (ms) | 23.7 | 48 | 24.6 |
| Warm references p95 (ms) | 61.8 | 124 | 65.1 |
| Wrapper repair (ms) | 1,041.3 | 2,083 | 1,821.0 |
| Peak process tree (bytes) | 4,762,489,856 | 7,143,734,784 | 2,737,002,496 |

To repeat the build, check out the measured commit with Go 1.27.5 on
Linux amd64. Place the matching manifest and upstream license next to the
private gopls and run the following command with a prepared module cache.

```sh
python3 scripts/release.py build --version v0.0.0-acc.f02a6156 \
  --backend "$backend" --output "$dist"
```

The archive SHA-256 was `e36f76e4a870c7d7adebf850fd7f1d131bb53f414d8ff9896fa5150db83f83c7`.
The broker and backend digests are in the run's `inputs`. Use the
[driver commands](../../../docs/development.md) with the three prepared
scopes, their independent oracles and the analysis SDK Go 1.27.4. The
calibration recorded the tool digest and finished before the run began.

The measured run itself matched the selected file and package counts and
found zero selected checkout files under each of the three nested module
roots in all profiles. The boundary record summarizes that same run and
names its raw digest and driver digest. Each retained record includes its
raw source digest. The public copies replace local SDK, fixture, scratch and
missing compiler paths with logical names.

### Cilium vendored graph

The pinned Cilium checkout is `f4ab5c846a8efd6ed2685bb51d4674831ea1b4da`.
The broker and oracle ran on Linux ARM64 with eight CPU equivalents, 17 GiB
of container memory and Btrfs for the checkout and scratch paths. They were
built with Go 1.27.5. The frozen profile uses Go 1.27.4 to analyze the Linux
AMD64 graph with `CGO_ENABLED=0`, `-mod=vendor` and `osusergo`.

The first Btrfs verdict on `bd9470a` confirmed generated navigation,
worktree isolation, Kubernetes and AWS definitions, edit rebuilds, and
vendor manifest recovery. It failed cold attach (9.71 s against 8.08 s),
returned `permission_denied` for vendor origins excluded by the profile,
and failed the restart check because the driver reused an edit it had
already stored. Warm definition and reference p95 were 5.72 ms and 6.40 ms.
Peak PSS was 2.39 GB and vendor repair took 4.15 s. The earlier overlayfs
run stopped during warm queries and produced no verdict. The initial
calibration stopped before it could freeze a budget when a checkout named
`vendor` caused the oracle to omit workspace references.

The final verdict on `7df41bf` passed all 15 cells and 8 criteria. Every
measured metric also passed the first Btrfs budget. The clean worktree
restored 2,922 artifacts without type-checking a package after restart. An
unseen offline edit missed the store and type-checked again. When the vendor
manifest was broken, private gopls and the Go SDK confirmed the inconsistency
and the native attachment reported `workspace_load_failed`.

| Metric | Private gopls | goplsd | Final limit |
| --- | ---: | ---: | ---: |
| First correct answer | 4.11 s | 7.53 s | 8.22 s |
| Peak process-tree PSS | 3.25 GB | 1.80 GB | 4.88 GB |
| Vendor recovery | 4.06 s | 4.15 s | 8.13 s |
| Warm definition p95 | 71.22 ms | 5.89 ms | 143 ms |
| Warm references p95 | 146.97 ms | 7.51 ms | 294 ms |

The cold-and-warm navigation sample used 24.19 CPU seconds and had 0.91 GB
steady PSS, compared with 39.49 CPU seconds and 2.27 GB for private gopls.
To reproduce the archived build, use `7df41bf` with
`scripts/release.py build --version v0.0.0-acc.7df41bf` and the qualified
private backend. The Linux ARM64 archive SHA-256 is
`0497d0f190b99c02f75d84af510322f39c636356c93023a4b4c1569209e19fdb`.
Use the Cilium driver commands in [the development guide](../../../docs/development.md)
with separate oracle-only calibration and candidate verdict outputs.

### Grafana watcher-noise

The fixture is Grafana `560afb4f431b1979ec4d804a0e1be2ed48cc4090`.
The committed and filtered profiles select all 44 workspace modules. A third
profile selects the logger module alone. The runs used Linux amd64 under
emulation with six CPUs, 20 GiB of memory, and a 16,384-file descriptor limit.
Go 1.27.4 was the analysis SDK and Go 1.27.5 built the broker. The initial
calibration and both verdicts used overlayfs scratch worktrees and the
prepared checkout on Btrfs.

The initial broker came from `c3d889e601b4dfab7109a879795727498e932d70`.
Its archive digest was
`a3c538e95a402d55994f73d027ad825d0bd3dea12344d263c8b886c13a162869`.
The first verdict failed when workspace-wide native MCP diagnostics reached
the 30-second request deadline. The edit oracle was also blocked by a
nonzero exit from `gopls check`.

The second verdict used the same broker, oracle calibration, and frozen
budget with the file-scoped LSP diagnostics driver at
`0e45a4582c06adfee4efbab6750653a864f026d7`. It passed 12 of 13 cells.
The performance cell failed because the root edit took 40,767 ms to
recover against an 11,920 ms limit. The other four measured metrics
were within budget. The diagnostics, both filtering states, the idle
settle, and the artifact-store restart passed.

The first Btrfs verdict used broker `fde51c8d49738d4b27d6387fc4d9744f51dacdbb`,
archive `27043ebbaeb2aef9f5be4510a31738b63c5c94cf12e3ac84b1bd9ee2185a7942`,
and placed both the oracle and candidate scratch worktrees on Btrfs. It
passed the same 12 cells. The root edit recovered in 11,834 ms against a
limit of 11,726 ms. First answer was 22,542 ms, warm definition and references
p95 were 5.60 and 9.33 ms, and peak process-tree memory was 3,161,196,544
bytes. These four measurements were inside their limits.

The [next Btrfs verdict](grafana-btrfs-final-linux-amd64.json.gz) reported
13 passing cells under the original driver. Review found that the default
noise replay and both logger-save answers completed only after the burst.
This record preserves the measured performance and does not qualify the
stricter in-burst checks. The broker was built from
`d6c7755737d25c40040951101d20ad99ecbb8704` and its SHA-256 was
`37ee2a3dbd6b7a301eb1ee56cc3fb0998bc4b8ee875d9f40c9651a3c198bde8a`.
The archive SHA-256 was
`ce91b234a86abb17300c8a61de22e8c0bf1d665779b134024174e30e67f67bbf`.
The [budget](grafana-btrfs-final-budget-linux-amd64.json) binds that
broker to the original Btrfs calibration and identical limits before timing.

| Metric | Private gopls oracle | goplsd | Frozen limit |
| --- | ---: | ---: | ---: |
| First correct answer | 16,453 ms | 20,859 ms | 32,907 ms |
| Peak sampled process-tree memory | 9,423 MB | 3,113 MB | 14,135 MB |
| First correct answer after the root save | 5,863 ms | 10,571 ms | 11,726 ms |
| Warm definition p95 | 132.34 ms | 5.57 ms | 265 ms |
| Warm references p95 | 366.32 ms | 9.26 ms | 733 ms |

Review added an exact in-burst window to the driver. These Linux amd64
Btrfs diagnostics used the same 1,000 operations and edit positions with a
50 ms interval. Each ran only the cells needed to isolate the current failure.

| Diagnostic | Broker source | Result |
| --- | --- | --- |
| [Strict driver baseline](grafana-review-baseline-linux-amd64.json.gz) | `91f74999` | 21 `not_ready` refusals and zero complete passes during default noise. The filtered lane passed. Both saved-state checks missed their burst windows. |
| [Go input equivalence](grafana-review-semantic-linux-amd64.json.gz) | `993eb460` | Three complete default-noise passes, no refusals, and zero type checks. Both logger answers landed during the burst. The root pass ended at 15.46 s, after the next hold began. |
| [Saved-state batches](grafana-review-batches-linux-amd64.json.gz) | `993eb460` | The same root and logger query sets passed during the burst at 3.42 s and 2.78 s in the committed workspace. These are diagnostic timings. |

The [qualified verdict](grafana-review-verdict-linux-amd64.json.gz) passed
all 13 cells and all eight criteria. The default and filtered profiles
completed three and 84 matching single-request passes during the burst,
respectively, without type-checking unchanged packages. Root and logger
saves returned correct answers in both views before their burst windows
closed. The native diagnostic, generated-file, filtered-worktree, idle,
and artifact-store restart checks passed.

The broker source was `993eb460a6fa095ea50d23778cc2d6f02c5bc214`, the
archive SHA-256 was
`4494ffa6ae4562fc280e7e17e8c222254fa494f620d4923feace1b1b335f6fd9`,
and the broker SHA-256 was
`d746178f5832be089421bee891199461a4bf5b7c173474fa7bc70dfd86469f05`.
The driver came from `f27dc1f93e77d6ccd36c3cde3f5a098bb8f233ed`.
The [calibration](grafana-review-calibration-linux-amd64.json.gz) and
[budget](grafana-review-budget-linux-amd64.json) bind that broker to the
same 1,000 operations at 50 ms intervals. The candidate uses two indexed
batches for the 24 root-workspace save queries. Private gopls answers the
same queries through LSP. Both arms time from the atomic save until the
first complete correct pass. Cold and warm navigation use single requests.

| Metric | Private gopls oracle | goplsd | Frozen limit |
| --- | ---: | ---: | ---: |
| First correct answer | 16,294 ms | 20,150 ms | 32,588 ms |
| Peak sampled process-tree memory | 9,826 MB | 3,126 MB | 14,740 MB |
| First correct pass after the root save | 6,187 ms | 3,374 ms | 12,374 ms |
| Warm definition p95 | 128.65 ms | 5.69 ms | 258 ms |
| Warm references p95 | 354.73 ms | 9.46 ms | 710 ms |

After review tightened validation for `lineDirectives`, the
[confirmation on `3ef6f421`](grafana-review-vanished-entry-linux-amd64.json.gz)
exposed a scan race: an enumerated frontend file vanished before its stat or
read, and the request returned `unavailable_root`. The final broker reports
`not_ready` for that incomplete observation and keeps the configured root
checks. The regression reproduces the old refusal and passes after the fix.

The [final verdict](grafana-checkout-verdict-linux-amd64.json.gz) passed all
13 cells and all eight criteria on `d8014256cff7ab4f19ca5e0cdab650e41634d614`.
The archive SHA-256 was
`f6eb4ff9e4ca079fa67e08dac0fe0947cedd92b942f830a13d9bc550cf9a8283`
and the broker SHA-256 was
`d8ca92137f52aa3a8924ae337239b213db4f0ea046258ab4ec943c5d60ba52d5`.
The [final budget](grafana-checkout-budget-linux-amd64.json) binds the
same calibration, workload, and numerical limits to this broker. The
verdict again recorded three default and 84 filtered in-burst passes with
zero type checks. Committed-workspace root and logger recovery took 3,377
and 2,845 ms respectively, with both profile answers inside each window.
First answer took 20,251 ms, peak sampled process-tree memory was 3,150 MB,
and warm definition and references p95 were 5.62 and 8.92 ms.

Use the [Grafana driver commands](../../../docs/development.md) to prepare
the three pinned profile scopes and their independent oracles. In the final
broker checkout, build with Go 1.27.5 and
`scripts/release.py build --version v0.0.0-acc.d8014256 --backend "$backend" --output "$dist"`.
Use source `993eb460` and version `v0.0.0-acc.993eb460` for the first
strict verdict.
Set `$backend` to the private gopls executable with SHA-256
`ddb19e954eec111d895c970d6db6fff1d33635dc3b26776a3f145b08da3f079b`.
Keep its matching provenance file at `$backend.manifest.json`. Build the
older diagnostic archive with source `d6c77557` and version
`v0.0.0-acc.d6c77557`. For the qualified verdict, run the driver revision
above with `--noise-interval-ms 50`, Btrfs scratch worktrees in both arms,
and Go 1.27.4 for source analysis.

### Reproduce the idle macOS batch result

To check [#228](https://github.com/go-extras/goplsd/issues/228) from the
public records, run the following at the repository root with Python 3.12.
The gate uses the 40th and 76th sorted warm timings out of 80 per arm.
The raw driver's `warmP50Ms` averages the two middle samples. Compute both
ranks from the individual queries before taking the five paired ratios.

```sh
PYTHONPATH=scripts python3 - <<'PY'
from pathlib import Path
import gzip, json, statistics
from scale import semantic_digest
from scale_agent_worktrees_report import load

base = Path("research/qualification/results")
name = "ptah-batch-bbf181ce-darwin-arm64"
path = base / (name + ".json.gz")
raw = json.loads(gzip.decompress(path.read_bytes()))
oracle = json.loads(gzip.decompress((base / (name + "-oracle.json.gz")).read_bytes()))
_, arms, rows = load([path], 224)
assert arms == ["indexed-batch", "shared-gopls"] and raw["worktreeState"] == "diverged"
assert raw["roundsPerContext"] == 8 and raw["maxReferenceLoad1"] == 4.5
answers = [semantic_digest({k: a[k] for k in ("definition", "references")})
           for a in oracle["variants"]["identical"]["answers"]]
ratios = []
for r in range(5):
    cells = {}
    for mode, row in zip(arms[::(-1)**r], rows[2*r:2*r+2], strict=True):
        assert (row["repeat"], row["mode"]) == (r, mode) and "failure" not in row
        assert row["hostLoadBefore"][0] <= 4.5
        for first, warm in zip(row["initial"], row["warm"], strict=True):
            assert [x["answerSHA256"] for x in first["queries"]] == answers
            assert [x["answerSHA256"] for x in warm] == answers * 4
        cells[mode] = sorted(x["ms"] for client in row["warm"] for x in client)
    ratios.append([cells[arms[0]][i] / cells[arms[1]][i] for i in (39, 75)])
for q, values in zip(("p50", "p95"), zip(*ratios)):
    print(q, "%.2f%%" % (100 * statistics.median(values)))
    assert statistics.median(values) <= 1.10
PY
```

To repeat the workload, use the idle 18-core macOS arm64 host with Go
1.27.5. The measured checkout was `bbf181ceeca963dc7eeb20beb6c55b7684801e07`.
The four modified files and one new file per worktree are specified by
`diverged_worktrees`. The two arms use the prepared build and module caches,
a fresh gopls cache each time and no artifact store. The original run used
an offline mirror of the pinned Ptah source and dependencies. For a fresh
capture, prepare the same revision and dependencies, then capture the oracle
with the same backend that will serve the control. Use private temporary
paths outside the clean checkout.

```sh
set -eu
work=$(mktemp -d)
export GOTOOLCHAIN=local GOENV=off GOWORK=off
export GOPLSD_QUALIFICATION_MANIFEST="$PWD/research/qualification/shared-engine-ptah.json"
sdk_go=$(command -v go)
test "$("$sdk_go" env GOVERSION)" = go1.27.5
CGO_ENABLED=0 "$sdk_go" build -mod=readonly -trimpath -buildvcs=true -o "$work/goplsd" ./cmd/goplsd
python3 scripts/build-backend.py --output "$work/gopls"
python3 scripts/shared_index_oracle.py prepare ptah --go "$sdk_go" --prepared "$work/fixture"
python3 scripts/shared_index_oracle.py oracle ptah --go "$sdk_go" --prepared "$work/fixture" \
  --backend "$work/gopls" --backend-manifest "$work/gopls.manifest.json" --output "$work/oracle.json"
python3 scripts/scale_agent_worktrees_darwin.py ptah --go "$sdk_go" --prepared "$work/fixture" \
  --broker "$work/goplsd" --backend "$work/gopls" --manifest "$work/gopls.manifest.json" \
  --oracle "$work/oracle.json" --arms indexed-batch shared-gopls --worktree-state diverged \
  --contexts 10 --rounds 8 --repetitions 5 --max-reference-load1 4.5 --output "$work/raw.json"
```

### Rebuild the measured Tailscale broker

The candidate revision predates the rebase. To recover its exact tree,
take the product commits from [PR #389](https://github.com/go-extras/goplsd/pull/389)
and reverse [#387](https://github.com/go-extras/goplsd/pull/387), which
entered master after the measurement base. The tree check covers every
tracked path. The historical release stamps below come from the original
build. This reproduces the Linux amd64 broker and verifies the measured
driver file. It does not reconstruct the private backend or ZIP, rerun
the workload, or qualify later changes.

Run in a subshell with Go 1.27.5, Git and `shasum`. The commands print
the path of a new temporary directory and leave the sources and broker
there for inspection.

```sh
(
set -eu
work=$(mktemp -d)
echo "Rebuilding in $work"
cd "$work"
git init -q
git fetch --no-tags https://github.com/go-extras/goplsd.git refs/pull/389/head
git read-tree 9f406e2780994332bcc74c09ca35b447c6447432
change=53c6cf8d45401ab3d2520e6a3c4ef94c0b3b80cb
git diff --binary "$change^" "$change" | git apply --cached --reverse
test "$(git write-tree)" = a77bd0d0e823935bd0e7bb06bfad12825ab9f1a9
git checkout-index -a
git show 7c63464de438d634bf860ace61c265bcf2ea5fc0:scripts/acceptance_tailscale.py > driver.py
echo 'dc7e7876216601def65b91b89c40607cda46e8e0401bc9644ef3b4c3894a1a63  driver.py' | shasum -a 256 -c -

export GOOS=linux GOARCH=amd64 GOAMD64=v1 CGO_ENABLED=0
export GOTOOLCHAIN=local GOWORK=off GOENV=off GOFLAGS=-mod=readonly
test "$(go env GOVERSION)" = go1.27.5
pkg=github.com/go-extras/goplsd/internal/version
revision=3327d5b0f1cccf5448f42848cf1789c16fe4457c
stamp="-X $pkg.version=v0.0.0-acc.3327d5b -X $pkg.commit=$revision -X $pkg.date=2026-12-13T08:21:39Z"
go build -trimpath -buildvcs=false -ldflags "$stamp" -o broker ./cmd/goplsd
echo '903a47cfabc752ae5882cbefd5e733cc16fff6a79ba63cc1f0a207c1c0f6b3de  broker' | shasum -a 256 -c -
)
```

### Preparing and publishing measurements

A record that names local directories, such as an SDK or a per-profile
module cache, is published with one `--name-prefix DIRECTORY=NAME` per
directory. The directory itself appears as `<NAME>` and a path below it as
`<NAME>/rest`. A path that only starts with the same characters, such as
`DIRECTORY+other`, keeps its local form. The publisher stops on the private
paths it detects (absolute POSIX paths, Windows user profiles, `file://` and
`ssh://`), but it cannot recognize every local detail, so read the output
before publishing it.

First prepare the selected corpus and independent oracle as described in
[`docs/development.md`](../../../docs/development.md). Use fresh private raw
paths outside the repository. The placeholders below name the prepared fixture,
oracle, candidate broker, matched backend, backend sidecar, and Go executable.

The Darwin direct comparison is:

```sh
python3 scripts/scale_agent_worktrees_darwin.py ptah \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --arms indexed-batch shared-gopls independent-gopls \
  --repetitions 5 --rounds 8 --output "$private_raw"
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
python3 scripts/scale_agent_worktrees_report.py "$public_raw" \
  --summary "$summary" --figure "$figure"
```

The Linux direct comparison uses the cross-platform driver and natural PSS:

```sh
python3 scripts/scale_indexed_mcp.py ptah \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --arms indexed-batch shared-gopls --scenarios saved --contexts 10 \
  --repeats 5 --rounds 8 --extended --pss-by-role \
  --memory-settle-seconds 3 --shared-prepared-go-caches \
  --output "$private_raw"
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
python3 scripts/scale_indexed_report.py "$public_raw" --summary "$summary"
```

The second-corpus Linux rows use this same command with `x-tools`. Prepare the
fixture separately on each target filesystem; copying a prepared linked
worktree is invalid because its Git administrative files bind absolute physical
paths. The overlayfs row records `snapshotJournal: unsupported` and 80 complete
warm inventory scans per trial. The tmpfs row records
`snapshotJournal: eligible` and zero complete warm scans in every trial, which
is the retained-journal proof. Apply `CAP_SYS_PTRACE` (and the container
runtime's narrowly required process-inspection policy) when PSS is collected;
the reducer rejects missing steady-memory samples.

The test-inclusive comparison uses the same command with `--index-tests`,
`--arms indexed-batch independent-gopls`, and a test-inclusive oracle generated
with `shared_index_oracle.py --index-tests`. The observable edit row selects
`research/qualification/test-scope-corpus.json`, corpus
`x-tools-test-scope`, and `--save-variant testReference --contexts 1`.

The 10-to-11 workload records a ten-context-only control and identical,
function-body, and API-edit additions for both arms:

```sh
python3 scripts/scale_indexed_boundary.py "$corpus" \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --repeats 5 --output "$private_raw"
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
python3 scripts/scale_indexed_boundary_report.py "$public_raw" \
  --output "$summary"
```

For `golang/tools`, set the frozen overlay before preparation and every driver
invocation:

```sh
export GOPLSD_QUALIFICATION_MANIFEST=research/qualification/open-corpus.json
```

The sustained workload opens ten agents and one editor, closes and reopens all
agents, edits every worktree for at least two hours, idles for 15 minutes, and
then verifies every agent and the editor overlay:

```sh
python3 scripts/scale_indexed_churn.py "$corpus" \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --duration-seconds 7200 --idle-seconds 900 --output "$private_raw"
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
python3 scripts/scale_indexed_churn_report.py "$public_raw" \
  --output "$summary"
```

Individual operations use one file per operation and concurrency level so each
p95 has an unambiguous denominator:

```sh
python3 scripts/scale_indexed_mcp.py ptah \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --arms indexed-mcp shared-gopls --scenarios saved --contexts 10 \
  --operation "$operation" --rounds "$requests_per_agent" \
  --repeats 5 --extended --shared-prepared-go-caches \
  --output "$private_raw"
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
python3 scripts/scale_indexed_report.py "$public_raw" --summary "$summary"
```

Run the command separately for `definition` and `references`, with
`requests_per_agent` set first to `1` and then to `8`. The indexed arm and
shared-gopls arm use the same frozen oracle and saved source state.

The macOS regression control runs exact broker binaries sequentially on the
same internal APFS fixture. It alternates their order for five rounds, applies
the same 120-second service request budget to both builds, and stops before a
cell if system-wide descriptor headroom is too low:

```sh
ulimit -n 224
python3 scripts/scale_indexed_binary_ab.py ptah \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --baseline "$master_broker" --candidate "$candidate_broker" \
  --backend "$backend" --manifest "$backend_manifest" \
  --operation definition --contexts 10 --requests-per-agent 8 \
  --repeats 5 --service-request-timeout 120 --output "$private_raw"
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
python3 scripts/scale_indexed_binary_ab_report.py "$public_raw" \
  --output "$summary"
```

The focused counter control omits product-tree memory sampling. It warms ten
production indexed clients, snapshots service counters, sends exactly one
simultaneous definition request per worktree, and requires ten oracle-matching
answers plus ten checkout-proof attempts in every repeat:

```sh
python3 scripts/scale_indexed_proof_attempts.py ptah \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --operation definition --contexts 10 --repeats 5 \
  --output "$private_raw"
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
```

Cold-start cells use a fresh daemon and an empty isolated Go build cache while
reusing only the prepared offline module cache. Apply the requested CPU quota
outside the process, then run one cell for each corpus and quota. Omit
`--default-service-request-timeout` for the older explicit 120-second cells;
include it to prove that the ordinary 30-second request default does not shorten
the separate initialization budget:

```sh
python3 scripts/scale_indexed_cold_start.py "$corpus" \
  --prepared "$fixture" --oracle "$oracle" --go "$go" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --go-build-cache empty --default-service-request-timeout \
  --output "$private_raw"
python3 scripts/publish_qualification_evidence.py "$private_raw" \
  --output "$public_raw"
```

The timeout recovery probe uses the product's actual 120-second limit and a
client wait longer than that limit. Add `--retry`; use a CPU quota slow enough
for the first attach to cross 120 seconds. Do not restart the daemon between
attempts. The retained raw result records the first JSON-RPC error and the
verified second attempt.

Darwin reports complete product-tree physical footprint. Linux reports PSS.
These metrics are not interchangeable, so the reports compare candidates only
within a platform and workload.
