# Changelog

Notable changes in each published goplsd release. The
[`Publish qualified release`](.github/workflows/release.yml) workflow copies
the section of the released version into the GitHub release, so each section
must stand on its own and use absolute links.

Versions before 1.0.0 follow the initial-development rule of semantic
versioning: a minor version may change commands, flags, or protocol details.

## v0.1.1 - 2026-12-05

Second release of goplsd, a per-user service that shares Go code intelligence
across projects, Git worktrees, editors, and AI agents. It adds a Linux arm64
archive and an opt-in index of Go test files, and it removes the wait after a
saved edit in `goplsd mcp`. The description of the product and its measured
results is in the
[v0.1.0 release notes](https://github.com/go-extras/goplsd/releases/tag/v0.1.0).

### Changed since v0.1.0

- A Linux arm64 archive. The release has five archives: Linux amd64 and arm64,
  macOS amd64 and arm64, and Windows amd64. The new target passes the same
  native gates and the same 900-second sustained workload as the others.
- `goplsd mcp` keeps its gopls session across saved edits. In v0.1.0 a saved
  source change rebuilt the session, and the first query after it waited for a
  workspace load. In the goplsd repository on macOS arm64 that query took 1.0
  to 1.6 seconds with v0.1.0 and 0.2 to 0.35 seconds with this change, against
  about 0.2 seconds for a warm query. Each query found the function that the
  edit had just added.
- The index can include Go tests. A profile with `"indexTests": true` indexes
  test files, internal test packages and external `_test` packages. The
  default profile is unchanged and excludes them. Every indexed result now
  carries a `scope` object that says whether tests are covered. The index
  with tests is larger: for ten worktrees of `golang/tools` on macOS arm64 it
  used 143 to 155 MiB against 97 to 110 MiB without tests. On Linux amd64 it
  used 193 MiB against 4,327 MiB for ten gopls processes that saw the same
  test files. The first correct answer after a saved edit to a test file took
  230 ms against 128 ms for direct gopls. See the
  [report](https://github.com/go-extras/goplsd/blob/master/docs/indexed-test-variants.md).
- The quick start in the README was corrected after it was run as written
  against v0.1.0. It starts the service with `--max-contexts 12`, gives an
  agent the indexed MCP entry only, and registers that entry with
  `--scope user` so that it is available in every worktree.

### Known limits

- The archives are unsigned and the macOS binaries are not notarized. Verify
  the SHA-256 digest before use. See the
  [installation guide](https://github.com/go-extras/goplsd/blob/master/docs/install.md).
- The indexed path covers one module with `GOWORK=off` and `CGO_ENABLED=0`,
  saved files only, and definition and references queries only. Test files
  are indexed only by a profile with `"indexTests": true`. Diagnostics,
  refactoring, and unsaved editor buffers need ordinary `goplsd mcp` or an
  explicit editor attachment.
- References to methods are often refused by the index. It answers only when
  it can decide interface correspondence exactly; the refusal is explicit, and
  `goplsd mcp` answers the same query.
- A single warm definition lookup can be faster through direct gopls than
  through the indexed path. The indexed path is built for many agents and
  batched lookups.
- A file counts as unchanged when its modification time and size match; files
  younger than two seconds are read again. An edit that restores both the old
  modification time and the old size is not detected.
- The service keeps eight contexts unless it is started with
  `--max-contexts`. A context is one MCP entry in one worktree, shared by the
  agents that start that entry there. At the limit the service closes a
  context that no agent is attached to, and refuses a further entry with
  `overloaded` when every context is in use. Indexed entries and native gopls
  sessions share this one limit, so raising it for many indexed agents also
  allows as many gopls sessions. Editor sessions are counted separately
  against the same number.
- An agent that attaches plain `goplsd mcp` holds a gopls session for its
  worktree while it runs. The memory result applies to agents that attach the
  indexed entry only.
- The index lives in memory. The first indexed attach after a daemon start
  builds it, which took 5 to 40 seconds in the measured cold starts and can
  take longer on a slow machine. That attach is limited to 120 seconds. A
  build that takes longer returns a retryable `timeout`: keep the service
  running and attach again. In the one measured case the second attempt took
  21 seconds.

## v0.1.0 - 2026-12-05

First published release of goplsd, a per-user service that shares Go code
intelligence across projects, Git worktrees, editors, and AI agents.

### What is included

- A broker (`goplsd serve`, or an optional per-user service) that registers
  projects, discovers their Git worktrees, and keeps one warm analysis context
  per checkout and build profile.
- `goplsd mcp`: the native gopls MCP tools over stdio. Agents that work in the
  same checkout share one context instead of starting a language server each.
- `goplsd mcp --indexed`: an opt-in saved-file path for several agents in
  related worktrees. It answers definition and references queries from a
  shared in-memory index and offers `goplsd_index_batch` for related lookups.
- `goplsd lsp`: an editor forwarding command. Each editor keeps its own LSP
  session and unsaved buffers; an agent can attach to one editor session
  explicitly.
- `goplsd daemon install|start|stop|update|rollback|uninstall`: a per-user
  login service on macOS (LaunchAgent), Linux (systemd user unit), and Windows
  (Task Scheduler), with verified staging and rollback.
- Reproducible archives for Linux amd64, macOS amd64 and arm64, and Windows
  amd64. Each archive contains `goplsd` and the pinned private build of
  gopls v0.24.0 that the service requires.

### Measured results

Ten agents in ten linked worktrees of one large Go repository, compared with
one shared gopls daemon serving the same ten worktrees:

- Steady memory: 475 MiB instead of 10,640 MiB on macOS arm64, and 485 MiB
  instead of 12,165 MiB on Linux arm64.
- Attaching all ten agents: 37 s instead of 128 s on macOS, and 8 s instead
  of 47 s on Linux.
- CPU to admit an eleventh identical worktree: 3.4 s instead of 35.8 s on
  macOS, and 0.5 s instead of 44.4 s on Linux.
- A definition plus its references, p95: 419 ms instead of 664 ms on macOS,
  and 29 ms instead of 1,323 ms on Linux.

These are results of `goplsd mcp --indexed`. Plain `goplsd mcp` keeps one
gopls session per checkout and uses about as much memory as one shared gopls
daemon.

On the public `golang/tools` corpus, two hours of continuous edits with one
editor and ten agents (more than 6,300 edits on each platform) returned no
incorrect answer. Memory after a 15-minute idle was below its starting value
on both platforms.

The complete tables, the second public corpus (`golang/tools`), raw data, and
reproduction commands are in the
[indexed acceptance report](https://github.com/go-extras/goplsd/blob/master/docs/indexed-agent-acceptance.md).

### Known limits

- The archives are unsigned and the macOS binaries are not notarized. Verify
  the SHA-256 digest before use. See the
  [installation guide](https://github.com/go-extras/goplsd/blob/master/docs/install.md).
- The indexed path covers one module with `GOWORK=off` and `CGO_ENABLED=0`,
  saved files only, and definition and references queries only. Diagnostics,
  refactoring, and unsaved editor buffers need ordinary `goplsd mcp` or an
  explicit editor attachment.
- References to methods are often refused by the index. It answers only when
  it can decide interface correspondence exactly; the refusal is explicit, and
  `goplsd mcp` answers the same query.
- A single warm definition lookup can be faster through direct gopls than
  through the indexed path. The indexed path is built for many agents and
  batched lookups.
- With `goplsd mcp`, a saved edit rebuilds the gopls session of that checkout,
  so the first query after an edit waits for a workspace load.
- A file counts as unchanged when its modification time and size match; files
  younger than two seconds are read again. An edit that restores both the old
  modification time and the old size is not detected.
- The service keeps eight contexts unless it is started with
  `--max-contexts`. A context is one MCP entry in one worktree, shared by the
  agents that start that entry there. At the limit the service closes a
  context that no agent is attached to, and refuses a further entry with
  `overloaded` when every context is in use. Indexed entries and native gopls
  sessions share this one limit, so raising it for many indexed agents also
  allows as many gopls sessions. Editor sessions are counted separately
  against the same number.
- An agent that attaches plain `goplsd mcp` holds a gopls session for its
  worktree while it runs. The memory result applies to agents that attach the
  indexed entry only.
- The index lives in memory. The first indexed attach after a daemon start
  builds it, which took 5 to 40 seconds in the measured cold starts and can
  take longer on a slow machine. That attach is limited to 120 seconds. A
  build that takes longer returns a retryable `timeout`: keep the service
  running and attach again. In the one measured case the second attempt took
  21 seconds.

The detailed behavior notes are in the
[release notes](https://github.com/go-extras/goplsd/blob/master/docs/release-notes.md).
