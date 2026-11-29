# M3 measurements and cache decisions

[M3](https://github.com/go-extras/goplsd/milestone/4) delivers [explicit workspace
symbol search](search.md), reproducible scale measurements, and two cache
investigations. The four stories are traced below.

| Story | Implementation and evidence |
| --- | --- |
| [S22 / #23](https://github.com/go-extras/goplsd/issues/23) | [Session comparison](../scripts/scale.py), [broker churn and fanout](../scripts/scale_scenario.py), [fixture and reporting tests](../scripts/test_scale.py), and the [measurement workflow](../.github/workflows/measured-scale.yml) |
| [S23 / #24](https://github.com/go-extras/goplsd/issues/24) | [Upstream differential runner](../scripts/scale_warm.py), [raw results](../research/m3-evidence/warm-load.json), and the upstream assessment below |
| [S24 / #25](https://github.com/go-extras/goplsd/issues/25) | [Lexical producer](../research/worktreecache/main.go), [invalidation and differential runner](../scripts/scale_artifact.py), and [raw results](../research/m3-evidence/worktreecache.json) |
| [S34 / #35](https://github.com/go-extras/goplsd/issues/35) | [MCP contract](search.md), [native three-project fixture](../internal/service/search_test.go), and the sequential-versus-fanout experiment |

## Session comparison

The [active-Ptah follow-up](ptah-scale.md) compares resource use at higher
concurrency and tests experimental cache variants on a real checkout.
The [performance study](performance-research.md) follows MCP and LSP request
paths, quantifies their bottlenecks, and defines acceptance tests for improvements.

The four routes use one byte-identical gopls executable. The first three run
it in ordinary LSP mode. The fourth runs the qualified private backend behind
the shipped broker. The isolated process handles one editor connection at a
time. The transient shared process keeps the daemon alive while its editor
connections turn over. The retained route keeps one live LSP session for all
calls in a trial. The broker route opens separate LSP clients against the same
manager. The second workload exercises the broker's retained MCP keepers,
fanout, and simultaneous editor/agent clients.

Preparation creates a dependency-free fixture, checks out x/tools at
`1f9922d1dcc5836d5c5bcb552c8fed230f885372` with a `go.work` containing the
tools and gopls modules, and checks out Kubernetes v1.35.0 at
`66452049f3d692768c39c797b21b793dce80314e`. The preparation step downloads
dependencies into a disposable cache. Measurement uses that cache offline
and starts each mode/trial with an empty gopls cache namespace. Later
independent-session samples reuse disk cache. Transient and broker samples
can also reuse process state. Later retained-session requests use the same
live session. The churn fixture changes a saved symbol while preserving
the file size and modification time, retires worktree registrations, and
searches successfully with six registered projects alongside two active
saved-file contexts.

The isolated LSP process serves as the semantic oracle. The comparison
normalizes checkout-relative locations and verifies symbol kinds and ranges.
The first multi-module pilot used `Load`. Its fuzzy top results differed even
between repeated independent processes. The measured fixture uses the
specific `ToProtocolDiagnostics` symbol to avoid that ranking ambiguity.

To reproduce on Linux amd64 or macOS with the preferred Go toolchain:

```sh
go_sdk="$(go env GOROOT)/bin/go"
make GO="$go_sdk" private-backend build
python3 scripts/scale.py prepare --directory /tmp/goplsd-scale-corpus --corpus all --go "$go_sdk"
python3 scripts/scale.py measure --directory /tmp/goplsd-scale-corpus \
  --output /tmp/goplsd-scale-results --go "$go_sdk" --trials 3 --operations 3 \
  --backend .tools/private-gopls/gopls --broker bin/goplsd \
  --manifest .tools/private-gopls/gopls.manifest.json --timeout 180
python3 scripts/scale_scenario.py --directory /tmp/goplsd-scale-corpus \
  --output /tmp/goplsd-broker-scenario.json --go "$go_sdk" \
  --backend .tools/private-gopls/gopls --broker bin/goplsd \
  --manifest .tools/private-gopls/gopls.manifest.json
```

Choose new output directories for each run. The manifest includes tool
digests, host CPU and RAM, project revisions, cache policy, build profile,
and run seed. `operations.json` includes per-call latency, initialization,
initial-load completion, full client-cycle time where applicable, and every
failure or mismatch. The summary reports sample counts, median and range,
with p95 only when a group has at least 20 successful samples.

On Linux the resource report captures simultaneous sampled RSS and descriptor
counts by process role and overall peak RSS. RSS includes shared pages and
can differ from unique memory use. CPU counters and process counts are
sampled lower bounds for short-lived descendants. On other hosts the
portable comparison reports unsupported counters as unavailable. The workflow
runs a deterministic small smoke on PRs and the complete corpus on its schedule,
when dispatched manually, or when the PR has the `measured-scale` label.
There is no timing threshold. Keep the current admission and retention
defaults until behavior has been measured across deployment profiles.

## Warm initial workspace load

The [upstream proposal](https://github.com/golang/go/issues/83453) reported
same-root performance on its own machine and fixture stack. On 2026-11-29,
each item in the following linear Gerrit stack was still in review. The
comparison used its unmodified immediate parent
`03dfcdfadf4218c49f2261588045bf3f85d9df98` and the intact tip
`80580ebf0da5eb55dcf98bc919fdbd6041aec141`, built with Go 1.27.4.
The parent is the base for this patch comparison. The portable runtime itself
remains at gopls v0.24.0 with the qualified private patches.

| Order | Gerrit change | Patchset revision |
| --- | --- | --- |
| 1 | [866174](https://go.dev/cl/866174) | `5608240b2a648cea6369d5a46d2badab1477a0e1` |
| 2 | [867665](https://go.dev/cl/867665) | `ac4f48c521ca26b301bdbd18f6ea0f42d4239556` |
| 3 | [863168](https://go.dev/cl/863168) | `ebeb1f5e810b360e2e487b8c0377f356df83a7d6` |
| 4 | [867666](https://go.dev/cl/867666) | `b950ae1ee9ec434ce3f729b30cc92bcd3d112f2b` |
| 5 | [867943](https://go.dev/cl/867943) | `54cf89492a85e63dc192da59cb7188eaffe60497` |
| 6 | [868081](https://go.dev/cl/868081) | `5b24c57f1018df4a6faf9220074126350ad0fd5a` |
| 7 | [868082](https://go.dev/cl/868082) | `5e8798a108bd6af3efd74b64ddd4070074a5a310` |
| 8 | [864021](https://go.dev/cl/864021) | `80580ebf0da5eb55dcf98bc919fdbd6041aec141` |

Fetch the exact stack and build each executable independently:

```sh
git init /tmp/gopls-warm-candidate
git -C /tmp/gopls-warm-candidate fetch --no-tags --depth=10 \
  https://go.googlesource.com/tools refs/changes/21/864021/6:refs/heads/candidate
git -C /tmp/gopls-warm-candidate switch candidate
git -C /tmp/gopls-warm-candidate worktree add --detach \
  /tmp/gopls-warm-baseline 03dfcdfadf4218c49f2261588045bf3f85d9df98
(cd /tmp/gopls-warm-baseline/gopls && go mod download && go build -trimpath -o /tmp/gopls-base .)
(cd /tmp/gopls-warm-candidate/gopls && go mod download && go build -trimpath -o /tmp/gopls-candidate .)
previous_go="$(GOTOOLCHAIN=go1.26.11 go env GOROOT)/bin/go"
python3 scripts/scale_warm.py --directory /tmp/goplsd-scale-corpus \
  --baseline /tmp/gopls-base --candidate /tmp/gopls-candidate \
  --previous-go "$previous_go" --output /tmp/gopls-warm-results.json
```

The fixture warms one process, restarts it against the same persistent cache,
and compares normalized definition positions with a fresh isolated baseline.
Baseline and candidate alternate the first measurement position, and the
isolated reference probes run after both measured implementations.

The 96 observations contain 87 matches, six explicit namespace refusals,
and three saved-file mismatches. On the equal-size old-mtime mutation, the
unmodified candidate's definition request failed before `didOpen` in all
three trials. The baseline and the isolated reference resolved the new
dependency. The candidate resolved it after opening the document. The
report preserves the separate saved-file error and open-document result.
This case exposes a correctness risk in the proposed stat-only shortcut.

Both versions matched the reference after the other tested workspace and
dependency changes. Missing records and truncated payloads recomputed the
definition. Both versions refused a cache with a corrupted executable
identity marker. A fresh isolated cache recovered the expected definition.

The same-root and new-root timings have three samples per cell. Treat them
as exploratory. A backport requires the saved-file mismatch to be addressed
and measured on a representative corpus. Production keeps its qualified
v0.24.0 backend during that evaluation.

## Cross-worktree lexical artifact

The prototype deliberately computes only exported top-level declaration names
and byte offsets in one selected source file. The producer parses bytes with
the Go parser and excludes methods and nested declarations. The consumer
checks the version, key, and payload checksum, verifies names at their byte
offsets, and builds the requesting checkout's URI and UTF-16 selection start.
It uses separate native gopls processes as the differential oracle and
compares this exact subset of document symbols.

The format-1 key includes the producer binary digest, file contents, Go
version and executable digest, target and build settings, workspace and module
declarations, and the selected transitive package graph with relevant files
and bytes. Module and replacement paths are normalized relative to the
checkout, SDK, or module cache. Go list supplies selection and import mapping.
The proof includes generated and embedded bytes, rejects unsupported
cgo/SWIG, unrecognized external roots, and incomplete graphs, and bounds
the observed files and bytes. An unproved selection delegates directly to
gopls. Unsaved overlays always take the native path. Missing, corrupted, and
old-format artifacts are populated again by the producer. The prototype
assumes a stable, owned fixture during selection. It would need a freshness
protocol and trusted cache ownership before live-worktree use.

Build the probe, then use a stock or exact-source baseline:

```sh
go build -trimpath -o /tmp/gopls-worktree-lexical ./research/worktreecache
python3 scripts/scale_artifact.py --directory /tmp/goplsd-scale-corpus \
  --backend /tmp/gopls-base --producer /tmp/gopls-worktree-lexical \
  --output /tmp/goplsd-artifact-results.json --trials 3
```

All 36 fixture comparisons matched their expected outcomes. Six hits came
from identical worktrees or a canonical symlink alias. Twenty-four inputs
missed, including divergent source, changed configuration, and damaged or
old artifacts. Six used native fallback. Median hit latency was about 73 ms
on the measured small fixtures, including the equivalence proof. Python
peak allocations were about 2.2 MB and exclude the Go child. Native cold-cycle
latency also includes process startup and workspace loading, so the
comparison cannot establish savings over a live gopls session.

Stop at this prototype. The artifact carries no types, references, diagnostics,
or edits. Proving an equivalent selected graph costs substantial additional
work for a very small lexical artifact, with uncertain benefit in the retained
server. The native cache and default routing remain in place.
