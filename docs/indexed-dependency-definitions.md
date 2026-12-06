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
The cache follows ordinary artifact retention and eviction. Dependency
inventories continue to use the established validation boundaries.

## Correctness

`TestNativeIndexedDependencyDefinitions` compares exact definitions and
workspace-scoped references against native gopls for the SDK, a downloaded
module, and a local replacement. It includes two fields declared on one line,
a method, a physical source position after a line directive, and refusal to
query from the returned dependency file. The SDK definition case reproduces
`unsupported_index_query` against base revision `90034c3`.

`TestNativeIndexedDependencyVersionsAcrossWorktrees` queries two linked
worktrees that use the same import path at different versions. It checks the
versioned file and moved declaration against the native result and repeats
the first lookup after the other worktree is active. Updating the first
worktree's `go.mod` makes its previous attachment stale and binds a new
attachment to the newly selected version.

`TestDependencyDefinitionRefusesUnavailablePinnedSource` covers deleted
source and different bytes with the same size and timestamp when recovering a
cold declaration. Workspace-only references remain available without
loading the declaration. The test also checks cancellation while the cold
slot is occupied and verifies that the lookup started no external inventory
observation.

## Local lookup measurements

`BenchmarkIndexedDependencyDeclaration` attaches a synthetic module that
imports `net/http`, then resolves `http.NewRequest`. Setup and attachment
are outside the timing. The cold loop discards the declaration memo before
each lookup. The warm loop reuses it. The benchmark ran on macOS ARM64 with
Go 1.27.4, targeting Linux amd64 with cgo disabled and `GOMAXPROCS=2`.
Each row gives the median and range of three runs of five operations.

| Lookup | Median | Range | Transient allocation per operation |
| --- | ---: | ---: | ---: |
| Cold declaration check | 40.37 ms | 37.86–41.28 ms | 19.55 MiB |
| Cached declaration | 11.65 µs | 11.08–12.73 µs | 224 bytes |

The graph contained 188 dependency packages and 1,111 selected dependency
files. Their measured proof payload was 68,547 bytes, counting directory and
file names, digests and sizes. The one queried package retained 626
declarations. The payload measurement excludes allocator overhead, the
existing graph, and the declaration map. The timings cover the index lookup
only. They exclude transport, workspace validation, and response encoding.

```sh
GOMAXPROCS=2 go test ./internal/semanticindex -run '^$' \
  -bench '^BenchmarkIndexedDependencyDeclaration$' -benchtime=5x -count=3
GOPLSD_TEST_PRIVATE_GOPLS="$backend" go test ./internal/service \
  -run '^TestNativeIndexedDependency(Definitions|VersionsAcrossWorktrees)$' -count=1
```
