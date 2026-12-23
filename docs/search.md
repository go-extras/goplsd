# Search selected projects

Start a normal [MCP connection](runtime.md) with the additional `--multi` flag:

```sh
goplsd mcp --multi
```

Call `goplsd_contexts` to obtain the current context IDs. Set its `path`
argument to a file or directory to get only that project. On a `--resilient`
connection, a call without `path` lists only the contexts of the project
directories, so set `path` for a worktree. Each choice identifies
its project, checkout root, and build profile. Listing choices does not start
backends. Call `goplsd_search` with an explicit list of IDs:

```json
{
  "operation": "workspace_symbols",
  "contextIds": ["REPLACE_WITH_MAIN_ID", "REPLACE_WITH_WORKTREE_ID"],
  "query": "HandleRequest"
}
```

The tool searches saved files through native gopls `go_search`. It requires
1–16 distinct context IDs and a nonblank query up to 512 UTF-8 bytes. It reports
results in the supplied order in `structuredContent.contexts`. A completed
entry carries the native result, the project/root/profile, and the observed
disk revision, sequence, backend epoch, and generation. Sequence, epoch, and
generation are decimal strings so JSON clients retain their precision.
Identical names and repeated dependency locations remain separate entries.

Each group records its own freshness-checked observation. Concurrent writes
can move one checkout forward before another finishes. The response reports
these separate observations, including when a later context fails. After a
validated observation is ready, the service publishes it while closing the
temporary native connection. The connection still counts against search
capacity until cleanup finishes. Cleanup failures are logged by the service
and the successful observation stays completed.

| State | Meaning |
| --- | --- |
| `completed` | Native search finished and passed the saved-file freshness check. |
| `failed` | The context, its checkout, or its backend could not complete the operation. |
| `timed_out` | Work started and exceeded the request budget. |
| `pending` | The request budget expired or the request was canceled before work started. |
| `skipped` | Admission or the bounded result size prevented inclusion. |

`complete` is true when every context completed. A completed entry of a project
with [missing dependencies](runtime.md#work-with-a-project-that-has-missing-dependencies)
also has `incomplete`: the counts, the reasons and the packages whose matches
can be missing. Inspect each unsuccessful
entry's `failure.code` to decide whether to refresh the context list, restore
the checkout, or retry a smaller selection. Client cancellation follows normal
MCP cancellation and can end delivery of the entire response. Pending contexts
have no dispatched work. Started work receives cancellation when its budget
ends and retains its slot until cleanup finishes. A selected context may load
cold under the usual manager limits. Each request uses at most two workers, with a separate
process-wide bound and a 128 KiB native result limit per context. Oversized
groups are reported as skipped with a reason.

`workspace_symbols` supports discovery by name. Requests for cross-context
references, implementations, rename, or edit application return a capability
error. Use a native single-context tool when semantic identity or unsaved
editor state matters. The existing `goplsd_dispatch` and single-context tools
retain their original schemas and routing.
