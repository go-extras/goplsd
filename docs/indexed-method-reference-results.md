# Exact indexed method-reference coverage

Status: candidate qualification for issue #112. This report separates semantic
coverage, correctness, and representation cost. A query is counted as complete
only when the index returns the whole result set for its declared scope. A
query that the index can tell would be incomplete returns
`unsupported_index_query`. See [Limitations](#limitations) for the differences
that remain.

## Result

The fixed 14-query corpus increased from 7 complete queries on master
`a782348fafc6491d7335bbd9a3274bc7d05403de` to 12 complete queries on candidate
`fd89534f675d80f61df569ac8915c71b278c2dc5`. The five newly admitted cases are
generic concrete instantiation, generic interface correspondence, structural
interface and concrete signatures, and the concrete side of an alias
correspondence. Constraint interfaces and function-local named argument types
remain conservative refusals.

Issue #298 later showed that the admitted concrete side of the alias
correspondence was not exact. The pinned gopls v0.24.0 returns three locations
for the corpus query on `pinger.Ping()`: the declaration, `pinger.Ping()`, and
`alias.Ping()`, a call through `type AliasPinger = interface{ Ping() }` in the
same package. The candidate returned two. The index now refuses that query, so
the current corpus expects 11 complete queries and 3 classified refusals. The
table and the measurements below describe the study of `fd89534`, which used
the earlier corpus.

Issue #302 showed the opposite error. With `func (Pinger) Ping()` in package
`a` and `func Call[T interface{ Ping() }](v T) { v.Ping() }` in package `b`,
the pinned gopls returns two locations for `Pinger.Ping`: the declaration and
a direct call. The index also returned `v.Ping()` in `b`. It now returns the
same locations as gopls for calls through type parameters and function-local
types, as described below. The corpus has no such call, so its expectations
did not change.

| Outcome | Master | Candidate | Change |
| --- | ---: | ---: | ---: |
| Complete queries | 7 / 14 | 12 / 14 | +5 queries, +35.7 percentage points |
| Explicit refusals | 7 / 14 | 2 / 14 | -5 queries |
| Generic refusal | 7 | 0 | -7 |
| Constraint-interface refusal | 0 | 1 | +1 classified refusal |
| Function-local-identity refusal | 0 | 1 | +1 classified refusal |

This is coverage of a fixed representative corpus, not a population-wide
success rate. Its source and expected location counts are pinned in
[`method-reference-corpus.json`](../research/qualification/method-reference-corpus.json).
The corpus SHA-256 is
`8d1691cf45d00af8245ebaa4f07cc61dad1b22387b547e690e10b3574ddf95e3`. The
study measured the earlier corpus,
`c9afdbefc8449f033746e0aae1490a91692f8a3267b79c80024b94b50eb26271`, which
expected two locations for the `pinger.Ping()` query instead of a refusal.

Issue #301 found the same gap for named interfaces that no indexed workspace
package declares. For `func (MyErr) Error() string`, the pinned gopls also
returns a call `err.Error()` on an `error` value in the same package, and in
the same way `s.String()` through `fmt.Stringer` and `r.Read` through
`io.Reader`. The index returned one location fewer and no refusal. It now
refuses these queries as well. No corpus query is affected, so the corpus
counts did not change.

Issue #308 found the same gap for concrete types. For a query on
`type Reader interface{ Read([]byte) (int, error) }`, the pinned gopls also
returns a call `buffer.Read(nil)` on a `*bytes.Buffer` in the same package.
The index returned one location fewer and no refusal. It now returns the call.
No corpus query is affected.

Issue #309 found the opposite error. With `type Wide interface{ dep.Stringer }`
as a candidate, the index returned the calls of `dep.Stringer.String` in every
workspace package, and gopls only in the packages that depend on the one that
declares `Wide`. The same happened to every method that a candidate embeds,
also when a workspace package declares it. The index now follows the scope of
the native search described below. No corpus query is affected.

## Semantic scope

| Category | Candidate outcome | Exactness evidence |
| --- | --- | --- |
| Named concrete/interface | Complete | Native gopls differential |
| Generic instantiations | Complete | Native gopls differential; a query on an instantiated use returns only uses in the declaring package |
| Structural interface signatures | Complete | Native differential for representative signatures plus an independent collision regression |
| Aliases | Complete, except in the declaring package as below | Native differential across packages, including the native concrete-query asymmetry |
| Promoted methods | Complete | Multiple embedded receiver paths in the native differential |
| Packages searched for a corresponding method | As in gopls | Native differential with a package that depends on the candidate and one that does not; engine cases with gopls locations, including test variants, in every layout |
| Queries that start on a method outside the workspace | Complete for the workspace packages; refused when the source of the dependency cannot be verified | Native differential for `*bytes.Buffer` and `io.Reader` from four packages; engine cases for a local replacement |
| Pointer and value receiver sets | Complete | Concrete/interface and pointer-only receiver cases |
| Package-private methods | Complete | Package-qualified identity distinguishes equal spellings in different packages |
| Constraint interfaces | Refused | Identity proof intentionally not serialized |
| Function-local named types | Refused | Package artifacts cannot provide a stable local declaration identity |
| Calls through type parameters and function-local types | Complete; references only in the declaring package | Cross-package native differential; engine cases with gopls locations in every layout |
| Anonymous interface uses in the declaring package | Refused | No package offers an anonymous interface as a candidate; the same-package native differential checks the refusal and the fallback |
| Uses in the declaring package on a concrete type outside the workspace | Complete; refused when only some instances of a generic type correspond | Same-package native differential for the standard library, the module cache, and a local replacement; engine cases with gopls locations in every layout |
| Uses in the declaring package through a named interface outside the workspace | Refused | Only indexed workspace packages offer their named interfaces as candidates; the same-package native differential checks the refusal and the fallback for `error` |

Native gopls searches for a method in two ways. Across packages it uses an
index of the package-level named types of workspace packages, which leaves out
aliases, anonymous interfaces, type parameters, function-local types, and
types declared outside the workspace. A method without an object path, such as
a method of a function-local interface, gets no cross-package search at all.
In the declaring package of the queried method, and in its test variant, gopls
checks every method use whose receiver implements, or is implemented by, the
queried receiver. The receiver it compares is the type that declares the
selected method: for a call through a type parameter that is the constraint,
or an interface that the constraint embeds.

The cross-package search starts from the candidates, the indexed types whose
method sets correspond to the queried receiver. A method that a candidate
declares or embeds is a target. gopls looks for the uses of a target in two
places:

- the workspace packages that depend, directly or not, on a package with a
  candidate or on the declaring package of the queried method;
- the package that declares the target, if it has a candidate itself.

A package that uses the target but depends on no such package is not searched,
although its call is the same method. Test variants count as packages of their
own here. The index keeps the import graph of the listed packages with each
snapshot and applies the same rule. Checkouts with equal graphs share one. For
an unexported method, and for a method selected on an instance of a generic
type, gopls searches only the declaring package, and so does the index.

A query can also start on a method that a dependency declares, such as `Read`
in `buffer.Read(nil)` on a `*bytes.Buffer`. The index keeps no facts for a
dependency that it loads from a compiler export. It checks the declarations of
that package from its verified source, as it does for a
[dependency definition](indexed-dependency-definitions.md), and takes the
method set from there. The same memo keeps both. The cross-package search then
runs as for any other method. The search of the declaring package would return
uses inside the dependency, which are outside the scope of an indexed
reference query.

In the declaring package the rule is different: a use counts there when the
type that declares the used method corresponds, whether or not a candidate
embeds it. That package is searched as any other when it depends on a package
with a candidate. The test files of a package can add methods to its types, so
the ordinary package and its test variant compare their own method sets.

In the declaring package three more kinds of call count. One is a call through
an anonymous interface: a literal such as `interface{ Ping() }`, an alias of
one, or one declared in another package. Another is a call through a named
interface that no workspace package declares, such as `error`,
`fmt.Stringer`, or `io.Reader`, on a value of that type, of a struct that
embeds it, or of a type parameter that it constrains. The third is a call on
a concrete type that no workspace package declares, such as `*bytes.Buffer`.

The index records each method of the first two kinds that a package calls.
When such a call in the declaring package corresponds to the queried method,
and no candidate already made its method a target, the query returns
`unsupported_index_query`, and the hybrid tool answers it from native gopls.
A named interface of an indexed workspace package is a candidate, and so are
a type parameter and an interface declared in the declaring package; when one
of them corresponds to the queried method and holds the called method, the
call needs no refusal. The method of `error` has no symbol that the index can
name, so a corresponding call through `error` always refuses the query. When
the concrete type and the call are in different packages, native gopls does
not find the call either, and the index stays complete.

The index answers the third kind itself. A concrete type corresponds only to
an interface, and gopls finds the call only in the package that declares the
queried method. A package therefore records the methods that it calls on
concrete types of other packages only when they correspond to an interface
method that it declares, and keeps only the part of the method set that its
interfaces name. A corresponding method counts as a reference in the
declaring package and its test variant, and nowhere else.

In the declaring package gopls compares the instance of a generic type that a
call selects, but the index keeps one list of references for all instances. A
query is refused when only some of the called instances correspond. It is
also refused when the type arguments are type parameters and gopls, which
matches each method separately, finds a correspondence that no single
instantiation satisfies. Both apply to interfaces and to concrete types.

The index marks a type parameter or a function-local type as a candidate of
the declaring package only. It considers the candidate only when it is
declared in the declaring package of the queried method or in its test
variant, and it counts the references of the methods it adds only there. A
call through a type parameter or a function-local interface in another
package is therefore not a reference, as in gopls. The index keeps such a
candidate for a method only when the type that declares the method has the
same method set, so that it compares what gopls compares. A method that the
constraint or a local struct gets from an embedded type with fewer methods
is decided by that type: by its own candidate when it is a package-level
workspace type, and by the refusals above when it is anonymous or declared
outside the workspace.

Method signatures are serialized as structural fingerprints. Package-scope
named types use package path plus object name, aliases are resolved
structurally, type parameters use stable binder indexes, and anonymous
interfaces include their complete package-qualified method set. Printed Go type
names are not used as semantic identities. The fingerprint and refusal state
survive package-artifact serialization, compiler-export rehydration, package
reuse, and a dependent-package edit. Profiles that include Go test variants
apply the same canonical source-package mapping inside method fingerprints as
they do to symbol keys, so synthetic package paths do not split identities.

The pinned native gopls v0.24.0 oracle is used for exact locations across
dependent-package edits, dependency API edits, source-position shifts, and
divergent linked worktrees. One adversarial structural-interface case needs a
stronger independent regression: the pinned gopls fingerprint collapses every
nonempty anonymous interface to the same marker, so distinct `Read` and `Write`
interface signatures can be over-associated. The goplsd fingerprint includes
the complete interface method set and the unit test requires those signatures
to remain distinct. The native oracle is therefore evidence for representative
admitted categories, not authority for this known lossy collision.

## Measured representation and hot-path cost

Five alternating paired rounds ran on macOS arm64 with Go 1.27.4. Each round
performed 10,000 iterations over the seven queries already supported by the
baseline, for 70,000 warm lookups per arm. The edit changed a method body and
the study rechecked all coverage after `Engine.Update`.

| Metric | Master median | Candidate median | Paired candidate/master median (range) |
| --- | ---: | ---: | ---: |
| Serialized artifact file bytes | 18,058 B | 21,012 B | 1.1636 (fixed) |
| Warm lookup p50 | 1,750 ns | 958 ns | 1.0011 (0.5226–1.5420) |
| Warm lookup p95 | 2,333 ns | 2,084 ns | 0.9791 (0.8753–1.2003) |
| All warm lookup calls | 126.70 ms | 90.18 ms | 0.9338 (0.6427–1.2358) |
| Initial attach wall | 94.98 ms | 88.68 ms | 0.9230 (0.8100–25.6961) |
| Update wall | 91.63 ms | 94.87 ms | 0.9836 (0.7309–1.6283) |
| Fact-index stage | 231.7 μs | 157.1 μs | 0.8998 (0.4729–1.0953) |

The serialized artifact grew by 2,954 bytes in this deliberately small
two-package fixture. Query
offsets are prepared outside the timed interval. The paired median was within
0.2% of parity for p50, 2.1% lower for p95, and 6.6% lower for all 70,000 calls;
every range crosses parity, so the study establishes no lookup regression or
improvement. Update wall was within 1.7% of parity at the paired median. One
candidate attach took 2.240 seconds while the other nine arm observations were
75–100 milliseconds, producing the 25.7 upper ratio; the uncontrolled host
load is retained rather than censored. These costs are reported rather than
hidden; the product-level qualification below decides whether they affect the
agent workload. The compact paired observations are
[`method-reference-study-darwin-arm64.json`](../research/qualification/results/method-reference-study-darwin-arm64.json).

## Qualified workload preservation

Five alternating paired trials exercised the original qualified indexed batch
workload. Each trial used ten saved-file agents in ten linked clean worktrees of
`golang/tools` at `1f9922d1dcc5836d5c5bcb552c8fed230f885372`, Go 1.27.4,
and the same private backend for both arms. The host exposed six logical CPUs;
it ran Ubuntu 24.04 with 15.0 GiB of memory. The prepared fixture used
overlayfs, for which the retained snapshot journal was unavailable. Go build
and module caches were prepared before timing, every cell started with an empty
gopls disk cache, and the OS file cache and unrelated host load were
uncontrolled.

Each agent issued eight sequential definition-plus-references batches, giving
400 verified warm samples per arm. All answers had the same semantic digest.
The indexed service recorded exactly 80 checkout proof attempts and 80 complete
inventory scans in every trial: eight for each of the ten contexts. The result
therefore includes a full worktree traversal on every indexed request rather
than a journal shortcut.

| Metric | Indexed candidate | Shared gopls | Candidate/shared |
| --- | ---: | ---: | ---: |
| Complete trials | 5 / 5 | 5 / 5 | PASS |
| Median attachment plus initial verification | 0.867 s | 4.653 s | 18.6% |
| Median total attachment wall time | 12.638 s | 47.756 s | 26.5% |
| Median attachment CPU | 9.64 CPU-s | 66.60 CPU-s | 14.5% |
| Median steady PSS | 162.6 MiB | 2,682.3 MiB | 6.1% |
| Median peak PSS | 164.4 MiB | 2,682.3 MiB | 6.1% |
| Warm batch p50 | 414.1 ms | 760.8 ms | 54.4% |
| Warm batch p95 | 685.5 ms | 2,191.3 ms | 31.3% |
| Median warm CPU | 5.82 CPU-s | 13.44 CPU-s | 43.3% |
| Median warm wall time | 3.673 s | 6.663 s | 55.1% |

The candidate remains below the frozen #44 limits that this workload measures:
memory is below 70% of shared gopls, the conservative attachment-plus-initial-
verification bound is below 110%, and
both batch p50 and p95 are below 110%. This table does not replace the accepted
10-to-11 incremental-CPU or single-operation evidence; it is the product-level
regression check for the qualified ten-agent batch path affected by the larger
method artifacts and lookup descriptors.

The public [raw observations](../research/qualification/results/method-reference-main-linux-amd64.json)
and [validated summary](../research/qualification/results/method-reference-main-linux-amd64-summary.json)
pin the fixture, executables, cache policy, workload, platform, process-tree
memory, failures, and counters. The measured product implementation is
`a193e70461db06f6cbbae98ec4281ab372b9d751`; the later API-edit differential is
test-only and does not change the measured binary.

## Reproduction

Run the study from both revisions with the same Go executable and isolated
caches, alternating the order for five rounds. The driver and corpus do not
exist at the frozen baseline. Copy them from the candidate as untracked
measurement inputs; the copied driver then imports the baseline checkout's own
semantic-index implementation:

```sh
git -C "$candidate_checkout" archive "$candidate_revision" -- \
  research/method-reference-study \
  research/qualification/method-reference-corpus.json | \
  tar -x -C "$baseline_checkout"
```

```sh
go run ./research/method-reference-study \
  -corpus research/qualification/method-reference-corpus.json \
  -output "$observation" -label "$arm" -expect "$arm" \
  -revision "$revision" -iterations 10000

python3 research/method-reference-study/reduce.py \
  "$private_observations"/*.json \
  --output "$private_summary"
```

The reducer requires exactly five observations for each arm, identical corpus
and environment identities, stable per-arm coverage, validated expectations,
matching query workloads, and matching pre-edit and post-edit coverage. Both
output paths must be new; exclusive creation protects existing evidence.

The product-level workload uses the ordinary `goplsd mcp --indexed` CLI and the
pinned `golang/tools` corpus. Its exact command and public evidence are linked
from the qualification evidence map.

## Limitations

- The fixed corpus is a regression and decision corpus, not a statistical
  sample of Go code.
- Constraint interfaces and function-local named argument types remain
  unsupported for complete cross-receiver reference search.
- A reference query is refused when the declaring package of the method calls
  a corresponding method of an anonymous interface, or of a named interface
  that no indexed workspace package declares, and no candidate covers it.
- A reference query is refused when the declaring package calls the same
  method on several instances of a generic type, only some of them
  correspond, and the cross-package search does not cover the calls.
- A reference query searches the workspace packages. When it starts on a
  function, method, type, variable or field of a dependency, the pinned gopls
  also returns the uses inside that dependency.
- gopls always loads test files. When only the tests of a package import the
  package of a candidate, gopls also searches the ordinary files of the
  importing package. A profile without test variants does not see that import
  and leaves these calls out.
- Calls through type parameters and function-local types are references only
  in the declaring package of the queried method and its test variant, as in
  native gopls.
- A query on a method of an instantiated generic type returns only uses in
  the declaring package, as in native gopls, whatever package it starts in.
- Definitions can have a wider supported slice than complete method-reference
  correspondence. The transport still reports unsupported reference queries
  explicitly.
- The paired micro-study controls code, corpus, Go version, and order, but not
  all operating-system scheduling or filesystem-cache effects.
