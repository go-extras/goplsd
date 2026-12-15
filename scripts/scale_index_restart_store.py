#!/usr/bin/env python3
"""Measure a daemon restart with and without the experimental artifact store.

Every pair runs both arms, in alternating order. An arm copies the prepared
Go build cache and runs one unmeasured service, which with the store enabled
also saves its artifacts. It then starts a fresh service with the same runtime
directory, caches, and store, and times the start and the first indexed attach
to the same clean worktree. The saving of a pair is
1 - (start + attach with the store) / (start + attach without it).
See docs/persistent-index-restart.md.

--store-state changes the filled store before the measured restart, for
restarts that restore only part of it. Such a run is supplemental: only a
full store decides the criteria.
"""

import argparse
from contextlib import closing, nullcontext
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import sqlite3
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
# What the measured restart finds in the store the previous life filled:
# all of it; about half of the payloads removed, as eviction would; that
# half damaged, so its checksums fail; or every payload under a key no
# package can have, as a store filled by another project. Artifact keys
# include the profile, and with it each arm's own build cache path, so the
# half is a different pseudo-random set of packages in every restart.
# A stale graph keeps every artifact, but the stored package graph names an
# export file that go list no longer reports, as after a dependency was
# rebuilt, so the restart inventories the graph twice.
FULL, EVICTED, CORRUPT, UNRELATED, STALE_GRAPH = "full", "evicted", "corrupt", "unrelated", "stale-graph"
STORE_STATES = (FULL, EVICTED, CORRUPT, UNRELATED, STALE_GRAPH)
GRAPH_PREFIX = "package-graph:"
# The APFS restart seed wraps the same gzip graph. Keep its header format
# aligned with internal/semanticindex/stored_external_digests.go.
RESTART_DIGESTS_MAGIC = b"goplsd graph and restart digests 1\x00"
RESTART_DIGESTS_FIXED = len(RESTART_DIGESTS_MAGIC) + hashlib.sha256().digest_size + 8
DAMAGED_FRACTION = 0.5
STORE_DATABASE = re.compile(r"^artifacts-[0-9a-f]{16}\.db$")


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


def damaged(key, fraction=DAMAGED_FRACTION):
    """Select a fraction of keys by digest; a key is always selected alike."""
    return int.from_bytes(hashlib.sha256(key.encode()).digest()[:4], "big") < fraction * 2**32


def stale_graph(payload):
    """Make stored metadata disagree with the current package selection."""
    graph = payload
    framed = payload.startswith(RESTART_DIGESTS_MAGIC)
    if framed:
        checksum_size = hashlib.sha256().digest_size
        body, checksum = payload[:-checksum_size], payload[-checksum_size:]
        if len(body) <= RESTART_DIGESTS_FIXED or hashlib.sha256(body).digest() != checksum:
            raise RuntimeError("the stored package graph and restart digests fail their checksum")
        length = int.from_bytes(body[RESTART_DIGESTS_FIXED-4:RESTART_DIGESTS_FIXED], "big")
        end = RESTART_DIGESTS_FIXED + length
        if not length or end >= len(body):
            raise RuntimeError("the stored package graph and restart digest sizes are inconsistent")
        graph = body[RESTART_DIGESTS_FIXED:end]
        seed = body[end:]
    packages = [json.loads(line) for line in gzip.decompress(graph).splitlines() if line.strip()]
    dependency = next((package for package in packages if package.get("DepOnly") and package.get("Export")), None)
    if dependency is not None:
        dependency["Export"] += ".stale"
    else:
        # A graph built from source has no compiler export to replace.
        # Keeping at least one selected file makes this a stale selection
        # that Go's fresh package listing can check.
        package = next((item for item in packages if len(item.get("GoFiles") or ()) > 1), None)
        if package is None:
            raise RuntimeError("the stored package graph names neither a compiler export nor a package with multiple Go files")
        package["GoFiles"].pop()
    graph = gzip.compress(b"".join(json.dumps(package).encode() + b"\n" for package in packages), mtime=0)
    if not framed:
        return graph
    changed = body[:RESTART_DIGESTS_FIXED-4] + len(graph).to_bytes(4, "big") + graph + seed
    return changed + hashlib.sha256(changed).digest()


def prepare_store(path, state):
    """Change a stopped service's store as state describes; return the counts."""
    report = {"state": state, "payloads": 0, "changed": 0, "graphs": 0}
    databases = sorted(entry for entry in path.iterdir() if STORE_DATABASE.match(entry.name))
    if not databases:
        raise RuntimeError("the previous life left no artifact database")
    for database in databases:
        with closing(sqlite3.connect(database)) as db, db:
            # Set outside a transaction, before the first change opens one.
            # artifact_use references the key without an update action, so
            # renaming keys needs the check off; removing them cascades.
            db.execute(f"PRAGMA foreign_keys = {'OFF' if state == UNRELATED else 'ON'}")
            keys = [key for (key,) in db.execute("SELECT key FROM artifacts ORDER BY key")]
            report["payloads"] += len(keys)
            graphs = [key for key in keys if key.startswith(GRAPH_PREFIX)]
            report["graphs"] += len(graphs)
            if state == FULL:
                continue
            if state == STALE_GRAPH:
                for key in graphs:
                    (payload,) = db.execute("SELECT payload FROM artifacts WHERE key = ?", (key,)).fetchone()
                    db.execute("UPDATE artifacts SET payload = ? WHERE key = ?", (stale_graph(payload), key))
                report["changed"] += len(graphs)
                continue
            if state == UNRELATED:
                db.execute("UPDATE artifact_use SET key = 'unrelated:' || key")
                db.execute("UPDATE artifacts SET key = 'unrelated:' || key")
                report["changed"] += len(keys)
                continue
            chosen = [key for key in keys if damaged(key)]
            report["changed"] += len(chosen)
            if state == EVICTED:
                db.executemany("DELETE FROM artifacts WHERE key = ?", [(key,) for key in chosen])
                continue
            for key in chosen:
                (payload,) = db.execute("SELECT payload FROM artifacts WHERE key = ?", (key,)).fetchone()
                payload = bytearray(payload)
                payload[len(payload) // 2] ^= 0x40
                db.execute("UPDATE artifacts SET payload = ? WHERE key = ?", (bytes(payload), key))
    if state == STALE_GRAPH and not report["graphs"]:
        raise RuntimeError("the previous life left no package graph to make stale")
    return report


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
            row["previousLifeStoreFiles"] = files.report()
            row["storeState"] = prepare_store(store, args.store_state)
            row["storeBytesBeforeRestart"] = store_bytes(store)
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
    state = result.get("storeState", FULL)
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
    if state != FULL:
        # Part of the store cannot restore, by design of the run.
        criteria["storeRestores"] = None
        verdict = "SUPPLEMENTAL"
    elif not criteria["storeRestores"] or memory_status == "incomplete":
        verdict = "INVALID"
    else:
        verdict = "PASS" if all(criteria[key] is not False for key in criteria) else "FAIL"
    summary = {"corpus": result["fixture"]["corpus"], "platform": result["platform"], "pairs": len(pairs),
               "medians": medians, "saving": savings, "steadyMemoryStatus": memory_status, "steadyMemoryBytes": memory,
               "steadyMemoryRatio": memory[ENABLED] / memory[DISABLED] if memory else None,
               "storeState": state,
               "enabledTypeChecks": max(index["typeChecks"] for index in restored),
               "enabledStoreHits": min(index["storeHits"] for index in restored),
               "enabledStoreErrors": max(index["storeErrors"] for index in restored),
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
    result = {"format": 2, "fixture": {**prepared, "corpus": args.corpus}, "tools": tools, "storeState": args.store_state,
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
    run.add_argument("--store-state", choices=STORE_STATES, default=FULL,
                     help="change the filled store before the measured restart; only full decides the criteria")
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
