# Worktree demo

The demo replays two measured runs of one scenario side by side: one shared
gopls daemon on the left, goplsd on the right. Sixteen scripted agents work in
sixteen worktrees of [golang/tools](https://github.com/golang/tools) and ask
which code uses a symbol. No language model takes part, and no number in the
video is typed by hand.

![The replay at four times the speed](demo/replay.gif)

- [The replay in real time](https://github.com/go-extras/goplsd/releases/download/demo-2026-12-23/goplsd-demo.mp4), 89 seconds
- [The replay at four times the speed](https://github.com/go-extras/goplsd/releases/download/demo-2026-12-23/goplsd-demo-4x.mp4), 38 seconds
- [All recorded data](https://github.com/go-extras/goplsd/releases/download/demo-2026-12-23/goplsd-demo-data.tar.gz) and [checksums](https://github.com/go-extras/goplsd/releases/download/demo-2026-12-23/SHA256SUMS)

Issue [#281](https://github.com/go-extras/goplsd/issues/281) defines the goal.

## Result

Medians of five pairs on an Apple M5 Pro with 48 GiB and macOS 27.2.1, measured
on 2026-12-23 with goplsd at commit `7c7f5341` and unmodified gopls v0.25.0:

| | Shared gopls | goplsd | Ratio, with the range of the pairs |
| --- | ---: | ---: | --- |
| Whole scenario | 68.6 s | 63.1 s | 0.92 (0.91–0.92) |
| Processor time | 250 s | 155 s | 0.62 (0.61–0.65) |
| Peak memory | 3.90 GiB | 582 MiB | 0.15 (0.14–0.15) |
| Median answer | 35.8 ms | 56.8 ms | 1.58 (1.57–1.63) |
| 95% of the answers within | 94.6 ms | 75.4 ms | 0.80 (0.77–0.82) |
| Answers per second when all sixteen ask | 282 | 232 | 0.82 (0.80–0.83) |
| Most open files | 103 | 261 | 2.50 (2.12–2.95) |

Both sides gave the correct answer to all 14,865 tasks. An eleventh worktree
without a change, beside ten busy ones, added 5.7 s of processor time and
76 MiB to the shared gopls, and 1.7 s and 24 MiB to goplsd. Its first answer
came after 1.2 s from the shared gopls and after 0.5 s from goplsd. If the new
worktree has a change of its own, the shared gopls is faster: 1.2 s against
1.7 s. One pair and one control run were repeated, because other
processes had used the Mac. Both first attempts are in the data.

![Final screen](demo/summary.png)

## What is compared

| | Shared gopls | goplsd |
| --- | --- | --- |
| Program | Unmodified gopls v0.25.0 from the module proxy | The build under test |
| Processes | One `gopls serve` for all worktrees | One `goplsd serve` and one `goplsd mcp --indexed` launcher per worktree |
| Connection | One LSP session and one MCP endpoint per worktree | One MCP connection over standard input and output per worktree |
| Tool | `go_symbol_references` | `goplsd_index_references` |
| Answer | File and line of every place, including the declaration | File and exact range of every place, including the declaration |

The driver holds the LSP sessions of the shared daemon itself. In daily use
each editor or `gopls -remote` client is one more process, so the demo counts
less memory for the shared gopls than a real setup needs. The launchers of
goplsd are counted.

After an edit the driver sends `workspace/didChangeWatchedFiles` to the shared
gopls, as an editor does. goplsd gets no message and has to notice the saved
file itself.

The demo covers saved files and reference lookups only. It says nothing about
completion, unsaved buffers or other operations of a language server.

## Scenario

[research/demo/x-tools.json](../research/demo/x-tools.json) freezes the source
revision, the probes, the edits, the order of all 2,973 tasks, the
concurrency, the time limits and the idle limits of the host.

| Chapter | What happens |
| --- | --- |
| One worktree | The service starts, the first agent joins and repeats six lookups |
| Add worktrees | Agents 2 to 10 join one by one. Every active agent asks again after each join |
| Ten busy, one joins | Ten agents keep asking at a fixed rate while agent 11 joins |
| Edit one worktree | Ten agents keep asking. Worktree 3 gets a change in a function body and, five seconds later, a new caller. Its answer must change, and the answers of its neighbors must not |
| Change an API | Ten agents keep asking while worktree 5 changes an exported signature |
| Up to sixteen | Agents 12 to 16 join. Three of them bring their own change |
| All at once | All sixteen agents ask at the same time |

A step begins when the step before it has finished. In the three chapters with
a fixed rate the join and the edits also have a fixed time. A worktree counts
as ready when it has given its first correct answer.

[research/demo/smoke.json](../research/demo/smoke.json) is a small version
with a generated module, four worktrees and 49 tasks. It checks the tools, not
the performance.

### What the eleventh worktree adds

The replay cannot show the cost of one more worktree, because other work runs
at the same time. Separate control runs measure it. Each one starts a new
service, attaches ten worktrees, warms them with four rounds of lookups and
then lets them ask at a fixed rate for 20 seconds. Worktree 11 joins after four
seconds without a change, with the body edit or with the API change. In the
fourth control nobody joins. The added processor time, memory, open files and
disk traffic are the difference between a run with worktree 11 and the run of
the same repeat without it. The controls run three times on each side. If any
task of a control fails, that side gets no added cost for the case, and the
final screen shows the number of failed tasks.

## Correct answers

An independent gopls computes the expected places before the measured runs,
through LSP `textDocument/references` at the exact position of each symbol.
The result is frozen in `*.expected.json` next to the manifest. The new caller
must add a place, or the frozen file is refused, because an edit that changes
nothing cannot show a stale answer.

The driver compares every answer with the frozen one, and the reducer repeats
the comparison from the recorded answers. gopls names only file and line, so
its answers are compared as a list of lines. The ranges of goplsd are compared
in full. Every task ends in one of these states:

| State | Meaning |
| --- | --- |
| `ok` | The answer equals the frozen one |
| `stale` | The answer belongs to an earlier edit of the worktree |
| `foreign` | A place lies outside the worktree that asked |
| `wrong` | Any other difference |
| `refused` | The tool returned an error |
| `timeout` | No answer within the time limit |
| `transport` | The connection failed |
| `skipped` | The agent had no connection |

Failed tasks are not repeated. They stay in the counts and are shown in red.

## Measurement

`scripts/demo_run.py series` runs five pairs on one Mac. The two sides never
run at the same time, and the side that goes first alternates. Each run starts
with empty analysis caches. The Go module cache and build cache are warm and
shared by both sides.

Before each run the driver waits until the host is idle: other processes use
at most one core for a minute, the load average is at most 4, at least 30% of
memory is free, and the Mac has mains power and no thermal warning. If other
processes use more than 1.5 cores on average during a run, or if their use is
not known, the pair or the control is repeated. The first attempt stays in the
results with its reason.

Only one driver can use a work directory at a time. A driver that is stopped
with `SIGTERM` or Ctrl-C stops its services, removes its worktrees and keeps
the record of the unfinished run. If the driver was killed, the next command
that creates worktrees does this cleanup first.

The collector reads the counters of the product's process tree every 250 ms.

| Value | Source |
| --- | --- |
| Processor | User and system time of the process tree. One core at full use is 1.0. The live value is the mean of the last second |
| Memory | Physical footprint, as in Activity Monitor, summed over the tree. This is not the sum of resident sizes |
| Open files | Descriptors of the tree |
| Disk | Bytes that the processes read from and wrote to disk. A child process that lives for less than one sample can be missed |
| Time to each answer | From sending the request to reading the complete answer, as the client sees it |

The time and processor use of the driver are recorded separately. If a value
could not be read, the report says why and does not write zero.

Percentiles use the nearest rank over correct answers. The report gives their
number next to them.

## The video

The replay shows one pair: the one whose ratio of total times is closest to
the median of all pairs, or the earlier one on a tie. One clock drives both
halves. The side that finishes first stops its stopwatch and waits. Both
halves always play at the same speed, and the speed is written on the screen.
The final screen shows medians and ranges over all pairs.

| Time | Content |
| --- | --- |
| 5 seconds | The two sides, the task and the host |
| Replay | The seven chapters. Each half has the worktrees, the current request, memory, processor use, the time to each answer, and counters |
| 1.5 seconds | The last measured moment |
| 14 seconds | Totals, memory by number of worktrees, time until a new worktree has its first answer, the counts of correct answers, and what worktree 11 adds |

Large numbers with a chart below them were easier to read than numbers or
charts alone, so memory and processor use have both. The charts of the two
halves have the same scale. The time to each answer has a logarithmic scale
because a first answer takes much longer than a repeated one.

`goplsd-demo.mp4` plays at the smallest whole speed that keeps the replay
under 150 seconds. If that is not real time, `goplsd-demo-full.mp4` is the same
replay in real time. The published replay is short enough for real time, and
`goplsd-demo-4x.mp4` is an additional faster copy.

## Reproduce it

Requirements: a Mac, Python 3.12 or later, git, ffmpeg with libx264, the pinned Go
SDK, and a goplsd build. The first step needs the network. The measured runs
are offline.

```sh
python3 scripts/demo_run.py all \
  --manifest research/demo/x-tools.json \
  --work ~/goplsd-demo/work \
  --go "$(go env GOROOT)/bin/go" \
  --goplsd ./bin/goplsd \
  --output ~/goplsd-demo/result
```

The command prepares the sources, installs gopls, checks the frozen answers,
measures the pairs and the controls, writes `report.json` and `film.json`, renders the videos
and lists the checksums of all files. Try it with
`research/demo/smoke.json` first, which takes about a minute after the
caches are warm.

To draw the video again from published data, without a measurement:

```sh
cd research/demo/render
go run . --film /path/to/film.json --speed 4 --output /tmp/goplsd-demo.mp4
```

A frame depends only on the data and its time. The program prints the SHA-256
of all raw frames. Without `--output` it needs no ffmpeg and prints only that
value. `videos.json` has the values of the published videos, one for arm64 and
one for amd64: the two processors round differently, and a few color values of
a frame differ by one. Two Macs with arm64 gave the same value, and the one for
amd64 comes from Linux. The MP4 file itself can differ between versions of
ffmpeg.

The renderer uses the Go fonts, which come with `golang.org/x/image` under a
BSD license. The sources of golang/tools have a BSD license too.
