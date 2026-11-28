# Contributing

Start with the [development guide](docs/development.md) for implemented scope and commands, then the [roadmap](docs/roadmap.md), [architecture](docs/architecture.md), and [umbrella issue #1](https://github.com/go-extras/goplsd/issues/1). Sxx identifiers are stable planning references; link the corresponding issue when implementing a story. Coding agents should read [AGENTS.md](AGENTS.md) and select only the skills relevant to their change.

## Work scope

Keep a change tied to a story and its acceptance criteria. Record dependencies and explain any architecture change using evidence. [S02](https://github.com/go-extras/goplsd/issues/3) is the first runtime feasibility gate: source inspection, generated scaffolding, or a successful TCP connection does not complete it. Do not describe proposed commands as available features.

Preserve the core boundaries: separate checkout/build contexts, independent editor overlays, native MCP semantics, explicit freshness, and backend-epoch-scoped handles. A wrapper must not apply source edits simply because a native tool returned a rename proposal.

## Validation

Use `make check` for the local foundation gate. `make test-race` and `make security` are explicit local checks and required CI coverage. The [development guide](docs/development.md#check-commands) lists focused targets and platform commands. Start with the affected production path; broaden checks for a concrete remaining risk or the final gate. Reuse valid unchanged results and preserve command exit status when retaining logs. Report exact toolchain/backend versions and observed results, distinguishing passed, failed, skipped, and pending checks.

Use temporary repositories, real worktrees where topology matters, isolated runtime/configuration paths, and owned test processes. Tests must not contact a contributor's running daemon, read their private project registry, or kill a process identified only by PID. Cover wrong-context results, stale state, cancellation, and cleanup with automated fixtures. Manual editor checks supplement automated protocol coverage.

Changes to discovery or internal gopls extensions need compatibility tests. Performance changes need a reproducible baseline and measurements; reduced process count alone does not prove reduced memory or latency. Fault and platform tests should report skipped coverage honestly.

## Pull requests and licensing

Explain the problem, resulting behavior, validation, and remaining limits. Include relevant issue links and concise evidence; keep credentials and private paths out of logs and fixtures. Document changes to public configuration or lifecycle behavior.

Use a focused branch and a pull request. Do not commit generated binaries, local
tool installations, private configuration, or dependency caches. Update the
development guide when implemented scope changes. Keep Go analyzer pins in
`tools/versions.env`, Python policy dependencies in `tools/requirements.txt`,
Go compatibility in `go.mod`, and action pins at full commit
SHAs. The aggregate CI check must succeed before merge; maintainers review
dependency and automation changes without bot automerge.

Original contributions use MIT. Preserve the applicable license and notices when copying upstream code. Follow the conservative [fork policy](docs/upstream-evidence.md#fork-and-attribution-policy) before introducing an embedded or modified gopls implementation.
