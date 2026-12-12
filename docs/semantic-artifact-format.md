# Semantic artifact format

This document describes version 7. The engine restores and saves payloads through an
optional persister, which the service configures only with the
[persistent artifact store](semantic-artifact-store.md#default-location-and-overrides).
It is the first step of the #122 prototype, the canonical artifact format in the
[storage study's implementation plan](persistent-cache-storage-study.md#separately-authorized-implementation-plan).
The restart floor measurement for
[#122](https://github.com/go-extras/goplsd/issues/122) authorized that
prototype.

A payload holds one package artifact as the semantic index keeps it in
memory. `encodeArtifact` and `decodeArtifact` in
[`internal/semanticindex/artifact_format.go`](../internal/semanticindex/artifact_format.go)
convert between the two.

## What a payload proves

The artifact key covers the toolchain, the build namespace, the package's
selected inputs and configuration, and the keys of its dependencies. A
payload names its key, so a reader can refuse one stored under another
key. It does not prove that the inputs are still current. A reader must first
establish current input identity under the accepted freshness contract:
modification time and size, a reread inside the two-second young-file window,
per-request reconciliation, and the Linux journal exception. Only then may it
use the key to find a payload.

The key does not cover the goplsd build that extracted the facts. A store
must therefore keep payloads in a namespace of the producing build, and must
not read a namespace that another build wrote.

## Layout

The payload is the magic `GPLSDART`, the format version as a little-endian
`uint16`, the body, and the SHA-256 digest of everything before it.

The body uses these primitives:

- an unsigned value is a `uvarint`;
- a boolean is the value 0 or 1;
- a string or a byte string is its length followed by its bytes;
- a map is its entry count followed by entries in ascending key order;
- a SHA-256 digest is 32 raw bytes.

The body holds, in order:

1. the artifact key, its local key, and its importer key;
2. flags: bit 0 when downstream checkers import the package from source,
   bit 1 when a dependency source follows, and bit 2 when facts follow;
3. the compiler export path, which is empty unless the package was imported
   from compiler export data;
4. the Go export data, optionally preceded by the exact untyped-constant records described below;
5. the Go header proofs, a map from logical file name to the digest of what
   the Go loader reads from the file: the bytes through the line of the
   package clause, and the imports;
6. the dependency source, if flagged: its directory; its module, with at most
   one replacement; its import map; and each Go file's name, digest, and
   size;
7. the facts, if flagged, in the postings layout: the file and symbol tables,
   symbol 0 being the unsupported target; the occurrences; one occurrence row
   per file; the definition overrides; the definitions; the reference
   postings; one reference row per symbol; the reference count; and the
   method index.

The method index writes each method descriptor and each receiver method set
once, in the order of first use, and the facts, memberships, anonymous
interface uses, external interface uses, and external concrete uses refer to
them by position. Each receiver stores its method descriptors in strictly
increasing method ID order, its flags, and its refusal. Flag bit 0 marks an
interface and bit 1 a correspondence candidate, which an alias is not. Bit
2, added in version 5, marks a type parameter or a function-local type,
which is a candidate only in the declaring package of the queried method.
The anonymous interface uses are the methods of anonymous interfaces that
the package calls. The external interface uses, added in version 4, are the
methods it calls of named interfaces that another package declares or that
are predeclared, such as `error`. A reference query refuses when a use in
either list, in the declaring package, corresponds to the queried method and
is not already a target. The external concrete uses, added in version 6, are
the methods that the package calls on concrete types of other packages, if
they correspond to an interface method that the package declares. When one
instance of a generic type corresponds, the list holds every called
instance. Their receivers hold only the methods that an interface of the
package names. A reference query counts their references in the declaring
package. Each of the three lists is in method ID order. A restored index
shares these records as a built one does.

Only the postings layout, which the product uses, is represented. Encoding
the plain or the uncompressed dense layout of the tests fails.

### Untyped constant records

The ordinary indexed Go export stores floating-point constants as binary
values. Restoring an untyped rational through that format changes how
`go/types` evaluates later constant expressions. For example, an exact
zero can become a small nonzero value, changing an array length or causing
a valid importer to fail its type check.

A local export with these declarations starts with the byte `r`, the
package name, and a count. Each record contains the exported name, the
physical declaration file, line and column, a flag for complex values,
and one or two numeric components. A component records its representation
as a decimal integer, a reduced fraction, or a hexadecimal binary float
with its precision. The ordinary indexed export follows the records. The
decoder inserts the precise constants in the incomplete package scope
before decoding the remaining declarations into that same scope. If an
exact number exceeds the record's bounds, the index keeps the package's
checked facts and imports its types from source when needed.

Compiler archives are read directly because Go's unified export format
already preserves rational constants.

The same local export bytes are used for in-memory reuse and SQLite
restore. Indexed navigation still reads physical declaration ranges
from the saved facts.

## Reading a payload

A reader refuses a payload of any other version before it reads the rest.
It never interprets one. It then checks the length and the digest. The
digest detects corruption. The structural checks that follow keep a payload
whose digest matches from making a lookup index out of range or panic:

- every count is bounded by the bytes that remain;
- every table index is in range, and symbol 0 is the only empty symbol;
- every reference row decodes completely as a lookup would decode it, and
  the decoded total equals the stored reference count;
- map entries are in ascending order without repeats;
- receiver flags and method refusals are known values;
- anonymous interface, external interface, and external concrete uses are
  each in method ID order;
- no bytes follow the body.

The reader copies what it keeps and does not retain the payload. Any error
means the package must be computed again. A partial artifact is never
returned.

## Restoring in the engine

`Config.Persister` gives a reusing engine an `ArtifactStore`, implemented by
the [SQLite store](semantic-artifact-store.md) or by a test double. The
engine computes every package key from the current verified inputs as before.
Only when a key is in neither the engine's memory nor a replacement handoff
does it ask the store for that exact key. A payload that is
missing, fails to decode, or cannot be read makes the engine type-check the
package as before. The store never decides freshness: an edit changes the key,
so a stale payload is not found.

A restored payload counts as a memory hit in the build's work. `storeHits`,
`storeMisses`, and `storeErrors` count the store lookups, and the
`store-restore` stage times them. The lookup runs on the build goroutine, one
query per package that the engine would otherwise type-check.

After a successful publication the engine hands the payloads it type-checked
to the persister. One goroutine encodes and saves them in the background, so a
build never waits for the store. Its queue is bounded: a batch that does not
fit is dropped and counted, and those packages are type-checked again after
the next restart. Payloads that reference a compiler export are never saved,
because they name a build cache file that may be trimmed before the next
start, and the engine does not look up a package it loads from compiler
export data. `Persister.Close` waits for queued saves until its context ends and
then cancels the rest; the writer stops after the payload it is encoding.
The service calls `Engine.Close` when it drops an index engine, and the
persister then releases the refused payloads it kept for that engine's
retry, as the [store notes](semantic-artifact-store.md) describe.

The store keeps the first payload of a key, so a payload damaged on disk
would fail on every start, and since reading it counts as use, the age bound
would never remove it. When a restored payload fails to decode, the
persister therefore removes it through `DiscardArtifact` before its package
is type-checked, and the save after the type check stores the key again. A
payload that a root names is not removed. If the removal fails, the next
start tries again.

## Changing the format

Any change to the body or to the meaning of a field needs a new version. The
golden vector test freezes the bytes for the current version. A new version
records its own vector. Payloads of versions 1 to 6 are refused and their
packages are recomputed. Version 3 added the anonymous interface uses,
version 4 the external interface uses, version 5 the receiver flag for type
parameters and function-local types, and version 6 the external concrete
uses. Version 7 changed the header proof from a byte prefix to what the loader
reads, so a comment above the imports keeps it. The fuzz test signs arbitrary bodies, so it exercises the structural
checks instead of the digest. Every body it accepts must encode again and
decode to an equal artifact.

```sh
go test ./internal/semanticindex -run 'TestArtifactFormat|FuzzParseArtifact'
go test ./internal/semanticindex -run '^$' -fuzz FuzzParseArtifact -fuzztime 60s
```

## Measured cost

`TestMeasureArtifactFormat`, built with the `goplsd_storage_research` tag,
attaches a checkout, checks that every artifact round-trips, and times encoding
and decoding all of them in one goroutine over five rounds. On Linux amd64, in
a 6-CPU container with Go 1.27.4 and `CGO_ENABLED=0`, the pinned corpora gave
these medians:

| Corpus | Artifacts | Payload | Encode all | Decode all | SHA-256 part of decoding | Decoded heap |
| --- | --- | --- | --- | --- | --- | --- |
| `golang/tools` | 492, 215 with facts | 10.0 MiB | 38 ms | 46 ms | 22 ms | 17.6 MiB |
| Ptah | 2045, 828 with facts | 48.7 MiB | 176 ms | 196 ms | 103 ms | 85.6 MiB |

Decoding every artifact uses about 4% of the wall time that the
[restart floor](https://github.com/go-extras/goplsd/issues/122) leaves a store
on either corpus: 1.10 s on `golang/tools` and 5.1 s on Ptah. Reading the
payloads from the store, re-establishing input identity, and loading the
package graph are not included.

```sh
go test -c -tags goplsd_storage_research -o format.test ./internal/semanticindex
CGO_ENABLED=0 GOPLSD_ARTIFACT_FORMAT_CHECKOUT=/path/to/checkout \
  GOPLSD_ARTIFACT_FORMAT_OUTPUT=/path/to/new-report.json \
  ./format.test -test.run TestMeasureArtifactFormat
```

The store, its manifests, ownership, and restore integration are later steps
of #122.
