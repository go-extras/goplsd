# Adding the eleventh x/tools worktree on Linux

## Before the change

The [x/tools workload](../../open-corpus.json) uses commit 1f9922d1. The Linux amd64 run used the #492 build at 022ce56c with the fork at 6f2b16b09. The Go 1.27.5 build used locally prepared copies of the dependencies. Each trial started below the load limit of 1.5. All 40 observations had the expected answers, including the ten background worktrees.

The CPU ratio measures how much more CPU the whole process tree used to handle the eleventh worktree. Subtract the ten-only control from the same arm in the same round. Divide the engine increment by the shared gopls increment. The gate uses the median of those five ratios. The absolute columns are separate medians, so dividing them need not reproduce the ratio.

| Worktree 11 | Engine CPU (s) | Shared gopls CPU (s) | Paired CPU ratio | CPU limit | CPU result | First answer ratio | First answer limit |
| --- | ---: | ---: | ---: | ---: | --- | ---: | ---: |
| Identical | 2.36 | 3.41 | 0.7390 | 0.50 | FAIL | 0.9014 | 1.10 |
| Function body | 2.50 | 3.55 | 0.7042 | 0.50 | FAIL | 0.8626 | 1.10 |
| Exported API | 2.42 | 3.62 | 0.6732 | 1.00 | PASS | 0.8705 | 1.10 |

All five identical trials added 84 syntax checks each. Each trial with an edit added 121. These are process-wide counters during the timed window, which also includes the ten background requests.

The [raw observations](linux-amd64/boundary-x-tools.json.gz) have SHA-256 `1117a230e40fa29ca5f45376b3d05185a3ad0d667127bd1b6f5d2b4131fc6bd9` after decompression. The [summary](linux-amd64/boundary-x-tools-summary.json) uses the [frozen answers](linux-amd64/x-tools-oracle.json.gz) and [backend manifest](linux-amd64/backend.json). The original command exited successfully despite the two CPU misses. Rechecking the same bytes with #515 added the overall FAIL result and returned exit code 1. All the individual values stayed the same.
