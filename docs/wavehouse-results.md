# WaveHouse worktree results

This report answers #431. A WaveHouse developer saw about 3.5 GB of RAM per
gopls process, one gopls per Claude Code session, while working in Git
worktrees. The study measures that workload with stock gopls and with
goplsd's default embedded engine on Linux. It does not add WaveHouse to the
#239 acceptance matrix.

## Outcome

This Linux study did not reach the reported 3.5 GB per process. That does
not disprove the report: the study did not cover macOS, long editing
sessions or the reporter's configuration (see [Limits](#limits)). A stock
gopls on WaveHouse is still large: about 2 GiB of PSS after one minute of navigation with
seven files open, and 2.2–2.5 GiB with 330 of its Go files open.
Its live heap after a forced collection was only 0.8–0.9 GiB. The rest is
heap the Go runtime keeps for its collection headroom and has not returned
to the system. Analyzers, test files, cgo and the module cache size change
this by less than 10%, apart from a warm file cache (−20%).

With several worktrees the stock processes add up. Five worktrees cost
7.5 GiB with identical checkouts and 7.7 GiB with diverged ones. goplsd's
embedded engine held the same five worktrees in 1.4 GiB and 1.8 GiB, 5.2
and 4.3 times less, and gave the same answers. Each further worktree cost it
1.2–1.5 CPU seconds when identical and 2.5–2.9 when diverged, against
3.1–3.8 for a new gopls, and answered its first query in 0.5–0.6 s when
identical and 0.9–1.1 s when diverged, against 1.1–1.5 s.

The study found three goplsd defects, none of them in the semantic answers.
All three are fixed after the measured revision; the numbers here are from
before the fixes:

- #442: a checkout with installed `node_modules`, which gopls skips by
  default, exceeded goplsd's inventory budget and was refused. The cells
  used the project filter `"directoryFilters": ["-**/node_modules"]`, which
  is now the default.
- #443: an editor that sends more than 128 notifications in a burst, such
  as `didOpen` for many files, was disconnected with `overloaded`. A full
  queue now slows the editor down instead.
- #440: the `goplsd lsp` and `goplsd mcp` relays keep gopls's 100 MB heap
  ballast from package initialization. Most never touch it, but 1 of 10
  idle relays and 2 of 65 relays in the cells held it in memory. The fork
  update that lands with this report allocates the ballast only when a
  standalone gopls creates its cache.

## Setup

| Item | Value |
| --- | --- |
| Repository | [Wave-RF/WaveHouse](https://github.com/Wave-RF/WaveHouse) at `a0d2383c0a52a41592b79bbb926be00420e8c336`, still the head of `main` on 2026-12-17 |
| Go | go1.27.5 linux/amd64, `GOTOOLCHAIN=local` |
| Stock arm | gopls v0.25.0 built with go1.27.5, one `gopls serve` per worktree |
| goplsd arm | master `93e1cce9` (fork `v0.25.0-goplsd.10`), `goplsd serve` with the default embedded engine and package sharing, one `goplsd lsp --root` client per worktree |
| Environment | `CGO_ENABLED=0`, `GOFLAGS=-mod=readonly`, `GOPROXY=off`, `GOENV=off`, `GOTELEMETRY=off` unless a variant says otherwise |
| Host | remote-dev: Intel Xeon E-2276G, 6 CPUs, 15 GiB RAM, Ubuntu 24.04, kernel 7.0.0-42, ext4 Docker volume |
| Container | `golang:1.27.5-bookworm`, no network, `--cpus 5 --memory 12g --memory-swap 12g`, `SYS_PTRACE` for PSS |

remote-dev is shared. Other users' containers (databases, a fuzzer, Docker
builds) kept the one-minute load average between 2.4 and 7.1 when the cells
in the tables started, and other builds cause mount churn. CPU seconds are
less affected by this than wall time; latencies are the noisiest numbers
here.

WaveHouse is one module, `github.com/Wave-RF/WaveHouse`, with `go 1.26.12`,
no `toolchain` line, no `go.work` and no vendor directory. It has 36 packages
and 372 Go files; 39 files need the `integration` tag. gopls loads 958
packages from 138 modules, 66 of them workspace packages including test
variants (`gopls stats -anon`).

## Method

`research/wavehouse-study/run.py` runs one cell. `corpus.json` pins the
revision, the tools, the environment, eight definition and references
probes, the divergence edits and two build profiles: `default`, and
`integration` with `-tags=integration`. One stock gopls on the clean checkout
answers every probe first; that is the oracle. Every answer in every cell
is normalized to the worktree and compared with it.

Each cell starts from an empty gopls file cache and Go build cache and
shares only the prepared module cache. Each cell clones the checkout and
adds 1, 3 or 5 linked worktrees. In a diverged cell, every worktree gets a
unique constant appended to four files in four central packages
(`pkg/tenant`, `internal/observability`, `pkg/policy`, `internal/mq`) and a
new file in `internal/dedupe`.

Worktrees are admitted one at a time. An admission starts the client,
sends `initialize`, asks the first probe until the answer matches the
oracle, and then waits until the owned process trees use less than 10% of
one CPU for 4 seconds. CPU is the sum of user and system time of every
process in the trees, including the reaped `go` children. Memory is the
proportional set size (PSS) from `smaps_rollup` of every process in the
trees.

After the last admission, the navigation and diagnostics sequence opens the
seven default-profile probe files in every worktree, asks definition and
references for each probe three times, and waits for each file's first
diagnostics. With the files still open it waits for the trees to go quiet,
which includes analysis, and records memory. Then it closes the files. A
final admission opens the `integration` profile on the first worktree: a
second gopls with `-tags=integration` in the stock arm, a second profile of
the same project in goplsd. At the very end the stock arm asks every gopls
for `gopls.mem_stats`, which runs a collection, for the live heap.

The warm latency is the definition plus references pair of the second and
third pass. The main matrix ran three repetitions; arms alternated their
order between repetitions. Variants ran two repetitions each. Each variant
changes one thing in a one-worktree identical cell, or a three-worktree one
where the name says 3:

| Variant | Change |
| --- | --- |
| `warm` | An unmeasured admission first fills the gopls file cache and the Go build cache |
| `noanalyzers` | All 248 analyzers that `gopls api-json` lists set to `false` (stock only) |
| `notests` | Every `_test.go` file deleted; no answer is compared |
| `cgo` | `CGO_ENABLED=1` (stock only) |
| `bigcache` | An 11 GB module cache with 1,912 module versions |
| `nodemodules` | The output of `pnpm install --frozen-lockfile --ignore-scripts` copied into every worktree; goplsd cells add the project filter `-**/node_modules` |
| `openall` | After the `integration` admission, 330 Go files of the first worktree are opened, 32 at a time (`--open-batch`): every file outside `vendor`, `testdata`, `node_modules` and hidden directories whose first 4 KiB do not contain `//go:build`. This leaves out the `integration`, `dynamobench` and `unix` files |

A first pass of the matrix closed the files right after the queries, before
gopls finished analyzing them. It understated memory for one worktree and
was discarded; the driver now waits with the files open. In the second
pass, six cells of the third repetition ran while the host load rose to
8–10. They are kept in `results/contended` and were run again behind a
gate: a cell starts once the one-minute load is below 5.5, or after 30
minutes.

## Results

Medians over the repetitions, with the range in parentheses. "Per server" is
one stock gopls process, or goplsd's service process.

| Cell | Reps | PSS after load MiB | PSS, files open MiB | Per server, files open MiB | PSS after close MiB | Live heap per gopls MiB | Correct/wrong |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| stock-1-identical | 3 | 1,084 (997–1,380) | 2,019 (1,964–2,065) | 2,000 (1,944–2,046) | 2,159 (2,006–2,169) | 792 | 69/0 |
| goplsd-1-identical | 3 | 531 (522–532) | 1,061 (1,039–1,062) | 1,040 (1,018–1,040) | 1,061 (1,039–1,062) | – | 69/0 |
| stock-3-identical | 3 | 1,705 (1,580–1,735) | 5,415 (5,149–5,647) | 1,759 (1,467–2,084) | 5,483 (5,413–5,647) | 624 (584–791) | 201/0 |
| goplsd-3-identical | 3 | 688 (581–701) | 1,321 (1,259–1,386) | 1,213 (1,180–1,245) | 1,259 (1,085–1,386) | – | 201/0 |
| stock-5-identical | 3 | 2,832 (2,684–3,138) | 7,634 (7,259–8,115) | 1,442 (885–2,087) | 7,634 (7,259–8,116) | 532 (396–791) | 333/0 |
| goplsd-5-identical | 3 | 737 (622–747) | 1,478 (1,438–1,521) | 1,360 (1,316–1,373) | 1,309 (1,170–1,478) | – | 333/0 |
| stock-3-diverged | 3 | 1,828 (1,701–1,955) | 5,440 (5,240–5,538) | 1,749 (1,359–2,296) | 5,275 (5,240–5,628) | 620 (526–791) | 201/0 |
| goplsd-3-diverged | 3 | 876 (871–882) | 1,479 (1,361–1,560) | 1,433 (1,316–1,514) | 1,479 (1,361–1,560) | – | 201/0 |
| stock-5-diverged | 3 | 2,769 (2,623–2,968) | 7,930 (7,637–7,974) | 1,539 (1,114–2,067) | 7,940 (7,544–7,974) | 584 (416–790) | 333/0 |
| goplsd-5-diverged | 3 | 900 (898–941) | 1,852 (1,778–1,896) | 1,788 (1,712–1,827) | 1,852 (1,778–1,896) | – | 333/0 |
| stock-1-bigcache | 2 | 1,013 (989–1,036) | 2,158 (2,033–2,282) | 2,139 (2,014–2,264) | 2,158 (2,033–2,282) | 762 | 46/0 |
| goplsd-1-bigcache | 2 | 528 (510–547) | 1,031 (1,028–1,033) | 1,010 (1,007–1,012) | 1,032 (1,030–1,034) | – | 46/0 |
| stock-3-bigcache | 2 | 2,248 (2,201–2,294) | 5,765 (5,502–6,028) | 1,948 (1,278–2,267) | 5,765 (5,503–6,028) | 734 (649–761) | 134/0 |
| goplsd-3-bigcache | 2 | 598 (595–601) | 1,197 (1,142–1,252) | 1,152 (1,098–1,206) | 1,197 (1,143–1,252) | – | 134/0 |
| stock-1-bigcache-warm | 2 | 390 (344–437) | 1,996 (1,977–2,015) | 1,977 (1,958–1,996) | 1,996 (1,978–2,015) | 751 (744–758) | 46/0 |
| goplsd-1-bigcache-warm | 2 | 206 (204–208) | 678 (648–707) | 656 (627–686) | 678 (648–707) | – | 46/0 |
| stock-1-cgo | 2 | 1,216 (1,200–1,232) | 2,037 (2,005–2,070) | 2,018 (1,986–2,051) | 2,039 (2,007–2,070) | 793 | 46/0 |
| stock-1-noanalyzers | 2 | 1,023 (857–1,189) | 1,844 (1,769–1,918) | 1,778 (1,750–1,805) | 1,900 (1,769–2,031) | 782 (775–788) | 46/0 |
| stock-1-nodemodules | 2 | 778 (766–790) | 2,018 (1,990–2,046) | 1,999 (1,971–2,027) | 2,157 (2,156–2,158) | 792 | 46/0 |
| stock-3-nodemodules | 2 | 1,876 (1,756–1,996) | 5,337 (5,165–5,509) | 1,800 (1,491–2,019) | 5,333 (5,239–5,426) | 638 (545–781) | 134/0 |
| goplsd-1-nodemodules-filtered | 2 | 558 (530–587) | 1,047 (1,037–1,056) | 1,025 (1,015–1,035) | 922 (787–1,057) | – | 46/0 |
| goplsd-3-nodemodules-filtered | 2 | 590 (588–591) | 1,189 (1,061–1,316) | 1,143 (1,016–1,270) | 1,068 (1,061–1,074) | – | 134/0 |
| stock-1-notests | 2 | 684 (653–715) | 1,868 (1,781–1,955) | 1,848 (1,762–1,935) | 1,898 (1,789–2,008) | 732 (730–734) | 0/0 (44 unchecked) |
| goplsd-1-notests | 2 | 472 (430–513) | 914 (908–920) | 892 (886–899) | 914 (908–921) | – | 0/0 (44 unchecked) |
| stock-1-openall | 2 | 833 (807–859) | 2,102 (1,997–2,207) | 2,084 (1,978–2,189) | 2,096 (1,940–2,252) | 915 | 46/0 |
| goplsd-1-openall | 2 | 588 (540–636) | 1,078 (1,035–1,122) | 1,010 (1,006–1,014) | 1,079 (1,035–1,123) | – | 46/0 |
| stock-1-warm | 2 | 199 (198–200) | 1,628 (1,485–1,770) | 1,609 (1,467–1,751) | 1,628 (1,485–1,770) | 618 | 46/0 |
| goplsd-1-warm | 2 | 205 (204–205) | 628 (623–634) | 607 (601–613) | 628 (623–634) | – | 46/0 |

| Cell | CPU s per admission (1st, 2nd, …) | First correct answer ms (1st, 2nd, …) | Warm pair p50 ms | Warm pair p95 ms | Integration profile: CPU s, PSS delta MiB |
| --- | --- | --- | ---: | ---: | --- |
| stock-1-identical | 17.8 (17.0–20.5) | 4,612 (4,398–6,809) | 3.0 (2.9–8.6) | 81.4 (59.6–89.6) | 2.6 (2.4–2.7), 306 (285–400) |
| goplsd-1-identical | 11.4 (10.6–12.1) | 3,664 (3,287–3,744) | 2.1 (1.8–2.9) | 59.5 (57.9–60.4) | 3.0 (2.7–3.2), -209 (-231–-171) |
| stock-3-identical | 16.9 (16.4–17.9), 3.3 (3.2–3.3), 3.2 (3.1–3.5) | 4,128 (4,093–4,293), 1,104 (1,099–1,122), 1,110 (1,071–1,198) | 71.6 (55.9–84.2) | 514.1 (415.9–530.6) | 2.5 (2.4–3.2), 306 (301–307) |
| goplsd-3-identical | 11.5 (11.3–13.2), 1.3 (1.2–1.5), 1.5 (1.4–1.6) | 3,580 (3,482–5,346), 585 (523–718), 564 (561–727) | 9.4 (5.3–20.3) | 142.4 (118.7–239.2) | 2.1 (1.9–2.1), -175 (-218–-14) |
| stock-5-identical | 17.7 (16.4–18.0), 3.2 (3.2–3.4), 3.2 (3.1–3.2), 3.2 (3.2–3.3), 3.1 (3.1–4.3) | 4,858 (4,231–4,914), 1,094 (1,077–1,164), 1,101 (1,039–1,149), 1,097 (1,088–1,135), 1,077 (1,051–1,293) | 25.8 (23.2–36.1) | 276.2 (206.9–373.5) | 3.1 (2.7–3.6), 395 (285–396) |
| goplsd-5-identical | 11.2 (11.1–13.4), 1.2 (1.2–1.4), 1.4 (1.1–1.5), 1.4 (1.2–1.6), 1.4 (1.1–1.6) | 4,376 (3,354–4,414), 542 (525–677), 561 (559–626), 640 (530–651), 566 (537–646) | 9.0 (7.6–9.5) | 202.5 (133.5–242.2) | 2.2 (2.0–2.9), -95 (-157–-88) |
| stock-3-diverged | 17.2 (16.4–19.3), 3.8 (3.1–3.9), 3.2 (3.2–3.3) | 4,402 (4,083–5,895), 1,244 (1,075–1,728), 1,098 (1,080–1,350) | 80.6 (53.1–83.7) | 681.6 (527.6–1,061.2) | 2.5 (2.5–3.4), 303 (286–400) |
| goplsd-3-diverged | 11.4 (10.9–11.8), 2.8 (2.6–2.9), 2.6 (2.5–3.2) | 3,587 (3,397–4,628), 968 (951–1,188), 1,129 (880–1,155) | 10.1 (7.2–10.6) | 152.5 (141.6–203.6) | 2.5 (1.7–2.5), -115 (-140–9) |
| stock-5-diverged | 17.4 (16.9–18.3), 3.6 (3.1–3.8), 3.2 (3.1–3.3), 3.3 (3.1–3.8), 3.5 (3.1–4.4) | 4,508 (4,312–4,639), 1,264 (1,098–1,610), 1,126 (1,042–1,145), 1,106 (1,036–1,360), 1,458 (1,027–1,528) | 12.3 (10.2–41.8) | 472.7 (377.5–541.2) | 2.8 (2.4–3.2), 286 (285–307) |
| goplsd-5-diverged | 12.6 (11.2–13.0), 2.8 (2.7–2.8), 2.5 (2.4–2.5), 2.7 (2.7–2.8), 2.9 (2.8–2.9) | 4,225 (3,457–4,313), 968 (909–1,032), 907 (849–1,027), 965 (917–982), 956 (952–987) | 12.1 (10.2–13.9) | 188.4 (182.8–264.9) | 1.6 (1.6–2.7), 9 (-156–9) |
| stock-1-bigcache | 114.4 (110.8–118.0) | 4,438 (3,947–4,929) | 3.8 (3.6–4.0) | 67.7 (58.3–77.1) | 2.9 (2.9–3.0), 521 (477–565) |
| goplsd-1-bigcache | 11.8 (11.1–12.5) | 3,640 (3,502–3,777) | 3.0 (2.2–3.8) | 57.0 (50.9–63.1) | 5.6 (5.6–5.7), -205 (-215–-196) |
| stock-3-bigcache | 93.0 (90.9–95.1), 3.6 (3.5–3.7), 3.5 | 4,216 (3,830–4,601), 1,158 (1,126–1,191), 1,127 (1,112–1,142) | 95.5 (86.0–104.9) | 816.0 (778.4–853.5) | 3.0 (2.8–3.2), 513 (454–571) |
| goplsd-3-bigcache | 11.5 (11.4–11.6), 1.2 (1.1–1.3), 1.4 (1.4–1.5) | 3,538 (3,497–3,578), 528 (496–560), 555 (537–573) | 6.5 (6.3–6.7) | 153.8 (144.6–163.0) | 2.7, -198 (-255–-141) |
| stock-1-bigcache-warm | 2.4 | 814 (799–829) | 2.8 (2.8–2.9) | 61.0 (49.1–72.9) | 6.1 (5.9–6.4), 598 (530–667) |
| goplsd-1-bigcache-warm | 3.3 | 1,160 (1,156–1,163) | 3.2 (2.4–4.0) | 71.2 (62.1–80.3) | 5.9 (5.5–6.4), -101 (-151–-51) |
| stock-1-cgo | 54.7 (54.4–55.0) | 18,602 (18,546–18,658) | 4.2 (2.7–5.6) | 53.1 (48.0–58.2) | 2.5 (2.4–2.5), 295 (288–302) |
| stock-1-noanalyzers | 18.4 (16.4–20.3) | 5,116 (4,288–5,943) | 6.8 (2.7–11.0) | 63.7 (58.3–69.1) | 2.7 (2.5–2.9), 366 (304–429) |
| stock-1-nodemodules | 18.9 (18.3–19.6) | 4,332 (4,195–4,469) | 3.7 (3.6–3.8) | 68.7 (61.5–75.9) | 2.8 (2.6–2.9), 304 (302–306) |
| stock-3-nodemodules | 20.0 (19.3–20.7), 3.2, 3.6 (3.3–3.9) | 5,378 (4,997–5,758), 1,102 (1,092–1,112), 1,218 (1,095–1,340) | 72.5 (57.2–87.8) | 582.1 (541.0–623.3) | 2.7 (2.6–2.9), 350 (301–399) |
| goplsd-1-nodemodules-filtered | 12.4 (11.7–13.2) | 3,869 (3,587–4,151) | 3.3 (1.9–4.7) | 62.7 (60.0–65.4) | 2.7 (2.2–3.2), -101 (-212–11) |
| goplsd-3-nodemodules-filtered | 11.8 (11.3–12.3), 1.3 (1.2–1.4), 1.3 (1.2–1.4) | 3,653 (3,503–3,803), 540 (527–552), 528 (494–562) | 7.9 (6.7–9.2) | 168.8 (162.9–174.6) | 2.1 (2.0–2.2), -85 (-102–-69) |
| stock-1-notests | 16.3 (16.2–16.3) | 3,870 (3,809–3,932) | 2.5 (2.4–2.5) | 64.8 (55.9–73.6) | –, – |
| goplsd-1-notests | 10.2 (10.1–10.3) | 3,201 (3,181–3,221) | 1.6 (1.2–2.1) | 84.8 (69.1–100.4) | –, – |
| stock-1-openall | 16.7 (16.6–16.8) | 4,200 (4,130–4,269) | 4.0 (4.0–4.1) | 54.0 (51.7–56.3) | 2.5 (2.5–2.6), 295 (287–304) |
| goplsd-1-openall | 11.2 (11.1–11.2) | 3,415 (3,378–3,452) | 3.6 (3.4–3.9) | 64.8 (61.5–68.2) | 3.1 (3.1–3.2), -106 (-150–-62) |
| stock-1-warm | 2.0 (2.0–2.1) | 731 (729–733) | 3.2 (2.1–4.4) | 61.3 (58.8–63.8) | 3.4 (3.3–3.6), 488 (483–493) |
| goplsd-1-warm | 3.4 (3.4–3.5) | 1,251 (1,210–1,292) | 3.1 (2.9–3.4) | 79.3 (75.0–83.7) | 2.9, -2 (-19–14) |

| Cell | Files opened | PSS before MiB | PSS with all files open MiB | Quiet after s | CPU s | Live heap per gopls MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| stock-1-openall | 330 | 2,391 (2,243–2,540) | 2,735 (2,587–2,883) | 6.8 (6.5–7.0) | 13.7 (13.5–14.0) | 915 |
| goplsd-1-openall | 330 | 973 (973–973) | 1,109 (1,074–1,145) | 6.5 | 13.7 (13.6–13.8) | – |

All 3,362 answers compared with the oracle matched it, including the
`integration` probe in every cell that ran it. The 88 answers of the
`notests` cells were not compared. No cell reported an error. When a
file's first diagnostics publication arrived, the latest publication had no
items, except in worktree 5 of the stock diverged cells. There a later
publication with analysis results had already arrived, with one hint: the
constant the divergence appends is unused. `gopls check` reports that hint
for every diverged worktree.

With one worktree there is nothing to share, so the gap there, 1.0 GiB
for goplsd against 2.0 GiB for stock gopls, comes from the engine and the
service themselves. Among other things the service drops gopls's heap
ballast (#432) and returns memory when idle (#427). Sharing shows from the
second worktree on: goplsd grew by 80–130 MiB per identical worktree and by
about 200 MiB per diverged one, while every stock worktree added a process.
Those processes ranged from 0.9 to 2.2 GiB. The later ones load from the
file cache that the first one filled; a single gopls with a warm file cache
used 1.6 GiB.

The `integration` profile starts a second stock gopls, for 2.5–3.1 CPU
seconds. Across that admission the PSS of the stock process trees rose by a
net 290–400 MiB. goplsd builds the profile inside the same service for
1.6–3.0 CPU seconds, and its net PSS changed by −230 to +10 MiB. These are
net changes of the whole tree between two checkpoints. They include memory
that the processes already running gained or returned in the meantime, so a
fall does not mean that the profile used no memory.

Latency under the sequence includes contention: all servers analyze their
newly opened files while the queries run, on five CPUs. With 3 or 5
worktrees, stock gopls's median warm pair was 12–81 ms and its 95th
percentile 276–682 ms; goplsd's were 9–12 ms and 142–203 ms. With one
worktree both medians were 2–3 ms.

goplsd is slower in one case. With a warm gopls file cache and one worktree,
stock gopls answered first in 0.73 s for 2.0 CPU seconds, goplsd in 1.25 s
for 3.4. The cells with the large module cache show the same order.

A large module cache costs stock gopls CPU, not memory. With an 11 GB cache
of 1,912 module versions (WaveHouse's modules plus Kubernetes, Grafana and
Vault), the first stock admission took 91–118 CPU seconds instead of 16–21,
and the process allocated 35 GiB in total instead of 9 GiB. gopls v0.25.0
indexes the whole module cache for unimported completions when a view
starts. goplsd's fork builds that index on first use (#435) and stayed at
11–13 seconds.

cgo raises the stock cost too. `CGO_ENABLED=1`, the default wherever a C
compiler is installed, as on most macOS development machines, took 54–55
CPU seconds and 18.6 s to the first answer, for the same memory.

Installed `node_modules` from `pnpm install` (31,232 files, 750 MB) did not
change stock gopls, which skips the directory by default. goplsd refused
the checkout with its default limits in all four cells (#442); the filtered
cells in the tables use the project filter.

The `notests` cells delete every `_test.go` file, which changes the
reference sets, so none of their answers were compared, and their
first-answer times are for an unchecked answer. The `openall` cells finally
open the 330 Go files without a build constraint in the first worktree, in
batches of 32 with a `documentSymbol` request after each batch. Without that
pacing goplsd disconnected the editor (#443).

## What makes a stock gopls large

The memory is Go heap. For the one-worktree stock cells, the main gopls
process at the end of the cell, before the forced collection, compared with
the live heap that `gopls.mem_stats` reported after it:

| Variant | PSS MiB | Live heap MiB | Heap in use MiB | Allocated in total GiB |
| --- | ---: | ---: | ---: | ---: |
| Default | 1,979–2,143 | 792 | 1,022–1,029 | 8.9 |
| 330 files open | 2,274–2,552 | 915 | 1,140–1,160 | 11.9 |
| Analyzers off (all 248 in `gopls api-json`) | 1,865–1,910 | 775–788 | 982–1,001 | 7.8 |
| Test files deleted | 1,770–1,988 | 730–734 | 931–951 | 8.4–8.5 |
| `CGO_ENABLED=1` | 1,981–2,044 | 793 | 1,014–1,017 | 8.9 |
| Warm file cache | 1,640–1,839 | 618 | 795–812 | 4.1 |
| 11 GB module cache | 2,006–2,256 | 762 | 1,005–1,127 | 35.1 |

The study took no heap profiles, so the content of the live heap is not
broken down. It follows the package graph more than the open files. PSS
is about 2.6 times the live heap. Go's collector lets the heap grow to twice
the live heap before it collects (`GOGC=100`), and freed pages go back to
the system slowly, so a busy gopls keeps close to its peak. In these cells PSS stayed
within 2% of the process's peak resident size.

Opening 330 files instead of seven added about 340 MiB of PSS and
120 MiB of live heap. Edits were not measured. Each edit makes a new
snapshot, and a long agent session can keep more of the graph live.
Possible differences from the 3.5 GB report are such sessions, the macOS
memory metric, and the reporter's gopls and Go versions, which are not
known. With several worktrees, the total grows with the number of gopls
processes.

## Configuration effects

The `tool` block and the `go 1.26.12` line do not change what gopls loads.
`gopls stats -anon` reported the same 958 packages, 138 modules and 66
workspace packages for the pinned checkout, with all nine tools dropped
(`go mod edit -droptool`), with the tools dropped and `go mod tidy` run, and
with the `go` line raised to 1.27.5. `go list -deps -test ./...` gave the
same package and version list before and after the tidy. `-tags=integration`
adds 4 packages, 3 of them workspace packages, and 40 compiled files.

The tool block does change the module graph and the module cache. Dropping
it and running `go mod tidy` removed 65 of the 211 requirements in `go.mod`.
`go mod download` filled 1.2 GB and 194 module directories; the tidied module
alone needed 579 MB and 149. Stock gopls v0.25.0 indexes the whole module
cache for unimported completions when it starts, so the larger cache costs
allocation even though no tool package is loaded: `gopls stats` allocated
5.24 GB in total with the full cache and 3.25 GB with the tidied one, for
about the same live heap afterwards, 366 MB and 360 MB. goplsd's fork builds that index on
first use (#435).

Preparation needs Go 1.26.12 or later. With an older Go and the default
`GOTOOLCHAIN=auto`, the go command downloads go1.26.12 first; with
`GOTOOLCHAIN=local` it refuses. The only other step is `go mod download`.
Nothing in the Go analysis needs the pnpm frontend.

## Fixture recommendation

Do not add WaveHouse to the #239 acceptance matrix. Its Go side is small,
36 packages and a 958-package graph, and existing corpora cover that size
and larger ones.
Everything it exercises beyond them is covered better by targeted tests:

- the `node_modules` refusal (#442), with a fixture that has installed
  JavaScript dependencies and links between them;
- the notification burst (#443), with an editor test that sends more
  `didOpen` notifications than the queue holds.

After those fixes, rerun `goplsd-1-nodemodules` without the filter and
`goplsd-1-openall` with `--open-batch 0`, which sends all files at once. The driver and the manifest stay in
`research/wavehouse-study` for that.

## Limits

Not reaching 3.5 GB here does not mean the report is wrong. The study did
not cover:

- macOS. Everything ran on Linux and measured PSS. The reporter most likely
  reads Activity Monitor's Memory column, which shows macOS physical
  footprint; that was not measured.
- Long editing sessions. Each cell ran about a minute of navigation and
  diagnostics with seven open files per worktree and no edits. Edits create
  new snapshots, and a long agent session can hold more of the package
  graph.
- cgo. The main matrix used `CGO_ENABLED=0`. macOS defaults to 1 when a C
  compiler is installed. One Linux variant with `CGO_ENABLED=1` showed the
  same memory and three times the CPU.
- The reporter's configuration. Their gopls version, gopls settings and
  module cache size are unknown.

Two more limits apply to the measurements themselves:

- One shared host with background load from other users.
- The client is a test harness, not Claude Code. It sends `initialize` with
  `verboseWorkDoneProgress` and no other settings, opens files and asks
  definition and references.

## Reproduce

The commands below use a Docker context with an ext4 volume. Run the driver
inside the container with `umask 077`.

```sh
# Network container: checkout, module cache, gopls v0.25.0 and goplsd.
git init -q /lab/src/wavehouse
git -C /lab/src/wavehouse fetch -q --depth=1 https://github.com/Wave-RF/WaveHouse a0d2383c0a52a41592b79bbb926be00420e8c336
git -C /lab/src/wavehouse checkout -q --detach FETCH_HEAD
(cd /lab/src/wavehouse && GOMODCACHE=/lab/prep/modcache go mod download)
GOBIN=/lab/bin go install golang.org/x/tools/gopls@v0.25.0
git clone -q https://github.com/go-extras/goplsd /lab/src/goplsd
git -C /lab/src/goplsd checkout -q --detach 93e1cce993384f4d5d6b65fe674480ad98fa4e8f
(cd /lab/src/goplsd && go build -trimpath -o /lab/bin/goplsd ./cmd/goplsd)
# The measured revision has no study driver; take it from a later checkout.
git clone -q https://github.com/go-extras/goplsd /lab/src/study

# Offline container: oracle, one cell, tables.
cd /lab/src/study
common=(--source /lab/src/wavehouse --modcache /lab/prep/modcache
        --go /usr/local/go/bin/go --gopls /lab/bin/gopls --goplsd /lab/bin/goplsd)
python3 research/wavehouse-study/run.py oracle "${common[@]}" --work /lab/w/oracle --output oracle.json
mkdir -p cells
python3 research/wavehouse-study/run.py cell "${common[@]}" --oracle oracle.json \
  --arm goplsd --count 5 --state diverged --work /lab/w/cell --output cells/goplsd-5-diverged-r1.json
python3 research/wavehouse-study/reduce.py cells summary.json
```

`research/wavehouse-study/matrix.sh` runs every cell in the tables in the
order used here; its header lists the container layout it expects. Variants
add `--warm`, `--strip-tests`, `--env CGO_ENABLED=1`,
`--settings` with every analyzer from `gopls api-json` set to `false`,
another `--modcache`, `--overlay` with an installed `node_modules` tree,
`--directory-filters`, or `--open-all`.

The data is in [research/wavehouse-study/results](../research/wavehouse-study/results/):
`cells` holds the cells in the tables, `summary.json` their reduction, and
`oracle.json` the expected answers. `contended` holds the six cells run
again under the load gate. `nodemodules` holds the refused goplsd cells and
the attempts with raised limits, `open-burst` the cells that opened all
files without pacing, and `ballast.json` the idle relay samples for #440.
Every file holds aggregate numbers and paths inside the container only.
