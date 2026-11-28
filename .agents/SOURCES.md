# Sources for repository guidance

This suite is an original, repository-specific synthesis written for goplsd.
No upstream skill file, reference chapter, helper script, or executable was
copied into it. The sources below informed the selection of rules and the
failure cases worth checking. This is attribution and review provenance, not
an instruction to preload external documents.

Read [the research review](../docs/skills-research.md) when changing the suite.
The [architecture](../docs/architecture.md) and
[upstream evidence](../docs/upstream-evidence.md) define goplsd's design and
audited upstream assumptions. Current implementation status and commands belong
only in [the development guide](../docs/development.md).

## Organization sources

The default-branch snapshots below were inspected on 2026-11-28. Relevant PR
statuses were checked separately. Links use immutable revisions so subsequent
changes do not silently alter the provenance.

| Source | Selected material | Application |
| --- | --- | --- |
| Ptah, `0b573d72b54cba9f6d11ab1a67c7202e602901a4` | [Go development](https://github.com/stokaro/ptah/blob/0b573d72b54cba9f6d11ab1a67c7202e602901a4/.agents/skills/ptah-go-development/SKILL.md), [concurrency](https://github.com/stokaro/ptah/blob/0b573d72b54cba9f6d11ab1a67c7202e602901a4/.agents/references/go-concurrency.md), [semantic tools](https://github.com/stokaro/ptah/blob/0b573d72b54cba9f6d11ab1a67c7202e602901a4/.agents/references/go-semantic-tools.md), [validation](https://github.com/stokaro/ptah/blob/0b573d72b54cba9f6d11ab1a67c7202e602901a4/.agents/skills/ptah-validation/SKILL.md) | Go ownership and error contracts; cancellation versus completion; build-context evidence; bounded verification |
| KC, `4f3e7b165b793470daa226b322aefa48b490f134` | [Go](https://github.com/stokaro/kc/blob/4f3e7b165b793470daa226b322aefa48b490f134/.agents/skills/kc-go/SKILL.md), [Kubernetes identity](https://github.com/stokaro/kc/blob/4f3e7b165b793470daa226b322aefa48b490f134/.agents/skills/kc-kubernetes/SKILL.md), [verification](https://github.com/stokaro/kc/blob/4f3e7b165b793470daa226b322aefa48b490f134/.agents/skills/kc-verification/SKILL.md) | Narrow triggers; connection-generation identity applied to backend sessions; isolated fixtures and targeted checks |
| Hiewbie, `e2979bd359368779fc50a85fb27300b4d908130e` | [debugging](https://github.com/stokaro/hiewbie/blob/e2979bd359368779fc50a85fb27300b4d908130e/.agents/skills/systematic-debugging/SKILL.md), [CI diagnosis](https://github.com/stokaro/hiewbie/blob/e2979bd359368779fc50a85fb27300b4d908130e/.agents/skills/gh-fix-ci/SKILL.md), [agent tools](https://github.com/stokaro/hiewbie/blob/e2979bd359368779fc50a85fb27300b4d908130e/docs/agent-tools.md) | Falsifiable investigation; exact revision/run evidence; preserve raw output and command status |
| ArcForge, `18c2140c667fa6fc5660167be3bb33798b8b2e46` | [suite design](https://github.com/stokaro/arcforge/blob/18c2140c667fa6fc5660167be3bb33798b8b2e46/docs/agent-skills.md), [archive safety](https://github.com/stokaro/arcforge/blob/18c2140c667fa6fc5660167be3bb33798b8b2e46/.agents/skills/arcforge-archive-safety/SKILL.md) | Progressive disclosure; attribution and structural checks; filesystem/process ownership translated to daemon boundaries |

Ptah [#6814](https://github.com/stokaro/ptah/pull/6814) and
[#6816](https://github.com/stokaro/ptah/pull/6816), KC
[#392](https://github.com/stokaro/kc/pull/392) and
[#393](https://github.com/stokaro/kc/pull/393), Hiewbie
[#2](https://github.com/stokaro/hiewbie/pull/2), and ArcForge
[#4](https://github.com/stokaro/arcforge/pull/4) and
[#8](https://github.com/stokaro/arcforge/pull/8) were merged at inspection.

Ptah [#6858](https://github.com/stokaro/ptah/pull/6858), head
`2a1aad94e7cc4522c34f9b985c78d2a154da9af8`, was **open**, not part of the
default-branch snapshot. Its bounded-output and CI-wait proposals were reviewed.
Its reported gopls v0.21.1 experiment and session-cost figures were not
independently reproduced. The direct-launch advice does not establish a
requirement for one backend process per worktree.

The new skills omit database engine rules, Kubernetes libraries, Rust
conventions, external orchestration frameworks, global installers, and copied
project-specific test styles. They also avoid repeating implementation
inventories that had drifted between upstream instruction files.

## Primary technical references

- [Go code review comments](https://go.dev/wiki/CodeReviewComments) and
  [context](https://pkg.go.dev/context): idioms, cancellation ownership, and
  API contracts. Use the repository's supported Go version for API availability.
- [Git worktree documentation](https://git-scm.com/docs/git-worktree) and
  [Go workspace reference](https://go.dev/ref/mod#workspaces): structured
  discovery and workspace semantics. These do not make a Git common directory
  or a module path an analysis-session identity.
- [Audited gopls v0.24.0 MCP implementation](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/mcp/mcp.go)
  and [rename handler](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/mcp/rename_symbol.go):
  the native rename response is a unified-diff proposal. This is a
  version-specific source observation; verify compatibility on upgrade.
- [Claude instruction imports](https://code.claude.com/docs/en/memory) and
  [Claude skills](https://code.claude.com/docs/en/skills): a plain
  `CLAUDE.md` importing `AGENTS.md` supports shared project instructions.
  Automatic Claude skill discovery uses its documented skill locations;
  Markdown links in the router provide explicit file-based guidance.
  No symlink or automatic slash-command registration is claimed.

Repository-local skill structure follows the two-field `name` /
`description` frontmatter and progressive-disclosure approach described by
the skill-creator guidance. The personal-installation workflow does not apply
to this repository-scoped suite. There are no generated UI metadata files,
global hooks, or automatic upstream updates.

## Updating provenance and evaluating changes

Keep source paths and revisions with any substantive adaptation. If a future
change copies source, skill text, or helpers, retain the applicable license,
copyright, and required notices with those files; root repository licenses
alone do not describe all imported skill material.

Validate routing, frontmatter, local links, and size limits after edits.
Evaluate behavior separately with realistic tasks and raw artifacts, without
supplying expected conclusions. Record whether a result came from static
inspection, a fresh agent task, or an actual client/runtime test. Neither small
files nor valid metadata establish reduced token use or reliable triggering.
