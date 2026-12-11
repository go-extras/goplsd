# Shared engine architecture

Status: **proposed** for [#341](https://github.com/go-extras/goplsd/issues/341)
step 2. This page compares the two candidate foundations named by the issue
and recommends one. A maintainer must accept the recommendation before the
fork work in "Delivery" starts. The integrated slice that would prove the
choice does not exist yet.

## Requirement

The [frozen contract](shared-engine-contract.md) asks the shared engine for
57 LSP methods, 11 admitted commands, 14 fixes, 26 code action kinds, 8
inlay hint kinds, the analyzer baseline (248 analyzers, 161 on by default)
and 15 MCP tools. It also asks for error-tolerant analysis, cold attachment
to broken code and isolated unsaved buffers. The engine must share unchanged
package work across worktrees and clients.

## What one gopls process shares today

The qualified backend keeps one `cache.Cache` for every session. That cache
holds only a memoized file system and goimports state. The parse cache
belongs to each session, the metadata graph to each view, and type-checked
packages and their indexes to each snapshot. Export data, analysis
summaries, diagnostics, cross-references, method sets, test indexes and
symbols are written to the on-disk `filecache`. That cache is keyed by a
package key that hashes every input of the package, and it is shared across
sessions and processes.
[Cache](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/cache.go),
[Session](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/session.go),
[Snapshot](https://github.com/golang/tools/blob/1f9922d1dcc5836d5c5bcb552c8fed230f885372/gopls/internal/cache/snapshot.go)

Identical worktrees therefore reuse disk results, but each session parses,
loads metadata and type-checks the packages it needs again, and keeps them
in memory. `scripts/probe_shared_sessions.py` measures this directly. It
attaches four identical copies of this repository (480 Go files) to one
private backend, opens two files in each and records the live heap after
garbage collection:

| Run | 1 session | 2 | 3 | 4 | Mean per added worktree |
| --- | ---: | ---: | ---: | ---: | ---: |
| A | 195 MiB | 275 | 320 | 356 | 54 MiB |
| B | 177 MiB | 238 | 282 | 333 | 52 MiB |

These runs used macOS arm64, `v0.24.0-goplsd.4` and 25 s of settling per
session. The host was busy, with a one-minute load average of about 25 on
11 CPUs. An earlier run with 15 s of settling measured 667 MiB for the first
session while background analysis was still running, and is excluded. Each
identical worktree adds about 30% of the first session's live heap. That
heap is duplicated work, not new information. The existing large-corpus
reports show the same shape at scale. On Ptah under LSP, ten worktrees used
24–27 GiB PSS against 3.7–3.8 GiB for one
([Ptah scale](ptah-scale.md), [performance research](performance-research.md)).

The saved-file index removes that duplication for navigation. An identical
worktree costs no parse or type check, and memory at ten worktrees is
95–96% lower ([acceptance](indexed-agent-acceptance.md)). It reaches that
by keeping only compact facts from complete, valid packages.

## Options

### A. Extend the semantic index

Add lazy syntax, types and analyzer state to the immutable package artifacts
of `internal/semanticindex`. Then implement the contract on that state.

- The sharing, verified inputs, persistence and resource gates already
  exist and pass for navigation.
- The index rejects incomplete and erroneous packages. It publishes nothing
  until a package graph is complete, and it keeps no syntax trees or
  `go/types` objects. The diagnostics prototype that worked around this
  timed out on navigation after the first clean save, and the cause was
  never attributed ([study](indexed-diagnostics-feasibility.md)).
- Nearly every contract entry would need a new implementation. Completion,
  refactorings, code actions, fixes, inlay hints and most analyzers live in
  `gopls/internal`, a module-internal tree that another module cannot
  import. Reusing them means copying them and adapting their pervasive
  dependence on gopls `cache.Snapshot`, `cache.Package` and parsed-file
  types to a different storage model.

### B. Adopt the gopls core and share its storage

Fork the qualified gopls core (`cache`, `golang`, `server`, `analysis`,
`protocol` and their internal `x/tools` dependencies) into goplsd and run it
in the broker process. Replace its per-session and per-view storage with
process-wide storage keyed by the inputs it already hashes.

- Parity follows from the source: `TestNativeSharedEngineBaseline` can run
  against the embedded core unchanged. Error-tolerant analysis, partial
  packages, diagnostics on broken code, cold attachment to invalid code and
  per-session overlays already exist upstream.
- The package key already covers all transitive inputs, so equal keys
  identify equal type-checking results. Sharing is a storage change that
  is local to `cache`. Feature code does not change.
- The parse cache can move from the session to the process. Type-checked
  packages and their indexes can live in a reference-counted, process-wide
  map keyed by package key, and metadata in one keyed by verified load
  inputs. The index's input proofs are a candidate source for that last
  key.
- The cost is the fork. The core is about 92,000 lines without tests
  (`golang` 36k, `cache` 19k, `protocol` 18k, `server` 8k, `analysis` 8k)
  plus 188 `x/tools` packages in its dependency closure. Go does not allow
  importing `gopls/internal` from another module, even with `replace`. The
  fork must therefore be a module inside this repository, with the goplsd
  entry point in its tree. Each upstream upgrade becomes a rebase of a
  patch series, as the private backend patch is today, and those patches
  will be larger. The upstream BSD license and notices carry over.

## Recommendation

Choose **B**. Option A would reimplement or copy most of the same upstream
code and adapt it to a storage model that cannot represent broken code. The
recommendation does not keep a native process for any contract entry. Keep
the index as the navigation path until B meets the #44 navigation gates
itself, then retire it or keep only the parts that B reuses.

## Delivery

1. **Fork mechanics.** Generate `third_party/gopls` from the pinned module
   and an ordered patch series, starting with the existing private patch.
   Use it through a `replace` directive, and check that the tree matches
   its patches in CI. The goplsd entry package lives inside the fork.
2. **In-process engine.** Serve keeper and editor sessions from the
   embedded core behind the existing manager and editor interfaces.
   `TestNativeSharedEngineBaseline` must pass with no backend executable.
   This step removes the backend bundle but does not yet share more.
3. **Shared storage.** Share the parse cache, type-checked packages and
   their indexes across sessions by package key, then metadata by load
   inputs. Add counters for parses, type checks, cache hits and retained
   bytes per kind, and bound retention by reference counts and a budget.
4. **Integrated slice.** Use three worktrees with shared dependencies.
   Cover diagnostics on broken code, exact navigation after recovery and a
   cold attach to an invalid worktree, through MCP and two editors.
   Proceed only if:
   - identical packages are type-checked once;
   - the probe's live heap per added identical worktree is at most 10% of
     the first session;
   - every response meets the request deadline in both execution orders;
   - the baseline harness still passes.

Steps 1 and 2 remove the native process. Step 3 is what makes the engine
shared. The resource and latency gates of #251 apply after step 4.

## Reproduce the probe

```sh
for i in 1 2 3 4; do rsync -a --exclude .git ./ "$work/wt$i/"; done
python3 scripts/probe_shared_sessions.py --backend "$backend" \
  --worktree "$work/wt1" --worktree "$work/wt2" --worktree "$work/wt3" --worktree "$work/wt4" \
  --open internal/service/hybrid.go --open internal/semanticindex/engine.go \
  --query Contract --settle 25
```

`$backend` is the private backend built by `scripts/build-backend.py`. Run
the probe with the Go SDK of the build profile first on `PATH`.
