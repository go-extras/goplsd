# Native effect audit: gopls v0.24.0

Inspected upstream `golang.org/x/tools/gopls@v0.24.0`, source commit
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`. The private-listener patch does not
change semantic tool handlers. `NativeAudit` enumerates every default and optional
tool in `internal/mcp/mcp.go:addToolByName`; unknown tools fail closed.

| Surface | Policy | Evidence |
| --- | --- | --- |
| Workspace, package API, search, references, file/context/metadata queries | Read | Corresponding `internal/mcp` handlers inspect snapshots and package metadata. |
| `go_rename_symbol` | Validate proposal | `rename_symbol.go` calls `golang.Rename`, then `writeUnifiedDiff`. It returns text and does not apply the changes. |
| `go_diagnostics`, `go_file_diagnostics` | Validate proposal | `file_diagnostics.go:summarizeDiagnostics` embeds quick-fix unified diffs. It requests `CodeAction` but never runs a returned command. |
| `go_vulncheck` | Explicit denial. The native catalog keeps the entry, and a `--resilient` connection leaves it out | `internal/vulncheck/scan/command.go:RunGovulncheck` executes a child gopls with package/directory selectors and unbounded upstream log/result buffers. A bounded, independently authorized subprocess capability is outside this implementation. |
| LSP `workspace/applyEdit` | Denied by keeper | Native sessions have no write capability. |
| LSP `workspace/executeCommand` | Not exposed to native MCP clients | No audited native handler forwards an arbitrary execute command. |

The embedded core adds `go_call_hierarchy`. It is classified as Read:
`internal/mcp/call_hierarchy.go` in the fork runs reference, implementation and
symbol queries on one snapshot and returns text. It starts no process and
proposes no edit. Its `file` and `from_file` arguments pass the same scope check
as the other file selectors.

Unified diff text remains byte-for-byte native text. Validation covers all file
headers, including create/delete/rename pairs; paths inside hunks are ordinary
source text. A failure rejects the entire result. The broker attaches proposal
identity/profile/client/disk revision and existence/SHA-256 preconditions to its
own metadata, without converting text into a `WorkspaceEdit`.

Structured LSP `WorkspaceEdit` validation is a separate function. It verifies
both forms, UTF-16 ranges, versions, resource-operation endpoints, annotations,
and physical edit roots. gopls marks a file without an editor buffer with
version 0 instead of null; for a document the editor has not opened, version 0
is validated like null, against the disk content digest. An open document must
match its version. External dependency roots are readable only unless
explicitly permitted. Nested checkouts remain excluded, and so do nested
repositories that contain a module but no main module. Edit and resource
paths with a `.git` component, or with a `.` or `..` segment in the URI, are
refused. A create followed by text edits of the created file is validated
against its proposed content in memory. Other ordered operations that reuse a
path and directory resource operations are explicitly unsupported.
No validator applies anything or promises an atomic filesystem transaction.

Normal Go analysis may populate toolchain/module/build caches. That is distinct
from permission to apply source edits. Any future native tool or backend version
must repeat the audit and the no-write tests before its capability is enabled.

Sources:

- <https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/mcp/mcp.go>
- <https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/mcp/rename_symbol.go>
- <https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/mcp/file_diagnostics.go>
- <https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/vulncheck/scan/command.go>
