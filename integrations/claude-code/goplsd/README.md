# goplsd for coding agents

Go code intelligence for Claude Code and Codex from one shared
[goplsd](https://github.com/go-extras/goplsd) service. All agents, sessions and
Git worktrees use the same service, so ten agents do not start ten copies of
gopls.

## Before you install

Install the `goplsd` executable and start its service, as the
[installation guide](https://github.com/go-extras/goplsd/blob/master/docs/install.md)
describes. You need v0.2.0 or newer. The plugin does not download or install anything. It runs the
`goplsd` that it finds in `PATH`.

## What the plugin runs

- **MCP server:** `goplsd mcp --auto-project --multi --resilient`. The agent gets
  tools to read code by name or line, to list all references and callers and to
  check files for errors. One call can ask for all of that. The first session in a
  Go project registers this project with your local service. If a call names a
  file or a directory in another Go module, it registers that one.
- **Language server:** `goplsd lsp --auto-project`. Claude Code shows the agent
  the compiler errors after an edit, also in another worktree. Codex does not use
  it.
- **Hook at the start of a session or a subagent:** `goplsd remind`. In a project
  with Go code, it adds a few lines about the goplsd commands, and asks your local
  service to load the project if it is registered. It adds nothing if the service
  does not run.
- **Hook before shell commands, searches and goplsd calls:** `goplsd remind`. If
  the agent searches Go code with `grep`, `rg` or `sed`, it also gets one line with
  the goplsd command or call for it, at most once in ten minutes. For a `git diff`, it
  gets the command that lists the changed declarations. If a command reads Go files
  of a registered project, the hook asks your local service to load it. The hook
  does not change, block or approve a command.

If your agents still search Go code with `grep`, one line in `CLAUDE.md` or
`AGENTS.md` helps. The
[guide](https://github.com/go-extras/goplsd/blob/master/docs/ai-clients.md#plugin-for-claude-code-and-codex)
has it.

Everything runs on your machine. The plugin sends no code and no commands
anywhere, and it does not store the commands. The
[guide](https://github.com/go-extras/goplsd/blob/master/docs/ai-clients.md)
has the details and the setup without the plugin.
