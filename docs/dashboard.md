# Live dashboard

The dashboard is a local web page that shows what the running service does:
which projects it has analyzed, what the connected clients share, and which
limits are close. It only reads. It cannot change a project, a context or a
setting.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="dashboard/overview-dark.png">
  <img alt="Five clients use three checkouts of two projects through one shared engine. A third project has not been opened. Below, processor use, memory and open files share one time axis." src="dashboard/overview-light.png">
</picture>

## Open and close it

```sh
goplsd dashboard --open
```

The command prints a link and opens it in the default browser. Without `--open`
it only prints the link. Each link works once. Run the command again for
another window or after the browser session is lost.

Close the page to end it. The command stops reading the service within 90
seconds and exits after five minutes without a page. `Ctrl+C` stops it at once.

Use the same `--runtime-dir` as the service if it does not run in the default
place. The command needs a service from the same build. An older service does
not report the data, and the page says so.

## What it shows

- The sentence at the top counts analyzed projects, clients and open checkouts,
  and says whether anything needs attention.
- **Who uses what** draws clients, the checkouts they opened, and the engine
  behind them. Several clients of one checkout meet at one point. An editor has
  a point of its own, because its unsaved files are separate, but it uses the
  same engine. A line turns dark while its checkout answers requests. If a
  checkout has several clients, only the line to the engine changes: the
  service does not report which client asked. Select anything to see
  its details and to isolate it. The list shows the same data in sortable
  columns, and replaces the drawing in a narrow window.
- **Over time** aligns processor use, memory, open files and requests on one
  time axis. Point at it to read all values at one moment, and select a moment
  to see what else happened within five seconds of it. The page reports what
  overlapped. It does not claim a cause.
- **Limits** compares each limit with what counts against it. **Processes**
  separates the service from gopls backends and from the Go and Git commands
  that it runs.
- **Shared work** counts package loads, checks and reuse since the service
  started. These belong to the whole service and are never split between
  projects.

A project is in one of these states:

| State | Meaning |
| --- | --- |
| Not opened yet | It is registered, but no client has asked for it since the service started. |
| Loading | Its first analysis or a recovery is running. |
| Up to date | It is analyzed, and no newer files are known. |
| Changed since analysis | Files changed. The next request analyzes them. |
| Failed | The last attempt failed. The details name the reason and a remedy. |
| Released | It was analyzed earlier and holds no analysis now. |
| Folder unavailable | The registered folder cannot be read. |

This recording adds two agents, an editor and a second worktree, isolates one
project, then inspects a processor spike. The projects are made up.

![Clients connect one by one and share an engine; then a spike on the timeline is selected](dashboard/sharing.gif)

## How to read the numbers

The page samples the service once a second while it is visible and every five
seconds in the background. It keeps up to 3,600 samples and 500 changes in the
memory of the dashboard command. A shaded area marks a time without samples,
and a red line marks a restart of the service, when its counters begin at zero.

- Memory is the physical footprint on macOS, the resident set size on Linux and
  private memory on Windows. The Go heap is reported separately and is already
  part of the service's memory.
- CPU time of Go and Git commands arrives when a command finishes, so a long
  command appears as one peak at its end. Memory and open files count the
  commands running at the moment of the sample.
- Watched patterns and system watches are not open files. A watch costs a file
  descriptor only where the platform needs one, and then the open file count
  contains it.
- "Files open on this computer" covers every program. A warning about it states
  how many of them goplsd holds.
- "Not available" and "n/a" mean that the platform does not report the value.
  Windows has no system-wide file table or per-process file limit to show, and
  does not list the commands that are running.

`goplsd status --json` contains the same measurements. See
[Diagnostics and access boundary](runtime.md#diagnostics-and-access-boundary).

## Warnings

| Warning | What to do |
| --- | --- |
| A checkout is close to its inventory limit, or has too many files | The text names the largest directories if the limit was exceeded. Exclude large directories without Go code with `directoryFilters`, or raise `goplsd serve --max-files` or `--max-inventory-bytes`. |
| The computer is running out of open files | The text separates goplsd from other programs. If most files are not goplsd's, look for their owner with `lsof` first. |
| Linux allows no more file watches | Raise `fs.inotify.max_user_watches` and `fs.fanotify.max_user_marks`, or close other programs of the user that watch many files. |
| The service is close to its own file limit | Close idle clients, or start the service with a higher `ulimit -n`. |
| The folder of a project cannot be read | Reconnect its disk or restore the folder, or remove the project with `goplsd project remove`. |
| No more checkouts can be opened | Close clients, or raise `--max-contexts`. |
| Requests are waiting for a free slot | It passes after a burst. Otherwise look for a long load on the timeline. |
| A checkout is still loading after 30 seconds | Look for an access prompt, a slow disk or a waiting Go command. `goplsd doctor --root PATH` checks the workspace. |

Warnings about a limit appear at 80% and turn critical at 95%.

## Access and privacy

The page is served on a random port of `127.0.0.1` by the `goplsd dashboard`
process, which runs only while you use it. The service itself opens no port.
The command reads the service over the same owner-checked local connection as
`goplsd status`.

- The link carries a random one-time code after `#`, which browsers do not send
  to servers. The page exchanges it for a token that stays in its tab. With
  `--open`, the browser gets the link through a private temporary file, so that
  the code is not visible in the process list. The file is removed after use.
- Requests from other sites, other local ports and other host names are
  refused. The page loads nothing from the internet.
- Project folders are hidden. Add `--include-paths` to show them. Project,
  checkout and branch names, editor names and generated IDs are always visible,
  so check a screenshot before you share it.
- The page never contains source code, environment values, credentials, editor
  attachment handles or service logs.

Watching keeps nothing alive. A sample does not open a project, refresh an
index, extend an idle period or prevent an eviction.

## What watching costs

Three clients searched a twelve-package module in two worktrees, each waiting
0.1 seconds between requests. After a warm-up, blocks with the view closed and
open alternated: five of each for 30 seconds on Linux, and three of each for
20 seconds on macOS. The table shows medians.

| | Linux, closed | Linux, open | macOS, closed | macOS, open |
| --- | ---: | ---: | ---: | ---: |
| Service, cores under load | 0.131 | 0.134 | 0.257 | 0.241 |
| Service, cores with no requests | 0.0004 | 0.0035 | 0.003 | 0.005 |
| Service, open files | 21 | 21 | 16 | 16 |
| Request p50, ms | 13.8 | 14.0 | 112 | 124 |
| Request p95, ms | 16.3 | 16.7 | 241 | 212 |
| Dashboard process, cores | | 0.0027 | | 0.0025 |
| Dashboard process, memory | | 47 MiB | | 38 MiB |
| Dashboard process, open files | | 7 | | 7 |
| Samples per second | | 1.0 | | 1.0 |

The Linux host was idle, with 6 cores and Ubuntu 24.04. An open view added about
0.003 cores to the service there. The five open blocks had a median p50 0.25 ms
above that of the closed ones, and the two ranges overlap: 13.8 to 14.1 ms
against 13.7 to 14.2 ms.

The Mac, with Apple silicon, was busy with other work and had a load average
between 11 and 53. Its latency differences point in opposite directions and are
within that noise, so they do not show an effect of the view.

After ten more views were opened and closed, the service had the same number of
goroutines and open files as before on both systems. With a view open and all
clients gone, every checkout was still released.
