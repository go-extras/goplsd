# Windows indexed restart measurement method

These rules describe a future Windows AMD64 comparison of the experimental
SQLite artifact store. The calibration exercises API availability and process
accounting. It uses no restart timing observation in the comparison.

## Workload and sample boundaries

Use one packaged broker and qualified backend, one Go SDK, and the same pinned
source revision and build profile in both arms. Record binary and manifest
hashes. Prepare Go build and module caches before timing. Each arm gets its own
copy of the prepared Go build cache, one unmeasured foreground service life to
warm it, and an isolated runtime directory. The store arm also fills its store
during that first life. Keep each arm's runtime directory, registry, environment,
and caches through its measured restart. Record the OS cache state as
uncontrolled and keep all failed observations.

Time from starting the new broker to the first definition and references
answers that match the direct gopls oracle. Record launch-to-readiness and
readiness-to-answer separately when a native readiness probe is available.
If a CLI status process performs the readiness check, include its time in the
wall interval and disclose that method. The CPU metric covers the product
processes, including a product launcher if it runs outside the broker's job.

Start the broker suspended, assign it to a new Job Object, and resume it.
Sample `TotalUserTime + TotalKernelTime` to include descendants that exit before
the end of the observation. Measure any separately launched product processes
with the same start and end boundaries. Keep the fixture driver, oracle, and
readiness diagnostics out of the product CPU totals.

## Memory metric

The primary Windows metric is the sum of `PrivateWorkingSetSize` for every
live product process. It counts resident private pages in each process.
`PrivateUsage` is reported alongside it as private committed memory. Keep the
Linux PSS and macOS physical footprint series distinct from these Windows
metrics.

After the first correct result, leave the indexed client connected. Start
sampling after three seconds and take five samples one second apart. Report
the median of the five sums and the peak sampled value. Enumerate the live
job members for each sample and account for any separately launched product
process. Inaccessible or missing member counters make that sample incomplete.
[Windows process memory counters](https://learn.microsoft.com/en-us/windows/win32/api/psapi/ns-psapi-process_memory_counters_ex2) ·
[Windows Job Object accounting](https://learn.microsoft.com/en-us/windows/win32/api/winnt/ns-winnt-jobobject_basic_accounting_information).

## Comparison

Run five pairs in alternating order per pinned corpus. Apply the existing #122
restart wall and CPU criterion of at least 30% savings and the 110% steady
memory criterion to the registered Windows primary metric within Windows.
Keep correctness and store hits as prerequisites. A run with a small synthetic
module is a method check. The corpus results are required for a workload
conclusion. A pass here does not replace the other #122 qualification gates.
