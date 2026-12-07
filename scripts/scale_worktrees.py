#!/usr/bin/env python3
"""Measure simultaneous live Ptah worktrees in three gopls architectures on Linux."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
import json
import os
from pathlib import Path
import random
import re
import shutil
import tempfile
import threading
import time

import scale

MODES = ("independent", "shared", "broker")
COUNTS = (1, 5, 10, 25, 50, 100)
CGROUP = Path("/sys/fs/cgroup")
QUERY = "ParseAtlasHCLWithOptions"
DEFINITION = "atlascompat/atlascompat.go"
REVISION = "e4bfb85d0da1aa1ca4ab3090301e0517c48b6980"


def counters(name):
    return {key: int(value) for key, value in
            (line.split() for line in (CGROUP / name).read_text().splitlines())}


def pss():
    # This tool runs in a disposable PID namespace. Exclude the harness and
    # container's idle PID 1. Include the broker, clients, and Go descendants.
    harness = os.getpid()
    total = 0
    count = 0
    for proc in Path("/proc").iterdir():
        if not proc.name.isdecimal() or int(proc.name) in (1, harness):
            continue
        try:
            if (proc / "comm").read_text().strip() not in {"gopls", "goplsd", "go", "compile", "cgo", "asm", "link", "gcc", "clang"}:
                continue
            for line in (proc / "smaps_rollup").read_text().splitlines():
                if line.startswith("Pss:"):
                    total += int(line.split()[1]) * 1024
                    count += 1
                    break
        except OSError:
            continue
    return total, count


class Footprint:
    def __init__(self):
        self.peak = 0
        self.stop = threading.Event()
        self.thread = threading.Thread(target=self.measure)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.stop.set()
        self.thread.join()

    def measure(self):
        while not self.stop.is_set():
            size, _ = pss()
            self.peak = max(self.peak, size)
            self.stop.wait(.5)


def prepare(args):
    repo = args.repository
    if scale.git(repo, "rev-parse", "HEAD", env=None) != REVISION:
        raise ValueError("the checkout does not match the pinned Ptah revision")
    args.worktrees.mkdir(exist_ok=True)
    for number in range(1, args.maximum + 1):
        root = args.worktrees / f"w{number:03}"
        if not root.exists():
            scale.git(repo, "worktree", "add", "--detach", "--quiet", str(root), REVISION, env=None)
        verify_worktree(root)


def verify_worktree(root):
    if scale.git(root, "rev-parse", "HEAD", env=None) != REVISION or scale.git(
        root, "status", "--porcelain", "--untracked-files=all", "--ignored=matching", env=None
    ):
        raise ValueError(f"worktree {root.name} differs from the pinned test fixture")


@contextmanager
def server(args, env, runtime, mode, roots):
    with ExitStack() as stack:
        if mode == "shared":
            command = [args.backend, "serve", f"-listen=unix;{runtime / 'stock.sock'}", "-listen.timeout=10m"]
            proc = stack.enter_context(scale.process(command, env, runtime, "backend", None))
            scale.wait_for_socket(runtime / "stock.sock", proc, args.timeout)
        elif mode == "broker":
            command = [args.broker, "serve", "--runtime-dir", runtime, "--config-dir", runtime / "config",
                       "--backend", args.backend, "--backend-manifest", args.manifest, "--go", args.go,
                       "--max-contexts", str(len(roots)), "--max-initializing", str(min(len(roots), args.jobs)),
                       "--max-backends", "1", "--request-timeout", f"{args.timeout}s",
                       "--poll-interval", args.broker_poll_interval]
            stderr = runtime / "broker-stderr.log" if args.trace_broker else None
            proc = stack.enter_context(scale.process(command, env, runtime, "manager", None, stderr_path=stderr))
            scale.wait_for_socket(runtime / "broker.sock", proc, args.timeout)
            for root in roots:
                scale.register(args, env, runtime, root)
        yield


def ms(start):
    return (time.monotonic_ns() - start) / 1e6


def owned_peer(args, env, runtime, mode, root, number, guard, previous_oom, admission_origin=None):
    if admission_origin is not None:
        scheduled = admission_origin + (number - 1) * args.admission_spacing * 1e9
        time.sleep(max(0, (scheduled - time.monotonic_ns()) / 1e9))
    started = time.monotonic_ns()
    observation = {"worktree": number}
    if admission_origin is not None:
        observation["startOffsetMs"] = (started - admission_origin) / 1e6
    if counters("memory.events")["oom_kill"] > previous_oom or counters("memory.stat")["anon"] >= guard:
        return None, dict(observation, failure="memory admission guard")
    stack = ExitStack()
    try:
        peer = stack.enter_context(scale.lsp(args, env, root, "transient" if mode == "shared" else mode, runtime, None))
        handshake, loaded = peer.initialize(root, scale.profile(root) if mode != "broker" else None)
        observation.update(initializeMs=handshake, workspaceLoadedMs=loaded)
        definitions = scale.search(peer, root, QUERY)
        scale.prove(definitions, [QUERY, DEFINITION])
        marker = f"PtahBenchmarkAnchor{number:03}"
        file = root / "cmd/ptah/main.go"
        body = file.read_text() + f"\nfunc {marker}() {{}}\n"
        peer.send(method="textDocument/didOpen", params={"textDocument": {
            "uri": file.as_uri(), "languageId": "go", "version": 1, "text": body}})
        query_marker(peer, root, marker)
        return (stack, peer, root, marker), dict(observation, readyMs=ms(started),
                                                  digest=scale.semantic_digest(definitions))
    except scale.MEASUREMENT_ERRORS as exc:
        try:
            stack.close()
        except scale.MEASUREMENT_ERRORS:
            pass
        return None, dict(observation, **failure(exc), elapsedMs=ms(started))


def query_marker(peer, root, marker):
    symbols = scale.search(peer, root, "PtahBenchmarkAnchor")
    scale.prove(symbols, [marker, "cmd/ptah/main.go"])
    if any(symbol[0].startswith("PtahBenchmarkAnchor") and symbol[0] != marker for symbol in symbols):
        raise ValueError("another worktree's unsaved marker leaked into this result")


def query_burst(client, rounds, origin=None):
    _, peer, root, marker = client
    rows = []
    for _ in range(rounds):
        observation = {"startOffsetMs": (time.time_ns() - origin) / 1e6} if origin is not None else {}
        started = time.monotonic_ns()
        try:
            query_marker(peer, root, marker)
            rows.append(dict(observation, ms=ms(started)))
        except scale.MEASUREMENT_ERRORS as exc:
            rows.append(dict(observation, ms=ms(started), **failure(exc)))
    return rows


def close_client(client):
    try:
        client[0].close()
    except scale.MEASUREMENT_ERRORS:
        # Peer cleanup follows the last published observation. The contained
        # process is still reaped by the session context manager.
        return False
    return True


def failure(exc):
    if isinstance(exc, scale.RPCError) and type(exc.code) is int:
        return {"failure": "RPCError", "rpcCode": exc.code}
    if isinstance(exc, TimeoutError):
        reason = "deadline"
    else:
        # Keep path names and native log lines out of published observations.
        message = str(exc).partition("\n")[0]
        reason = message if re.fullmatch(r"[\w /:.']{1,120}", message) and "/" not in message else type(exc).__name__
    return {"failure": reason}


def cell(args, env, runtime, mode, count, repeat):
    roots = [args.worktrees / f"w{number:03}" for number in range(1, count + 1)]
    for root in roots:
        verify_worktree(root)
    home = runtime / "home"
    cache = scale.cache_home(home)
    cache.mkdir(parents=True)
    launch = dict(env, HOME=str(home), GOPLSCACHE=str(cache))
    launch.pop("XDG_CACHE_HOME", None)
    if args.trace_broker:
        launch["GOPLSD_EXPERIMENT_TRACE"] = "1"
    origin = time.time_ns() if args.trace_broker else None
    previous_oom = counters("memory.events")["oom_kill"]
    result = {"requested": count, "mode": mode, "repeat": repeat, "admissionJobs": args.jobs,
              "readiness": [], "queries": [], "steadySamples": []}
    memory = Footprint()
    try:
        with server(args, launch, runtime, mode, roots), memory:
            started = time.monotonic_ns()
            if origin is not None:
                result["admissionStartOffsetMs"] = (time.time_ns() - origin) / 1e6
            cpu = counters("cpu.stat")["usage_usec"]
            clients = []
            with ThreadPoolExecutor(max_workers=args.jobs) as admissions:
                guard = int((CGROUP / "memory.max").read_text()) * 85 // 100
                result["anonymousAdmissionLimitBytes"] = guard
                futures = [admissions.submit(owned_peer, args, launch, runtime, mode, root, number, guard,
                                             previous_oom, started)
                           for number, root in enumerate(roots, start=1)]
                for item in futures:
                    client, observation = item.result()
                    result["readiness"].append(observation)
                    if client is not None:
                        clients.append(client)
            result["readyWallMs"] = ms(started)
            result["readyCPUSeconds"] = (counters("cpu.stat")["usage_usec"] - cpu) / 1e6
            result["ready"] = len(clients)
            result["readyPeakPSSBytes"] = max(memory.peak, pss()[0])
            for _ in range(3):
                size, processes = pss()
                result["steadySamples"].append({"pssBytes": size, "processes": processes})
                time.sleep(.5)
            query_cpu = counters("cpu.stat")["usage_usec"]
            with ThreadPoolExecutor(max_workers=args.query_jobs) as executor:
                try:
                    result["worktreesWithAllQueries"] = 0
                    for rows in executor.map(lambda client: query_burst(client, args.rounds, origin), clients):
                        result["queries"].extend(rows)
                        result["worktreesWithAllQueries"] += all("failure" not in row for row in rows)
                finally:
                    result["queryCPUSeconds"] = (counters("cpu.stat")["usage_usec"] - query_cpu) / 1e6
                    result["cleanupFailures"] = sum(not closed for closed in executor.map(close_client, clients))
    except scale.MEASUREMENT_ERRORS as exc:
        result.update(failure(exc))
    result["peakPSSBytes"] = max(memory.peak, result.get("readyPeakPSSBytes", 0),
                                 *(sample["pssBytes"] for sample in result["steadySamples"]))
    if args.trace_broker:
        with (runtime / "broker-stderr.log").open(encoding="utf-8", errors="replace") as log:
            result["brokerTrace"] = list(scale.trace_records(log, origin))
        if not result["brokerTrace"]:
            result["failure"] = "instrumented broker emitted no spans"
    result["oomKills"] = counters("memory.events")["oom_kill"] - previous_oom
    digests = {entry["digest"] for entry in result["readiness"] if "digest" in entry}
    result["semanticDigests"] = sorted(digests)
    result["complete"] = (result.get("ready") == count and len(digests) == 1 and not result["oomKills"]
                          and len(result["queries"]) == count * args.rounds
                          and all("failure" not in row for row in result["queries"]) and "failure" not in result)
    return result


def measure(args):
    limit = (CGROUP / "memory.max").read_text().strip()
    quota, period = (CGROUP / "cpu.max").read_text().split()
    env = scale.environment(args.prepared, args.go, offline=True)
    env["GOPATH"] = str(args.prepared / "gopath")
    report = {"format": 1, "fixture": "Ptah", "revision": REVISION, "seed": args.seed,
              "go": scale.run(args.go, "version", env=env), "backendSHA256": scale.digest(args.backend),
              "brokerSHA256": scale.digest(args.broker), "platform": "Linux amd64",
              "goSDKExecutableSHA256": scale.digest(args.go), "manifestSHA256": scale.digest(args.manifest),
              "memoryLimitBytes": int(limit),
              "cpuQuota": int(quota) / int(period), "rounds": args.rounds,
              "timeoutSeconds": args.timeout, "admissionJobs": args.jobs, "queryJobs": args.query_jobs,
              "admissionSpacingSeconds": args.admission_spacing,
              "brokerTrace": args.trace_broker,
              "selection": {"counts": args.counts, "modes": args.modes, "trials": args.trials},
              "semanticProbe": QUERY, "observations": []}
    if args.broker_poll_interval != "1s":
        report["brokerPollInterval"] = args.broker_poll_interval
    if args.resume:
        prior = json.loads(args.output.read_text(encoding="utf-8"))
        if {key: value for key, value in prior.items() if key != "observations"} != {
            key: value for key, value in report.items() if key != "observations"
        }:
            raise ValueError("existing evidence uses different benchmark inputs")
        report["observations"] = prior["observations"]
    recorded = {(row["repeat"], row["requested"], row["mode"]) for row in report["observations"]}
    rng = random.Random(args.seed)
    for repeat in range(args.trials):
        for count in args.counts:
            modes = list(args.modes)
            rng.shuffle(modes)
            for mode in modes:
                if (repeat, count, mode) in recorded:
                    continue
                print(f"start {count} {mode} replicate {repeat}", flush=True)
                scratch = Path(tempfile.mkdtemp(prefix="gd-"))
                row = cell(args, env, scratch, mode, count, repeat)
                report["observations"].append(row)
                scale.dump(args.output, report)
                try:
                    shutil.rmtree(scratch)
                except OSError:
                    # A recently exiting backend can finish a cache write
                    # while its scratch directory is being removed. Persist
                    # the observation first and retry the owned directory.
                    time.sleep(.5)
                    try:
                        shutil.rmtree(scratch)
                    except OSError as exc:
                        row["scratchCleanupFailure"] = type(exc).__name__
                        scale.dump(args.output, report)
                print(f"done {count} {mode}: {row.get('ready', 0)} ready, complete={row['complete']}", flush=True)


def cli():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="action", required=True)
    prep = sub.add_parser("prepare")
    prep.add_argument("--repository", type=Path, required=True)
    prep.add_argument("--worktrees", type=Path, required=True)
    prep.add_argument("--maximum", type=int, choices=COUNTS, required=True)
    run = sub.add_parser("measure")
    run.add_argument("--worktrees", type=Path, required=True)
    run.add_argument("--prepared", type=Path, required=True)
    run.add_argument("--output", type=Path, required=True)
    run.add_argument("--resume", action="store_true")
    run.add_argument("--go", type=scale.absolute_program, default=scale.absolute_program("go"))
    run.add_argument("--backend", type=scale.absolute_program, required=True)
    run.add_argument("--broker", type=scale.absolute_program, required=True)
    run.add_argument("--manifest", type=Path, required=True)
    run.add_argument("--broker-poll-interval", choices=("1s", "1h"), default="1s")
    run.add_argument("--counts", nargs="+", type=int, choices=COUNTS, default=list(COUNTS[:5]))
    run.add_argument("--modes", nargs="+", choices=MODES, default=list(MODES))
    run.add_argument("--seed", type=int, default=8675309)
    run.add_argument("--jobs", type=int, default=6)
    run.add_argument("--query-jobs", type=int)
    run.add_argument("--admission-spacing", type=float, default=0, help="minimum seconds between indexed admissions")
    run.add_argument("--trace-broker", action="store_true", help="capture spans from an instrumented broker")
    run.add_argument("--rounds", type=int, default=5)
    run.add_argument("--trials", type=int, default=1)
    run.add_argument("--timeout", type=int, default=120)
    args = parser.parse_args()
    args.worktrees = args.worktrees.resolve()
    if args.action == "prepare":
        args.repository = args.repository.resolve()
        prepare(args)
    else:
        if args.query_jobs is None:
            args.query_jobs = args.jobs
        if (args.output.exists() != args.resume or not 1 <= args.jobs <= 12 or not 1 <= args.query_jobs <= 12
                or not 0 <= args.admission_spacing <= 30 or not 1 <= args.rounds <= 30 or not 1 <= args.trials <= 5):
            parser.error("select a new output file and keep the workload budgets bounded")
        if args.trace_broker and (args.modes != ["broker"] or args.counts != [1]):
            parser.error("broker tracing uses one isolated worktree")
        args.go = scale.resolve_go(args.go)
        args.manifest = args.manifest.absolute()
        args.prepared = args.prepared.resolve()
        measure(args)


if __name__ == "__main__":
    cli()
