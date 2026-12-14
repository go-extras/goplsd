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
| Ordinary MCP or LSP with the default service | The qualified private gopls backend owns the Go session and runs cgo through the selected Go toolchain. | `native-gopls` for broker navigation results |
| `goplsd mcp --indexed` | Refused before index construction because the saved-file index requires `CGO_ENABLED=0`. | `unsupported_index_profile` error |
| `goplsd mcp --hybrid` with the default service | The indexed admission is refused and the request is answered by the qualified private gopls session. | `native-gopls` |
| MCP or LSP through `serve --engine` | The embedded gopls core handles the profile in-process; no private backend is started. | `goplsd-engine` |
| Hybrid through `serve --engine` | The saved-file index may still refuse the profile, but the embedded engine answers the fallback. | `goplsd-engine` |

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
  R -->|"default"| N["Qualified private gopls"]
  R -->|"--engine"| C["Embedded gopls core"]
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

The embedded engine also reads `CC`, `CXX`, and `FC` from `go env`. It records
the launcher selected by the profile's `PATH` and repeats lookup at freshness
barriers. A newly preferred launcher, a different file identity, or a change to
the selected launcher's size, mode, or modification time invalidates the
session. This observes the launcher, not every compiler or tool that a wrapper
may invoke.

## Embedded-engine cache and invalidation

Go's build cache does not include every external header or same-path compiler
replacement in the key for generated cgo files. Reusing an ordinary warm cache
can therefore return stale generated Go types. An embedded disk session with
`CGO_ENABLED=1` switches to a private build cache when its read roots contain a
C-family input or a Go source that imports `"C"`.

The private cache lives below the GoPLSD runtime directory and is removed with
the session. Directory filters force the conservative private-cache path,
because hidden source cannot safely prove that cgo is absent. Adding the first
possible cgo input to a live context replaces the session before publishing a
new generation.

For disk sessions, these changes replace the cgo session and cache before a
new result is accepted:

- a tracked C, C++, Objective-C, Fortran, assembly, SWIG, object, or header
  input is added, removed, or changed;
- a Go source starts importing `"C"`;
- the selected `CC`, `CXX`, or `FC` launcher changes;
- a compiler command resolves to a different launcher because `PATH` changed.

The cgo classifier skips file names that start with `_` or `.`, even if a
source file includes that header. To put a checkout header under this check,
rename it to a name without either prefix and update its `#include` directives.
The next inventory sees the newly tracked header and replaces the session.

The ordinary checkout freshness barrier still surrounds each admitted request.
A racing source change rejects the result rather than publishing a mixed
generation. Divergent worktrees receive separate cgo sessions and private
caches; changing a header in one worktree does not change the other's result.

## Source locations and explicit limits

Generated cgo Go files use line directives. Definitions and references to Go
declarations in an original cgo file are mapped back to that Go file. A query
for a C name such as `C.VALUE` may instead return a generated file inside a Go
build cache, because gopls has no C declaration location to return. GoPLSD
passes that result through and does not present it as a stable C source
location. The generated path can disappear when its private cache is removed.

The current boundary is intentionally explicit:

- headers outside the registered read roots, including SDK and system headers,
  are outside the freshness check. A header edit leaves the session and its
  private build cache in place. Compiler revalidation checks the selected
  launcher itself. After editing an external header, restart the embedded
  disk session to get a fresh private build cache;
- tools invoked indirectly by a compiler wrapper are not independently
  identified;
- `pkg-config` runs as the Go command requests it, but its output is not part of
  context identity;
- native and embedded editor sessions keep their own cache behavior; restart an
  editor session after a C-family change that it must observe;
- GoPLSD does not implement C/C++ parsing, cross-language rename, or stable
  Go-to-C source navigation;
- the host must already provide a compiler and libraries suitable for the
  selected target. A `GOOS`/`GOARCH` profile is not a cross-compiler installer.

## Failures and remediation

| Symptom | Meaning | Action |
| --- | --- | --- |
| `unsupported_index_profile` mentions `CGO_ENABLED=0` | A strict indexed client selected a cgo profile. | Keep the cgo profile and remove `--indexed` from `mcp` or replace it with `--hybrid`. For an embedded session, also start the broker with `serve --engine`. |
| `workspace_load_failed` reports a missing C compiler | `go env CC` selected a launcher that the effective service `PATH` cannot resolve. | Set an absolute `CC`, or fix the service `PATH` and restart it; then run `doctor` with the same profile. |
| Package metadata reports missing headers or libraries | The selected compiler exists, but its build inputs are incomplete. | Install or select the required target inputs and keep the profile flags explicit. |
| A C name resolves into a Go cache directory | gopls returned a generated Go location, not a C source definition. | Treat it as transient generated evidence; use a C-aware tool for C navigation. |
| An editor does not observe a C-family change | Editor sessions do not use the disk session's private-cache replacement rule. | Restart the editor session and repeat the request. |

Do not fix a cgo failure by switching the profile to `CGO_ENABLED=0` unless the
pure-Go graph is the intended product configuration. That selects different
files and can intentionally produce different definitions, diagnostics, and
dependencies.

## Qualification evidence

The production contract is covered by the compiler-admission tests in
`internal/supervisor`, compiler identity tests in `internal/cgocompiler`, cgo
cache and worktree tests in `internal/engine`, and the hybrid routing tests in
`internal/service`. The [go-ethereum acceptance story](../research/qualification/results/README.md#go-ethereum-cgo)
qualifies pure-Go, native-cgo, and native-cgo-ckzg profiles in one daemon,
including compiler refusal, header freshness, divergent worktrees, recovery,
and independent gopls answers.

The [feasibility study](indexed-cgo-feasibility.md) remains the negative proof
for cgo in the saved-file index. It does not describe the embedded engine's
private-cache implementation.
