# Indexed definitions in dependencies

Indexed Go definitions can point into the selected SDK, downloaded module
version, or local replacement. References with `includeDeclaration` can
return the same dependency location. Reference searches still cover the
loaded workspace packages. A dependency URI identifies a read-only result.
Query origins and edit authority continue to use their existing workspace
boundaries.

## Source identity and retention

The package graph records the selected Go files and their verified digests.
A dependency artifact retains that proof with its immutable package key.
The key incorporates the SDK/profile, actual source inputs, module selection,
and package dependencies. Separate versions of the same import path therefore
use different declaration caches. An unchanged artifact can share its cached
declarations across checkouts with the same verified inputs.

The first request for a dependency declaration reads and checks the selected
files of that package against the pinned proof. The checker uses the selected
target's type sizes and existing package artifacts for imports. It retains
physical Go declaration spans keyed by package and object path. This avoids
using approximate columns from export data or export positions adjusted by a
line directive. A missing, changed, or unmappable input returns
`unsupported_index_query`. [Compiler export data](https://pkg.go.dev/golang.org/x/tools@v0.51.0/go/gcexportdata),
[Go object paths](https://pkg.go.dev/golang.org/x/tools@v0.51.0/go/types/objectpath)

The declaration lookup uses the pinned dependency state from attachment or an
accepted build-configuration change. Cold lookup reads the requested package
and uses the existing verified source fallback if an imported compiler
artifact is unavailable. The compatible index engine admits one cold
declaration check at a time under the caller's context and byte budget.
Cached lookups require neither source reads nor acquisition of that slot.
Each compatible engine retains at most 128 declaration memos under a 2 MiB
accounting budget and evicts the oldest first. Entries hold declaration spans
and the method sets of the package, or a stable refusal. A reference query that
starts on a method of the dependency uses the method sets; see the
[method-reference report](indexed-method-reference-results.md#semantic-scope).
When they do not fit into the budget, the entry keeps only the spans, and such
a query checks the package again. The status reports memo count, span count,
and charged bytes. Source changes and cancellation stay eligible for a fresh attempt.
An outdated pinned source requires reattachment to the current dependency
inputs. Dependency inventories follow the established validation boundaries.

## Correctness

`TestNativeIndexedDependencyDefinitions` compares exact definitions and
workspace-scoped references against native gopls for the SDK, a downloaded
module, and a local replacement. It includes two fields declared on one line,
a method, generic methods declared in different files, a physical source
position after a line directive, and refusal to query from the returned
dependency file. The generic cases preserve native gopls's declaration-only
result for imported method instances that lack cross-package object paths.
The SDK definition case reproduces `unsupported_index_query` against base
revision `90034c3`.

`TestNativeIndexedDependencyVersionsAcrossWorktrees` queries two linked
worktrees that use the same import path at different versions. It checks the
versioned file and moved declaration against the native result and repeats
the first lookup after the other worktree is active. Updating the first
worktree's `go.mod` makes its previous attachment stale and binds a new
attachment to the newly selected version.

`TestDependencyDefinitionRefusesUnavailablePinnedSource` covers deleted
source and different bytes with the same size and timestamp when recovering a
cold declaration. Workspace-only references to anything but a method remain
available without loading the declaration. `TestMethodReferencesRefuseAnUnavailableDependency`
covers the refusal for a method. The first test also checks cancellation while the cold
slot is occupied, memoization of stable budget refusals, and the absence of
new external inventory observations. `TestDependencyDefinitionMemoBounds`
checks count eviction and the byte limit.

## Local lookup measurements

`BenchmarkIndexedDependencyDeclaration` attaches a synthetic module that
imports `net/http`, then resolves `http.NewRequest`. Setup and attachment
are outside the timing. The cold loop discards the declaration memo before
each lookup. The warm loop reuses it. The benchmark ran on macOS ARM64 with
Go 1.27.4, targeting Linux amd64 with cgo disabled and `GOMAXPROCS=2`.
Each row gives the median and range of three runs of five operations.

| Lookup | Median | Range | Transient allocation per operation |
| --- | ---: | ---: | ---: |
| Cold declaration check | 53.01 ms | 50.28–58.18 ms | 19.55 MiB |
| Cached declaration | 7.34 µs | 6.34–8.44 µs | 224 bytes |

The graph contained 188 dependency packages and 1,111 selected dependency
files. Their measured proof payload was 68,547 bytes, counting directory and
file names, digests and sizes. The one queried package retained 626
declarations with a cache charge of 124,228 bytes. That charge includes
estimated map storage and ownership of strings. With the method sets, which
were added later, the charge of the same package is 392,297 bytes. The timings cover the
engine lookup. Transport, workspace validation, and response encoding
belong to the separate end-to-end gates.

```sh
GOMAXPROCS=2 go test ./internal/semanticindex -run '^$' \
  -bench '^BenchmarkIndexedDependencyDeclaration$' -benchtime=5x -count=3
GOPLSD_TEST_PRIVATE_GOPLS="$backend" go test ./internal/service \
  -run '^TestNativeIndexedDependency(Definitions|VersionsAcrossWorktrees)$' -count=1
```
