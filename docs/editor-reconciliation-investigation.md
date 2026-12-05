# Editor reconciliation stage attribution

## Native progress callback

The follow-up for [#117](https://github.com/go-extras/goplsd/issues/117) reproduced
eight timeouts during 1,040 verified edits in the retained five-minute Linux
workload. An instrumented build of the `.2` backend recorded the JSON-RPC queue
and native change-handler stages. A goroutine sample during a stall showed
`didModifyFiles` waiting in `progress.Tracker.Start` for the editor to answer
`window/workDoneProgress/create`. The harness enables verbose work-done progress
and services editor callbacks when it queries the overlay, about every 30 seconds.
An editor that delays this optional callback can hold the native request queue.

In one observed timeout, the watched-file handler entered the LSP queue within
0.15 ms and stayed between the watcher wake-up and directory expansion for
29,768.66 ms. The snapshot clone then took 1.04 ms and the entire native fence
took 29,770 ms. The sampled stack attributes the long interval to waiting for
progress registration before processing the disk update. Loading and type
checking did not dominate that observed request.

The `.3` backend reports watched-file progress asynchronously for managed
sessions. It admits one outstanding report per session and cancels that report
when the session shuts down. Saved-file invalidation, semantic diagnostics,
and the ordering fence continue to run. The native regression holds progress
registration open, verifies a real definition from an unsaved overlay after its
target moves on disk, and exercises 16 additional watched-file notifications
with one outstanding progress request. A second regression shuts down the
session with the registration unanswered.

## Result

The 30-second eager editor reconciliation timeout is not caused by the
worktree inventory scan or by waiting for goplsd's editor lane. It is consumed
by the native synchronization fence that follows
`workspace/didChangeWatchedFiles`.

`internal/editor.session.pollRefresh` now records exclusive elapsed time for
the initial worktree observation, editor-lane wait, native notification write,
native fence, and final observation. A warning also records both the stage at
which the deadline became visible and the stage that consumed the most time.
Ordinary successful saves do not add one log record per edit: only successful
reconciliations slower than one second are recorded, while every timeout
remains visible.

## Bounded reproducer

The reproducer used the fixed public `golang/tools` corpus at revision
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`, Go 1.27.4, and the pinned
`v0.24.0-goplsd.2` backend. It opened ten indexed agents in ten linked
worktrees plus one ordinary editor session with an unsaved overlay. The driver
then saved source continuously across all ten worktrees for five minutes and
finished by querying both every agent and the editor overlay.

| Platform | Logical CPUs | Filesystem | Verified agent edits | Changed editor reconciliations | Timeouts | Worktree observation | Editor lane wait | Native fence | Final observation | Overlay after the run |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| macOS arm64 | 11 | APFS | 1,870 | 9 | 7 | 72–198 ms | 0 ms | 56–29,926 ms | 0–77 ms | 23.00 ms |
| Linux amd64 | 6 | overlayfs | 711 | 11 | 8 | 142–364 ms | 0 ms | 129–29,840 ms | 0–289 ms | 455.31 ms |

All seven macOS timeouts had a native-fence duration between 29,800 and
29,926 ms. Initial observation took 72–198 ms and editor-lane wait was zero in
every timeout. Three warnings reached the final observation before the
deadline became visible, but their preceding fence had already consumed
29,803–29,886 ms. The explicit `dominantStage` field therefore reports
`native_fence` and avoids misreading the last active stage as the source of the
delay.

The macOS run completed without a harness or semantic failure. All 1,870
indexed responses used strictly newer accepted generations, and the unsaved
editor definition remained available after the timeout sequence. All eight
Linux timeouts had `dominantStage=native_fence`: the fence took
29,634–29,840 ms, initial observation took 157–363 ms, editor-lane wait was
zero, and the notification write took 0–4 ms. That run also completed without
a harness or semantic failure; all 711 indexed responses advanced to a newer
accepted generation and the unsaved editor overlay survived. The Linux row
uses the same source, corpus, workload, and backend protocol. Its container
granted process-inspection access only so the existing harness could collect
PSS from descendants; this did not change the reconciliation stage timing.

The private trace logs were reduced to
[`editor-reconciliation-stages.json`](../research/qualification/results/editor-reconciliation-stages.json).
The reduced artifact contains no paths, hostnames, logins, endpoint names, or
repository text.

## Why the fence is the expensive stage

The notification write itself completes in zero to a few milliseconds. The
following `gopls/sessions` request is used as an ordering fence. In gopls
v0.24.0, `jsonrpc2.AsyncHandler` starts each request in a goroutine but does
not allow it to begin until the preceding request or notification releases
the queue. Consequently, the fence measures the time until the preceding
`workspace/didChangeWatchedFiles` handler has completed and the sessions
request can reply. It is not a network round trip and it is not evidence that
the trivial sessions handler is intrinsically slow.

The observed production path is:

```text
worktree observation (tens to hundreds of milliseconds)
    -> editor lane (no measured wait)
    -> didChangeWatchedFiles write (zero to a few milliseconds)
    -> gopls serialized change processing / sessions fence (up to 30 seconds)
    -> final worktree observation (tens of milliseconds)
```

This finding does not authorize removing the fence. Without an explicit
backend acknowledgement, publishing the new inventory before gopls has
incorporated the saved change could return a stale semantic result. Any future
latency change belongs to the backend synchronization contract and must retain
editor overlays and per-request saved-file freshness.

## Reproduction

Prepare the public corpus and oracle as described in
[`development.md`](development.md), then run an instrumented broker:

```sh
export GOPLSD_QUALIFICATION_MANIFEST=research/qualification/open-corpus.json
python3 scripts/scale_indexed_churn.py x-tools \
  --prepared "$fixture" --oracle "$oracle" \
  --broker "$broker" --backend "$backend" --manifest "$backend_manifest" \
  --go "$go" --duration-seconds 300 --idle-seconds 5 \
  --edit-interval-seconds 0 --memory-interval-seconds 30 \
  --flush-interval-seconds 10 --settle-seconds 0 \
  --memory-samples 2 --memory-sample-spacing 1 \
  --close-settle-seconds 1 --trace-log "$trace" \
  --editor-log "$editor_log" --output "$raw" --smoke
```

The five-minute run is a bounded diagnostic, not the two-hour retention
qualification. It deliberately removes the one-second edit pacing to make the
queueing failure repeatable. Heavy profiling was not enabled, and the stage
timers use the ordinary production calls.

## Regression coverage

The deterministic regression stalls the native fence after a real saved-file
change. It verifies that the warning names both `stage=native_fence` and
`dominantStage=native_fence`, while the editor session remains live and the
unsaved overlay retains its version and bytes. The existing slow-observation
regression separately verifies `stage=worktree_observation` and retry after a
timed-out scan.
