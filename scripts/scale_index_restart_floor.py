#!/usr/bin/env python3
"""Measure the restart floor for a persistent semantic store.

Each round first runs the service once, unmeasured, so the Go build cache
holds what a previous daemon run would have left. It then starts a fresh
service with that cache and times the first indexed attach to one clean
worktree. In the same service it
then times an attach to a second clean worktree with the same content, which
reuses every artifact from memory. A store that restores artifacts from disk
after a restart cannot be cheaper than that second attach. See
docs/persistent-index-restart.md.
"""

import argparse
import json
import os
from pathlib import Path
import statistics
import shutil
import tempfile
import threading
import time

import scale
import scale_indexed_mcp as mcp
import scale_shared_index as shared
import scale_worktrees
import shared_index_oracle as oracle

FIRST, SIBLING = "w01", "w02"
METRICS = ("wallMs", "cpuSeconds")
COUNTERS = ("typeChecks", "artifactHits", "metadataJobs", "metadataReuses", "compilerExportLoads")
# Committed with docs/persistent-index-restart.md before any measurement.
# Changing it needs a new experiment.
MINIMUM_SAVING = 0.30


class CPUTree:
    """CPU time of the product process tree, reaped children included."""

    def __init__(self):
        self.inner = shared.ProductTree() if Path("/proc/self/stat").exists() else None
        self.darwin = None
        if self.inner is None:
            from darwin_process_tree import DarwinProcessTree
            self.darwin = DarwinProcessTree()
        self.roots = {}
        self.lock = threading.Lock()

    def __enter__(self):
        if self.inner:
            self.inner.__enter__()
        return self

    def __exit__(self, *exc):
        if self.inner:
            return self.inner.__exit__(*exc)
        return None

    def add(self, pid, role):
        if self.inner:
            self.inner.add(pid, role)
        with self.lock:
            self.roots[pid] = role

    def exited(self, pid, role):
        if self.inner:
            self.inner.exited(pid, role)
        with self.lock:
            self.roots.pop(pid, None)

    def memory_bytes(self):
        """Physical memory of the product tree: PSS on Linux, footprint on Darwin."""
        if self.inner:
            return self.inner.sample(memory=True)[self.inner.memory_key]
        with self.lock:
            roots = dict(self.roots)
        sample = self.darwin.sample(roots, memory=True) if roots else None
        return sample and sample["physicalFootprintBytes"]

    def cpu_seconds(self):
        for _ in range(20):
            if self.inner:
                value = self.inner.cpu_seconds()
            else:
                with self.lock:
                    roots = dict(self.roots)
                sample = self.darwin.sample(roots, memory=False) if roots else {"cpuSeconds": 0.0}
                value = sample and sample["cpuSeconds"]
            if value is not None:
                return value
            time.sleep(.05)
        raise ValueError("the product process tree could not be sampled")


def counters(before, after, keys=COUNTERS):
    """Index work done between two service states."""
    delta = {key: after.get(key, 0) - before.get(key, 0) for key in keys}
    stages = after.get("stageNanos") or {}
    previous = before.get("stageNanos") or {}
    delta["stageMs"] = {stage: (value - previous.get(stage, 0)) / 1e6 for stage, value in sorted(stages.items())
                        if value != previous.get(stage, 0)}
    return delta


def previous_life(args, env, runtime, fixture, answers):
    """Run and stop one unmeasured service, as the daemon before a restart."""
    root = args.prepared / FIRST
    with CPUTree() as tree, mcp.product(args, env, runtime, mcp.INDEXED, tree, args.prepared / "repository"):
        for attempt in range(1, args.warmup_attempts + 1):
            # A cold Go build cache can exceed the initialization limit. The
            # service keeps indexing, and a new client continues where it was.
            try:
                with mcp.agent(args, env, runtime, mcp.INDEXED, root, tree) as client:
                    client.initialize()
                    for probe in shared.probes(root, fixture, answers):
                        mcp.observe_query(client, probe)
                return attempt
            except scale.RPCError:
                if attempt == args.warmup_attempts:
                    raise
    raise AssertionError("unreachable")


def attach(args, env, runtime, tree, worktree, fixture, answers, keys=COUNTERS):
    root = args.prepared / worktree
    probes = shared.probes(root, fixture, answers)
    before = mcp.service_state(args, runtime, env)
    cpu = tree.cpu_seconds()
    started = time.monotonic_ns()
    with mcp.agent(args, env, runtime, mcp.INDEXED, root, tree) as client:
        handshake, ready = client.initialize()
        for probe in probes:
            # Raises unless both operations match the independent oracle.
            mcp.observe_query(client, probe)
        row = {"wallMs": scale_worktrees.ms(started), "cpuSeconds": tree.cpu_seconds() - cpu,
               "initializeMs": handshake, "workspaceReadyMs": ready, "probes": len(probes)}
    row["index"] = counters(before, mcp.service_state(args, runtime, env), keys)
    return row


def service_environment(args, base, name):
    runtime = base / name
    # The service accepts only a private runtime directory.
    runtime.mkdir(mode=0o700)
    env = oracle.environment(runtime, args.go, args.prepared)
    # Both lives of the daemon share one Go build cache, as a user's daemon
    # does across a restart. The module cache is read-only, so every round
    # reads the prepared one.
    env.update(GOCACHE=str(base / "gocache"), GOMODCACHE=str(args.prepared / "modcache"))
    return runtime, env


def run_round(args, fixture, answers):
    # A short prefix keeps the backend sockets inside the runtime directory
    # limit on Darwin, whose temporary directory is long.
    with tempfile.TemporaryDirectory(prefix="rf-") as directory:
        # The service refuses symlinked runtime ancestors, such as Darwin's /var.
        base = Path(directory).resolve(strict=True)
        # Each round starts from its own copy of the prepared build cache.
        shutil.copytree(args.prepared.joinpath("gocache").resolve(strict=True), base / "gocache", symlinks=True)
        runtime, env = service_environment(args, base, "p")
        row = {"previousLifeAttempts": previous_life(args, env, runtime, fixture, answers)}
        runtime, env = service_environment(args, base, "m")
        with CPUTree() as tree:
            started = time.monotonic_ns()
            with mcp.product(args, env, runtime, mcp.INDEXED, tree, args.prepared / "repository"):
                row["start"] = {"wallMs": scale_worktrees.ms(started), "cpuSeconds": tree.cpu_seconds()}
                row["first"] = attach(args, env, runtime, tree, FIRST, fixture, answers)
                row["sibling"] = attach(args, env, runtime, tree, SIBLING, fixture, answers)
        return row


def saving(row, metric):
    start = row["start"][metric]
    return 1 - (start + row["sibling"][metric]) / (start + row["first"][metric])


def summarize(result):
    """Reduce raw rounds to the pre-registered floor verdict for one corpus and platform."""
    rows = result["rounds"]
    if len(rows) < 5 or any(row.get("failure") for row in rows):
        raise ValueError("the floor needs at least five complete rounds")
    medians = {}
    for phase in ("start", "first", "sibling"):
        medians[phase] = {metric: statistics.median(row[phase][metric] for row in rows) for metric in METRICS}
    savings = {metric: statistics.median(saving(row, metric) for row in rows) for metric in METRICS}
    sibling_type_checks = max(row["sibling"]["index"]["typeChecks"] for row in rows)
    criteria = {
        # Every observation was verified against the independent oracle.
        "answersMatchOracle": True,
        "siblingSkipsTypeChecks": sibling_type_checks == 0,
        "wallSaving": savings["wallMs"] >= MINIMUM_SAVING,
        "cpuSaving": savings["cpuSeconds"] >= MINIMUM_SAVING,
    }
    if not criteria["siblingSkipsTypeChecks"]:
        verdict = "INVALID-FLOOR"
    else:
        verdict = "PASS" if criteria["wallSaving"] and criteria["cpuSaving"] else "FAIL"
    return {"corpus": result["fixture"]["corpus"], "platform": result["platform"], "rounds": len(rows),
            "medians": medians, "floorSaving": savings, "siblingTypeChecks": sibling_type_checks,
            "criteria": criteria, "verdict": verdict}


def measure(args):
    prepared = oracle.verify_prepared(args.prepared, args.corpus)
    expected = json.loads(args.oracle.read_text(encoding="utf-8"))
    tools = oracle.validate_tools(args, exact=False, expected=expected["tools"])
    if expected["tools"] != tools or expected["corpus"] != args.corpus \
            or expected["manifestSHA256"] != prepared["manifestSHA256"]:
        raise ValueError("fixture, oracle, and measured tools must match")
    fixture = oracle.query_fixture(args.corpus)
    answers = expected["variants"]["identical"]
    result = {"format": 1, "fixture": {**prepared, "corpus": args.corpus}, "tools": tools,
              "brokerSHA256": scale.digest(args.broker), "backendManifestSHA256": scale.digest(args.manifest),
              "harnessSHA256": scale.digest(Path(__file__)), "oracleSHA256": scale.digest(args.oracle),
              "platform": {"os": os.uname().sysname, "arch": os.uname().machine, "logicalCPU": os.cpu_count()},
              "cache": {"goBuild": "per-round copy of the prepared cache, warmed by one unmeasured service run",
                        "goModule": "prepared cache, read-only", "semantic": "empty service", "os": "uncontrolled"},
              "rounds": []}
    for number in range(args.rounds):
        started = time.monotonic_ns()
        row = run_round(args, fixture, answers)
        row.update(round=number + 1, elapsedMs=scale_worktrees.ms(started))
        result["rounds"].append(row)
        scale.dump(args.output, result)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    run = commands.add_parser("measure")
    run.add_argument("corpus", choices=oracle.manifest()["corpora"])
    run.add_argument("--prepared", type=Path, required=True)
    run.add_argument("--oracle", type=Path, required=True)
    run.add_argument("--output", type=Path, required=True)
    run.add_argument("--broker", type=scale.absolute_program, required=True)
    run.add_argument("--backend", type=scale.absolute_program, required=True)
    run.add_argument("--manifest", type=Path, required=True)
    run.add_argument("--go", default="go")
    run.add_argument("--rounds", type=int, default=5)
    run.add_argument("--timeout", type=int, default=600)
    run.add_argument("--warmup-attempts", type=int, default=5,
                     help="initialize attempts for the unmeasured service run before each restart")
    run.add_argument("--service-log", type=Path, help="keep the service log of a one-round diagnosis in a new private file")
    report = commands.add_parser("report")
    report.add_argument("raw", type=Path)
    args = parser.parse_args()
    if args.command == "report":
        print(json.dumps(summarize(json.loads(args.raw.read_text(encoding="utf-8"))), indent=2))
        return
    if args.output.exists():
        parser.error("--output already exists")
    if args.rounds < 1:
        parser.error("--rounds must be positive")
    if args.service_log and args.rounds != 1:
        parser.error("--service-log records one diagnostic round")
    args.go = scale.resolve_go(args.go)
    args.prepared = args.prepared.resolve(strict=True)
    args.extended = False
    args.mode = "restart-floor"
    args.trace_log = args.service_log
    args.workspace = False
    args.index_tests = False
    args.smoke = False
    measure(args)
    if args.rounds >= 5:
        print(json.dumps(summarize(json.loads(args.output.read_text(encoding="utf-8"))), indent=2))


if __name__ == "__main__":
    main()
