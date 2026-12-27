# Data and privacy

goplsd runs on your machine as your user. It has no account, no server of its own
and no telemetry. The project gets nothing from your installation: no code, no
questions, no usage numbers and no crash reports.

This page describes goplsd and its plugin. What your agent or editor does with an
answer is up to that program. An agent usually sends it to the provider of its
model, like the output of any other tool.

## What it reads

- The Go files, `go.mod`, `go.work` and the embedded files of the projects that you
  open, the source of their dependencies and the Go SDK.
- The state of Git in these projects, such as the list of worktrees and changed files.
- With the plugin: the shell commands and searches of your agent, before they run.
  `goplsd remind` looks for a search in Go files, answers with the goplsd command
  for it and ends. It keeps neither the command nor the conversation, and it does not
  read the transcript of the session.

## What it stores

All of this is in directories that only your user can read:

| Content | macOS | Linux | Windows |
| --- | --- | --- | --- |
| The list of your projects with their paths and settings, and the installed program versions | `~/Library/Application Support/goplsd` | `~/.config/goplsd` | `%AppData%\goplsd` |
| Derived data for a faster start, and compiled packages for code with cgo | `~/Library/Caches/goplsd` | `~/.cache/goplsd` | `%LocalAppData%\goplsd` |
| Type information of packages, in the cache of gopls | `~/Library/Caches/gopls` | `~/.cache/gopls` | `%LocalAppData%\gopls` |

- The log of the login service has the time, the kind, the duration and the result of
  each request, with generated IDs. It has no questions, answers or source code. An
  error can contain a path. On macOS the log is `service.stderr.log` in the
  installation directory, on Linux it is in the journal of your user.
- The plugin keeps empty files for each agent, so that a reminder comes at most
  once in ten minutes, or in two minutes if the agent has asked goplsd about code
  in the last half hour. The name of a file is a hash.

`goplsd support` prints a report without names and paths. It goes to your terminal
and nowhere else.

## What it sends

The service listens on a private local socket. With the default engine it opens no
network port. A separate gopls process, if you select one, listens on a loopback
address of your machine only.

The service runs the Go command with downloads turned off. The Go command itself
follows your own setting of [Go telemetry](https://go.dev/doc/telemetry).

There are two exceptions, and you start both yourself:

- `goplsd mcp --prepare-public` lets the Go command download missing public modules
  of your project from `proxy.golang.org`. The proxy sees their names and versions.
  The plugin does not use this flag. The
  [guide](runtime.md#optional-public-dependency-preparation) has the limits.
- `goplsd dashboard` serves a page on `127.0.0.1` while you use it. It
  [loads nothing from the internet](dashboard.md#access-and-privacy).

## How to delete it

Stop and [remove the service](install.md#stop-and-removal) and disable the plugin.
Then delete the `goplsd` directories of the table. The cache of gopls is shared with
other programs that use gopls, and you can delete it at any time.

## Questions

Ask in the [issues](https://github.com/go-extras/goplsd/issues). For a security
problem, use the [private report](https://github.com/go-extras/goplsd/security/advisories/new).
