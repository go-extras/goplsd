---
name: goplsd-workspaces
description: "Implement or review goplsd project/worktree discovery, Go workspace or build-profile identity, file watching, freshness, semantic scope, and edit validation. Use when a request could analyze the wrong checkout or stale files. Skip transport-only protocol work and unrelated Go refactoring."
---

# Workspace identity and semantic scope

## Resolve the actual analysis context

Separate registry membership from a loaded analysis context. Identify the
physical checkout, resolved Go workspace, effective build profile, and backend
compatibility. A branch name, module path, relative filename, or Git common
directory cannot identify a unique analysis context.

Parse `git worktree list --porcelain -z` as NUL-delimited records and resolve
`.git` files and worktree metadata. Treat the common Git directory as grouping
information. Account for
bare repositories, nested checkouts, locks, moved or deleted worktrees, and a
new checkout reusing an old path. Preserve a generation or equivalent
incarnation check when path identity can be reused.

Resolve `go.work`, its modules, local replacements, and explicit `GOWORK`
settings, including `off`. Do not synthesize one workspace containing all
branches. Report duplicate module paths within a workspace explicitly while
keeping distinct worktree contexts independent. Apply platform path and URI
rules without conflating symlinks, case, or nonexistent paths.

Include the effective toolchain, target, tags, cgo and relevant environment in
compatibility decisions. Distinguish the launcher's executable/PATH from
per-view settings. Changing a profile must not reuse incompatible analysis.

## Establish freshness honestly

Treat watcher registration as a client-owned lifecycle, with applicable roots,
filters, deduplication, and release. Test new packages and topology changes,
not only modifications to an already-open file. Cover atomic replacement,
Git switch/reset, module files, local replacements, embed inputs, and lost
events.

Define what a freshness barrier observes and how concurrent writes affect its
result. Event delivery alone does not prove that analysis incorporated the
change. Recover missed or ambiguous state through a bounded rescan or context
reload, and return an explicit stale/unready outcome when the contract cannot
be met.

Keep saved-file contexts separate from editor overlays. Bind an agent to a
particular editor session only when selected explicitly; reconnect must not
invent or transfer unsaved content.

## Separate reads from effects

Semantic reads may return dependency locations outside the checkout. Edits
need stricter validation: originating context and generation, allowed target
roots, document versions or content preconditions, and resource operations.
Validate all targets before applying any change; reject stale or out-of-scope
proposals without partially applying them. Recheck preconditions at the
application boundary; an earlier preflight cannot exclude concurrent changes.

Use temporary real Git worktrees with identical module paths and different
contents to prove routing. Exercise nested explicit attachment, path reuse,
local replacement changes, and two editor states where relevant. A fixture
with differently named modules cannot establish same-module isolation.

Read the [architecture](../../../docs/architecture.md), current
[development guide](../../../docs/development.md), and
[sources](../../SOURCES.md) for the applicable contracts.
