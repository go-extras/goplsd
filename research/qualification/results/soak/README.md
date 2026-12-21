# A16 mixed-project soak

The standalone engine completed the four [A16](https://github.com/go-extras/goplsd/issues/256)
checks for correctness, resource limits and cleanup. Ten agents and a live editor
shared a service across Kubernetes, Ptah, etcd and Tailscale. Each check used
a separate reference with the **same executable, host class, store and workload**.
This measures repeatability and resource release. For the comparison with shared
gopls, see [A11](https://github.com/go-extras/goplsd/issues/251).

Each row below links to the compressed JSON. The reference has a BLOCKED
resource gate by design. It freezes the limits before the verification starts.
The remaining ten gates must already pass.

| Cell | Executable SHA-256 prefix | Reference | Limits | Verification |
| --- | --- | --- | --- | --- |
| Linux default | `bacde71482f8` | [Record](linux-amd64-default-reference.json.gz) | [Envelope](linux-amd64-default-envelope.json) | [PASS](linux-amd64-default-verification.json.gz) |
| Linux memory | `20c820a1bf19` | [Record](linux-amd64-memory-reference.json.gz) | [Envelope](linux-amd64-memory-envelope.json) | [PASS](linux-amd64-memory-verification.json.gz) |
| macOS default | `ef0d0b19b62a` | [Record](darwin-arm64-default-reference.json.gz) | [Envelope](darwin-arm64-default-envelope.json) | [PASS](darwin-arm64-default-verification.json.gz) |
| macOS memory | `522d009b7552` | [Record](darwin-arm64-memory-reference.json.gz) | [Envelope](darwin-arm64-memory-envelope.json) | [PASS](darwin-arm64-memory-verification.json.gz) |

Linux amd64 had 16 logical CPUs and 58.6 GiB of RAM. The Apple silicon Mac
had 18 logical CPUs and 48 GiB. Both used a 4,096 descriptor limit per process.
The default store used [aabc6de4](https://github.com/go-extras/goplsd/commit/aabc6de4418f1a8745f1897cbc2d5c301681655d).
Memory-only runs used [2943c985](https://github.com/go-extras/goplsd/commit/2943c985401a35a5e0168c0c2a34870564e61168).
Both revisions use the .12 fork and Go 1.27.5 builds. The different revisions
preclude attributing the difference between rows solely to the store.
This evidence covers those builds and these two hosts. Release archive smoke
tests and the original single-project control remain separate.

## What ran

Seed 256 assigns three indexed agents to Kubernetes. Ptah gets an indexed
agent sharing its worktree with the editor, a hybrid agent and a native agent.
etcd and Tailscale each have an indexed and a hybrid agent. These are client
modes. All analysis ran in process. Every sampled engine check matched the
candidate and found zero external gopls backends. The eight attachment
checks per recording each saw ten clients, one editor, nine indexed
contexts, nine checkouts and thirteen contexts in all.

The plan allows 20 contexts, eight backends, four simultaneous initializations,
16 concurrent requests and 256 pending requests. Each request has a 120-second
timeout. The clients compare locations and generations with the prepared
oracles, save changes, switch branches, replace worktrees, detach and return.
Diagnostics check a deliberately invalid edit and its repair. The editor
inserts an unsaved line and checks the definition both before and after
discarding it. Saved-file queries must remain independent. No faults are
injected into these normal-load runs.

Every verification finished **13,735 scheduled events** in the two-hour plan
and **20,934** more in six identical 30-minute cycles. Each event can check
several results. These are the successful checks in *each* verification.
| Operation | Two-hour plan | Six cycles |
| --- | ---: | ---: |
| indexed query | 7,119 | 10,875 |
| indexed batch | 2,893 | 4,194 |
| hybrid query | 3,751 | 5,981 |
| hybrid diagnostics | 1,210 | 2,052 |
| native diagnostics | 2,240 | 2,934 |
| editor overlay | 240 | 360 |
| **Total** | **17,453** | **26,396** |

Each main window also verified nine idle evictions. The cycles verified
six more. Concurrent saved-file isolation checks vary with overlap and
appear separately below. There were zero wrong, stale or misrouted
answers, unplanned fallbacks, refusals or protocol failures in these four
verifications. Planned diagnostics use the native tool directly.

## Speed under churn

Rates count the checks above per second of measured active time. They
exclude isolation checks, idle intervals and final reactivation. Lag is
the largest difference between a scheduled start and its actual start
in the main window. The driver finishes late events instead of dropping
them.

| Cell | Active s | Max lag s | Isolation checks | Cycle isolation checks | Checks/s | Cycle checks/s |
| --- | --- | --- | --- | --- | --- | --- |
| Linux default | 7,596.305 | 400.1 | 421 | 597 | 2.298 | 2.337 |
| Linux memory | 7,883.706 | 775.4 | 421 | 604 | 2.214 | 2.264 |
| macOS default | 7,199.912 | 44.2 | 390 | 560 | 2.424 | 2.444 |
| macOS memory | 7,199.942 | 53.8 | 390 | 559 | 2.424 | 2.443 |

The duration gate requires the complete 7,200-second schedule. Its last
event starts at second 7,199.844. A run can finish that event just before
second 7,200, or drain a backlog after it. The table retains observed
durations to the millisecond. The [native Ptah stream](https://github.com/go-extras/goplsd/issues/577)
on Linux accounted for the long delays. The other nine agents each stayed
below 19 seconds of maximum lag. Agent 5 started 947 of 1,289 events more
than two minutes late with the default store and 1,106 in memory-only mode.
Its 777 diagnostics events include the bad edits and repairs. A passing
soak alone does not establish interactive latency.

The following p95 times are milliseconds from the main ledger. The overlay
column covers a whole change, hold and discard cycle, including a deliberate
15-second hold. It cannot be used as editor response latency.

| Cell | Indexed query | Batch | Hybrid query | Hybrid diagnostics | Native diagnostics | Overlay cycle |
| --- | --- | --- | --- | --- | --- | --- |
| Linux default | 3,364 | 1,572 | 2,561 | 3,708 | 3,940 | 19,077 |
| Linux memory | 3,702 | 1,717 | 2,835 | 4,099 | 4,646 | 19,366 |
| macOS default | 2,935 | 733 | 3,272 | 1,212 | 1,310 | 16,230 |
| macOS memory | 3,260 | 790 | 3,531 | 1,300 | 1,396 | 16,400 |

## Resource limits

Values below are **observed / frozen maximum** in MiB, with the slope in
MiB/hour. Linux uses proportional set size and macOS uses physical footprint.
After the first 30 minutes the reducer takes the three remaining half-hour
medians. Their maximum is the plateau. It estimates the slope from these
same points. Idle is the median of the final three idle samples. All three
metrics must also pass for process count and index snapshots. Each envelope
records the 1.25 margin and absolute floors.

| Cell | Plateau | Slope/h | Idle |
| --- | --- | --- | --- |
| Linux default | 6,026.2 / 7,580.2 | 707.2 / 1,015.7 | 211.1 / 323.5 |
| Linux memory | 8,364.1 / 10,510.4 | 859.2 / 1,268.8 | 216.2 / 330.0 |
| macOS default | 5,933.0 / 7,402.5 | 828.3 / 1,160.6 | 336.6 / 514.3 |
| macOS memory | 8,127.0 / 10,287.6 | 665.5 / 1,139.4 | 331.5 / 495.4 |

These are maxima of individual samples in the main window, except for CPU
and load. CPU is the change in recorded process-tree CPU seconds divided
by elapsed time from the first to the last sample, in cores. Load is the
median one-minute system load. It includes other activity on the host.
The goroutine count belongs to the broker. The three request counts give
active, pending and queued work.

| Cell | MiB | CPU | Load | Processes | FDs | Goroutines | Requests | Snapshots | Artifacts |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Linux default | 6,989 | 4.08 | 4.97 | 13 | 843 | 123 | 3/6/5 | 11 | 17956 |
| Linux memory | 8,985 | 4.70 | 6.12 | 13 | 869 | 155 | 3/6/6 | 11 | 17678 |
| macOS default | 6,736 | 1.67 | 4.32 | 13 | 1034 | 117 | 2/7/5 | 11 | 18069 |
| macOS memory | 9,138 | 1.98 | 4.99 | 13 | 1385 | 110 | 2/7/5 | 11 | 18069 |

The following sizes are MiB. The [store limit](../../../../docs/semantic-artifact-store.md#size-and-age-bounds)
counts payload bytes. SQLite pages and the write-ahead log take additional space.

| Cell | Peak DB | Peak WAL | Final DB | Final payload |
| --- | --- | --- | --- | --- |
| Linux default | 1,039.4 | 23.2 | 1,040.4 | 1,023.52 |
| Linux memory | off | off | off | off |
| macOS default | 1,039.7 | 22.5 | 1,040.4 | 1,023.57 |
| macOS memory | off | off | off | off |

## Release after idle

After each window all clients detach for 600 seconds, twice the configured
300-second TTL. No contexts, clients, editors, active requests, deliveries,
queued work or pending requests remained at those checkpoints. Growth from
the initial warm-up is visible in the first column. It is separate from the
retention gate, which compares every cycle's quiet broker memory with the
idle after the full main window. No forced garbage collection is used.
All values are MiB.

| Cell | Warm-up to main idle delta | Main idle | Idle after each cycle, in order | Largest cycle delta / limit |
| --- | --- | --- | --- | --- |
| Linux default | 40.1 | 211.1 | 220.9, 227.2, 218.8, 228.6, 215.7, 220.7 | 17.6 / 32.0 |
| Linux memory | 55.0 | 216.2 | 225.7, 229.9, 227.6, 226.8, 235.6, 232.7 | 19.4 / 32.0 |
| macOS default | 107.9 | 336.6 | 328.1, 329.2, 321.6, 335.9, 338.6, 327.1 | 2.0 / 32.0 |
| macOS memory | 125.9 | 331.5 | 316.8, 332.6, 333.7, 323.3, 327.3, 330.7 | 2.2 / 32.0 |

All ten agents and the editor returned for the final sequence. Every
reactivation check passed. Every broker exited with code zero, with no
surviving owned process, socket or unexpected file.

## Attempts outside the passing pairs

- [macOS default verification](darwin-arm64-default-blocked.json.gz) was
  BLOCKED at shutdown. The oracle manifest was missing when the driver
  needed it. There is no verdict for this attempt. The completed retry used
  the same frozen envelope.
- [macOS memory reference](darwin-arm64-memory-reference-failed.json.gz)
  failed during the steady cycles. The ledger contains 256 failures, including
  unavailable project roots and secondary failures when a worker had no
  client. Shutdown passed. This reference supplied no limits. See
  [#571](https://github.com/go-extras/goplsd/issues/571) for the disconnected
  worker reproducer. A fresh complete reference supplied the memory-only
  envelope.

## Check the records

Run this from the repository root, offline. The test checks the compressed
records against [checksums.json](checksums.json), regenerates the schedules
and envelopes and reduces the resource and six-cycle retention series. It
also verifies the observed topology, event counts, identities, final queries
and cleanup. It does not rerun an oracle or infer the original bytes from a
redacted file. Source hashes were compared before publication.

```sh
python3 -B -m unittest discover -s scripts -p 'test_soak_evidence.py'
```

For a fresh measurement use the matching source revision above and the
[development guide](../../../../docs/development.md#implemented-scope).
Match the four checkouts, profiles and precomputed oracles in
[inputs.json](inputs.json). The original revisions retain the matching
driver in `scripts/acceptance_soak.py`. Set the project paths as in the
guide. Use fresh output and log paths. Set `envelope_option` to `--write-envelope` on the reference run,
then set `envelope_option` to `--envelope` pointing to the resulting file. Each pair uses
a single archive, SDK, oracle and store mode.

```sh
python3 scripts/acceptance_soak.py --engine --archive "$archive" --sha256 "$sha256" \
  --oracle-backend "$backend" --oracle-backend-manifest "$backend_manifest" \
  --go "$go" --store "$store" --duration-seconds 7200 --steady-cycles 6 --idle-ttl 300 \
  --project kubernetes="$k8s_prepared,$k8s_scope,$k8s_oracle" \
  --project ptah-current="$ptah_prepared,$ptah_scope,$ptah_oracle" \
  --project etcd="$etcd_prepared,$etcd_scope,$etcd_oracle" \
  --project tailscale="$tailscale_prepared,$tailscale_scope,$tailscale_oracle" \
  "$envelope_option" "$envelope" --log-dir "$logs" --output "$result"
```
