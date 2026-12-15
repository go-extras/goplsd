# Standalone restart and recovery

The candidate is the standalone package built from
[goplsd 24e331a](https://github.com/go-extras/goplsd/commit/24e331a7b78fe591995e9a927a8725708c7e5d5c).
The broker ran with its embedded engine. A separate private gopls provided
the oracle. The [evidence index](index.json) binds each report to the broker
archive, executable, SDK, oracle, and frozen corpus and profile. Each
compressed report retains the original raw record's SHA-256.

| Scenario | Corpus | Host | Verdict | Evidence |
| --- | --- | --- | --- | --- |
| Store states, startup policy, offline repair, and four timed crash points | Ptah | Linux arm64 | PASS | [record](restart-engine-ptah-linux-arm64.json.gz) |
| The same recovery suite | etcd | Linux arm64 | PASS | [record](restart-engine-etcd-linux-arm64.json.gz) |
| The same recovery suite | x/tools | Linux arm64 | PASS | [record](restart-engine-x-tools-linux-arm64.json.gz) |
| API declaration edit and a separate embedded-asset-only edit, each with a fresh oracle | Hugo | Linux arm64 | PASS | [record](restart-engine-hugo-mutations-linux-arm64.json.gz) |
| Remove and restore an etcd workspace member | etcd | Linux arm64 | PASS | [record](restart-engine-etcd-workspace-linux-arm64.json.gz) |
| Restart with a second analysis SDK, then return to the original SDK | Ptah | Linux arm64 | PASS | [record](restart-engine-ptah-sdk-linux-arm64.json.gz) |
| SIGKILL and replay an earlier snapshot token | Ptah | macOS arm64 | PASS | [record](restart-engine-ptah-stale-snapshot-darwin-arm64.json.gz) |

The old snapshot replay returned the structured error `stale_generation`.
The fresh answer matched the independent oracle and carried a new token and
backend epoch. No owned child remained after bounded cleanup.

## Store-on/off comparisons

Both modes used the same broker executable and frozen answers. Enabled
arms used the default store and disabled arms passed
`--no-artifact-store`. Each arm primed its own Go build cache before the
timed restart. The original decision rule requires five alternating
pairs, median paired savings of at least 30% for wall time and owned-tree
CPU, and steady whole-tree memory at most 110% of the disabled arm.

| Corpus | Host | Pairs | Wall saving | CPU saving | Steady memory, enabled / disabled | Reference verdict |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| Ptah | Linux arm64 VM | 5 | 48.0% | 75.0% | 36.3% PSS | [BLOCKED](restart-pairs-engine-ptah-linux-arm64-diagnostic.json.gz), no frozen reference load limit |
| x/tools | Linux arm64 VM | 5 | 32.0% | 69.8% | 49.8% PSS | [BLOCKED](restart-pairs-engine-x-tools-linux-arm64-diagnostic.json.gz), no frozen reference load limit |
| Ptah | macOS arm64 | 4 | | | | [BLOCKED](restart-pairs-engine-ptah-darwin-arm64-blocked-load.json.gz), pair 5 load 5.34 exceeded 1.5 before timing |
| Ptah | macOS arm64 | 5 | 34.2% | 78.0% | 41.6% physical footprint | [PASS](restart-pairs-engine-ptah-darwin-arm64.json.gz) |
| x/tools | macOS arm64 | 5 | 15.4% | 61.1% | 46.7% physical footprint | [FAIL](restart-pairs-engine-x-tools-darwin-arm64.json.gz), wall saving below 30% |

Both macOS reference cells ran on an Apple M5 Pro with 18 logical CPUs
and 48 GiB of physical memory. Each timed arm started at one-minute load
at or below 1.5. After the first Ptah attempt stopped at that limit, a fresh
five-pair series allowed up to 600 seconds for idle load while keeping the
180-second request timeout and the original timing window.

In the complete Ptah run, the default store restored 3198 artifacts from
one graph with zero type checks in every arm. Disabled restarts ran 3197
type checks. The median full startup was 8.796 s with the default store and
13.288 s with the store disabled.

On macOS x/tools, all ten arms matched the frozen oracle and started with
one-minute load at or below 1.5. The median time to the first verified
attach was 1.519 s with the default store and 1.799 s with the store disabled.
Default-store restarts restored 529 artifacts from one stored graph and ran
zero type checks. Disabled restarts ran 528 type checks. The default arm's
median external inventory, stored graph confirmation, and artifact-restore
stages recorded 416 ms, 485 ms, and 29 ms, respectively. Within graph
confirmation, the median Go graph listing was 261 ms and the cache
freshness query was 171 ms. Stage counters can nest.

A separate five-pair experiment on goplsd commit `de04a21` skipped compiler
cache discovery when the stored graph described source inputs only. It
kept the same fixture, analysis SDK, oracle, and load gate. It saved
24.0% wall time and 67.5% CPU, with 47.9% of the disabled arm's physical
footprint. [The result remains FAIL](restart-pairs-engine-x-tools-darwin-arm64-de04a21.json.gz)
under the original wall-time rule. Graph confirmation fell to 302 ms
and the external inventory remained at 415 ms. The median wall-time gap
to the threshold was 106 ms.

## Store-on/off comparisons on the verified restart candidate

Candidate `01cbcf2` checks saved shallow-file digests against the current
APFS write generation, file identity, and boot and volume identities.
Directory membership and files without a valid proof are checked live.
The Go package listing and its final input checks still run.

| Corpus | Host | Pairs | Wall saving | CPU saving | Steady memory, enabled / disabled | Reference verdict |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| x/tools | macOS arm64 | 5 | 45.4% | 69.7% | 44.5% physical footprint | [PASS](restart-pairs-engine-x-tools-darwin-arm64-01cbcf2.json.gz) |
| Ptah | macOS arm64 | 5 | 49.8% | 81.6% | 40.8% physical footprint | [PASS](restart-pairs-engine-ptah-darwin-arm64-01cbcf2.json.gz) |
| x/tools | Linux arm64 VM | 5 | 39.1% | 72.8% | 49.8% PSS | [PASS](restart-pairs-engine-x-tools-linux-arm64-01cbcf2.json.gz) |
| Ptah | Linux arm64 VM | 5 | 47.9% | 75.3% | 36.0% PSS | [PASS](restart-pairs-engine-ptah-linux-arm64-01cbcf2.json.gz) |

All ten x/tools arms matched the same fixed oracle. The median time to the
first verified attach was 0.982 s with the default store and 1.833 s with
the store disabled. The enabled arm restored 529 artifacts and performed
zero type checks in every pair. Its median external inventory took 105 ms.

All ten Ptah arms matched the independent oracle. The median time to the
first verified attach was 6.631 s with the default store and 13.251 s with
the store disabled. The enabled arm restored 3198 artifacts with zero
type checks in every pair. Its median external inventory took 713 ms.

The Linux reference used a VM with a four-CPU cgroup quota, a 10 GiB
memory limit, a 384 PID limit, and the same frozen load gate before each
timed start. The kernel reported an ARM CPU identifier. On Linux x/tools,
the median time to the first verified attach was 0.496 s with the default
store and 0.874 s with the store disabled. The enabled arm restored 529
artifacts and performed zero type checks in each pair. Linux used the
source-only graph and a full external inventory in each enabled arm.
On Linux Ptah, all ten arms matched the oracle and the median first verified
attach took 4.425 s with the store enabled and 8.494 s with it disabled.

An additional [x/tools recovery run](restart-engine-x-tools-darwin-arm64-01cbcf2.json.gz)
on the same archive passed intact store, damaged artifacts, a stale graph,
and offline dependency removal and repair. The
[first attempt](restart-engine-x-tools-darwin-arm64-01cbcf2-blocked-driver.json.gz)
could not inject a stale graph because its driver expected a bare gzip
payload. The corrected driver kept the seed and updated the record checksum
after changing the graph. The packaged broker was identical in both runs.

See the [restart procedure](../../../../docs/development.md) to reproduce
the cases. The Linux diagnostic measurements ran with 4 CPUs of cgroup
quota, a 10 GiB memory limit, and a 384 PID limit.
