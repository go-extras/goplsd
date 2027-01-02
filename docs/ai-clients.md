# Move your AI clients from gopls MCP to goplsd

Keep the tool names your agents already use. Replace the command behind the
`gopls` entry once per client. Each client starts a small `goplsd mcp` process
over stdio. One service under your user account owns the Go analysis.

[Codex](#codex) · [Claude Code](#claude-code) · [Cursor, Claude Desktop and other JSON clients](#clients-with-mcpservers) · [Copilot and VS Code](#copilot-and-vs-code) · [Zed](#zed) · [OpenCode and Kilo](#opencode-and-kilo) · [Mistral Vibe](#mistral-vibe) · [Troubleshooting](#troubleshooting)

For a client that starts in your project, the change looks like this.

| Client field | Before | After |
| --- | --- | --- |
| Server name | `gopls` | `gopls` |
| Executable | `gopls` | `/absolute/path/to/goplsd` |
| Arguments | `["mcp"]` | `["mcp", "--auto-project", "--multi", "--resilient"]` |

Start the service first. Then change **one** client, verify the project and
repeat for the others. If your client starts in a fixed directory, choose a
[workspace policy](#choose-a-workspace-policy) before copying the arguments.

## Start one service

You need goplsd v0.2.0 or newer. `goplsd version` shows yours. Use the same
build for the service and all clients. Keep the regular `gopls` executable if
your editor uses it for completion.

1. Follow the [installation guide](install.md#download-a-published-release).
   For a trial of this checkout on Linux or macOS, use the commands below
   instead. Keep the final process running.
2. In another terminal, run `/absolute/path/to/goplsd status --json`.
   Use the full path printed in step 1 throughout this guide. A GUI app
   may have a different `PATH` from your shell.

```sh
go mod download
make build
printf '%s\n' "$PWD/bin/goplsd"
./bin/goplsd serve --go "$(go env GOROOT)/bin/go"
```

If a service already answers, [update that installation](install.md#update-rollback-and-interruption)
when necessary. Run the client, relay and service as the same user on the
same host. For a remote workspace or container, install on the side where
the MCP command actually runs. A hosted agent that only accepts remote MCP
URLs cannot run this local command.

## Choose a workspace policy

| Where the client starts | Arguments to pass after the executable |
| --- | --- |
| In the intended trusted checkout, possibly a different one every time | `mcp --auto-project --multi --resilient` |
| At a fixed location unrelated to the code, with one known project | `mcp --root /absolute/path/to/repo --multi --resilient` |
| Outside a checkout, choosing between registered projects for each call | `mcp --multi --resilient` |

Automatic mode registers a missing project from the launch directory. It
recognizes a containing Go workspace, a Go module or, at a Git root, the only
module below it. In a repository with several independent modules, start the
client in the one that you work on most. The tools reach the others with
[`dir`](#several-modules-in-one-repository). A global `cwd` or `--root` pointing
at last week's project pins every session to it. Remove that override before
using automatic selection. Changing directories in a terminal after startup
does not move the MCP connection.

For the other two modes, register the intended checkout once with
`goplsd project add --root /absolute/path/to/repo`. Run `goplsd project list --json`
first to check existing profiles. For a directory without Git, add
`--discovery none`. Use `--discovery git` on registration if
one project should cover its linked Git worktrees. Automatic registrations
cover only the selected physical tree, and each other worktree gets its own when
a tool call names it. See [selection details](runtime.md#automatic-project-selection).

The examples keep the service and launcher offline for analysis. To allow
the launcher to fetch missing, checksum-pinned public modules on startup,
append `"--prepare-public", "--go", "/absolute/path/to/go"` to the **automatic**
argument list. Set `GOPRIVATE` first, use the same SDK and module cache as
the service, and review [what goes to the public proxy](runtime.md#optional-public-dependency-preparation).
Enable this only for projects you trust. Private dependencies, missing
checksums and unavailable versions still require project setup.

## Replace the old entry

Back up the client configuration. Find the entry whose executable is
`gopls` and whose arguments include `mcp`. Check user and project settings
for duplicates, including wrappers that change directory. Edit the existing
entry or remove it from its original scope before adding its replacement.
Preserve unrelated servers and tool approvals. Keeping the key `gopls` is
intentional. The client can still display that name after migration.

Use the example for your client, then [verify the connection](#verify-the-connection).
The examples show Linux and macOS paths. In JSON, escape backslashes in
Windows paths. Never put `serve` in each client's startup command.

### Plugin for Claude Code and Codex

The plugin `goplsd` is the shortest way for these two clients. It brings the MCP
server, the [Go errors after each edit](#go-errors-after-each-edit), the
[text at the start](#a-text-at-the-start) and the
[reminder](#a-reminder-during-long-sessions). It runs `goplsd` from `PATH`, so
check `command -v goplsd` first.

```sh
claude plugin marketplace add go-extras/goplsd
claude plugin install goplsd@goplsd
```

```sh
codex plugin marketplace add go-extras/goplsd
codex plugin add goplsd@goplsd
```

Then remove what it replaces:

- An MCP entry for goplsd or gopls that you added by hand, for example with
  `claude mcp remove --scope user gopls` or `codex mcp remove gopls`. Otherwise
  the agent gets every tool twice.
- The plugin `gopls-lsp`, with
  `claude plugin disable gopls-lsp@claude-plugins-official`. Claude Code uses
  only [one language server](https://code.claude.com/docs/en/plugins/components.md)
  for `.go` files, and it could be the other one.

Start a new session. Codex runs the hooks only after you trust them. A
new CLI session asks for that, and `/hooks` shows the state. Codex does not use
the language server of the plugin. This was tested with Claude Code 2.1.358 and
Codex CLI 0.179.0.

The next two sections describe the setup without the plugin. You need it for
other arguments, such as `--root`, or for an executable outside of `PATH`.

### Codex

For Codex CLI, the app and IDE extension, edit the existing table in
[`~/.codex/config.toml`](https://developers.openai.com/codex/mcp/).
Check for an override in a trusted project's `.codex/config.toml`. Leave
`cwd` unset when the client launches in the checkout.

```toml
[mcp_servers.gopls]
command = "/absolute/path/to/goplsd"
args = ["mcp", "--auto-project", "--multi", "--resilient"]
startup_timeout_sec = 120
tool_timeout_sec = 120
```

Check `codex mcp list` and open `/mcp` in a new CLI session. With
`--resilient` the connection does not wait for the project, so the default
startup timeout is enough. The longer values help other modes.

#### Check what Codex actually uses

Start a fresh session in a trusted Go module. Leave out tool names when
you ask a question. Pick a function with a known caller. For example, a
small test package might contain these two functions.

```go
func Double(n int) int { return n * 2 }
func Total(n int) int { return Double(n) }
```

Ask “Where is Double declared, what does it do, and who calls it?”
Expand the tool calls in the transcript. A single [`go_query`](#ask-several-questions-in-one-call)
can show the body, the declaration and the use in `Total`. Codex may
run it inside `exec`. Look for the call there, too. The answer should
say that `Double` multiplies its argument by two. A correct answer by
itself does not tell you how Codex found it.

- If `/mcp` shows no tools, check the command, working directory and
  project overrides in the [troubleshooting guide](#troubleshooting).
- If `go_query` is missing, check that the command includes `--resilient`.
- If the reply starts with `PARTIAL ANSWER`, repeat the question once
  the project has loaded. Check the references in the complete answer.
- If the tool is available but Codex uses a text search, try
  [showing the tool definitions at startup](#help-the-agent-choose-the-tools).
  Repeat the same question in a new session before adding project rules.

### Claude Code

Check `claude mcp list` for scope conflicts. For a new [user-scoped entry](https://code.claude.com/docs/en/mcp),
run this after removing the old entry. Keep the separator before the
executable. Use `/mcp` in a fresh session to check it. The connection is ready
at once. While a large project loads for the first time, questions about names,
uses, packages and files get a partial answer from the source files. For other
questions, such as the errors in a file, the answer can be that the project is
still loading, and the agent then repeats the call.

```sh
claude mcp add --transport stdio --scope user gopls -- /absolute/path/to/goplsd mcp --auto-project --multi --resilient
```

For an existing project-scoped `.mcp.json`, edit the JSON entry below
instead. Keep personal absolute paths out of shared configuration.

#### Go errors after each edit

Claude Code can show an agent the compiler errors that its edits cause. It
starts one language server per session and sends it every Go file that the
agent edits, also in other worktrees. gopls checks only the checkout where
the session started. `goplsd lsp --auto-project` checks each file in its own
checkout.

This is a part of the [plugin](#plugin-for-claude-code-and-codex). The first edit
in a session opens the checkout, and its errors come
after the project is loaded. Later errors come within a second or two and
appear with the agent's next step. The agent also sees errors in files that
it did not touch, for example in the callers of a changed function.

If a project cannot be checked, the edited file shows one warning with the
reason. A missing warning means that the project is checked.

#### A text at the start

A subagent begins with an empty context, and after a compaction an agent has
lost most of its own. The [plugin](#plugin-for-claude-code-and-codex) therefore
adds a few lines when a session or a subagent starts and after each compaction.
They show the [shell command](#ask-in-a-shell-line) with the usual questions, or
`go_query` in Codex. The hook adds them only if the directory belongs to a Go
module, or to a checkout with one, and if the service runs. It also asks the service to
[load the project](runtime.md#load-a-project-before-the-first-question).

Some clients give their own advice about searching. In its auto mode, Claude Code
suggests to read files with `cat` and `sed` and to search with `grep`. An agent
follows its instruction file more closely than the text at the start. If your
agents still search Go code as text, add this line to `CLAUDE.md` or `AGENTS.md`
of the project, or to `~/.claude/CLAUDE.md` for all projects:

```markdown
To find and read Go declarations and their uses, use `goplsd query`, or the MCP tool `go_query`, in place of `grep`, `rg`, `cat`, `head` and `sed -n`. `goplsd query --help` shows the forms. For comments, strings, other patterns and the exact text of a whole file, search and read the text.
```

#### A reminder during long sessions

An agent reads the instructions of the MCP server at the start. After some
hours of work it often searches Go code with `grep` and `sed` again. Codex shows
the model little about the tools from the start. The
[plugin](#plugin-for-claude-code-and-codex) therefore looks at each shell command
before it runs. If it recognizes
the search for a Go declaration or for the uses of a name, the agent also gets
one line with the [shell command](#ask-in-a-shell-line) for it, such as
`goplsd query Lease.Release`. If a command looks for several things, the line
covers all of them. For the search tool of Claude Code and for Codex, whose
sandbox keeps commands away from goplsd, it names a call such as
`go_query {"queries":[{"symbol":"Lease.Release"}]}`. The reminder knows the
usual forms of `grep`, `rg`, `git grep` and `sed -n`, also with variables that the
command itself sets. Other searches, such as one for a text or for all functions
of a directory, get no reminder.

After a `git diff`, an agent usually reads the changed functions again, one by one.
In a Go module, it gets the command that [lists them](#ask-about-a-change), such as
`goplsd query --changed origin/main`. The command starts at the last common commit
and includes everything that is not committed, so it can show more than the diff.
This reminder has a pause of its own.

In Claude Code the plugin also looks at the calls of goplsd. They are about the directory in
which the session started, unless they name another one. If the shell of the
agent is in another worktree, the agent gets a line with the `dir` to add.

The plugin runs `goplsd remind` from `PATH`. It does not change, block or
approve a command, and the command runs also if the reminder fails. An agent
gets at most one reminder about a search in 10 minutes, or in 2 minutes if it has
asked goplsd about code in the last half hour, with `goplsd query` or a tool call. The commands are not stored and not
sent anywhere. The cache directory of goplsd only gets an empty file for each
reminder and for the last use of goplsd, named by a hash of the session. The next reminder of any session
removes the files that are older than a day.

If a command names or searches Go files, the hook also asks the running service
to [load their project](runtime.md#load-a-project-before-the-first-question), so
that the first question of the agent does not wait for it. It sends only the
directory of the module, and does not start a service or register a project.

### Clients with mcpServers

Merge the `gopls` entry into the existing `mcpServers` object. Choose the
fixed or broker-only arguments from the table above if a host starts in
your home directory. In particular, a desktop chat may have no project.

```json
{
  "mcpServers": {
    "gopls": {
      "command": "/absolute/path/to/goplsd",
      "args": ["mcp", "--auto-project", "--multi", "--resilient"]
    }
  }
}
```

| Client | Where to edit |
| --- | --- |
| [Claude Desktop](https://modelcontextprotocol.io/quickstart/user) | Settings → Developer → Edit Config. On macOS this opens `~/Library/Application Support/Claude/claude_desktop_config.json`. Quit and reopen the app. |
| [Cursor](https://cursor.com/docs/context/mcp) | `~/.cursor/mcp.json` for all projects or `.cursor/mcp.json` for one project. |
| [Gemini CLI](https://geminicli.com/docs/tools/mcp-server/) | User `~/.gemini/settings.json` or project `.gemini/settings.json`. |
| [Kiro IDE and CLI](https://kiro.dev/docs/mcp/configuration/) | Both read `~/.kiro/settings/mcp.json`. Check the workspace's `.kiro/settings/mcp.json` for overrides. |
| [Qwen Code](https://qwenlm.github.io/qwen-code-docs/en/users/configuration/settings/) | User `~/.qwen/settings.json` or project `.qwen/settings.json`. |
| [Google Antigravity](https://antigravity.google/docs/mcp/) | Under MCP Servers, use Copy Config File Path to find `~/.gemini/config/mcp_config.json`. |
| [Windsurf / Devin Desktop](https://docs.windsurf.com/windsurf/cascade/mcp) | Open the MCP settings and edit the raw configuration for your version. Devin Local reads `~/.config/devin/mcp_config.json`. |
| [JetBrains AI Assistant](https://www.jetbrains.com/help/ai-assistant/mcp.html) | Settings → Tools → AI Assistant → Model Context Protocol (MCP). Add a stdio server. Set Working directory to the intended checkout. |
| [Junie](https://junie.jetbrains.com/docs/junie-cli-mcp-configuration.html) | `~/.junie/mcp/mcp.json` or project `.junie/mcp/mcp.json`. Check `/mcp` for copies inherited from a host. |
| [Cline](https://docs.cline.bot/mcp/configuring-mcp-servers) | Open MCP Servers in the extension and edit the configuration. The CLI uses `~/.cline/data/settings/cline_mcp_settings.json`. |
| [Continue](https://docs.continue.dev/customize/deep-dives/mcp) | Save the JSON in `.continue/mcpServers/mcp.json` in the workspace. |
| [Roo Code](https://docs.roocode.com/features/mcp/using-mcp-in-roo) | For existing installations, use Edit Project MCP to open `.roo/mcp.json`. |

### Copilot and VS Code

For [GitHub Copilot CLI](https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/add-mcp-servers),
check `~/.copilot/mcp-config.json` or the file under `COPILOT_HOME`. If a
client manages this file, add the replacement through the CLI after removing
the old entry.

```sh
copilot mcp add gopls -- /absolute/path/to/goplsd mcp --auto-project --multi --resilient
```

In [VS Code](https://code.visualstudio.com/docs/copilot/reference/mcp-configuration),
use **MCP: Add Server** and check the destination. **Copilot Global** can
share the CLI's registration. If the entry is already visible there, keep
one copy. The native Copilot configuration in VS Code also supports a
workspace-root `.mcp.json` when offered. For that format, use this entry.
`tools` controls visibility. Keep any existing narrower allowlist.

```json
{
  "mcpServers": {
    "gopls": {
      "type": "stdio",
      "command": "/absolute/path/to/goplsd",
      "args": ["mcp", "--auto-project", "--multi", "--resilient"],
      "tools": ["*"]
    }
  }
}
```

If the editor already owns a `.vscode/mcp.json` or profile `mcp.json` with
`servers` at the top level, that format is different. Update the existing
entry in place. For a single-folder workspace, make the launch directory
explicit.

```json
{
  "servers": {
    "gopls": {
      "type": "stdio",
      "command": "/absolute/path/to/goplsd",
      "args": ["mcp", "--auto-project", "--multi", "--resilient"],
      "cwd": "${workspaceFolder}"
    }
  }
}
```

### Zed

Open [Zed's settings JSON](https://zed.dev/docs/ai/mcp) and add the
server under `context_servers`. Leave your Go language server settings
alone.

```json
{
  "context_servers": {
    "gopls": {
      "command": "/absolute/path/to/goplsd",
      "args": ["mcp", "--auto-project", "--multi", "--resilient"]
    }
  }
}
```

### OpenCode and Kilo

In [OpenCode](https://opencode.ai/docs/mcp-servers/), open
`~/.config/opencode/opencode.json` or project `opencode.jsonc`. The
`mcp.servers` format puts the executable **inside** the command array.

```json
{
  "mcp": {
    "servers": {
      "gopls": {
        "type": "local",
        "command": ["/absolute/path/to/goplsd", "mcp", "--auto-project", "--multi", "--resilient"]
      }
    }
  }
}
```

[Kilo](https://kilo.ai/docs/automate/mcp/using-in-kilo-code) uses a direct
entry under `mcp` in `~/.config/kilo/kilo.jsonc` or project `kilo.jsonc`.
Use this shape also if your installed OpenCode schema expects named servers
directly under `mcp`.

```json
{
  "mcp": {
    "gopls": {
      "type": "local",
      "command": ["/absolute/path/to/goplsd", "mcp", "--auto-project", "--multi", "--resilient"],
      "enabled": true
    }
  }
}
```

### Mistral Vibe

Edit the existing [MCP server table](https://docs.mistral.ai/vibe/code/cli/mcp-servers)
in your Vibe `config.toml`. Each server has its own table. Keep your
current tool permissions.

```toml
[[mcp_servers]]
name = "gopls"
transport = "stdio"
command = "/absolute/path/to/goplsd"
args = ["mcp", "--auto-project", "--multi", "--resilient"]
```

## Verify the connection

1. Reconnect MCP or restart the client. A running stdio process keeps its
   original command and directory. Check the server's tools in the client.
   `goplsd_workspace_status` distinguishes this configuration from stock
   `gopls mcp`, even when both entries are named `gopls`.
2. In a tool inspector call `goplsd_workspace_status` with `{}`. When
   `state` is `attached`, verify the **root** in that response. Then call
   `go_workspace` with `{}` and check the module. Two worktrees on different
   branches can have the same module name.
3. Start a second session in a different checkout. Its default must point
   at that checkout. To query it from the first session, call `go_workspace`
   with the directory:

```json
{
  "name": "go_workspace",
  "arguments": {"dir": "/absolute/path/to/checkout"}
}
```

Call `go_workspace` with `{}` again. The first session's default should
still be its own module. A client without a tool inspector can use the
[CLI diagnostics](runtime.md#diagnostics-and-access-boundary) to check the
service and project independently. No assistant is needed to configure,
diagnose or roll back the service.

These commands operate on **saved files**. Keep your editor's existing LSP
configuration during migration. To work with unsaved edits, follow the
[editor integration guide](editors.md) for a separate `goplsd lsp` connection
and an explicit `--editor-session` handle.

## Help the agent choose the tools

Many clients show an agent only the names of the tools and a short text of each
server. A `--resilient` connection sends such a text. It says which question
each tool answers, and that the tools replace a text search in Go code. Agents
with many other tools often use `grep` without it.

Claude Code shows the tools of an MCP server only by name until the agent
searches for them. In a Go project, a `--resilient` connection therefore marks
`go_query` with
[`anthropic/alwaysLoad`](https://code.claude.com/docs/en/mcp), so that Claude
Code loads its definition at the start. The other tools stay behind the
search. To defer it, too, set `"alwaysLoad": false` for the server in the
configuration of Claude Code.

With deferred tools, Codex 0.179.0 showed the first 250 characters of
the server's first line. The line names `go_query` and `go_diagnostics`.
The model can find tool definitions in `ALL_TOOLS`. We also observed
Codex 0.180.0 calling `go_query` in sessions that showed this line
and had no user reminder. Tool choice can vary between sessions.

To show the complete instructions and all tool definitions at startup,
add `omit_tools_from = ["deferred"]` under `[mcp_servers.gopls]` in
`config.toml` (use the actual server name). In the
[Codex 0.179.0 measurement](https://github.com/go-extras/goplsd/issues/695)
this added about 13 KB to each request.

If your client does not show this text, or an agent still searches Go code with
`grep`, add this to the `AGENTS.md` or `CLAUDE.md` of the project:

```markdown
For Go code, use the goplsd tools instead of grep, sed and cat. One call of
go_query reads functions by name or line, lists files and packages, and finds
all uses and callers. Put all that you want to know next into one call.
In a shell line, goplsd query NAME|FILE|FILE:LINE [--refs] does the same.
go_diagnostics shows the errors after an edit, and go_call_hierarchy the way
from main to a function.
```

## Ask several questions in one call

An agent rarely wants to know only one thing. In a shell it puts several
searches into one command. `go_query` does the same with one call:

```json
{"name": "go_query", "arguments": {"queries": [
  {"symbol": "Lease.Release", "show": ["source", "references"]},
  {"symbol": "internal/cli/cli.go:133"},
  {"file": "internal/bridge"},
  {"package": "net/http"},
  {"search": "Open|Close"}
]}}
```

| Query | Answer |
| --- | --- |
| `symbol` | The source of a function, method, type, field, variable or constant, or of the declaration at a [line](#read-code-by-line). `show` selects `source`, `references`, `callers` and `callees`. |
| `file` | The declarations of a Go file or of a package directory. `show` also has `source` and `diagnostics` for a file. Together with `symbol`, it is the file in which the symbol has this meaning. |
| `package` | The API of a package, also of a dependency. |
| `search` | The symbols with this part of a name. |

`include_tests` adds test files to a search and to callers and callees. The API of a
package never has them, and the other answers always do. If a question about a file or a directory asks for
references or calls, the answer lists the declarations there, because these need
the name of a symbol.

The answer has one or more parts for each question, in the order of the questions
and with the text of the single tools. `"show":["source","references"]` gives two
parts, for example. A part that fails does not affect the others. `dir` selects
[another project](#other-projects-and-worktrees) for all relative paths and names.

A call takes up to 20 queries. The answer has at most 60 KB. If it would be
longer, each part gets a fair share, and the answer names the call for the rest.
While a project loads, the parts are [partial
answers](runtime.md#keep-the-connection-open-during-a-load-failure). If one of them
has to wait for the project, for example for references, the others wait, too, and
all are complete if the load ends in time. Otherwise, the call returns what the
source files tell, and the other parts say that the project is still loading. A name
that no source file declares is reported as missing, unless it can belong
to a dependency.

Only a `--resilient` connection has this tool.

## Ask in a shell line

An agent often does several things in one shell line: it changes the directory,
runs a test, searches some names and cuts the output. A tool call cannot be a part
of that, but `goplsd query` can. It asks the same service and prints the answer
of [`go_query`](#ask-several-questions-in-one-call) as text:

```sh
cd ../fix-lease && goplsd query Lease.Release store.go:Open internal/cli/cli.go:133
goplsd query --refs Lease.Release | head -40
goplsd query NewLease --refs Lease.Release --search Pool
```

| Question | Answer |
| --- | --- |
| `Lease.Release`, `lib.Foo` | The source of the declaration. |
| `store.go:Open` | The same for the name as this file means it. |
| `./store:Open` | The same for the package in this directory. |
| `store.go:120`, `store.go:120-160` | The declaration at a line, or those in a range. |
| `store.go`, `./store` | What a file or the package in a directory declares. |

`--refs`, `--callers`, `--callees`, `--source` and `--errors` select other
answers. `--search` finds parts of names, and `--package` shows the API of a
package. Such a flag is for the questions after it, up to the next one. The third
line above shows the source of `NewLease`, the uses of `Lease.Release` and the names
with `Pool`. A flag at the end of the line is for the questions before it, and so
is one that follows each question, as in `a.go --errors b.go --errors`.
`goplsd query --help` lists all flags.

`--errors` always covers the whole module, so one question after an edit is
enough: `goplsd query --errors`. With files or packages, the answer also has what
`go vet` and the other checks of gopls find in them, for example with
`goplsd query ./internal/store --errors`. It is useful to name the files that you
have changed: goplsd checks their packages first, then those that import them. If
the time of a call is not enough for the whole module, the answer has the errors
found so far. A line that begins with `INCOMPLETE` comes before them and says what
is missing. The command says so on standard error, too. Repeat it for the rest:
goplsd keeps the results of the finished packages.

The names of `go_query` work, too, such as `--references`, `--diagnostics`,
`--include-tests` and `--show callers,callees`. There is no flag for build tags. The
source, the lists, `--refs`, `--callers` and `--search` also show what the build of
the project leaves out. With `--tags`, the command says so and answers.

### Ask about a change

A review usually starts with `git diff`, which shows lines and not the functions
around them. `--changed` lists the declarations that a branch changes, package by
package:

```sh
goplsd query --changed origin/main
goplsd query --changed origin/main --refs internal/store
```

```text
Go declarations that have changed since 03554f85b2d4, the last commit in common with origin/main, in internal/store, with the changes that are not committed
Paths are relative to /home/me/project

internal/store (package store)
	new lease.go:10-12 func (l *Lease) Release()
	changed store.go:3-9 func Open(name string, wait bool) error
		before: func Open(name string) error
	comments store.go:11-14 func Close()
	removed gone.go func Gone()
```

The list compares the files on the disk with the last common commit, and new
files count before `git add`. A range such as `v1.0..v1.1` compares two commits.
With paths, the answer is only about these files or directories. A declaration
that has moved to another file of its package has not changed. `comments` means
that only a comment or the format is different. The comparison knows no types: a
constant that gets another value only through `iota` or another constant is not
in the list.

`--source` adds the source of the new and the changed declarations. `--refs`,
`--callers` and `--callees` add their uses and calls, without those that are
declared in test files. `--errors` adds the compiler errors in the changed files. For
a long list, one command answers only a part, and says for what a path is needed.

The list and `--source` come from Git and need no service, so they also work in a
sandbox. The other answers are about the files on the disk. If one of them changes
while the command runs, a note says so. Files of more than 16 MB are not compared.

### Limits

An agent sees only the start of a long command output. The answer therefore
ends after 28 KB. The parts that are cut say so, and there is a note on the
standard error output, which a filter such as `grep` does not hide.

The project is the one of the current directory, or of `-C DIR`. A path in another
project still means that project, so `-C` is no limit for an agent. A new worktree or
clone needs no preparation: the command registers its project like an MCP client
that starts there. While the project loads, the answer can be
[partial](runtime.md#keep-the-connection-open-during-a-load-failure) and says so.
The load goes on after the command ends. The exit status is 0 if at least one
question has an answer. Otherwise, the reason is on the standard error output.

The command needs a running service and does not start one. It changes no files of
the project. To let Claude Code run it without a question, allow
`Bash(goplsd query *)`. A shell in a sandbox may not be able to connect to the
service. The command then says so, and the agent can use `go_query`. In Claude
Code, you can also add `goplsd query *` to
[`sandbox.excludedCommands`](https://code.claude.com/docs/en/sandboxing).

## Read code by name

`go_symbol_source` returns the source of functions, methods, types, constants
and variables. It replaces a search for the position and a guess how many lines
to read:

```json
{"name": "go_symbol_source", "arguments": {"symbols": ["Lease.Release", "manager.Options"]}}
```

```text
Paths are relative to /home/me/project

internal/manager/lease.go:44-61
(the code with its comment)

internal/manager/types.go:81-100
(the code with its comment)
```

One call takes up to 20 names. A type also has a list of its methods with their
lines. A field shows its struct, and a constant its group if that has fewer
than 60 lines. If two or three declarations have the name, the answer shows all
of them. If there are more, it lists them. A declaration with more than 400
lines is cut, and an answer has at most 60 KB. Both cases are marked.

If several packages have the name, set `file` to a Go file that uses the right one,
or to the directory of its package. `go_symbol_references` and
`go_call_hierarchy` take such a directory, too.

The tool also finds declarations in imported packages, such as
`http.Client.Do`. It answers while the project is still loading, and for files
that the build leaves out.

### Read code by line

Compilers, tests and linters print places such as `cli.go:133`. Use one in place
of a name to get the declaration there: `{"symbols": ["cli.go:133"]}`. A range
such as `internal/cli/cli.go:120-160` also works, and so does a column at the end.
A file name without its directory is enough if only one file has it. Otherwise
the answer lists the files. A declaration with more than 150 lines is cut to 40
lines on each side of the place.

`go_symbol_references` and `go_call_hierarchy` take such a place as `symbol`, too.
In all tools with a `file`, the name without its directory works. `go_call_hierarchy`
answers about one function. If the lines have several, it lists them, while
`go_query` and `goplsd query --callers` answer for up to ten of them.

### List what a file or a package declares

Without `symbols`, the tool lists the declarations of a file or of all files in
the directory of a package, with their signatures and lines:

```json
{"name": "go_symbol_source", "arguments": {"file": "/home/me/project/internal/safefs"}}
```

```text
Paths are relative to /home/me/project

internal/safefs/flags_unix.go (package safefs)
	10 const nonblockingReadFlag = syscall.O_NONBLOCK
	12 func retainRoot(root *os.Root) (*os.Root, error)

internal/safefs/flags_windows.go (package safefs), not in the build for darwin/arm64, selected with GOOS=windows
	8-10 const nonblockingReadFlag = 0
	12-25 func retainRoot(original *os.Root) (*os.Root, error)

internal/safefs/read_test.go (package safefs)
	16-25 func rootFixture(t *testing.T) (string, *os.Root)
```

The lines include the comment of a declaration. Tests come last. This answer
does not wait for the project to load and is complete before that, because it
needs no types. It covers the saved files of the project's own packages. For a
dependency, use `go_package_api`. For a package with more than 400 declarations or
26 KB, the answer has only the names in each file.

## Follow a call chain

`go_call_hierarchy` answers questions about callers, callees and the way from
one function to another. It takes names, so the agent does not have to find a
position or read the files between the two functions. This request asks how
`main` reaches a method:

```json
{
  "name": "go_call_hierarchy",
  "arguments": {"from": "main.main", "symbol": "engine.Engine.Process"}
}
```

```text
main.main, declared at main.go:8
  main.go:9 calls main.newCommand
      cmd := newCommand()
  main.go:17 passes main.run to the field cli.Command.RunE
      return &cli.Command{RunE: run}
      cli/cli.go:7 (*cli.Command).Execute calls it
  main.go:22 calls (*engine.Manager).Start
      return m.Start()
  engine/engine.go:19 passes (*engine.Manager).handle to engine.Processor.Start
      return m.processor.Start(m.handle)
      engine/engine.go:32 (*engine.queue).Start calls it
  engine/engine.go:24 calls (*engine.Engine).Process [in a goroutine]
      m.engine.Process(packet)
```

The first path is the most direct one. Up to two more take other ways where
they exist. Below a call are its source line and the conditions around it. `if`
has the conditions of the enclosing statements, and `not if` has those that end
the function before the call. Checks of an error are left out.

To choose the way, add `through` or `avoid`. Both are lists of functions, types
or packages. A path must contain all of the first and none of the second:

```json
{
  "name": "go_call_hierarchy",
  "arguments": {
    "from": "main.main",
    "symbol": "engine.Engine.Process",
    "through": ["engine.Manager"],
    "avoid": ["main.replay"]
  }
}
```

Without `from` the tool prints a tree of callers. Add `"direction": "callees"`
for the functions that a function calls, and `depth` for more levels.

Two kinds of steps are less certain than a call, and the answer marks both:

- A function that is passed as a value runs when the receiver calls it. The
  answer follows arguments, struct fields, variables and function literals to
  that call, up to the end of the workspace. In a tree of callees, a call of a
  function value has the functions that the program passes for it.
- A call through an interface can run any implementation, and the answer lists
  the known ones. A path through a method of another implementation, such as
  `V4.Rewrite` on the way to `V6.Apply`, is usually impossible. It comes last
  and has a note.

The tool leaves out test files unless `include_tests` is set. It does not
follow calls in files that the build configuration excludes. For a question
about callers or about such a file, a `--resilient` connection
[lists the files](runtime.md#files-that-the-build-leaves-out) that mention the
name. The tool does not follow a method that only code of another module calls,
such as `ServeHTTP` of a handler, but it names the interface. An answer that
reaches a limit says that it is cut. In a large project that was just loaded,
the search can run out of time. A repeated call gets farther.

### Short answers

An agent pays for every byte that it reads. A `--resilient` connection therefore
gets shorter answers than other connections:

- `go_search` has one line for each symbol, with a path relative to the project
  and the line number. It shows up to 40 symbols whose names contain the query.
  If there are none, it shows up to ten rough matches, and those in dependencies
  only if the project has no match. It searches `_test.go` files if
  `include_tests` is set, if the query contains `test`, or if no other name
  contains the query. A query can have up to ten names, as in `Open|Close`.
- `go_symbol_references` groups the references by file, with one source line for
  each. If there are more than 100, some files have only line numbers. After
  600, they have only the number of references. For a method, it says that uses
  through interfaces of the project are included. A call can name up to ten
  symbols, as in `Open|Lease.Release`. They share these limits, and one that
  goplsd does not find does not hide the others.
- `go_file_context` names what the file uses from the standard library, without
  the declarations.
- `go_package_api` shows what other packages can use. It leaves out imports that
  the declarations do not need, unexported fields of structs, and files that
  export nothing and have no package comment. A field that shares a line with
  other code stays.
- `go_package_api` and `go_file_context` shorten declarations if they exceed
  16 KB together. They then have only the first sentence of each comment. If more
  than 48 KB remain, they have one line for each declaration, up to 64 KB.

The answer says what it leaves out, except for those imports and files. Other
connections get the texts of gopls. A client can ask for them on a `--resilient`
connection with `"go-extras.github.io/gopls/brief": false` in `_meta`.

`go_symbol_references` names the function or method around each reference.
`go_diagnostics` counts lines and columns from one, as the Go command does. Only
a separate gopls, `goplsd serve --backend`, still counts them from zero. It has
no `go_call_hierarchy` and no `go_symbol_source`, and its `go_symbol_references`
needs a file.

## Other projects and worktrees

A session belongs to the checkout in which it started. Agents often work in a
Git worktree that they created later, or look something up in another project.
On a `--resilient` connection the Go tools take an absolute path for that:

- `go_file_context`, `go_symbol_source`, `go_symbol_references`,
  `go_rename_symbol` and `go_diagnostics` with `files` answer for the project and the worktree that
  contain the file.
- `go_query`, `go_search`, `go_symbol_source`, `go_symbol_references`,
  `go_call_hierarchy`, `go_package_api` and `go_diagnostics` also work without a file. They take `dir`, for example
  `{"query": "Handler", "dir": "/absolute/path/to/worktree"}`.

A new worktree of a registered project needs no registration, wherever it is.
If the project was registered automatically, the first call with a path in the
worktree registers this worktree with the same build profiles. The registration
usually [ends with the worktree](runtime.md#build-and-run). In [automatic
mode](runtime.md#automatic-project-selection) this also works for a module that
goplsd does not know, such as a fresh clone or a small test module. Without
automatic mode, start a session there or run
`goplsd project add --root DIRECTORY`. The first call loads the other checkout
like the session's own, with a partial answer if that takes long. The files of
one call must belong to one checkout. A relative path, and a call without a
path, always mean the session's own project. With `dir`, a relative path is
relative to the root of the project that `dir` selects. `goplsd_contexts` lists
the registered projects.

If the other project has a build profile with the name of the session's profile,
the answer uses it. Otherwise it uses the default profile of that project. If
the chosen profile does not work, the call reports why. It does not answer for
another build.

### Several modules in one repository

A session loads one module or one `go.work`. Modules beside it, such as
`examples` or an SDK, are projects of their own. `go_workspace` lists the other
modules of the checkout, and `dir` selects one of them. Automatic mode registers
the checkout if the session's module does not contain them all. Without a
registration the answer lists them separately and says how to add one.

If a tool does not find a name or a package, the answer lists the modules that
have it, with its position, or says that none of them has it. For that, goplsd
reads their source files for at most 2 seconds. It does not load the modules:

```text
> go_search {"query": "Second"}
No symbols found.
The project does not include these modules of the checkout. Set dir to ask about one of them:
	/home/me/project/two
		has Second (function) second.go:3
```

If the time is not enough, the answer says so and lists all modules.

If `go.work` exists but does not use a module, the `go` command refuses to work
there, and so the tools cannot answer for it. The answer names these modules
separately. Add them to `go.work`, or use a profile with `gowork` set to `off`.

### Sessions outside a Go project

`dir` also works in a session that did not start in a Go project, for example in
a directory with several repositories. Every call then needs an absolute path
or `dir`, and only the tools that take one are listed.

## Arguments of the tools

A file argument can be an absolute path, a `file://` URI or a path relative to
the root of the Go project. `go_package_api` needs import paths. On a
`--resilient` connection it also accepts the directory of a package.

`go_symbol_source`, `go_symbol_references` and `go_call_hierarchy` need only the
name of a symbol, such as `Type.Method`. If several symbols have the name,
`go_symbol_source` shows up to three of them, or up to ten small ones, and
`go_symbol_references` has the references of each for up to eight. Otherwise, the
answer lists the symbols.
Then put the package name or path before it, as in `store.Type.Method` or
`example.com/app/store.Type.Method`. `go_symbol_source` and
`go_symbol_references` also find symbols of a dependency or the standard
library, such as `json.Decoder.Decode`, if the project imports the package. With `file`, a name means what it means in that
file.

If no symbol has the name, the answer says so and shows the closest match: the same
name in another case, a method without its type, or the name in another package.
`go_symbol_source` shows up to three of them, or the only similar name of the project.
`go_symbol_references` has the references if there is a single match. Otherwise,
both list up to five similar names with their files and lines. `go_rename_symbol`
always needs the file and the exact name.

On a `--resilient` connection, an answer without a result gives the reason: the
file does not exist or belongs to no package, the argument is a directory, or
the package has a symbol with a similar name. If a name begins with a package or
a type of the project, such as `store.Opne` or `Lease.Relase`, the answer lists what
this package or type declares. That connection does not list `go_vulncheck`,
because goplsd always refuses it. Run `govulncheck ./...` in a shell.

## Troubleshooting

| Symptom | Check or action |
| --- | --- |
| Failed, zero tools, or `Transport closed` | Run `goplsd status --json` on the client host. Check the absolute binary path, matching versions and client stderr. If the service is installed but stopped, run `goplsd daemon start`. Check that the host supports local stdio and MCP `2025-11-25`. |
| The first connection times out | Add `--multi --resilient`. The connection then starts before the project is loaded. Without `--resilient`, allow time for the load, and for up to a minute of public preparation, in the client's startup timeout. |
| `loading`, or a `not_ready` error from a Go tool | The project is not ready yet. Repeat the call. `goplsd_workspace_status` shows the stage and the elapsed time. |
| "goplsd cannot read" a directory "until the user allows it in macOS" | Answer the macOS dialog about `goplsd`, or allow the access in System Settings > Privacy & Security > Files and Folders. It can come back [after an update](install.md#cache-access-at-login). |
| "The call took too long and was stopped" | The call reached the limit of 30 seconds. Repeat it: goplsd keeps what it has loaded, so the next call is usually faster. If it does not help, ask about one package or one file. |
| A line with `INCOMPLETE` before the errors | There was no time for a complete check, for example after an edit of a package that many others import. The line says what is missing. Either some packages are not checked and can have errors, too, or the compiler errors are complete and only the other checks of the named files are missing. Repeat the call: goplsd goes on with the rest. |
| An answer begins with `PARTIAL ANSWER` | The project is not loaded, or the complete answer took too long. The answer comes from the source files. The text says what can be missing. Repeat the call later for the complete answer, or repair the reason that the text gives. If the text says that the build leaves out the file, a repeated call gives the same answer: see the next row. |
| A symbol is only found in "files that the build … leaves out" | The file is for another platform or needs a build tag. The text gives the setting. Add a [profile](runtime.md#profiles-and-dependency-scope) with it for answers with type information. |
| "The goplsd service is restarting or stopped" | The connection waits for the service. Repeat the call. If it lasts, run `goplsd status --json` and `goplsd daemon start`. You do not have to reconnect. |
| Go works in a terminal but the login service stalls | Run `/absolute/path/to/go env GOCACHE GOMODCACHE`. Check that the service can read and write those directories. On macOS, access to a removable volume can require separate approval for `goplsd`. |
| Connected to the wrong module | Stop using the selection for edits. Check for duplicate entries, a fixed `cwd`, a wrapper with `cd` or an explicit `--root`. Reconnect in the intended checkout and verify the root. |
| `inactive` | No default was selected. Set `dir`, start in the module, set an explicit root, or dispatch by context ID. |
| "no registered Go project contains this path" | Start a session in that project once, or run `goplsd project add --root DIRECTORY`. For a dependency, use `go_package_api`. |
| `degraded` | Read `failure.code` and `nextStep`. Run `goplsd doctor --root /absolute/path/to/repo --json` with the same profile. Other projects remain available by their paths. |
| Missing inputs or `workspace_checksum_missing` | Check the selected Go SDK and cache, private module settings and the project's approved dependency setup. With `--prepare-public`, look in the client's server logs for the module and version the proxy could not supply. A retry stays offline. Reconnect for opt-in public preparation. Keep checksum verification enabled. |
| Answers start with `Incomplete project` | Some packages have an unresolved import or a broken file. The rest works. The note names the import and a command that can repair it. Later answers say when all packages are loaded. |
| A Go tool still reports the old problem after a repair | Repeat the call after 10 seconds, or call `goplsd_workspace_status` with `{"retry":true}`. |
| Only index tools | Check for `--indexed`. Use the command in this guide for the ordinary Go tool set. |

For a support report, run `goplsd support --json` and review it locally
before sharing. The default omits names and paths. Keep raw logs, private
module names and configuration files out of public reports.

## Roll back

Disable the plugin if you installed it, with
`claude plugin disable goplsd@goplsd` or `codex plugin remove goplsd@goplsd`.
Restore the backed-up entry, usually `gopls` with `["mcp"]`, and start a new
session. Its list of tools must not have those of goplsd any more.
Check `go_workspace` again. Leave the service running for other users of
that installation. If no other sessions need it, follow [stop and removal](install.md#stop-and-removal).
Restoring a client configuration leaves registrations and the Go module
cache intact.

## Verification scope

The repository checks the example arguments against the CLI and exercises
automatic selection and failure recovery with temporary workspaces over MCP.
The [Codex example](#check-what-codex-actually-uses) has an automated
check for the short introduction, the source by name and the reference
in `Total`. That check sends the request itself. Use the transcript to
see what the agent chose.
On macOS, Codex CLI 0.179.0's app server listed the tools, returned the
expected module through `go_workspace` and dispatched a query to a second
project without changing the first session's selection. The linked client
manuals describe where to enter the other settings. Verify the selected
checkout in each client you use, especially on remote hosts.
