# Agent skills research and selection

Reviewed on **2026-11-28**. This is a source review and a record of local design
decisions, not a benchmark of model quality or token savings. The survey covers
four Stokaro repositories and eight external candidate families. Repository
snapshots below distinguish current default-branch content from an open proposal.

The selected approach is small, original repository skills with explicit
triggers, a shared source of project facts, and deterministic local validation.
No third-party marketplace, global skill installation, runtime hook, or mandatory
multi-agent workflow is required.

## What is being selected

The [Agent Skills specification](https://agentskills.io/specification) defines a
skill as a directory containing a `SKILL.md` with required `name` and
`description` frontmatter. Scripts, references, and assets are optional. Its
progressive-disclosure model loads metadata first, instructions when relevant,
and supporting material as needed. The format does not make every host discover
the same repository directory.

A Markdown skill is therefore not equivalent to installing an executable plugin.
A plugin can also introduce hooks, processes, connectors, dependencies, and
configuration. Review those surfaces independently. A useful instruction does
not justify accepting its surrounding installer or workflow.

## Stokaro review

These are the reviewed default-branch snapshots, not claims that every file or
every historical PR in these repositories was audited.

| Repository and snapshot | Reviewed material | Decision for goplsd |
| --- | --- | --- |
| [stokaro/ptah](https://github.com/stokaro/ptah/tree/0b573d72b54cba9f6d11ab1a67c7202e602901a4), `master` | `.agents/skills/ptah-go-development/SKILL.md`, `ptah-validation/SKILL.md`; concurrency and semantic-tool references | Adapt narrow routing, Go lifetime ownership, validation tiers, and the separation between semantic tools and textual search. Lint/setup adaptation is reviewed separately against goplsd's actual toolchain. |
| [stokaro/kc](https://github.com/stokaro/kc/tree/4f3e7b165b793470daa226b322aefa48b490f134), `main` | `kc-go`, `kc-kubernetes`, `kc-verification`; debugging reference | Adapt runtime identity checks and bounded verification. Kubernetes-specific contracts are outside this daemon's scope. |
| [stokaro/hiewbie](https://github.com/stokaro/hiewbie/tree/e2979bd359368779fc50a85fb27300b4d908130e), `main` | `systematic-debugging`, `gh-fix-ci`, `docs/agent-tools.md` | Adapt evidence-led debugging and source-based CI diagnosis. Do not import Rust/toolchain assumptions. |
| [stokaro/arcforge](https://github.com/stokaro/arcforge/tree/18c2140c667fa6fc5660167be3bb33798b8b2e46), `main` | `docs/agent-skills.md`; debug, review, verify, and archive-safety skills | Adapt safety preconditions and production-path tests. Archive-editing rules are domain-specific. |

The reviewed setup/skill PRs were merged: Ptah [#6814](https://github.com/stokaro/ptah/pull/6814)
and [#6816](https://github.com/stokaro/ptah/pull/6816), KC
[#392](https://github.com/stokaro/kc/pull/392) and
[#393](https://github.com/stokaro/kc/pull/393), Hiewbie
[#2](https://github.com/stokaro/hiewbie/pull/2), and ArcForge
[#4](https://github.com/stokaro/arcforge/pull/4) and
[#8](https://github.com/stokaro/arcforge/pull/8). The default-branch pins above
are the content baseline.

Root licenses at those pins are MIT for Ptah, Hiewbie, and ArcForge, and
Apache-2.0 for KC. Individual imported skills retain their own licenses; for
example, Hiewbie's CI skill is Apache-2.0. The local instructions are original,
so these repositories are references, not a vendored skill distribution.

[Ptah PR #6858](https://github.com/stokaro/ptah/pull/6858), reviewed at
`2a1aad94e7cc4522c34f9b985c78d2a154da9af8`, was **open** at review time. It is
additional design input, not part of the default-branch baseline above. Its author
reports a gopls 0.21.1 experiment around direct MCP startup; that report is not a
new goplsd experiment and does not establish that a shared daemon with isolated
keeper sessions requires one process per worktree.

The comparison also found maintenance risks worth avoiding: KC's Claude skill
symlink needs a Windows strategy; Hiewbie's tool guidance disagreed with its
current Cargo workspace and had incomplete UX-skill routing; ArcForge duplicated
an older feature-status statement in skills after root documentation had changed.
For goplsd, supported commands and implementation status should have one canonical
development reference. Agent-specific entry points should route to canonical
skills rather than duplicate their bodies. This is explicit file routing, not a
claim that every host automatically registers these files as slash commands.

## External candidates

“Adapt” means write focused local instructions informed by the source.
“Reference” means consult or link the source without installing its bundle.
Pins record the reviewed material; they are not an automatic update channel.

| Candidate | Reviewed revision / license | Selection and limitation |
| --- | --- | --- |
| **Agent Skills specification** | [`83021e2be457a9b6679148719c1f6074f0ad975e`](https://github.com/agentskills/agentskills/tree/83021e2be457a9b6679148719c1f6074f0ad975e); code Apache-2.0, documentation CC-BY-4.0 | **Adopt** the minimal portable format and progressive disclosure. Keep descriptions about when to load the skill. Treat optional `allowed-tools` as host-dependent; the specification marks it experimental. |
| **Anthropic authoring guidance and skill-creator** | [Best practices](https://platform.claude.com/docs/en/agents-and-tools/agent-skills/best-practices); [skill-creator](https://github.com/anthropics/skills/blob/e4bb5d960d87126ff3b3a8af1a104b7db67560ba/skills/skill-creator/SKILL.md) at `e4bb5d960d87126ff3b3a8af1a104b7db67560ba`, Apache-2.0 for this skill | **Adapt** concise instructions, trigger tests, and realistic evaluation scenarios. Do not add the full authoring/evaluation package as a prerequisite for ordinary Go work. Check licenses per skill. |
| **OpenAI plugin examples** | [Current examples](https://github.com/openai/plugins/blob/981b02c0c44058b595f3b4180002c3ae3c806d40/README.md) at `981b02c0c44058b595f3b4180002c3ae3c806d40`; licenses depend on component | **Reference** packaging boundaries. [openai/skills](https://github.com/openai/skills/blob/49f948faa9258a0c61caceaf225e179651397431/README.md) explicitly marks itself deprecated and redirects to `openai/plugins`. Do not recommend the legacy catalog as the maintained distribution or install a marketplace for repository-only guidance. |
| **obra/superpowers** | [`22f0b463e7a5e579904dd6211a520321035526f7`](https://github.com/obra/superpowers/tree/22f0b463e7a5e579904dd6211a520321035526f7), v7.0.2 release commit; MIT | **Adapt selectively** from systematic debugging and verification. **Reject** blanket bootstrap, hook installation, and mandatory workflow chains for this repository. |
| **samber/cc-skills-golang** | [`d68d80aec298e1b74b37c2a472c002b5217248b3`](https://github.com/samber/cc-skills-golang/tree/d68d80aec298e1b74b37c2a472c002b5217248b3); MIT. Reviewed concurrency 1.2.1, context 1.3.1, testing 1.4.0 | **Adapt** goroutine ownership, cancellation, and behavioral tests. Correct overbroad prescriptions, remove unpinned tool installation, and specialize context ownership for persistent services. |
| **Jeffallan/claude-skills golang-pro** | [`plugin/skills/golang-pro/SKILL.md`](https://github.com/Jeffallan/claude-skills/blob/bdbd3bb9179a3512b92d2b0ce593b42e4b8fd819/plugin/skills/golang-pro/SKILL.md) at `bdbd3bb9179a3512b92d2b0ce593b42e4b8fd819`; skill 1.1.1, MIT | **Reference only**. Its compact entry file is useful structurally, but broad Go triggers and mandatory interface design, optimization, functional options, and 80% coverage are not appropriate for every change. |
| **Anthropic mcp-builder** | [`skills/mcp-builder/SKILL.md`](https://github.com/anthropics/skills/blob/e4bb5d960d87126ff3b3a8af1a104b7db67560ba/skills/mcp-builder/SKILL.md); Apache-2.0 for this skill | **Reference** protocol evaluation ideas. **Reject** server templates and tool-catalog redesign: this project preserves native gopls MCP behavior through a Go broker. The skill targets new API-wrapper servers and prefers TypeScript, with Python as an alternative. |
| **Official Go engineering and testing references** | [Code Review Comments](https://go.dev/wiki/CodeReviewComments), [Google Go style](https://google.github.io/styleguide/go/guide), [context](https://pkg.go.dev/context), [sync](https://pkg.go.dev/sync), [race detector](https://go.dev/doc/articles/race_detector), [synctest](https://pkg.go.dev/testing/synctest) | **Adopt as references** for original local Go guidance. These are documentation, not installable skills. Google style is Google's convention; apply relevant clarity and simplicity principles without importing every organization-specific rule. Match APIs to the repository's declared Go version. |

### Why selective adaptation matters

The reviewed
[Superpowers bootstrap](https://github.com/obra/superpowers/blob/22f0b463e7a5e579904dd6211a520321035526f7/skills/using-superpowers/SKILL.md)
makes even a small possibility of relevance a reason to invoke another skill
before acting. Its
[debugging skill](https://github.com/obra/superpowers/blob/22f0b463e7a5e579904dd6211a520321035526f7/skills/systematic-debugging/SKILL.md)
offers useful reproduction, evidence, and hypothesis discipline, but its broad
trigger includes simple failures. The local trigger should cover unclear,
nondeterministic, or recurring failures. A known mechanical correction does not
need an architecture investigation. Its
[verification skill](https://github.com/obra/superpowers/blob/22f0b463e7a5e579904dd6211a520321035526f7/skills/verification-before-completion/SKILL.md)
supports evidence before completion claims; goplsd can preserve that principle
without repeatedly running a full suite for unchanged code between updates.

The Samber
[concurrency](https://github.com/samber/cc-skills-golang/blob/d68d80aec298e1b74b37c2a472c002b5217248b3/skills/golang-concurrency/SKILL.md)
and
[context](https://github.com/samber/cc-skills-golang/blob/d68d80aec298e1b74b37c2a472c002b5217248b3/skills/golang-context/SKILL.md)
guidance needs daemon-specific interpretation. A backend and its keepers are
owned by the service; cancellation of the first requesting agent must not end
their lifetime. Each request still needs bounded cancellation. Transferring a
pointer through a channel can be valid with clear ownership; a blanket
copy-values rule is unnecessary. The standard library describes
[`sync.Map`](https://pkg.go.dev/sync#Map) as specialized and generally favors
ordinary typed maps with explicit coordination for maintaining invariants.

The reviewed
[testing skill](https://github.com/samber/cc-skills-golang/blob/d68d80aec298e1b74b37c2a472c002b5217248b3/skills/golang-testing/SKILL.md)
includes `gotests@latest` and generic timing/scaffolding rules. goplsd should
use pinned, necessary tools and tests proving its own contracts. No arbitrary
coverage target, per-test duration target, or requirement to make every test
table-driven is adopted.

## Project-specific guidance selected

The external collections do not capture the main correctness boundaries of this
project. Local skills should reinforce the
[architecture](architecture.md) and [upstream evidence](upstream-evidence.md):

- Worktree identity includes checkout paths, build configuration, and backend
  epoch. Matching module paths do not establish matching contexts.
- Keeper sessions own disk state; editor overlays require explicit attachment
  and isolation. Request cancellation must not destroy a shared keeper.
- MCP routing preserves upstream names, schemas, instructions, and results for
  admitted operations. Unsupported or out-of-scope operations receive explicit
  policy errors; output is not silently filtered.
- Filesystem events, fresh snapshots, cancellation, process ownership, endpoint
  access, and recovery need tests at the boundary where they actually occur.
  Source inspection alone cannot prove these behaviors.

The six canonical skills separate those concerns by the changed contract:

| Local skill | Relevant work | Do not load merely for |
| --- | --- | --- |
| `goplsd-go` | Nontrivial Go APIs, errors, and ownership | Prose, mechanical edits, dependency-only updates |
| `goplsd-protocols` | LSP/MCP framing, capabilities, session routing, native compatibility | Registry-only changes or unrelated Go code |
| `goplsd-lifecycle` | Goroutines, leases, queues, subprocesses, IPC, supervision | Pure synchronous transforms |
| `goplsd-workspaces` | Worktree/build identity, watchers, freshness, semantic edit scope | Transport-only protocol changes |
| `goplsd-verification` | Selecting/interpreting checks for substantive changes and PR readiness | Tiny prose or formatting changes without structural impact |
| `goplsd-debugging` | Unclear, nondeterministic, or recurring failures | Obvious mechanical corrections or planned feature work |

Canonical files live in `.agents/skills`. Agent-specific entry points route to
them without duplicating bodies or requiring filesystem symlinks. These skills
must not all activate merely because a task mentions Go.

For deterministic concurrency tests,
[`testing/synctest`](https://pkg.go.dev/testing/synctest) can control time and
goroutine progress within its test environment. It does not replace real gopls
subprocess, socket, and filesystem-watcher integration tests. The
[race detector](https://go.dev/doc/articles/race_detector) observes exercised
paths, so a passing unit run does not establish all lifecycle behavior. Select
targeted checks while iterating, then run the declared integration/race gates
when the affected behavior requires them. Report the actual commands and gaps.

## Context budget and maintenance

Context cost should be controlled by routing and file size, not an unmeasured
claim that a particular bundle saves tokens. At the reviewed revisions, the
three Samber entry files contain approximately 4,490 whitespace-delimited words
combined before references; Anthropic's skill-creator entry contains about
5,200. These are source-size observations, not model token counts or quality
scores.

For local skills, prefer a short main file, one level of optional references,
and explicit positive and negative triggers. A practical starting budget is
roughly 60–120 lines per main skill, adjusted when a necessary invariant would
otherwise be lost. Keep routine facts and runnable commands in the canonical
development document. Avoid an always-loaded textbook, recursive skill chains,
and duplicate copies for different agents.

Record each external influence in the repository source inventory with its
upstream URL, full commit, reviewed path, license, selection decision, and local
deviation. A source pin is review evidence, not permission to copy. Any later
verbatim or substantial adaptation must preserve the applicable notices;
goplsd's MIT license does not replace upstream license terms. Reference-only
material is not vendored.

Updates should be explicit PRs: inspect the upstream diff, confirm triggers and
links still match, verify any executable dependency separately, and run the
local structural checks plus a few representative transfer scenarios. Do not
track `latest` through an installer or silently refresh workflow instructions.
The source review did not run third-party installers or execute their scripts.

A useful evaluation includes ordinary behavior and exceptions: an agent
cancellation during a shared session, two same-module-path worktrees, a stale
snapshot after a branch switch, a targeted CI failure, and a documentation-only
change. Check whether the agent chooses relevant guidance, preserves the stated
invariants, selects proportionate validation, and stops once evidence is
sufficient. Passing these scenarios is evidence about those cases, not a general
claim about skill effectiveness.
