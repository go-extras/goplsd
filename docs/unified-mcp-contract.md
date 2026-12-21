# Unified MCP contract

This contract scopes [issue #111](https://github.com/go-extras/goplsd/issues/111).
It describes the new opt-in connection. Existing native MCP and strict
`mcp --indexed` keep their wire contracts and query behavior.

## Connection and tools

`goplsd mcp --hybrid` selects one saved-file checkout and build profile using
the existing root, context, and profile flags. It is mutually exclusive with
`--indexed`, `--multi`, and explicit editor attachment. Initialization binds
to the resolved checkout, registration, and profile. If the index supports
that profile, the connection can retain an indexed lease under its existing
initialization budget. A profile outside the index's accepted scope can use
the same connection with native navigation, and skips index attachment.
For example, the index currently requires default gopls analysis settings.
A profile that configures `mcpTools` uses native navigation.

| Tool | Arguments | Behavior |
| --- | --- | --- |
| `goplsd_definition` | `uri`, `byteOffset` | Latest saved-file definition, indexed when supported. Eligible refusals can use LSP `textDocument/definition`. |
| `goplsd_references` | `uri`, `byteOffset`, optional `includeDeclaration` (default `true`) | Latest saved-file references, indexed when supported. Eligible refusals can use LSP `textDocument/references`. |
| `goplsd_index_batch` | Existing indexed batch schema | The whole batch uses one verified indexed snapshot, including explicit historical reads. Advertised only for index-eligible profiles. |
| Admitted native MCP tools | Qualified backend schemas | Dispatch to the existing native MCP bridge and edit guards. Diagnostics and rename retain their proposal semantics. |

`uri` is an absolute workspace Go source URI. `byteOffset` is a zero-based UTF-8
byte offset in the saved file. Reject a byte offset inside a UTF-8 code point
or outside the file. The native adapter converts the verified saved input
position to the keeper's default LSP encoding, UTF-16. Both routes return
`engine`, `coverage`, `scope`, and `locations` with UTF-16 ranges. The
`scope.testScope` value is `included`, `excluded`, or `native-workspace`.
Native results report the effective build tags after applying `GOFLAGS` and
the selected profile's build flags. Indexed results report the indexed scope.
Results carry the responding keeper's context and generation. A minimum
sequence is valid only for the selected route. An indexed snapshot
token identifies only an indexed publication. Native definitions normalize
LSP locations or location links to target identifier locations. Preserve the
native references declaration flag, including `false`.

Native tool discovery uses the catalog captured from the pinned backend and
the selected profile's `mcpTools` settings. It preserves admitted tool names
and schemas without acquiring a native lease. The native test checks the
default catalog and all audited variants against the qualified backend.
Unknown or unaudited tool names never acquire execution rights through hybrid
routing. Calling an admitted native tool uses its normal argument, result,
and edit-proposal validation. Application of edits remains client-owned.

## Eligible fallback

Fallback is one native attempt for a latest single navigation query. The
router can select it when the profile was accepted for native use but the
index cannot represent it, or when a validated indexed query returned
`unsupported_index_query`. Before dispatch, verify that the native keeper
will use the same checkout incarnation, SDK, target, build flags, exclusions,
and read authority. Reject positions and returned locations outside the
allowed source scope. Native workspace reads may include admitted dependency
locations when the resolved read roots permit it.

An indexed profile's test scope also applies to fallback. In particular,
filtering `_test.go` locations after a native references query is insufficient:
test variants can affect which declarations and corresponding methods are
searched. Where the required native scope cannot be established, retain the
explicit unsupported result. For a profile whose whole analysis is native,
advertise native workspace coverage rather than an indexed profile claim.

Invalid arguments or selection, permission failures, stale snapshots, backend
failures, overload, resource limits, cancellation, and deadlines retain their
original failure. Native refusal or failure ends the request. Batches use the
existing indexed validation and publication rules. A failed batch gets an
explicit indexed error instead of a partial result or per-query fallback.

## Lifetime and freshness

Use the existing checked routing binding and admission limits. Index and
native work consume one outer request deadline, including native keeper
creation, acquisition, readiness, conversion, and result validation. The
request holds its native lease through result delivery and bounded cleanup.
Keepers may live for the normal idle TTL and compete under the normal capacity
limits. A hybrid client that never uses a native tool or fallback holds no
native context lease. Native access uses a saved-file keeper independent of
editor sessions and their overlays.

On Linux and macOS the embedded engine prepares the native keeper for a
cgo-enabled hybrid profile within the initialization deadline. This
profile has no indexed route. Release the startup lease before returning
the binding. The same admission and request limits apply to subsequent
calls, including any restart after idle eviction.

Bracket the native read with the existing disk and binding checks. Convert
the offset using input bytes from that checked worktree. Reject publication
if the source revision, route authority, selected registration, or backend
generation changes before the answer can be delivered. Apply the existing
freshness contract, including its qualified Linux journal path. A historical
token can be consumed only by the existing indexed batch route.

## Verification

- Compare exact definitions and references against the qualified native LSP
  session for indexed and fallback cases. Assert provider, scope, position
  encoding, declaration handling, and refusal behavior on the MCP wire.
- Exercise cross-target SDK/profile routing, excluded paths, a conflicting
  editor overlay, concurrent saves, sibling worktrees, cancellation during
  acquire and during a query, backend failure, and native lease retirement.
- Compare admitted native tool names and schemas with the qualified backend.
  Verify that diagnostics and rename retain guarded proposal semantics.
- Measure the hybrid process tree on a frozen mixed workload. Report fallback
  count/rate, retained native and indexed contexts, memory, CPU time, first
  correct answer, and warm latency. Run the existing indexed-only acceptance
  controls separately and label their results by connection type.

See the [mixed-workload results](unified-mcp-measurements.md) for reproduction
and coverage of these checks.
