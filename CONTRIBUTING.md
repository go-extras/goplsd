# Contributing

The project is currently planning implementation. Start with the [roadmap](docs/roadmap.md), [architecture](docs/architecture.md), and [umbrella issue #1](https://github.com/go-extras/goplsd/issues/1). Sxx identifiers are stable planning references; link the corresponding issue when implementing a story.

## Work scope

Keep a change tied to a story and its acceptance criteria. Record dependencies and explain any architecture change using evidence. [S02](https://github.com/go-extras/goplsd/issues/3) is the first runtime feasibility gate: source inspection, generated scaffolding, or a successful TCP connection does not complete it. Do not describe proposed commands as available features.

Preserve the core boundaries: separate checkout/build contexts, independent editor overlays, native MCP semantics, explicit freshness, and backend-epoch-scoped handles. A wrapper must not apply source edits simply because a native tool returned a rename proposal.

## Validation

[S01](https://github.com/go-extras/goplsd/issues/2) will establish the actual build and check commands. Until those exist, do not add documentation claiming that an unimplemented test suite passes. Once available, run the relevant checks and report exact backend/toolchain versions and observed results.

Use temporary repositories, real worktrees where topology matters, isolated runtime/configuration paths, and owned test processes. Tests must not contact a contributor's running daemon, read their private project registry, or kill a process identified only by PID. Cover wrong-context results, stale state, cancellation, and cleanup with automated fixtures. Manual editor checks supplement automated protocol coverage.

Changes to discovery or internal gopls extensions need compatibility tests. Performance changes need a reproducible baseline and measurements; reduced process count alone does not prove reduced memory or latency. Fault and platform tests should report skipped coverage honestly.

## Pull requests and licensing

Explain the problem, resulting behavior, validation, and remaining limits. Include relevant issue links and concise evidence; keep credentials and private paths out of logs and fixtures. Document changes to public configuration or lifecycle behavior.

Original contributions use MIT. Preserve the applicable license and notices when copying upstream code. Follow the conservative [fork policy](docs/upstream-evidence.md#fork-and-attribution-policy) before introducing an embedded or modified gopls implementation.
