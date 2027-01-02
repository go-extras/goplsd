# Changelog

Notable changes in each published goplsd release. The
[`Publish qualified release`](.github/workflows/release.yml) workflow copies
the section of the released version into the GitHub release, so each section
must stand on its own and use absolute links.

Versions before 1.0.0 follow the initial-development rule of semantic
versioning: a minor version may change commands, flags, or protocol details.

## Unreleased

- Removing a Go file while a project loads no longer breaks later searches by name
  with `no such file or directory`. If an edit changes imports during the load,
  the engine also picks them up without waiting for another edit.
- A new worktree and a project that was closed for some time open without `go list` if
  its packages, imports and dependencies are known from an earlier load. On a Mac, a
  second checkout of a module with 2,200 packages was ready in about 10 seconds
  instead of 26. This works on Linux and macOS for a single module without local
  `replace` directives, if the service shares packages, which is the default. See the
  [conditions](https://github.com/go-extras/goplsd/blob/master/docs/development.md#implemented-scope).
- goplsd no longer runs its own `go list` check after a load without errors, except for
  a `go.work` workspace and for a module with a package that needs cgo.
- After a load, goplsd no longer checks all packages in the background and no longer
  runs `go mod tidy`. Nobody read the result. Three checkouts of a module with 2,200
  packages took about 70 seconds of CPU time instead of 110 to 130. Before, this was
  so only with `"gowork": "off"` in the profile.
- The same holds after an edit, unless it affects at most 64 packages. In that module,
  six edits of a widely used package took about 40 seconds of CPU time instead of 85.
  The next question for the uses of such a package can take a little longer.
- On Linux, goplsd reads the files of a new checkout once and watches them from then on.
  Before, the load, the first request and each editor read or compared all of them again.
  A new worktree of golang.org/x/tools with one editor and one agent costs a third less
  CPU time. The editors of one checkout now share these checks on all systems.
- The six projects that were used last stay open for 30 minutes without a client, others
  for 5 minutes as before. In a replay of 647 questions of agents, that halved the number
  of loads. `goplsd serve --recent-contexts` and `--recent-ttl` change it. A project without
  a client no longer costs any checks of its files after five minutes (`--idle-ttl`).
- If the complete answer of a loaded project does not come within the time of a call, for
  example on a busy machine, goplsd answers from the source files. The answer says that it
  is partial. Before, the agent got only an error. In `goplsd query` with many questions, a
  few slow ones no longer make the others fail.
- The plugin reminds an agent that has used goplsd in the last half hour every two minutes
  in place of ten, if it searches Go files with `grep` or `sed` again.
- `goplsd query --errors` lists the compiler errors of the whole module, and
  `goplsd query ./internal/store --errors` adds the findings in a package. `go_query` and
  `go_diagnostics` accept the directory of a package, too. The files of one command give
  one list of errors. Before, each file repeated the errors of the module.
- If the time of a call is not enough to check the whole module, the answer has the
  errors found so far and says for how many packages. The packages of the named files
  come first, then those that import them. A repeated call goes on with the rest.
  Before, the agent got no errors at all, also not those in the files that it had changed.
- In `goplsd query a.go --errors b.go --errors`, the flag is for both files. Before, the
  answer for the first one was the list of its declarations.
- `goplsd query` answers questions of different kinds for a loaded project at the same time.
- An answer during the load of a project tells how long the project has been loading. With
  `goplsd query`, the time began again with each question.
- `goplsd query` accepts the names of the MCP tool as flags, such as `--references`,
  `--diagnostics`, `--include-tests` and `--show callers,callees`. With `--tags`, it
  answers and says that this flag has no effect.
- `--tests` also follows calls in test files for `--callers` and `--callees`, also
  with `--changed`.
- A question for the uses of a file or a directory lists its declarations.
- The callers of a function that does not exist: the answer lists similar functions.
- `store:Open` works like `./store:Open`, and a directory that does not exist is
  reported as such.
- If a name is missing, the answer no longer lists other modules of the checkout that
  do not have it either.
- For a wrong name in a known package or type, such as `store.Opne` or `Lease.Relase`,
  the answer lists what this package or type declares. Before, it only had similar names
  of any package.
- While a project loads, a name that its source files do not declare is reported as
  missing. Before, the answer only said that the project was still loading.
- `goplsd query` answers a name that is almost right, such as `store.open` for
  `store.Open`, `store.Release` for `store.Lease.Release`, or a name with the wrong
  package. The answer says that the exact name does not exist and shows the closest
  match. Before, it only listed similar names.
- Up to ten small declarations with the same name are shown together. Before, the answer
  listed more than three of them without their code.
- A worktree no longer gets answers from the main checkout if the project's profile
  names a `go.work` file outside the repository. A question at the root of a worktree
  finds its module. `goplsd doctor` shows a file without a module of the directory as
  `unusedWorkspaceFile`.
- `directoryFilters` of a project apply to its other modules and to its worktrees
  relative to the project directory. Before, such a module could be empty.
- A project no longer stays unloaded with "request was cancelled" after a canceled
  reload.
- `goplsd daemon update` on macOS waits until launchd has removed the old service. Before,
  it sometimes restored the previous version with "launchd label belongs to another
  executable".

## v0.3.0 - 2026-12-26

### For agents

- `goplsd query --changed origin/main` lists the declarations that are new, changed
  or removed since the last common commit. `--source`, `--refs` and `--callers` add
  the code and the uses. An agent that runs `git diff` gets a reminder about it. See
  the [guide](https://github.com/go-extras/goplsd/blob/master/docs/ai-clients.md#ask-about-a-change).
- A question can name the directory of a package and a name in it, as in
  `goplsd query ./store:Open`. For a name that the package does not have, the answer
  says so and lists similar names of the package.
- The tools say that they only read, and have a title. A client can then use them
  without a question for each call.
- A package created after the project was loaded is in the next answer.

### Service

- During an update of goplsd, an editor waits for the old service for as long as it
  needs to stop. Before, it gave up after five seconds.
- A page about
  [data and privacy](https://github.com/go-extras/goplsd/blob/master/docs/privacy.md)
  says what goplsd reads, stores and sends.

## v0.2.0 - 2026-12-25

An agent now gets all Go tools from one shared service, in every worktree of
every project, with one plugin or one MCP entry. The
[quick start](https://github.com/go-extras/goplsd#quick-start) needs a few
commands.

### For agents

- A plugin for Claude Code and Codex. It has the MCP server, tells each new session
  and each subagent about goplsd, and reminds an agent that searches Go code with
  `grep`, `rg` or `sed`. It also loads the project when the agent first reads a Go
  file. In Claude Code the agent sees the compiler errors after each edit. See the
  [guide for AI clients](https://github.com/go-extras/goplsd/blob/master/docs/ai-clients.md).
- `goplsd query` answers questions about Go code in a shell line, for example
  `goplsd query Lease.Release store.go:120` or `goplsd query --refs Open`. See the
  [guide](https://github.com/go-extras/goplsd/blob/master/docs/ai-clients.md#ask-in-a-shell-line).
- `goplsd mcp --auto-project --multi --resilient` registers the project in which
  the agent starts, connects at once and loads the project in the background.
  Until it is loaded, questions about names, packages, files, references and callers
  get a partial answer from the source files. The connection survives a restart or an
  update of the service.
- `go_query` answers several questions in one call: the code, the uses and the
  callers of symbols, the declarations of files and packages, and the API of
  dependencies.
- `dir` in a call asks about another worktree or project. A new worktree or clone
  is registered on its own, and the registration goes away with its directory.
- `go_symbol_source` shows declarations by name or by a place such as
  `cli.go:133`, and lists what a file or a package declares. `go_symbol_references`
  takes several names, and shows the uses of each declaration if a few have the same
  name. `go_call_hierarchy` finds the paths between two functions. If a name does not
  exist, the answer lists similar ones.
- Answers are shorter. They name files relative to the project, and they say what
  the build leaves out, such as files for another platform.
- `goplsd lsp --auto-project` serves one language client from all checkouts.

### Service

- gopls v0.25.0 runs inside goplsd. Worktrees share type-checked packages and
  analysis results. In a test with four copies of the goplsd repository, a further
  copy added 57 MiB of heap, and 210 MiB without sharing.
- A saved edit no longer rebuilds the gopls session. In v0.1.0 the first query
  after an edit waited for a workspace load. A project also loads while its files
  change, and a file that has nothing to do with Go, such as a log, no longer
  delays an answer. If Go files are saved while a question runs, goplsd repeats
  it up to four times. A project stays loaded if a check of its files fails or if
  a client cancels its request.
- In a container that denies fanotify, which is Docker's default, goplsd no longer
  compares all files of a checkout for each request. It relies on the inotify
  watches of the directories and compares the files at most every five seconds.
- A project that no agent asks about needs almost no processor time, also while its
  files change.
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
