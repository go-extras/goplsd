# Shared engine compatibility contract

Issue [#341](https://github.com/go-extras/goplsd/issues/341) replaces native
gopls with a shared semantic engine. Its first step freezes what that engine
must provide. The contract compares the private v0.24 backend with the
embedded v0.25 core selected by `serve --engine`.

## Baseline

The contract is bound to the qualified private backend:

| Field | Value |
| --- | --- |
| Upstream release | `gopls/v0.24.0` |
| Private variant | `v0.24.0-goplsd.4` (`patches/gopls-v0.24.0-private-mcp.patch`) |
| Source revision | `1f9922d1dcc5836d5c5bcb552c8fed230f885372` |
| Module checksum | `h1:nPO/LffYa4sP62Ueuema5PPnZPGaZjGl+vZGvbTek4g=` |
| MCP protocol and server version | `2025-11-25`, `v1.0.0` |

`TestContractBaselineIsTheQualifiedBackend` checks these values against
`scripts/build-backend.py`, the release fixture and the edit-guard audit, so a
backend upgrade cannot change the baseline silently.

## Where the contract lives

[`internal/parity/contract.json`](../internal/parity/contract.json) is the
canonical, machine-readable contract. Its fixtures in
[`internal/parity/baseline`](../internal/parity/baseline) were captured from
the qualified backend:

- `lsp-initialize.json`: the client capabilities and initialization options
  the harness sends, and the backend's `initialize` result.
- `api.json`: `gopls api-json` without documentation text, which lists 45
  user options, 248 analyzers (161 on by default), 8 code lenses and 8 inlay
  hints.
- `methods.json`: the protocol inventory derived from the pinned source. It
  holds 45 implemented client methods and 31 that the baseline leaves
  unimplemented. It also holds the 11 messages that the server sends.

Each entry records its inputs, outputs, scope, supported profiles,
configuration semantics, error behavior, current owner, status and
conformance tests. Per-section defaults supply the shared wording, and
`parity.Load` refuses an entry without any of these fields. A missing or
partial entry must say what is missing. An excluded entry must give the
reason.

## Status

| Surface | Entries | Missing | Partial | Shared | Excluded |
| --- | ---: | ---: | ---: | ---: | ---: |
| MCP tools and cross-project search | 20 | 0 | 0 | 19 | 1 |
| LSP methods (client and server) | 57 | 0 | 0 | 55 | 2 |
| `workspace/executeCommand` commands | 50 | 0 | 0 | 11 | 39 |
| `gopls.apply_fix` fixes | 14 | 0 | 0 | 14 | 0 |
| Code action kinds | 36 | 0 | 0 | 26 | 10 |
| Code lenses | 8 | 0 | 0 | 0 | 8 |
| Inlay hints | 8 | 0 | 0 | 8 | 0 |
| Settings | 48 | 0 | 2 | 42 | 4 |
| Analyzer diagnostics | 1 | 0 | 0 | 1 | 0 |

The private backend does not have the MCP tools `go_call_hierarchy` and
`go_symbol_source`. The contract marks them with the catalog `engine`, their
schemas are in `internal/service/engine_catalog.json`, and only the engine runs
their cases.
The engine also names the enclosing declaration of each reference in
`go_references` and `go_symbol_references`. The comparison of both backends
ignores these lines. In `go_diagnostics` the engine counts lines and columns
from one and writes a repeated diagnostic once. The private backend counts from
zero, so the comparison converts its positions first.

### Selecting the service and the tools

| Service command | Where gopls runs | Package sharing across worktrees |
| --- | --- | --- |
| `goplsd serve` or `goplsd serve --engine --share-packages` | Inside goplsd | On for compatible inputs |
| `goplsd serve --share-packages=false` | Inside goplsd | Off |
| `goplsd serve --backend PATH --backend-manifest FILE` | In a supervised private process | The private backend's own caches |

Both private backend arguments are required together. Mixing either
argument with `--engine` fails at startup. See the [runtime guide](runtime.md#embedded-engine)
for the executable and manifest paths.

To check a running service, run `goplsd status --json`.
`result.backendProcesses.engine` is `embedded` in both embedded modes.
The session counters under `result.backendProcesses.sessions` show how
many keeper and editor sessions the engine has opened.

Plain `goplsd mcp` offers the selected service's tools. The client can
request `--indexed` for saved-file navigation or `--hybrid` to combine
indexed navigation with session tools. In Hybrid, a supported fallback
from the index goes to the selected service. The answer identifies
`goplsd-engine` on the default service and `native-gopls` on the private
service. goplsd owns the three `goplsd_index_*` tools and the
`fileWatcher` setting. The index interprets `env` and `directoryFilters`
only in part.

`TestEngineSharedEngineBaseline` and `TestEngineSharedEngineBaselineWithSharing`
exercise the embedded core against the compatibility cases. Each shared
entry lists its tests. The [standalone package check](releases.md#standalone-engine-candidates)
exercises a broker installed without a gopls executable. The
[resource and latency comparisons](shared-engine-qualification.md)
measure separate requirements for release.

## Exclusions

Excluded entries are outside the requirement because goplsd policy refuses
them or makes them unusable. They are not missing functionality, and the
contract records each reason:

- `go_vulncheck` and the 39 commands outside the editor effect policy
  (`internal/editor/commands.go`). They run programs or the go command, use
  the network, write files directly, open listeners, or have no effect audit.
- The 10 code action kinds whose command is one of those denied commands,
  for example `source.assembly`, `source.test` and `refactor.move.moveType`.
- All 8 code lenses. Every baseline lens runs a denied command.
- `workspace/didChangeWorkspaceFolders`. An editor session is bound to the
  folders it resolved at `initialize`, and goplsd ends the session with
  `conflict`.
- `window/showMessageRequest` and the `telemetryPrompt` setting. The baseline
  prompts only for telemetry, and goplsd turns that off.
- The `vulncheck` setting, which goplsd forces to `Off`.
- `moveType` and `moveDeclaration` controlled actions whose commands
  goplsd refuses in both modes. The v0.24 backend accepts both options.
  The v0.25 core removed both options and the Move Type action. It still
  advertises Move Declaration and checks client dialog support.

Before enabling the embedded engine, delete both move options from profile
settings, editor initialization options and `workspace/configuration`
responses. Even an explicit `false` triggers an `unexpected setting`
message naming the option. The keeper treats this as a failed load.

The upstream methods that gopls v0.24.0 leaves unimplemented, such as
`textDocument/declaration` and `completionItem/resolve`, are not part of the
contract.

## Conformance

`TestNativeSharedEngineBaseline` in `internal/service` covers each contract
entry through goplsd against the qualified backend. Each entry's
conformance list names its case. The test:

- calls every native MCP tool with all optional tools enabled and checks
  that `go_vulncheck` is refused;
- checks that the editor receives the frozen capabilities, with only the
  admitted commands advertised;
- requests every non-excluded code action kind at a fixed position and
  resolves each `apply_fix` fix to an edit;
- runs every admitted command, including the interactive
  `implement_interface` and `modify_tags` flows;
- sends every implemented client method and notification, and observes every
  required server message;
- checks every inlay hint kind by its label.

Without `GOPLSD_TEST_PRIVATE_GOPLS` the test skips. `make private-service`
runs it with the other native gates. Other tests need no backend:

| Test | Package | Checks |
| --- | --- | --- |
| `TestContractMethodsMatchTheBaselineInventory` | `internal/parity` | Every implemented method and advertised capability has an entry |
| `TestContractCommandsCodeActionsLensesAndHintsMatchTheBaseline` | `internal/parity` | Commands, code action kinds, lenses and hints match the fixtures |
| `TestContractSettingsAndAnalyzersMatchTheBaseline` | `internal/parity` | Settings and analyzer counts match `api.json` |
| `TestContractConformanceCasesExist` | `internal/parity` | Every conformance case names an existing test |
| `TestSharedEngineContractMatchesTheMCPCatalog` | `internal/service` | Catalog, Hybrid defaults, indexed tool names and index-accepted settings |
| `TestSharedEngineBaselineHarnessCoversTheContract` | `internal/service` | The harness has a fixture position for every code action kind and fix |
| `TestCommandPolicyMatchesTheSharedEngineContract` | `internal/editor` | The effect policy admits exactly the admitted commands and fixes |

`TestNativeBaselineAPIMatchesTheBackend` in `internal/parity` compares
`api.json` with a fresh `gopls api-json` from the selected backend.

## Baseline behavior worth knowing

Recording the baseline exposed behavior that a replacement must reproduce
and that the earlier inventories did not list:

- The baseline implements pull diagnostics (`textDocument/diagnostic`)
  without advertising them.
- `source.fixAll` comes from the `simplifycompositelit`, `simplifyrange` and
  `simplifyslice` analyzers.
- `gopls.add_test` opens the new test through `window/showDocument` after
  the editor applies the edit.
- `implement_interface` and `modify_tags` are interactive. They use
  `command/resolve` forms and `interactive/listEnum`, and the code action is
  offered only to clients that declare `experimental.interactiveResolve`.
- The `unusedparams` quick fix carries an empty edit and an `apply_fix`
  command, which proposes the edit through `workspace/applyEdit`.
- The backend publishes analyzer diagnostics only for open files.
- The backend unregisters a watch registration only after the client
  accepted it. A new view, such as a nested module whose file is opened,
  replaces the registration. Creating a `go.mod` while a session runs
  starts a new native session instead.

## Limits

The harness checks the result of each operation on a small fixture.
`TestDifferentialSharedEngineBaseline` compares the recorded native and
embedded answers. The settings case checks the frozen initialization
options and both boolean values of each removed move option. It does
not exercise every possible setting value or measure the resource and
latency gates of #251.

## Refreshing the baseline

A backend upgrade needs a source audit, a new matrix row and new fixtures
(see [compatibility](compatibility.md)). For this contract it also needs:

1. Capture `initialize` with the client capabilities in
   `lsp-initialize.json`, and capture `gopls api-json`.
2. Derive `methods.json` from the new revision's `internal/protocol` and
   `internal/server/unimplemented.go`.
3. Update `contract.json` until the `internal/parity` tests pass, then run
   `make private-service`.
