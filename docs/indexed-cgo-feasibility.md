# Indexed cgo feasibility on macOS ARM64

## Decision

The current shared index should keep refusing cgo profiles. A bounded prototype
can recover Go navigation from cgo compiler inputs, including references in a
cgo file after a transformed C expression. A warm Go build cache can supply
outdated generated sources and type information after changes outside a cgo
package directory. The indexed service needs a verified input boundary and a
compiler cache policy before it can publish those results.

This study covers saved Go files on macOS ARM64 and the public synthetic
fixture in the [runner](../research/cgo-study/run.py). It uses the shipped
native gopls variant as a navigation oracle. Native mode remains available for
cgo projects. Analysis of C declarations, cross-compilation, editor overlays,
and shared semantic residency require their own qualification.

## Compiler inputs and source locations

`go list -compiled` reports the Go files passed to the compiler. For a cgo
package, that includes generated stubs and rewritten Go files. The
[prototype](../research/cgo-study/main.go) loads these inputs through
`go/packages`. For an original Go file it uses physical source positions.
For generated files it checks adjusted positions against the selected
original source and verifies the identifier bytes before returning a span.
This is a fixture-level projection. A product implementation needs to prove
the ownership and correspondence of the generated span, including conflicts
with hand-written line directives. [Go package listing](https://pkg.go.dev/cmd/go#hdr-List_packages_or_modules)

Native gopls uses the cgo-specific metadata mode in its pinned `go/packages`
integration and enables cgo-aware type checking internally. The study
compares definitions and references from the Go consumer, within the cgo
package, and across the ordinary Go dependency. It also checks the array
length exposed by the native hover. Fifteen definition and reference pairs
matched across five workspace states. The prototype explicitly refuses the
Go-to-C occurrence. The native oracle returned a location outside the
checkout for that occurrence in the controlled fixture.
[gopls metadata loader](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/cache/load.go),
[gopls type checker](https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/cache/check.go)

## Invalidation and worktree isolation

The fixture has a Go caller, a cgo package with a C translation unit, a
package-local header, an external include directory, and a Go dependency.
Header constants, compiler flags, the compiler wrapper, and the Go dependency
each contribute to the type of `Shape`. Each trial compares the observed array
length with the expected length derived from the fixture.

An external header edit gave the same stale array type in the warm source
loader. Passing `-a` through that loader also left the cached source result
stale. A fresh Go build cache produced the updated type, and an explicit
`go build -a ./...` refreshed the old cache before a subsequent source load.
When the external header was removed, the warm source loader still returned a
type. The fresh cache produced a compiler error naming the missing header.
Go documents that changes outside a cgo package directory do not trigger
package recompilation. [cgo build inputs](https://pkg.go.dev/cmd/cgo)

The compiler wrapper at one fixed path was replaced while forwarding the same
underlying clang version. The warm cache retained the old C constant. An
isolated cache picked up the replacement. The package-local header, the Go
dependency, and the explicit cgo flags each changed the loaded type in their
separate trials. Two linked worktrees with the same module path and different
header contents produced different array lengths. The first worktree kept its
original type after the second was loaded.
Sharing the resulting artifacts across those physical roots requires a
separate provenance and equivalence proof.

| Trial | Expected array length | Observed array length |
| --- | ---: | ---: |
| Cold or unchanged warm fixture | 7 | 7 |
| External header changed, warm cache | 12 | 7 |
| External header changed, warm native gopls cache | 12 | 7 |
| External header changed, source loader with `-a` | 12 | 7 |
| External header changed, fresh cache or explicit rebuild | 12 | 12 |
| Package-local header changed | 17 | 17 |
| Go dependency changed | 19 | 19 |
| C compiler flags changed | 24 | 24 |
| Wrapper at the same path replaced, warm cache | 24 | 22 |
| Wrapper replaced, fresh cache | 24 | 24 |
| External header deleted, warm cache | Compiler error | 19 |
| External header deleted, fresh cache | Compiler error | Compiler error |
| Left worktree, right worktree, left recheck | 7, 17, 7 | 7, 17, 7 |

The standard-library metadata probe also loaded `runtime/cgo` with one
original cgo file and nine compiled Go inputs. The selected `net` package
reported zero cgo files on this SDK and profile.

## Measurement and containment

The runner constructs and cleans up its own Git worktrees and Go caches. It
starts each command in a managed process group with offline modules and
`-mod=readonly`, verifies checkout bytes after each measured operation, and
guards descriptors and process-tree physical footprint. It records wall time,
CPU after reaping the child tree, and sampled physical footprint for Go,
gopls, and their descendants. Native ready-state footprint is measured after
the oracle queries. The single-shot prototype measures transient footprint.
The benchmark leaves the operating-system cache and other host load
uncontrolled. Its cold native and prototype arms use separate empty Go build
caches.

The measured configuration used Go 1.27.4, Apple clang 21.0.0, macOS SDK
27.2, and gopls `v0.24.0-goplsd.4`, with `GOMAXPROCS=2`. Each row is a
single observation on the small fixture.

| Trial | Wall time | Process-tree CPU | Sampled peak physical footprint |
| --- | ---: | ---: | ---: |
| Prototype with empty Go build cache | 5.55 s | 6.84 s | 269.8 MiB |
| Prototype with warm unchanged cache | 0.12 s | 0.14 s | 15.2 MiB |
| Package-local header changed | 0.62 s | 0.55 s | 21.9 MiB |
| Go dependency changed | 0.67 s | 0.55 s | 22.1 MiB |
| External header changed, isolated fresh cache | 4.18 s | 5.90 s | 275.0 MiB |
| External header changed, explicit rebuild plus reload | 5.42 s | 6.46 s | 274.3 MiB |

The native cold workspace reported ready at 1.83 s with an independent empty
Go build cache. Its footprint after the navigation checks was 126.3 MiB.
The prototype timing includes materializing and type-checking the compiler
inputs in a fresh process. The two measurements use different ready
boundaries.

The [raw observations](../research/cgo-study/results-darwin-arm64.json) include
the SDK and compiler versions, phase timings, checked array lengths, exact
Go spans, and the prototype's refusal of the Go-to-C query.

## Product qualification requirements

1. Select the compiler and SDK explicitly. Pin the launcher bytes, effective
   compiler, SDK identity, Go toolchain and target, and effective preprocessor,
   compiler, and linker arguments. An unchanged executable path and reported
   version cannot identify a replaced compiler wrapper.
2. Observe the actual C input closure. Include translation units, transitive
   headers, include search order and absent candidates, and selected libraries.
   Apply the existing freshness policy to checkout-owned C inputs. Give
   external inputs an explicit scope and revalidation rule before sharing
   artifacts. Qualify `pkg-config` and other tool execution separately.
3. Generate Go inputs in an owned cache domain built from that verified
   closure. Check that edits, deletes, and compiler replacements advance both
   the Go export data and the generated source used for type checking.
4. Prove an origin map for returned spans and define the explicit refusal for
   unsupported C results. Cover divergent worktrees, shifted columns, and
   malformed or conflicting origin information.
5. Compare incremental attach and update cost against native gopls with the
   same compiler, using matched cache states. Run the existing pure-Go gates
   before exposing an indexed cgo profile.

## Reproduction

On macOS ARM64 with the selected Go SDK and Xcode command-line tools, build
the Go probe and point the runner at a qualified direct gopls binary. Use an
existing directory for temporary Go caches and an unused output path.

```sh
go build -mod=readonly -o "$probe" ./research/cgo-study
python3 research/cgo-study/run.py --go "$go" --probe "$probe" \
  --backend "$backend" --cache-parent "$cache_parent" --output "$raw"
python3 scripts/publish_qualification_evidence.py "$raw" --output "$public_raw"
```
