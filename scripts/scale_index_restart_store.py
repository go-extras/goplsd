#!/usr/bin/env python3
"""Measure a daemon restart with and without the experimental artifact store.

Every pair runs both arms, in alternating order. An arm copies the prepared
Go build cache and runs one unmeasured service, which with the store enabled
also saves its artifacts. It then starts a fresh service with the same runtime
directory, caches, and store, and times the start and the first indexed attach
to the same clean worktree. The saving of a pair is
1 - (start + attach with the store) / (start + attach without it).
See docs/persistent-index-restart.md.
"""

import argparse
from contextlib import nullcontext
import json
import os
from pathlib import Path
import shutil
import statistics
import tempfile
import time

import scale
import scale_index_restart_floor as floor
import scale_indexed_mcp as mcp
import scale_worktrees
import shared_index_oracle as oracle

DISABLED, ENABLED = "disabled", "enabled"
# A daemon without stored graphs reports neither graph counter; both read 0.
COUNTERS = floor.COUNTERS + ("storeHits", "storeMisses", "storeErrors", "storedGraphs", "storedGraphMisses")
# #122's end-to-end criteria from the storage study, committed before any
# store measurement.
MINIMUM_SAVING = 0.30
MAXIMUM_MEMORY_RATIO = 1.10
# Steady memory follows the #44 harness: settle, then the median of samples.
MEMORY_SETTLE_SECONDS, MEMORY_SAMPLES = 3, 5


def steady_memory(tree):
    time.sleep(MEMORY_SETTLE_SECONDS)
    samples = []
    for number in range(MEMORY_SAMPLES):
        if number:
            time.sleep(1)
        samples.append(tree.memory_bytes())
    if all(sample is None for sample in samples):
        # A confined container may deny /proc/<pid>/smaps_rollup. Stop at the
        # first arm rather than record a run whose memory criterion is empty.
        raise RuntimeError("cannot read the product tree's memory; on Linux, smaps_rollup must be readable")
    return samples, statistics.median(samples) if None not in samples else None


def store_bytes(path):
    return sum(entry.stat().st_size for entry in path.iterdir() if entry.is_file())


def run_arm(args, arm, fixture, answers):
    # A short prefix keeps the backend sockets inside the runtime directory
    # limit on Darwin, whose temporary directory is long.
    with tempfile.TemporaryDirectory(prefix="rs-") as directory, (
        tempfile.TemporaryDirectory(prefix="rs-go-", dir=args.cache_parent)
        if args.cache_parent is not None else nullcontext(directory)
    ) as cache_directory:
        # The service refuses symlinked runtime ancestors, such as Darwin's /var.
        base = Path(directory).resolve(strict=True)
        build_cache = Path(cache_directory).resolve(strict=True) / "gocache"
        shutil.copytree(args.prepared.joinpath("gocache").resolve(strict=True), build_cache, symlinks=True)
        arm_args = argparse.Namespace(**vars(args))
        store = None
        if arm == ENABLED:
            store = base / "artifacts"
            store.mkdir(mode=0o700)
            arm_args.artifact_store = store
        # A restarted daemon keeps its runtime directory and environment. The
        # index profile covers that environment, so a new directory would
        # give every package a new key.
        runtime, env = floor.service_environment(arm_args, base, "r")
        env["GOCACHE"] = str(build_cache)
        # The previous life fills the store; its WAL peaks while saves commit.
        row = {"arm": arm, "goBuildCacheSharesRuntimeFilesystem": build_cache.stat().st_dev == base.stat().st_dev}
        with mcp.StoreFiles(store) if store else nullcontext() as files:
            row["previousLifeAttempts"] = floor.previous_life(arm_args, env, runtime, fixture, answers)
        if store:
            row["storeBytesBeforeRestart"] = store_bytes(store)
            row["previousLifeStoreFiles"] = files.report()
        with floor.CPUTree() as tree:
            started = time.monotonic_ns()
            with mcp.product(arm_args, env, runtime, mcp.INDEXED, tree, args.prepared / "repository"):
                row["start"] = {"wallMs": scale_worktrees.ms(started), "cpuSeconds": tree.cpu_seconds()}
                row["first"] = floor.attach(arm_args, env, runtime, tree, floor.FIRST, fixture, answers, COUNTERS)
                row["steadyMemorySamples"], row["steadyMemoryBytes"] = steady_memory(tree)
                row["artifactStore"] = mcp.service_state(arm_args, runtime, env).get("artifactStore")
    return row


def restart_cost(row, metric):
    return row["start"][metric] + row["first"][metric]


def saving(pair, metric):
    return 1 - restart_cost(pair[ENABLED], metric) / restart_cost(pair[DISABLED], metric)


def summarize(result):
    """Reduce raw pairs to the pre-registered end-to-end verdict for one corpus and platform."""
    pairs = result["pairs"]
    if len(pairs) < 5 or any(pair.get("failure") or DISABLED not in pair or ENABLED not in pair for pair in pairs):
        raise ValueError("the decision needs at least five complete pairs")
    medians = {arm: {phase: {metric: statistics.median(pair[arm][phase][metric] for pair in pairs)
                             for metric in floor.METRICS} for phase in ("start", "first")}
               for arm in (DISABLED, ENABLED)}
    savings = {metric: statistics.median(saving(pair, metric) for pair in pairs) for metric in floor.METRICS}
    restored = [pair[ENABLED]["first"]["index"] for pair in pairs]
    memory = {arm: [pair[arm].get("steadyMemoryBytes") for pair in pairs] for arm in (DISABLED, ENABLED)}
    measured = all(None not in values for values in memory.values())
    memory = {arm: statistics.median(values) for arm, values in memory.items()} if measured else None
    # Format 1 predates memory sampling. From format 2 on, a missing sample
    # leaves the memory criterion undecided, so the run cannot pass.
    if measured:
        memory_status = "measured"
    elif result.get("format", 1) < 2:
        memory_status = "not sampled by format 1"
    else:
        memory_status = "incomplete"
    criteria = {
        # Every observation was verified against the independent oracle.
        "answersMatchOracle": True,
        "storeRestores": all(index["storeHits"] > 0 and index["storeErrors"] == 0 for index in restored),
        "wallSaving": savings["wallMs"] >= MINIMUM_SAVING,
        "cpuSaving": savings["cpuSeconds"] >= MINIMUM_SAVING,
        # None when memory was not measured; see memory_status.
        "steadyMemory": memory[ENABLED] <= MAXIMUM_MEMORY_RATIO * memory[DISABLED] if memory else None,
    }
    if not criteria["storeRestores"] or memory_status == "incomplete":
        verdict = "INVALID"
    else:
        verdict = "PASS" if all(criteria[key] is not False for key in criteria) else "FAIL"
    summary = {"corpus": result["fixture"]["corpus"], "platform": result["platform"], "pairs": len(pairs),
               "medians": medians, "saving": savings, "steadyMemoryStatus": memory_status, "steadyMemoryBytes": memory,
               "steadyMemoryRatio": memory[ENABLED] / memory[DISABLED] if memory else None,
               "enabledTypeChecks": max(index["typeChecks"] for index in restored),
               "enabledStoreHits": min(index["storeHits"] for index in restored),
               "criteria": criteria, "verdict": verdict}
    if "steadyMemoryMetric" in result:
        summary["steadyMemoryMetric"] = result["steadyMemoryMetric"]
    return summary


def measure(args):
    prepared = oracle.verify_prepared(args.prepared, args.corpus)
    expected = json.loads(args.oracle.read_text(encoding="utf-8"))
    tools = oracle.validate_tools(args, exact=False, expected=expected["tools"])
    if expected["tools"] != tools or expected["corpus"] != args.corpus \
            or expected["manifestSHA256"] != prepared["manifestSHA256"]:
        raise ValueError("fixture, oracle, and measured tools must match")
    fixture = oracle.query_fixture(args.corpus)
    answers = expected["variants"]["identical"]
    system = os.uname()
    result = {"format": 2, "fixture": {**prepared, "corpus": args.corpus}, "tools": tools,
              "brokerSHA256": scale.digest(args.broker), "backendManifestSHA256": scale.digest(args.manifest),
              "harnessSHA256": scale.digest(Path(__file__)), "floorHarnessSHA256": scale.digest(Path(floor.__file__)),
              "oracleSHA256": scale.digest(args.oracle),
              "platform": {"os": system.sysname, "arch": system.machine, "release": system.release,
                           "logicalCPU": os.cpu_count()},
              "steadyMemoryMetric": "physical-footprint" if system.sysname == "Darwin" else "pss",
              "cache": {"goBuild": "per-arm copy of the prepared cache, warmed by one unmeasured service run",
                        "goBuildScratch": "separate directory" if args.cache_parent is not None else "runtime directory",
                        "goModule": "prepared cache, read-only",
                        "semantic": "empty memory; the enabled arm's store holds the previous run's artifacts",
                        "os": "uncontrolled"},
              "pairs": []}
    for number in range(args.pairs):
        started = time.monotonic_ns()
        order = (DISABLED, ENABLED) if number % 2 == 0 else (ENABLED, DISABLED)
        pair = {"pair": number + 1, "order": list(order)}
        try:
            for arm in order:
                load_before = os.getloadavg()
                try:
                    pair[arm] = run_arm(args, arm, fixture, answers)
                except scale.MEASUREMENT_ERRORS as exc:
                    pair["failure"] = arm
                    pair[arm] = scale_worktrees.failure(exc)
                    raise
                finally:
                    if arm in pair:
                        pair[arm]["hostLoadAverage"] = {"before": load_before, "after": os.getloadavg()}
        finally:
            pair["elapsedMs"] = scale_worktrees.ms(started)
            result["pairs"].append(pair)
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
    run.add_argument("--pairs", type=int, default=5)
    run.add_argument("--cache-parent", type=Path,
                     help="place owned Go build cache copies here, keeping the runtime under TMPDIR")
    run.add_argument("--timeout", type=int, default=600)
    run.add_argument("--warmup-attempts", type=int, default=5,
                     help="initialize attempts for the unmeasured service run before each restart")
    report = commands.add_parser("report")
    report.add_argument("raw", type=Path)
    args = parser.parse_args()
    if args.command == "report":
        print(json.dumps(summarize(json.loads(args.raw.read_text(encoding="utf-8"))), indent=2))
        return
    if args.output.exists():
        parser.error("--output already exists")
    if args.pairs < 1:
        parser.error("--pairs must be positive")
    args.go = scale.resolve_go(args.go)
    args.prepared = args.prepared.resolve(strict=True)
    if args.cache_parent is not None:
        args.cache_parent = args.cache_parent.resolve(strict=True)
        if not args.cache_parent.is_dir():
            parser.error("--cache-parent must be a directory")
    args.extended = False
    args.mode = "restart-store"
    args.trace_log = None
    args.workspace = False
    args.index_tests = False
    args.smoke = False
    measure(args)
    if args.pairs >= 5:
        print(json.dumps(summarize(json.loads(args.output.read_text(encoding="utf-8"))), indent=2))


if __name__ == "__main__":
    main()
