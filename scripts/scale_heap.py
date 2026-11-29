#!/usr/bin/env python3
"""Measure live shared-gopls heap and navigation-first diagnostics on pinned Ptah."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import socket
import tempfile
import time
from urllib.request import ProxyHandler, build_opener

import scale
import scale_startup
import scale_worktrees


def debug_address():
    with socket.socket() as reserved:
        reserved.bind(("127.0.0.1", 0))
        return f"127.0.0.1:{reserved.getsockname()[1]}"


def profile_heap(args, backend, address, runtime, env):
    opener = build_opener(ProxyHandler({}))
    with opener.open(f"http://{address}/debug/pprof/heap?gc=1", timeout=30) as response:
        body = response.read((16 << 20) + 1)
    if len(body) > (16 << 20):
        raise ValueError("heap profile exceeds the capture budget")
    path = runtime / "live-heap.pb.gz"
    path.write_bytes(body)
    post_gc_pss, _ = scale_worktrees.pss()
    text = scale.run(args.go, "tool", "pprof", "-top", "-nodecount=16", "-unit=bytes",
                     "-sample_index=inuse_space", backend, path, env=env)
    # Preserve numeric heap and public function symbols only. Pprof headers
    # and the raw protobuf may include machine-local paths or times.
    lines = text.splitlines()
    start = next((i for i, line in enumerate(lines) if line.startswith("Showing nodes")), None)
    if start is None:
        raise ValueError("live heap summary missing")
    return {"postGCPSSBytes": post_gc_pss, "top": lines[start:]}


def verified_definition(client):
    _, peer, root, _ = client
    started = time.monotonic_ns()
    try:
        result = scale_startup.definition(peer, root)
        return {"ms": scale_worktrees.ms(started), "digest": scale.semantic_digest(result)}
    except scale.MEASUREMENT_ERRORS as exc:
        return {"ms": scale_worktrees.ms(started), **scale_worktrees.failure(exc)}


def cell(args, profile, requested, runtime):
    home = runtime / "home"
    cache = scale.cache_home(home)
    cache.mkdir(parents=True)
    env = scale.environment(args.prepared, args.go, offline=True)
    env.update(HOME=str(home), GOPLSCACHE=str(cache),
               GOPLSD_EXPERIMENT_ONDEMAND_DIAGNOSTICS="1" if profile == "on-demand" else "0")
    env.pop("XDG_CACHE_HOME", None)
    address = debug_address()
    oom = scale_worktrees.counters("memory.events")["oom_kill"]
    guard = int((scale_worktrees.CGROUP / "memory.max").read_text()) * 85 // 100
    row = {"profile": profile, "requested": requested, "readiness": [], "definitions": [], "pssSamples": []}
    cmd = [args.backend, "serve", f"-listen=unix;{runtime / 'stock.sock'}", f"-debug={address}"]
    try:
        with scale.process(cmd, env, runtime, "backend", None) as proc, scale_worktrees.Footprint() as memory:
            scale.wait_for_socket(runtime / "stock.sock", proc, args.timeout)
            started = time.monotonic_ns()
            cpu_started = scale_worktrees.counters("cpu.stat")["usage_usec"]
            clients = []
            with ThreadPoolExecutor(max_workers=args.jobs) as executor:
                try:
                    jobs = [executor.submit(scale_worktrees.owned_peer, args, env, runtime, "shared",
                                            args.worktrees / f"w{n:03}", n, guard, oom)
                            for n in range(1, requested + 1)]
                    for job in jobs:
                        client, observation = job.result()
                        row["readiness"].append(observation)
                        if client is not None:
                            clients.append(client)
                    row["ready"] = len(clients)
                    row["readyWallMs"] = scale_worktrees.ms(started)
                    row["readyCPUSeconds"] = (scale_worktrees.counters("cpu.stat")["usage_usec"] - cpu_started) / 1e6
                    row["definitions"] = list(executor.map(verified_definition, clients))
                    row["verified"] = sum("digest" in observation for observation in row["definitions"])
                    for _ in range(3):
                        row["pssSamples"].append(scale_worktrees.pss()[0])
                        time.sleep(.5)
                    if clients and proc.poll() is None:
                        try:
                            row["heap"] = profile_heap(args, args.backend, address, runtime, env)
                        except scale.MEASUREMENT_ERRORS as exc:
                            row["heapFailure"] = type(exc).__name__
                    row["peakPSSBytes"] = memory.peak
                finally:
                    row["cleanupFailures"] = sum(not closed for closed in executor.map(scale_worktrees.close_client, clients))
    except scale.MEASUREMENT_ERRORS as exc:
        row.update(scale_worktrees.failure(exc))
    row["oomKills"] = scale_worktrees.counters("memory.events")["oom_kill"] - oom
    row["complete"] = (row.get("ready") == requested and row.get("verified") == requested
                       and not row["oomKills"] and "failure" not in row)
    return row


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--worktrees", type=Path, required=True)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--go", type=scale.absolute_program, default=scale.absolute_program("go"))
    parser.add_argument("--jobs", type=int, default=6)
    parser.add_argument("--timeout", type=int, default=90)
    parser.add_argument("--profiles", nargs="+", choices=("workspace", "on-demand"), required=True)
    parser.add_argument("--counts", nargs="+", choices=scale_worktrees.COUNTS, type=int, required=True)
    args = parser.parse_args()
    if args.output.exists() or not 1 <= args.jobs <= 12:
        parser.error("select a new report and bounded concurrent initialization")
    args.go = scale.resolve_go(args.go)
    args.worktrees = args.worktrees.resolve()
    args.prepared = args.prepared.resolve()
    for number in range(1, max(args.counts) + 1):
        scale_worktrees.verify_worktree(args.worktrees / f"w{number:03}")
    report = {"format": 1, "revision": scale_worktrees.REVISION, "backendSHA256": scale.digest(args.backend),
              "go": scale.run(args.go, "version"), "observations": []}
    for count in args.counts:
        for profile in args.profiles:
            print(f"start heap {profile} {count}", flush=True)
            with tempfile.TemporaryDirectory(prefix="gdheap-", ignore_cleanup_errors=True) as directory:
                row = cell(args, profile, count, Path(directory))
                report["observations"].append(row)
                scale.dump(args.output, report)
            print(f"done heap {profile} {count} {row.get('verified', 0)} verified", flush=True)


if __name__ == "__main__":
    main()
