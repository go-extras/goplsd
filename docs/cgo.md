# cgo execution and freshness

GoPLSD treats cgo as part of a resolved Go build profile. It does not provide a
C or C++ language server. It provides Go navigation, diagnostics, and edits for
the Go view of a cgo package, using either the qualified private gopls backend
or the embedded gopls core.

This guide describes the current runtime contract. The earlier
[cgo feasibility study](indexed-cgo-feasibility.md) explains why the saved-file
index still refuses cgo profiles and why the embedded engine uses an isolated
build cache for cgo inputs.

## Profile and context identity

Set cgo deliberately in a named profile. A minimal Linux profile looks like
this:

```json
{
  "root": "/absolute/path/to/repository",
  "defaultProfile": "linux-cgo",
  "profiles": {
    "linux-cgo": {
      "go": "/absolute/path/to/go",
      "goos": "linux",
      "goarch": "amd64",
      "cgo": "1",
      "gowork": "off",
      "buildFlags": ["-mod=readonly"],
      "env": {
        "CC": "/usr/bin/clang",
        "CGO_CFLAGS": "-I/absolute/path/to/include"
      }
    }
  }
}
```

Configuration precedence is the selected SDK's setup environment, the
profile's `env`, and then the dedicated `goos`, `goarch`, `cgo`, and `gowork`
fields. The resolver runs the selected `go` command with automatic toolchain
switching disabled and records its effective `GOOS`, `GOARCH`, `CGO_ENABLED`,
SDK, caches, flags, and workspace selection.

`PATH` comes from the service environment, with the verified SDK's `bin`
directory prepended; registrations cannot supply an arbitrary `PATH`. Prefer an
absolute `CC` or `CXX` in a profile when compiler selection must not depend on
the service launch environment.

The context fingerprint includes the verified Go executable, effective
environment, target, cgo setting, tags, build flags, and analysis settings.
Changing `CC`, `CXX`, cgo flags, the SDK, or `CGO_ENABLED` therefore selects a
new profile identity instead of silently retargeting a live request. The
service does not download a compiler, toolchain, module, or C dependency.

Enabling cgo does not prove that the selected package graph contains a cgo
package. The package preflight records whether any selected package reports
`CgoFiles`; compiler admission is required only when it does.

## Which engine answers

| Client or service mode | cgo behavior | Reported engine |
| --- | --- | --- |
| Ordinary MCP or LSP with the default service | The embedded gopls core handles the profile in-process; no private backend is started. | `goplsd-engine` |
| `goplsd mcp --indexed` | Refused before index construction because the saved-file index requires `CGO_ENABLED=0`. | `unsupported_index_profile` error |
| `goplsd mcp --hybrid` with the default service | The saved-file index refuses the profile, and the embedded engine answers the fallback. | `goplsd-engine` |
| MCP or LSP through `serve --backend … --backend-manifest …` | The qualified private gopls backend owns the Go session and runs cgo through the selected Go toolchain. | `native-gopls` for broker navigation results |
| Hybrid through a private backend | The indexed admission is refused and the request is answered by the qualified private gopls session. | `native-gopls` |

On Linux and macOS, a hybrid client using the embedded engine and a
cgo-enabled profile starts the saved-file session during initialization.
A cold build can take longer than a tool call allows. The client releases that first
lease before it receives the catalog. Each call still uses the configured
request deadline and verifies its inputs, even if the session is warm.
An idle session can expire between calls.

An editor sends `initialized` after the server replies to `initialize`.
GoPLSD checks the upstream session ID before marking the editor ready.
That check uses the time left in the original initialization budget.
Queued editor requests still have deadlines measured from arrival.

The saved-file index is intentionally narrower than the embedded engine. It
publishes relocatable artifacts only for its qualified cgo-disabled scope.
The embedded engine is the gopls core and accepts the same profile contract as
a backend keeper. With `--share-packages`, ordinary compatible packages may
share type-checking results across worktrees; cgo packages remain private to
their physical paths because generated files contain absolute locations.

```mermaid
flowchart LR
  P["Resolved profile"] --> G["go list preflight"]
  G --> I{"Indexed profile eligible?"}
  I -->|"yes"| X["Saved-file index"]
  I -->|"no, hybrid"| R{"Service runtime"}
  I -->|"no, strict indexed"| E["unsupported_index_profile"]
  R -->|"default"| C["Embedded gopls core"]
  R -->|"--backend"| N["Qualified private gopls"]
```

## Compiler admission

The native readiness barrier first runs a bounded, read-only `go list` that
reports package errors and `CgoFiles`. It does not compile cgo. If the selected
graph contains cgo files, the barrier asks the same profile's `go env CC` for
the C compiler command and resolves the command's first argument using only the
profile's `PATH`.

A missing launcher fails setup with `workspace_load_failed` instead of allowing
gopls to keep answering from a partial package graph. Quoted launcher paths and
commands with arguments are supported; the first command argument identifies
the executable. Use `goplsd doctor` with the same project and profile to run
this preflight without starting a backend.

The embedded engine records the Go SDK tools that generate and compile cgo
sources. It also reads the effective `CC`, `CXX`, `FC`, and `PKG_CONFIG`
commands and cgo flags from the selected Go command. It repeats launcher
lookup on the profile's `PATH` and verifies the selected executable's
contents. This detects a new earlier candidate and a replacement at the
same path even if the old size and modification time are preserved.

## Embedded-engine cache and invalidation

Go can reuse generated cgo files after an external header changes. The
embedded engine gives each cgo-enabled disk or editor session a private
build cache under the runtime directory. A dependency can import `"C"`
even in a checkout with only Go files. When an observed input changes,
the broker discards the affected cache before accepting another result.
Editor views are refreshed on the same connection with their unsaved
documents intact. Closing the session removes its cache.

The engine checks actual invocations as well as the resolved profile.

- C and C++ probes and compilations record the generated preamble and
  compiler arguments. Replaying include lookup verifies transitive headers,
  including headers outside the checkout, and detects newly available
  earlier candidates. GCC and Clang driver plans identify indirectly
  selected tools. For supported native GCC installations on Linux, the
  engine records the search paths and individual candidate names, including
  absent headers, before compilation. It checks the actual compiler's
  dependency file and GNU as input report. For a closed set of C inputs
  this avoids emitting the expanded translation unit twice. A later check
  can reuse that observation only while the journal, tools, input files
  and lookup results still match. This covers literal header existence
  tests even when the file is never included. Unsupported flags and
  unresolved include expressions cause a replay.
- On macOS, the first check replays every recorded command. For ordinary
  C compiled by a single Apple Clang frontend, the broker can retain the
  verified inputs for this session. This covers the `clang` of Xcode or the
  Command Line Tools and `/usr/bin/clang`, the default `CC` of Go, which
  selects one of them. On each use the broker asks the driver for its plan
  (`-###`). The plan names the selected compiler, linker, SDK and search
  directories, and the driver starts none of the tools. The broker also
  checks the journal contents, selected files and earlier candidates.
  For example, a new header in an earlier `-I` directory requires
  a fresh comparison even if the old header has the same contents.
  An expression such as `__has_include(<optional.h>)` also depends on
  whether the name exists. If the broker cannot account for every lookup,
  it replays that command. Other commands in the same journal can still
  use their verified inputs.
  The link that lists the dynamic imports of a package is retained in the
  same way if its options only name search directories, libraries and Go's
  own objects. A `.S` source is retained if its preprocessed text has no
  directive that can read a file or build such a directive: `.include`,
  `.incbin`, `.macro`, `.irp` or an escape. Otherwise the broker assembles
  it again and compares the object.
- A Clang C action may contain symbol labels from system headers or
  empty assembly templates used as compiler barriers. During replay the
  broker compares the expanded source, selected headers, compiler plan
  and tool files. If every assembly spelling
  consists only of simple symbol names or an empty template, there is
  no assembly input to fetch. Directives such as `.incbin` and `.include`,
  escaped strings and uncertain forms still require the object check.
  A plain diagnostic like `report("Failed to init asm args")` can skip
  that check. A real assembly directive elsewhere in the same file still
  requires the broker to compare the compiled object.
- Native GNU ld and Apple ld invocations verify the selected libraries
  and earlier search candidates. A successful link requires evidence of
  its inputs. GNU thin archives also verify their referenced members.
  GNU Fortran and assembly check the observed inputs and compare compiler
  output where those languages require replay.
- The broker observes `pkg-config` independently. It replays Go's arguments,
  environment, and working directory and compares the output and exit
  status. The compiler and linker still check the actual headers and
  libraries when `pkg-config` returns the same flags.

Another file in the checkout, such as a log, does not discard the cache, because
the records name each file that a tool has read. There are two exceptions. The
link has no record on Windows and for another target system, and SWIG has none at
all. There, a change of any file discards the cache.

A racing edit rejects the result, and divergent worktrees have independent
cgo generations. Replacing the complete private cache can trigger a cold
rebuild. The compiler-admission, semantic freshness, and latency checks
exercise distinct parts of this path.

## Source locations and explicit limits

Generated cgo Go files use line directives. Definitions and references to Go
declarations in an original cgo file are mapped back to that Go file. A query
for a C name such as `C.VALUE` may instead return a generated file inside a Go
build cache, because gopls has no C declaration location to return. GoPLSD
passes that result through and does not present it as a stable C source
location. The generated path can disappear when its private cache is removed.

An opaque launcher can hide tools from the driver plan. The qualified
linker scope covers GNU ld on native Linux and Apple ld on native macOS.
The host supplies the compiler, SDK, and libraries for its selected
target. C and C++ parsing, cross-language rename, and stable Go-to-C
source locations require a separate tool.

## Failures and remediation

| Symptom | Meaning | Action |
| --- | --- | --- |
| `unsupported_index_profile` mentions `CGO_ENABLED=0` | A strict indexed client selected a cgo profile. | Keep the cgo profile and remove `--indexed` from `mcp` or replace it with `--hybrid`. |
| `workspace_load_failed` reports a missing C compiler | `go env CC` selected a launcher that the effective service `PATH` cannot resolve. | Set an absolute `CC`, or fix the service `PATH` and restart it; then run `doctor` with the same profile. |
| Package metadata reports missing headers or libraries | The selected compiler exists, but its build inputs are incomplete. | Install or select the required target inputs and keep the profile flags explicit. |
| A C name resolves into a Go cache directory | gopls returned a generated Go location, not a C source definition. | Treat it as transient generated evidence; use a C-aware tool for C navigation. |
| A cgo request reports an unverified input | The selected compiler or linker did not expose a proof the embedded engine accepts. | Inspect the reported command and select a qualified compiler and linker. |

Do not fix a cgo failure by switching the profile to `CGO_ENABLED=0` unless the
pure-Go graph is the intended product configuration. That selects different
files and can intentionally produce different definitions, diagnostics, and
dependencies.

## Qualification evidence

The compiler-admission tests in `internal/supervisor` and the input-proof
tests in `internal/cgotools` cover compiler and linker selection. The
`TestEngineCgo*` tests in `internal/service` exercise saved-file MCP, editor
LSP, and editor-bound MCP. The fixtures cover same-mtime changes, earlier
include and library candidates, a module dependency outside the checkout,
and unsaved overlays. The [go-ethereum acceptance story](../research/qualification/results/README.md#go-ethereum-cgo)
qualifies pure-Go, native-cgo, and native-cgo-ckzg profiles in one daemon,
including compiler refusal, header freshness, divergent worktrees, recovery,
and independent gopls answers.

The [macOS Clang comparison](../research/cgo-study/clang-replay.md)
measures repeat verification, definitions and references alongside a
direct package load and a new gopls process. It also reports the initial
verification cost and the timeouts in the original build.

The [feasibility study](indexed-cgo-feasibility.md) remains the negative proof
for cgo in the saved-file index. It does not describe the embedded engine's
private-cache implementation.
