<div align="center">

# goplsd

**One Go code-intelligence service for every agent, editor and Git worktree on your machine.**

[![Release](https://img.shields.io/github/v/release/go-extras/goplsd?label=release)](https://github.com/go-extras/goplsd/releases/latest)
[![CI](https://github.com/go-extras/goplsd/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/go-extras/goplsd/actions/workflows/ci.yml)
[![Platforms](https://img.shields.io/badge/platforms-macOS%20%7C%20Linux%20%7C%20Windows-informational)](docs/releases.md#supported-target-policy)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

<img src="docs/readme/hero.gif" width="880" alt="Animation in two scenes. First, ten gopls processes that hold 23,994 MiB for ten agents in ten worktrees shrink to one goplsd index that holds 475 MiB. Then four results against one shared gopls daemon on macOS arm64: memory 10,640 MiB against 475 MiB, attaching ten agents 128.3 s against 37.3 s, CPU for an eleventh worktree 35.8 s against 3.4 s, and p95 of a definition plus references 663.8 ms against 419.3 ms. No wrong answer in 6,359 edits">

</div>

Ten coding agents in ten worktrees of one repository usually means ten gopls
processes, each type-checking the same code again. goplsd runs once per user.
It analyzes every package once, shares the result between worktrees, and keeps
only the differences per checkout.

- **475 MiB instead of 10,640 MiB** for ten agents in ten worktrees, compared
  with one shared gopls daemon.
- **3.4x faster** to attach all ten agents, and **10.5x less CPU** to add an
  eleventh worktree.
- **p95 latency 1.6x lower** for a definition plus its references.
- **No wrong answer in 6,359 edits** during a two-hour run on `golang/tools`
  with ten agents and an editor.
- Agents connect over MCP stdio (tested with Claude Code and Codex), editors
  through `goplsd lsp`.

The numbers are for the [shared index](#many-agents-that-look-things-up), which
answers definitions and references. The quick start below gives an agent all Go
tools. They run in the same service and share type-checked packages between
worktrees: in one test, a further unchanged worktree of this repository added
57 MiB of heap, and 210 MiB without sharing
([method](docs/shared-engine-architecture.md#shared-analysis)).

**Already using `gopls mcp`?** [Move your AI clients to goplsd](docs/ai-clients.md).
The guide covers Claude Code, Codex and other clients, the selection of a
workspace, and the way back.

**See it work:** [one minute and a half](https://github.com/go-extras/goplsd/releases/download/demo-2026-12-23/goplsd-demo.mp4) with
sixteen agents in sixteen worktrees, one shared gopls on the left and goplsd on
the right. [How it was measured](docs/demo.md), with all data and the values
where goplsd is slower.

## Quick start

You need Go and Git. For Windows, see the [installation guide](docs/install.md).

```sh
# 1. Download, check and unpack. Other targets: darwin_amd64, linux_amd64, linux_arm64
v=v0.2.0 t=darwin_arm64
curl -fsSLO "https://github.com/go-extras/goplsd/releases/download/$v/goplsd_${v}_$t.zip"
curl -fsSLO "https://github.com/go-extras/goplsd/releases/download/$v/goplsd_${v}_$t.sha256"
shasum -a 256 -c "goplsd_${v}_$t.sha256" && unzip -qo "goplsd_${v}_$t.zip" -d "goplsd_${v}_$t" &&
  mkdir -p ~/.local/bin && cp "goplsd_${v}_$t/bin/goplsd" ~/.local/bin/

# 2. Agents start goplsd by its name. Add this line to the profile of your shell, too
export PATH="$HOME/.local/bin:$PATH"

# 3. Install the service for your user and start it, now and at each login
~/.local/bin/goplsd daemon install --go "$(go env GOROOT)/bin/go" --login &&
  ~/.local/bin/goplsd daemon start
```

In a new terminal, `command -v goplsd` has to name the file in `~/.local/bin`.
Then give goplsd to your agent. The plugin has the Go tools, the compiler errors
after each edit, and a reminder when the agent searches Go code with `grep`:

```sh
# Claude Code
claude plugin marketplace add go-extras/goplsd
claude plugin install goplsd@goplsd

# Codex
codex plugin marketplace add go-extras/goplsd
codex plugin add goplsd@goplsd
```

Other MCP clients take this command. An agent that starts in a Go project
registers it on its own, and a call can name any other Go project or worktree
with `dir`:

```json
{ "command": "/Users/you/.local/bin/goplsd", "args": ["mcp", "--auto-project", "--multi", "--resilient"] }
```

Without the login service, run `goplsd serve --go "$(go env GOROOT)/bin/go"` in
a terminal and leave it open. `goplsd dashboard --open` shows what the service
does. `goplsd COMMAND --help` lists the flags of a command. The
[guide for AI clients](docs/ai-clients.md) has the setup for each client and
what to do if a project does not load.

### Many agents that look things up

The shared index is a second, narrower path. It answers definitions and
references from saved files, needs the least memory, and gave the numbers at the
top of this page. It needs a registered project with a fixed build profile:

```sh
cat > project.json <<'EOF'
{
  "name": "repo",
  "root": "/path/to/repo",
  "discovery": "git",
  "defaultProfile": "default",
  "profiles": {
    "default": {},
    "index": {"goos": "linux", "goarch": "amd64", "cgo": "0", "gowork": "off"}
  }
}
EOF
goplsd project add --config project.json
claude mcp add --scope user goplsd-index -- goplsd mcp --indexed --profile index
```

The agent gets `goplsd_index_definition`, `goplsd_index_references` and
`goplsd_index_batch`, which answers up to 16 lookups from one verified snapshot.
The working directory of the agent selects the worktree. In a directory that is
not a registered checkout the entry fails with `unavailable_root`. If the
repository is already registered, apply the file with
`goplsd project update --id ID --revision N --config project.json`;
`goplsd project list --json` prints both values. Read [Limits](#limits) before
relying on it.

## What you get

| Command | For | What it shares |
| --- | --- | --- |
| `goplsd mcp --auto-project --multi --resilient` | Agents, with all Go tools: search, code by name, references, diagnostics, rename proposals. The plugin uses it | One warm session per checkout and build profile, and type-checked packages between checkouts |
| `goplsd mcp` | The same tools for one registered checkout | The same |
| `goplsd mcp --indexed` | Many agents reading saved files in related worktrees | One in-memory index for all worktrees of a repository |
| `goplsd mcp --hybrid` | Agents that need indexed navigation and native tools over one saved-file connection | The shared index and a gopls session acquired on demand for the selected checkout and profile |
| `goplsd lsp` | Editors | Type-checked packages; each editor keeps its own session and unsaved buffers |
| `goplsd lsp --auto-project` | Agents that edit in several worktrees, for example [Claude Code](docs/ai-clients.md#go-errors-after-each-edit) | The same, with one connection to the sessions of all checkouts |
| `goplsd daemon` | Running all of this as a login service | macOS LaunchAgent, Linux systemd user unit, Windows scheduled task |

An agent sees saved files unless it explicitly attaches to one editor session
with `--editor-session`. Editors never see each other's unsaved text.

One agent can also select a project explicitly and
[search all of them](docs/search.md). See the [unified MCP contract](docs/unified-mcp-contract.md) for the hybrid
profile, navigation fallback, and snapshot rules.

## How the shared index works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/readme/architecture-dark.svg">
  <img src="docs/readme/architecture-light.svg" width="880" alt="Left: every agent starts its own gopls, and each one holds a full analysis of the module. Right: every agent talks to one goplsd, which keeps one shared package index and a small set of changes per worktree">
</picture>

- **Packages are immutable artifacts.** A package with the same sources and
  build inputs is parsed and type-checked once, whichever worktree asks first.
- **The index can reuse work after a restart.** On macOS and Linux, SQLite
  stores package artifacts by default. The broker validates current inputs
  before reusing them. [Store settings and results](docs/semantic-artifact-store.md)
- **A worktree is a base plus a delta.** An identical sibling adds almost
  nothing. An edited worktree rebuilds only the packages its change affects.
- **Every request checks its own worktree.** A file is unchanged when its
  modification time and size match; files younger than two seconds are read
  again. Filesystem events only start the rebuild early.
- **Outside its scope it refuses.** An unsupported query returns
  `unsupported_index_query` instead of a partial result, and the agent uses
  the native tools. A reference query covers the workspace packages, not the
  uses inside a dependency; see the
  [method-reference limitations](docs/indexed-method-reference-results.md#limitations).

## Measured, not estimated

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/readme/memory-dark.svg">
  <img src="docs/readme/memory-light.svg" width="880" alt="Memory for ten agents in ten worktrees of one repository: 23,994 MiB with ten gopls processes, 10,640 MiB with one shared gopls daemon, 475 MiB with goplsd mcp --indexed">
</picture>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/readme/results-dark.svg">
  <img src="docs/readme/results-light.svg" width="880" alt="goplsd indexed compared with one shared gopls daemon on macOS arm64 and Linux arm64: steady memory, time to attach ten agents, CPU for an eleventh worktree, and p95 latency of a definition plus references">
</picture>

The workload is ten agents in ten linked worktrees of one large repository,
with one shared gopls daemon as the baseline. Six acceptance criteria were
[published before the final measurements](https://github.com/go-extras/goplsd/issues/44#issuecomment-7385978615)
and all six pass. Every measured answer was compared with real gopls output.

The same comparison on a public corpus, `golang/tools` at the gopls v0.24.0
tag, in a 4-CPU Linux container:

| Filesystem | Product | Memory | Attach ten agents | Definition + references, p50 / p95 |
| --- | --- | ---: | ---: | ---: |
| overlayfs, full worktree check | **goplsd indexed** | **155 MiB** | **12.2 s** | **369 / 759 ms** |
| overlayfs | shared gopls | 2,691 MiB | 15.1 s | 473 / 1,568 ms |
| tmpfs, kernel change journal | **goplsd indexed** | **182 MiB** | **6.9 s** | **24 / 55 ms** |
| tmpfs | shared gopls | 2,688 MiB | 15.6 s | 448 / 1,429 ms |

What the figures do not show:

- The median latency of the query pair on macOS equals shared gopls (298 ms
  against 300 ms). The advantage there is at p95 and in memory.
- One warm definition lookup alone is slower than direct gopls on macOS:
  208 ms against 34 ms.
- The Linux arm64 numbers use the kernel change journal on Btrfs. The table
  above shows the same product with and without it. They were measured on a
  build from source, before the Linux arm64 archive existed.
- The macOS machine was also doing other work, and its timings vary between
  runs.
- Every result here is for agents that use the indexed entry only. The entry
  with all Go tools also keeps a gopls session per worktree.
- They were measured with v0.1.0. The [demo](docs/demo.md) is from 2026-12-23.

Full tables, raw data and the command for each measurement:
[indexed acceptance report](docs/indexed-agent-acceptance.md),
[in-memory completion report](docs/in-memory-optimization-completion.md),
[raw results](research/qualification/results/README.md).

## The road to 0.1.0

<div align="center">
  <img src="docs/readme/evolution.gif" width="880" alt="Animated timeline from November 28 to December 4: ten gopls processes at 23,994 MiB; a shared gopls daemon at 10,640 MiB and a first broker that saved only 4.9 percent; a shared index that cut memory by 86 percent; a first service that took 7.2 seconds per query; request-path work that brought the query to 155 ms; six acceptance criteria and a two-hour run without a wrong answer; release 0.1.0">
</div>

The first design was a broker around stock gopls. It worked, and it saved
4.9% of memory against a plain shared gopls daemon while doubling the median
query time: a shared process still holds a full analysis per worktree. The
second design shares the analysis itself. Its first version was small and took
7.2 seconds per query, because every request verified the whole checkout from
scratch. The rest of the week went into making that check cheap without
weakening it. The reports linked above record each step, including the ones
that did not work.

## Limits

- **Indexed queries: saved files, definitions and references only.**
  Diagnostics, rename, and unsaved editor buffers use `goplsd mcp`.
- **Indexed Go scope uses cgo off and offline module resolution.** A
  registered context can use read-only or vendor mode for one checkout-root
  module or the main modules listed in its `go.work`. Choose `linux/amd64`, `linux/arm64`,
  `darwin/amd64`, `darwin/arm64`, or `windows/amd64` as the analysis target. Go test variants are excluded by
  default. Register a profile with `"indexTests": true` to navigate test files.
  See the [indexed profile rules](docs/runtime.md#indexed-saved-file-queries).
- **Method references are bounded by exact correspondence.** The index supports
  aliases, generic instantiations, structural interfaces, promoted methods,
  pointer/value method sets, and package-private names when it can prove the
  complete result. Constraint interfaces, function-local named types, and a
  method whose own package calls a corresponding method of an anonymous
  interface, or of a named interface such as `error` that no indexed
  workspace package declares, remain explicit refusals. A fixed 14-query
  decision corpus has 11 complete queries; the earlier repository sample
  refused 54 of 80 methods before this expansion and is not a
  population-wide failure rate. See the
  [method-reference report](docs/indexed-method-reference-results.md).
- **The first load takes time.** The service has to load a project once after it
  starts. Until then, questions about names, packages and files get a partial
  answer from the source files, and the agent is told to repeat other calls.
- **An edit that restores both the old modification time and the old size is
  not detected.**
- **The Linux and Windows executables are unsigned.** The macOS executables have a
  Developer ID signature and are notarized. The
  [provenance](docs/install.md#verify-release-provenance) of every archive can be
  verified.
- **goplsd contains its own build of gopls v0.25.0** from
  [a fork](https://github.com/go-extras/golang-tools) with the changes for
  sharing. It does not use a gopls that you have installed.

The exact profile, fallback rules and error codes are in the
[runtime guide](docs/runtime.md#indexed-saved-file-queries). The
[changelog](CHANGELOG.md) lists what each version contains.

## Documentation

| Topic | Read |
| --- | --- |
| Install, update, roll back, remove | [docs/install.md](docs/install.md) |
| Running the service, MCP launcher, profiles, freshness | [docs/runtime.md](docs/runtime.md) |
| Live view of projects, sharing and limits | [docs/dashboard.md](docs/dashboard.md) |
| What goplsd reads, stores and sends | [docs/privacy.md](docs/privacy.md) |
| Editors and explicit attachment to unsaved state | [docs/editors.md](docs/editors.md) |
| Releases, archive contents, verification | [docs/releases.md](docs/releases.md), [CHANGELOG.md](CHANGELOG.md) |
| Design | [docs/architecture.md](docs/architecture.md), [docs/upstream-evidence.md](docs/upstream-evidence.md) |
| Delivery history and open work | [docs/roadmap.md](docs/roadmap.md) |

gopls already provides a shared LSP daemon and native attached MCP endpoints.
goplsd adds what was missing around them: lifecycle, worktree routing,
endpoint protection, editor isolation, and the shared index. The
[upstream evidence](docs/upstream-evidence.md) separates what gopls does from
what goplsd adds.

## Development

```sh
go mod download
make tools
make check
make private-backend
```

On Linux, run the architecture experiment with the preferred Go toolchain:

```sh
make backend-tools
make feasibility
```

The [development guide](docs/development.md) lists prerequisites, supported Go
versions, individual checks, and CI coverage. [AGENTS.md](AGENTS.md) routes coding
agents to the relevant repository skills; their [research report](docs/skills-research.md)
records the Stokaro and external sources and adaptation decisions. The figures
and animations in this file are generated by
[scripts/readme_figures.py](scripts/readme_figures.py) from the published
measurements. See the [contribution guide](CONTRIBUTING.md)
before opening a pull request.

## License

Original goplsd material is licensed under [MIT](LICENSE). Adapted development configuration and upstream patch context retain their [third-party notices](THIRD_PARTY_NOTICES.md). The external Go backend remains under its upstream BSD license; the private build emits `LICENSE.upstream` beside the binary and manifest.
