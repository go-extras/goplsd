# Ptah start delays under the mixed Linux workload

[Issue #577](https://github.com/go-extras/goplsd/issues/577) concerns a queue
that grew while the service was returning correct answers. In both original
Linux verifications, the native Ptah client went **90 minutes without once
starting within a second of schedule**. Clearing the longer backlog took over
11 minutes past the end of the two-hour plan.

After the filter change, 1,286 of 1,289 Ptah events started within a
second of schedule with the default store and 1,287 with the memory store.
The largest delay in either run was 3.753 seconds. Active-window CPU
time fell 59% and 52% respectively. Sampled peak physical memory fell 3.5%
with the default store and rose 2.5% with the memory store.

## Where the time went

The schedule in [A16](../soak/README.md#what-ran) gives client 5 a separate
Ptah worktree. It calls native tools on the embedded engine. No external
gopls process analyzes those requests. The client runs 1,289 events,
including 777 diagnostic events. Each one saves a type error, checks the
diagnostic, repairs the file and checks the repair.

We first replayed just that client for 120 seconds. All 26 events passed,
the largest delay was 3.91 s and the final one was zero. For the next diagnostic
we replayed the first 180 seconds of all ten streams and the editor on
an instrumented broker. The largest delay for this client was 27.65 s.
Of 64 diagnostics calls, 63 matched recorded service spans. The median
time before the backend call was 2,075 ms,
compared with 47 ms in the call and 640 ms afterward. Medians describe
different parts of a distribution and do not add up to a request time.

A CPU profile of the broker recorded 334 of 884 sampled CPU seconds in
`watch.filterPath`, including 289 in regular expression matching.
Ptah starts by excluding everything and adds 687 literal directory
paths. On each scan, checking a single file could require walking
ancestors for every rule.

For this form of filter, the service now sorts the selected paths once.
It checks each ancestor by binary search. If none matches, a prefix
search determines whether the walker still needs to visit children.
A slash separates an ancestor from its descendants, so a sibling like
`lib-extra` cannot hide `lib/pkg`. The original matcher handles globs,
ordered exclusions and paths whose character encoding can affect a match.
Both matchers made the same decisions on all 14,210 files and directories
in the pinned Ptah Git tree.

The short repeat after this change covered the same 369 scheduled events.
All passed. Among the 37 events for the Ptah client, the largest delay
was 0.51 s. The median of its 23 diagnostic events fell from 5.77 s to
1.20 s. The first run included profiling and the second used a production
build. Use the full runs below to judge whether the queue stays short.

To measure selection alone, use the synthetic 688-rule benchmark below.
It exercises an excluded path, an ancestor, a selected directory and
a descendant. This microbenchmark excludes filesystem and compiler work.

```sh
go test ./internal/watch -run '^TestLiteralDirectory' \
  -bench '^BenchmarkLiteralDirectoryFilters$' -benchtime=250ms -count=5 -cpu=1
```

## Two-hour results

Start lag is the difference between the scheduled start and the actual
start. It includes earlier work in this stream. It is distinct from the
duration of the request. Diagnostics time is the total across all 777
events, including writes and both diagnostic checks.

| Store and recording | Active s | Max lag s | Over 120 s | Diagnostics s | Other max lag s |
| --- | ---: | ---: | ---: | ---: | ---: |
| [Default, aabc6de4](../soak/linux-amd64-default-verification.json.gz) | 7,596.305 | 400.084 | 947 | 4,660.248 | 17.210 |
| [Default, f1e6f2b2](default.json.gz) | 7,199.902 | 3.529 | 0 | 1,058.585 | 12.644 |
| [Memory, 2943c985](../soak/linux-amd64-memory-verification.json.gz) | 7,883.706 | 775.422 | 1106 | 4,855.030 | 18.628 |
| [Memory, f1e6f2b2](memory.json.gz) | 7,199.863 | 3.753 | 0 | 1,107.133 | 12.611 |

### Backlog every 30 minutes

We group events by scheduled time. The four periods contain 280, 365,
367 and 277 events. The p95 is the nearest-rank value in each period.
The last column counts earlier scheduled starts still waiting at the
end of the period, excluding any event already running.

| Store and recording | Minutes | p95 lag s | Max lag s | Within 1 s | Starts pending |
| --- | ---: | ---: | ---: | ---: | ---: |
| [Default, aabc6de4](../soak/linux-amd64-default-verification.json.gz) | 0–30 | 75.916 | 87.666 | 4 | 6 |
| [Default, aabc6de4](../soak/linux-amd64-default-verification.json.gz) | 30–60 | 210.958 | 217.262 | 0 | 40 |
| [Default, aabc6de4](../soak/linux-amd64-default-verification.json.gz) | 60–90 | 330.518 | 335.021 | 0 | 67 |
| [Default, aabc6de4](../soak/linux-amd64-default-verification.json.gz) | 90–120 | 391.603 | 400.084 | 0 | 6 |
| [Default, f1e6f2b2](default.json.gz) | 0–30 | 0.000 | 1.766 | 278 | 0 |
| [Default, f1e6f2b2](default.json.gz) | 30–60 | 0.000 | 0.074 | 365 | 0 |
| [Default, f1e6f2b2](default.json.gz) | 60–90 | 0.000 | 3.529 | 366 | 0 |
| [Default, f1e6f2b2](default.json.gz) | 90–120 | 0.000 | 0.688 | 277 | 0 |
| [Memory, 2943c985](../soak/linux-amd64-memory-verification.json.gz) | 0–30 | 153.530 | 166.743 | 3 | 6 |
| [Memory, 2943c985](../soak/linux-amd64-memory-verification.json.gz) | 30–60 | 381.818 | 390.526 | 0 | 70 |
| [Memory, 2943c985](../soak/linux-amd64-memory-verification.json.gz) | 60–90 | 650.793 | 679.534 | 0 | 114 |
| [Memory, 2943c985](../soak/linux-amd64-memory-verification.json.gz) | 90–120 | 762.272 | 775.422 | 0 | 71 |
| [Memory, f1e6f2b2](memory.json.gz) | 0–30 | 0.000 | 2.081 | 279 | 0 |
| [Memory, f1e6f2b2](memory.json.gz) | 30–60 | 0.000 | 0.039 | 365 | 0 |
| [Memory, f1e6f2b2](memory.json.gz) | 60–90 | 0.000 | 3.753 | 366 | 0 |
| [Memory, f1e6f2b2](memory.json.gz) | 90–120 | 0.000 | 0.691 | 277 | 0 |

### Resource use

These are samples of the complete owned process tree during active work.
The CPU interval spans the first and last sample, including the time
needed to drain queued work. Average cores divide the CPU delta by that
interval. Peak proportional set size and open descriptor counts are
sampled maxima. They exclude setup, idle release and reactivation.

| Store and recording | Sampled s | CPU s | Avg. cores | Peak PSS, MiB | p95 FDs | Peak FDs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| [Default, aabc6de4](../soak/linux-amd64-default-verification.json.gz) | 7,580.4 | 30,961.2 | 4.08 | 6,989.2 | 325 | 843 |
| [Default, f1e6f2b2](default.json.gz) | 7,156.6 | 12,772.5 | 1.78 | 6,746.9 | 236 | 1594 |
| [Memory, 2943c985](../soak/linux-amd64-memory-verification.json.gz) | 7,830.7 | 36,766.4 | 4.70 | 8,985.1 | 766 | 869 |
| [Memory, f1e6f2b2](memory.json.gz) | 7,163.9 | 17,812.8 | 2.49 | 9,210.5 | 688 | 758 |

With the default store, one whole-tree sample reached 1,594 open file
descriptors about 21 minutes into the run. The adjacent samples, a
minute apart from it, had 158 and 133. The p95 count fell from 325 to
236, but the highest observed count rose from 843 to 1,594. These
one-minute samples cannot identify which operation opened those files
or bound the true peak between samples. The FD p95 uses nearest rank.

## Verification scope

Each row uses the seed 256 active schedule with all 13,735 events, the
same pinned [inputs](../soak/inputs.json), expected answers and 120 s
service request deadline. The original default and memory runs used
separate binaries. The new measurements use one Linux amd64 executable
for both stores. Differences between releases can affect the comparison.
The profile and directory benchmark isolate the filter work separately.

The original A16 [release and retention checks](../soak/README.md#release-after-idle)
stand as recorded. This focused repeat includes the two-hour load,
idle period, reactivation and cleanup. It omits the six retention cycles
and uses no resource envelope. The full A16 status therefore reads
**BLOCKED** for each new report. Only `resources` and `steadyRetention`
must be blocked. The other nine gates must pass.

The offline test reconstructs the schedule, verifies the identities,
correctness, topology, idle release and cleanup, then recalculates
[all summary values](summary.json). The original measurements have
no starts within one second of schedule in each of the last three
half hours. For this regression check, the client must catch up to
within one second in each of those periods, with zero starts more
than two minutes late across the full window. This check is specific
to the observed backlog. It does not change A16 release limits.

```sh
python3 -B -m unittest discover -s scripts -p 'test_soak_evidence.py'
dir=research/qualification/results
python3 -B scripts/soak_start_lag.py \
  "$dir/soak/linux-amd64-default-verification.json.gz" "$dir/soak-start-lag/default.json.gz" \
  "$dir/soak/linux-amd64-memory-verification.json.gz" "$dir/soak-start-lag/memory.json.gz"
```

### Rebuild the measured executable

Both stores used the same Linux archive. We built it twice from clean
checkouts and compared every byte. The build used Go 1.27.5, Python
3.15.2 and zlib 1.2.12. The two modules from the fork have the
`.13` suffix. The archive contains only the embedded engine.

Run this in a subshell from the repository root with the measured
commit available locally. The verified archive remains in `$stage/dist`.

```sh
set -eu
revision=f1e6f2b2caf18e86f2c48f632ba44eda43d2570e
version=v0.0.0-team.f1e6f2b2caf1
digest=8bcb035fe19e1025acade26055674c5b55356e2017c7ee76f6814f711b186381
stage=$(mktemp -d)
stage=$(cd "$stage" && pwd -P)
git worktree add --quiet --detach "$stage/source" "$revision"
(
  cd "$stage/source"
  export GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOWORK=off
  python3 -B scripts/release.py build --version "$version" --engine --output "$stage/dist"
  python3 -B scripts/release.py verify --engine --sha256 "$digest" \
    --archive "$stage/dist/goplsd-engine_${version}_linux_amd64.zip"
)
git worktree remove "$stage/source"
```

For a live repeat, follow the [original procedure](../soak/README.md#check-the-records)
with the driver at `2943c985401a35a5e0168c0c2a34870564e61168`, archive
built from `f1e6f2b2caf18e86f2c48f632ba44eda43d2570e` and a fresh output
and log directory per store. Use `--steady-cycles 0` and omit both
envelope arguments. We used `--timeout 1000` for preparation and helper
commands. The client and service request limits stay at 120 seconds.
