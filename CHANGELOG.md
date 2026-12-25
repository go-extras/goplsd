# Changelog

Notable changes in each published goplsd release. The
[`Publish qualified release`](.github/workflows/release.yml) workflow copies
the section of the released version into the GitHub release, so each section
must stand on its own and use absolute links.

Versions before 1.0.0 follow the initial-development rule of semantic
versioning: a minor version may change commands, flags, or protocol details.

## Unreleased

- goplsd loads a registered project or a new worktree of it when an agent with the
  plugin first reads its Go files. The first question then rarely waits for the
  load.
- `goplsd query` answers questions about Go code in a shell line, for example
  `goplsd query Lease.Release store.go:120` or `goplsd query --refs Open`. The
  reminder of the plugin now names this command. See the
  [guide](https://github.com/go-extras/goplsd/blob/master/docs/ai-clients.md#ask-in-a-shell-line).
- The plugin tells each new session and each subagent in a Go project about
  `goplsd query`, also after a compaction. In Codex it names `go_query`.
- For a package that is too large for one answer, `go_symbol_source` lists the
  names in all of its files. Before, it left out the declarations of the last files.
- If up to eight declarations have a name, `go_symbol_references` shows the
  references of each one. Before, the agent had to ask again.
- `go_query` also shows the callers and callees of lines with several functions,
  such as `lease.go:20-200`. Before, this was an error.
- On a busy machine, a new session or command waits longer for a project that is
  already loaded. Before, it got a partial answer after five seconds, with the note
  that the project is still loading.
- While a project loads, the agent also gets references, callers and callees, found
  by name in the source files.

## v0.2.0 - 2026-12-25

An agent now gets all Go tools from one shared service, in every worktree of
every project, with one plugin or one MCP entry. The
[quick start](https://github.com/go-extras/goplsd#quick-start) needs a few
commands.

### For agents

- A plugin for Claude Code and Codex. It has the MCP server and a reminder when
  the agent searches Go code with `grep`, `rg` or `sed`. In Claude Code the agent
  also sees the compiler errors after each edit. See the
  [guide for AI clients](https://github.com/go-extras/goplsd/blob/master/docs/ai-clients.md).
- `goplsd mcp --auto-project --multi --resilient` registers the project in which
  the agent starts, connects at once and loads the project in the background.
  Until it is loaded, questions about names, packages and files get a partial
  answer from the source files. The connection survives a restart or an update of
  the service.
- `go_query` answers several questions in one call: the code, the uses and the
  callers of symbols, the declarations of files and packages, and the API of
  dependencies.
- `dir` in a call asks about another worktree or project. A new worktree or clone
  is registered on its own, and the registration goes away with its directory.
- `go_symbol_source` shows declarations by name or by a place such as
  `cli.go:133`, and lists what a file or a package declares. `go_symbol_references` takes several names.
  `go_call_hierarchy` finds the paths between two functions. If a name does not
  exist, the answer lists similar ones.
- Answers are shorter. They name files relative to the project, and they say what
  the build leaves out, such as files for another platform.
- `goplsd lsp --auto-project` serves one language client from all checkouts.

### Service

- gopls v0.25.0 runs inside goplsd. Worktrees share type-checked packages and
  analysis results. In a test with four copies of the goplsd repository, a further
  copy added 57 MiB of heap, and 210 MiB without sharing.
- A saved edit no longer rebuilds the gopls session. In v0.1.0 the first query
  after an edit waited for a workspace load.
- In a container that denies fanotify, which is Docker's default, goplsd no longer
  compares all files of a checkout for each request. It relies on the inotify
  watches of the directories and compares the files at most every five seconds.
- `goplsd dashboard --open` shows projects, clients and limits in the browser.
- One broken package or another checkout inside the project no longer prevents a
  project from loading. Refusals name the reason.
- `goplsd COMMAND --help` lists the flags of a command.
- The login service runs with the priority of an ordinary program. On macOS it
  keeps its permission for folders and volumes across updates.

### Shared index

- `goplsd mcp --indexed` also covers `go.work` workspaces, vendor directories,
  dependency sources, `//line` files, Go tests (`"indexTests": true`) and more
  kinds of method references. The target can be another platform.
- The index is stored on disk on macOS and Linux and is reused after a restart.
- `goplsd mcp --hybrid` answers from the index and asks gopls for the rest.

### Archives

- Linux arm64 is new.
- The macOS executables are signed and notarized. All archives have GitHub
  provenance attestations.

### Update from v0.1.0

- Run the new executable with `goplsd daemon update`. A rollback is possible.
- Remove `moveType` and `moveDeclaration` from profiles and editor settings.
  gopls v0.25 does not accept them.
- `--backend` and `--backend-manifest` are not needed anymore. With them, the
  service uses a separate gopls process as v0.1.0 did, without the new Go tools
  of the engine.

### Known limits

- The first load of a large project takes time and memory.
- The shared index covers saved files, definitions and references only. It refuses
  method references that it cannot decide exactly, and it needs cgo off.
- A file counts as unchanged when its modification time and size match. Files
  younger than two seconds are read again. An edit that restores both is not
  detected.
- Windows is tested less than macOS and Linux. The Linux and Windows executables
  are unsigned.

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
