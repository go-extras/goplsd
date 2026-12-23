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
- Agents connect over MCP stdio (tested with Claude Code), editors through
  `goplsd lsp`.

The numbers are for the shared index, `goplsd mcp --indexed`, which step 4
below turns on. Plain `goplsd mcp` gives an agent the whole gopls tool set and
uses about as much memory as one shared gopls daemon (4.9% less when we
measured it).

**Already using `gopls mcp`?** [Move your AI clients to goplsd](docs/ai-clients.md)
with one command for many projects. The guide covers the current source
build, workspace selection, recovery and rollback.

**See it work:** [one minute and a half](https://github.com/go-extras/goplsd/releases/download/demo-2026-12-23/goplsd-demo.mp4) with
sixteen agents in sixteen worktrees, one shared gopls on the left and goplsd on
the right. [How it was measured](docs/demo.md), with all data and the values
where goplsd is slower.

## Try it in two minutes

This example uses the released v0.1.0 bundle and its private backend.
If you built from this checkout, use `./bin/goplsd serve --go "$(go env GOROOT)/bin/go"`
instead. The [embedded engine](docs/runtime.md#embedded-engine) shares
analysis by default and needs only the broker executable. The measurements
above describe the released index.

You need Go and Git. For macOS on Intel or Linux on amd64, replace
`darwin_arm64` with `darwin_amd64` or `linux_amd64`.
See the [installation guide](docs/install.md) for Windows.

```sh
# 1. Download, check and unpack
v=v0.1.0 t=darwin_arm64
curl -fsSLO "https://github.com/go-extras/goplsd/releases/download/$v/goplsd_${v}_$t.zip"
curl -fsSLO "https://github.com/go-extras/goplsd/releases/download/$v/goplsd_${v}_$t.sha256"
shasum -a 256 -c "goplsd_${v}_$t.sha256" && unzip -q "goplsd_${v}_$t.zip" -d ~/goplsd

# 2. Start the service (leave it running). It keeps eight contexts by default,
#    one per worktree and MCP entry; 12 leaves room for ten worktrees.
#    The v0.1.0 binaries above require explicit cache exports.
export GOMODCACHE="$(go env GOMODCACHE)" GOCACHE="$(go env GOCACHE)"
~/goplsd/bin/goplsd serve --max-contexts 12 \
  --backend ~/goplsd/bin/gopls \
  --backend-manifest ~/goplsd/bin/gopls.manifest.json \
  --go "$(go env GOROOT)/bin/go"
```

Builds from current source ask the selected Go SDK once for `GOPATH`,
`GOMODCACHE`, and `GOCACHE`, including values configured with `go env -w`.
They freeze those paths for semantic work with `GOENV=off`. The exports in
step 2 are only needed for the v0.1.0 binaries used in this example.

```sh
# 3. In another terminal: register a repository with the build profile that
#    the shared index needs. Its Git worktrees are found automatically.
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
~/goplsd/bin/goplsd project add --config project.json

# 4. Give the shared index to your agent. Its working directory selects the worktree.
claude mcp add --scope user goplsd-index -- ~/goplsd/bin/goplsd mcp --indexed --profile index
```

`goplsd-index` is the shared index that the numbers above measure. The agent
gets three tools: `goplsd_index_definition`, `goplsd_index_references`, and
`goplsd_index_batch`, which answers up to 16 lookups from one verified
snapshot. The first indexed attach after the service starts builds the index.
The index covers a narrower set of queries than gopls, and it needs one Go
module at the repository root; another layout gets `unsupported_index_profile`.
Read [Limits](#limits) before relying on it.

`--scope user` makes the entry available in every directory, so one entry
serves all worktrees. Without it Claude Code registers the entry for the
current directory only. In a directory that is not a registered checkout the
entry fails with `unavailable_root`.

Other MCP clients take the same command and arguments. goplsd speaks MCP
protocol version `2025-11-25`:

```json
{ "command": "/Users/you/goplsd/bin/goplsd", "args": ["mcp", "--indexed", "--profile", "index"] }
```

### When an agent needs all of gopls

The native path gives an agent the gopls MCP tools (search, references,
diagnostics, rename proposals) and answers what the index refuses:

```sh
claude mcp add goplsd -- ~/goplsd/bin/goplsd mcp
```

Run this in the worktree that needs it: without `--scope user` the entry
belongs to that directory only. A native entry holds a gopls session for its
worktree from the moment the agent starts, whether or not a tool is called, and
the session stays for five minutes after the agent exits. With ten worktrees
of `golang/tools` on macOS arm64, one service used:

| Ten agents | Memory of the service and its gopls |
| --- | ---: |
| Indexed entry only | 100 MiB |
| Indexed and native entries attached, no native call yet | 2,070 MiB |
| Five minutes after the native entries closed | 210 MiB |

A context is one MCP entry in one worktree with one profile. Agents that
start the same entry in the same worktree share it: ten agents in ten
worktrees use ten contexts, and ten agents in one worktree use one. At
`--max-contexts` the service first closes a context that no agent is attached
to. It refuses the new entry with `overloaded` only when every context is in
use.

The limit does not tell an indexed entry from a native one, although an
indexed entry cost about 10 MiB in this measurement and a native session about
200 MiB; in the large repository above a gopls session is about 1 GiB. The
same number therefore also caps the gopls sessions of MCP entries. Raise it
for native entries only as far as your memory allows: ten worktrees with both
entries need 20 contexts, and that is ten gopls sessions. Editor sessions
from `goplsd lsp` do not use these contexts. They are counted separately
against the same number, and each one is a gopls session too.

To keep the service running across logins, use
`goplsd daemon install` from the [installation guide](docs/install.md). If the
repository is already registered, apply the file with
`goplsd project update --id ID --revision N --config project.json`;
`goplsd project list --json` prints both values.

## What you get

| Command | For | What it shares |
| --- | --- | --- |
| `goplsd mcp` | Agents that need the gopls tools: search, references, diagnostics, rename proposals | One warm gopls session per checkout and build profile |
| `goplsd mcp --indexed` | Many agents reading saved files in related worktrees | One in-memory index for all worktrees of a repository |
| `goplsd mcp --hybrid` | Agents that need indexed navigation and native tools over one saved-file connection | The shared index and a gopls session acquired on demand for the selected checkout and profile |
| `goplsd mcp --multi` | One agent that works across several projects | Explicit context selection and [cross-project search](docs/search.md) |
| `goplsd lsp` | Editors | A backend process; each editor keeps its own session and unsaved buffers |
| `goplsd lsp --auto-project` | Agents that edit in several worktrees, for example [Claude Code](docs/ai-clients.md#go-errors-after-each-edit) | The same, with one connection to the sessions of all checkouts |
| `goplsd daemon` | Running all of this as a login service | macOS LaunchAgent, Linux systemd user unit, Windows scheduled task |

An agent sees saved files unless it explicitly attaches to one editor session
with `--editor-session`. Editors never see each other's unsaved text.

See the [unified MCP contract](docs/unified-mcp-contract.md) for the hybrid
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
- Every result here is for agents that use the indexed entry only. An agent
  that also attaches the native entry holds a gopls session; see
  [When an agent needs all of gopls](#when-an-agent-needs-all-of-gopls).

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
- **A saved edit rebuilds the native session of that checkout.** With
  `goplsd mcp`, the first query after a saved change waits for gopls to load
  the workspace again: 0.5 to 1.2 seconds in this repository against 0.1 to
  0.4 seconds warm, and longer in a large one. The indexed path rebuilds only
  the affected packages.
- **The index is in memory.** The first indexed attach after the service
  starts builds it: 5 to 8 seconds for `golang/tools` and 26 to 40 seconds for
  a large repository on 4 to 8 fast cores. It has a 120-second budget, and a
  timeout is retryable on the same service.
- **An edit that restores both the old modification time and the old size is
  not detected.**
- **The archives are unsigned**, and the macOS binaries are not notarized.
  Download with `curl` as shown, or clear the quarantine attribute.
- **goplsd ships its own build of gopls v0.24.0** with a
  [small pinned patch](docs/backend-patch.md). A stock gopls cannot replace it.

The exact profile, fallback rules and error codes are in the
[runtime guide](docs/runtime.md#indexed-saved-file-queries) and the
[release notes](docs/release-notes.md).

## Documentation

| Topic | Read |
| --- | --- |
| Install, update, roll back, remove | [docs/install.md](docs/install.md) |
| Running the service, MCP launcher, profiles, freshness | [docs/runtime.md](docs/runtime.md) |
| Live view of projects, sharing and limits | [docs/dashboard.md](docs/dashboard.md) |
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
