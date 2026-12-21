#!/usr/bin/env python3
"""Compare ten agent worktrees on Darwin with explicit resource guards."""

import argparse
import concurrent.futures
import contextlib
import json
import math
import os
from pathlib import Path
import platform
import resource
import signal
import statistics
import subprocess
import sys
import tempfile
import threading
import time
import traceback

import acceptance_runtime
from darwin_process_tree import DarwinProcessTree
import scale
import scale_indexed_mcp as benchmark
import scale_worktrees
import shared_index_oracle as oracle


ARMS = (benchmark.INDEXED, benchmark.INDEXED_BATCH, benchmark.SHARED, "independent-gopls")
OPERATION_ARMS = (*benchmark.SINGLE_QUERY_ARMS, benchmark.SHARED, benchmark.ENGINE, "independent-gopls")


def executable_record(go, path):
    lines = scale.run(go, "version", "-m", path).splitlines()
    record = {"sha256": scale.digest(path)}
    if lines and ": " in lines[0]:
        record["goVersion"] = lines[0].rsplit(": ", 1)[1]
    for line in lines[1:]:
        fields = line.strip().split("\t")
        if fields[:1] == ["path"] and len(fields) == 2:
            record["module"] = fields[1]
        elif fields[:1] == ["mod"] and len(fields) >= 3:
            record["moduleVersion"] = fields[2]
        elif fields[:1] == ["build"] and len(fields) == 2 and fields[1].startswith("vcs."):
            key, value = fields[1].split("=", 1)
            record[key] = value
    return record


def system_record():
    def sysctl(name):
        return subprocess.check_output(["/usr/sbin/sysctl", "-n", name], text=True).strip()

    return {
        "osRelease": sysctl("kern.osrelease"),
        "logicalCPU": int(sysctl("hw.logicalcpu")),
        "physicalMemoryBytes": int(sysctl("hw.memsize")),
    }


class ProductTree:
    def __init__(self, backend):
        self.reader = DarwinProcessTree(backend)
        self.roots = {}
        self.lock = threading.Lock()
        self.peak = 0

    def add(self, pid, role):
        with self.lock:
            self.roots[pid] = role

    def exited(self, pid, _role):
        with self.lock:
            self.roots.pop(pid, None)

    def read(self, memory):
        for _ in range(30):
            with self.lock:
                roots = dict(self.roots)
            if not roots:
                return {
                    "cpuSeconds": 0.0,
                    "physicalFootprintBytes": 0 if memory else None,
                    "physicalFootprintByRoleBytes": {} if memory else None,
                    "processCount": 0,
                    "rootProcessCount": 0,
                    "descriptors": 0 if memory else None,
                }
            row = self.reader.sample(roots, memory=memory)
            if row:
                row.pop("cpuOwnByIncarnation", None)
                if memory:
                    self.peak = max(self.peak, row["physicalFootprintBytes"] or 0)
                return row
            time.sleep(0.01)
        raise RuntimeError("unstable process-tree sample")


def descriptor_headroom():
    maximum, used = subprocess.check_output(
        ["/usr/sbin/sysctl", "-n", "kern.maxfiles", "kern.num_files"]
    ).split()
    return int(maximum) - int(used)


def guard_product(tree, stop, record, start_free, backend, disk):
    reader = DarwinProcessTree(backend)
    while not stop.is_set():
        free = descriptor_headroom()
        record["minSampledFree"] = min(record["minSampledFree"], free)
        if free < record["stopFloor"] or start_free - free >= record["maximumDrop"]:
            record["stopReason"] = "system descriptor pressure"
            print(f"stopping before {record['stopReason']}", file=sys.stderr, flush=True)
            os.kill(os.getpid(), signal.SIGINT)
            return
        with tree.lock:
            roots = dict(tree.roots)
        if not roots:
            if stop.wait(0.25):
                return
            continue
        for pid, role in roots.items():
            count = reader.count_fds(pid)
            if count is not None and count > record["peakPerProcessFDs"]:
                record["peakPerProcessFDs"] = count
                record["peakPerProcessFDRole"] = role
        row = reader.sample(roots, memory=True, disk=disk)
        if not row:
            if stop.wait(0.25):
                return
            continue
        footprint = row.get("physicalFootprintBytes") or 0
        record["validProductSamples"] += 1
        record["peakSampledProductFDs"] = max(record["peakSampledProductFDs"], row["descriptors"] or 0)
        record["peakSampledProductFootprintBytes"] = max(record["peakSampledProductFootprintBytes"], footprint)
        if footprint >= record["productFootprintLimitBytes"]:
            record["stopReason"] = "excessive process-tree memory pressure"
            print(f"stopping before {record['stopReason']}", file=sys.stderr, flush=True)
            os.kill(os.getpid(), signal.SIGINT)
            return
        if stop.wait(0.25):
            return


@contextlib.contextmanager
def product_guard(tree, backend, *, start_floor=50000, stop_floor=40000, maximum_drop=10000, footprint_gib=32):
    start_free = descriptor_headroom()
    if start_free < start_floor:
        raise benchmark.ReferenceBlocked(f"insufficient system file-descriptor headroom: {start_free} free, need {start_floor}")
    record = {
        "startFree": start_free,
        "minSampledFree": start_free,
        "peakSampledProductFDs": 0,
        "peakPerProcessFDs": 0,
        "peakPerProcessFDRole": "",
        "peakSampledProductFootprintBytes": 0,
        "validProductSamples": 0,
        "observedProcesses": 0,
        "observedDiskReadBytes": None,
        "observedDiskWrittenBytes": None,
        "startFloor": start_floor,
        "stopFloor": stop_floor,
        "maximumDrop": maximum_drop,
        "productFootprintLimitBytes": footprint_gib * 2**30,
    }
    stop = threading.Event()
    disk = {}
    guardian = threading.Thread(target=guard_product, args=(tree, stop, record, start_free, backend, disk), daemon=True)
    try:
        try:
            # Start only after the caller has entered the context. The first
            # sample can signal an interrupt before Thread.start returns.
            yield record, guardian.start
        finally:
            stop.set()
            if guardian.ident is not None:
                guardian.join()
            if disk:
                record["observedProcesses"] = len(disk)
                record["observedDiskReadBytes"] = sum(pair[0] for pair in disk.values())
                record["observedDiskWrittenBytes"] = sum(pair[1] for pair in disk.values())
    except KeyboardInterrupt:
        if "stopReason" not in record:
            raise
        raise scale.ResourceGuardStop(record) from None


def failed_cell(args, arm, probes, tree, runtime, env, guard, seed, clients,
                attaches, initial, attach_cpu, phase, exc):
    try:
        # A footprint sample has no CPU counter, even when the last root exited.
        partial = dict(tree.read(True), cpuSeconds=None)
    except scale.MEASUREMENT_ERRORS:
        partial = {
            "cpuSeconds": None,
            "physicalFootprintBytes": None,
            "physicalFootprintByRoleBytes": None,
            "processCount": None,
            "rootProcessCount": None,
            "descriptors": None,
        }
    service = None
    if arm in benchmark.INDEXED_ARMS and phase != "product-start":
        try:
            service = benchmark.service_state(args, runtime, env)
        except Exception:  # noqa: BLE001 -- preserve the primary benchmark failure.
            pass
    if getattr(args, "trace_log", None):
        # The published row keeps only a short reason; an investigation needs the cause.
        traceback.print_exception(exc, file=sys.stderr)
    return {
        "mode": arm,
        "requestedAgentClients": len(probes),
        "agentClients": len(clients),
        "editors": 0,
        "seed": seed,
        "attachMs": attaches,
        "attachTreeCPUSeconds": attach_cpu,
        "initial": initial,
        "steady": [partial],
        "steadyPhysicalFootprintBytes": partial["physicalFootprintBytes"],
        "sampledPeakPhysicalFootprintBytes": max(
            tree.peak, guard["peakSampledProductFootprintBytes"]
        ),
        "service": service,
        "descriptorGuard": guard,
        "verifiedQueryPairs": sum(len(item["queries"]) for item in initial),
        "failurePhase": phase,
        **scale_worktrees.failure(exc),
    }


def run_cell(args, arm, probes, prepared, seed_probes):
    loads = {}
    try:
        row = measure_cell(args, arm, probes, prepared, seed_probes, loads)
    except benchmark.ReferenceBlocked as exc:
        row = {"mode": arm, "failurePhase": "reference-preflight", "failure": str(exc)}
    except scale.MEASUREMENT_ERRORS as exc:
        if not benchmark.reference_checks(args):
            raise
        # The trace can include paths. Only keep a short reason in the public record.
        if getattr(args, "trace_log", None):
            traceback.print_exception(exc, file=sys.stderr)
        row = {"mode": arm, "failurePhase": "observation", **scale_worktrees.failure(exc)}
    # Preserve each successful preflight even if a later phase fails.
    return {**row, **loads}


def measure_cell(args, arm, probes, prepared, seed_probes, loads):
    operation = getattr(args, "operation", None)
    with tempfile.TemporaryDirectory(prefix="goplsd-agent-scale-", dir=args.runtime_parent) as scratch:
        runtime = Path(scratch).resolve()
        isolated = getattr(args, "isolated_go_caches", False)
        env = oracle.environment(runtime, args.go, runtime if isolated else prepared)
        if isolated:
            benchmark.shared.seed_caches(prepared, runtime, build=not args.cold_build_cache)
        else:
            env["GOCACHE"] = str(prepared / "gocache")
        if getattr(args, "workspace", False):
            env.pop("GOWORK", None)
        env.update(
            GOMAXPROCS="4",
            GOPLSCACHE=str(runtime / "goplscache"),
            GOPLSD_RESEARCH_DISPOSABLE_ROOT=str(prepared / "repository"),
            GOPLSD_RESEARCH_PRISTINE_CONFIG=(prepared / "repository" / ".git" / "config").read_text(),
        )
        if benchmark.reference_checks(args):
            loads["referenceLoadBefore"] = list(benchmark.reference_start(args, env, arm))
        tree = ProductTree(args.backend)
        failed = None
        try:
            with contextlib.ExitStack() as stack:
                guard, start_guard = stack.enter_context(product_guard(
                    tree, args.backend, start_floor=args.start_fd_floor, stop_floor=args.stop_fd_floor,
                    maximum_drop=args.maximum_fd_drop, footprint_gib=args.footprint_limit_gib,
                ))
                start_guard()
                try:
                    stack.enter_context(benchmark.product(args, env, runtime, arm, tree, prepared / "repository"))
                except scale.MEASUREMENT_ERRORS as exc:
                    failed = failed_cell(
                        args, arm, probes, tree, runtime, env, guard, None, [], [], [], None, "product-start", exc
                    )
                    return failed
                seed = None
                if seed_probes:
                    started = time.monotonic_ns()
                    seed = {"queries": []}
                    phase = "seed-open"
                    try:
                        with benchmark.agent(args, env, runtime, arm, seed_probes[0].root, tree) as client:
                            phase = "seed-initialize"
                            handshake, ready = client.initialize()
                            seed.update(initializeMs=handshake, workspaceReadyMs=ready)
                            phase = "seed-query"
                            seed["queries"] = [benchmark.observe_query(client, probe) for probe in seed_probes]
                    except Exception as exc:  # noqa: BLE001 -- persist the failed observation.
                        seed["elapsedMs"] = (time.monotonic_ns() - started) / 1e6
                        failed = failed_cell(
                            args, arm, probes, tree, runtime, env, guard, seed, [], [], [], None, phase, exc
                        )
                        return failed
                    seed["elapsedMs"] = (time.monotonic_ns() - started) / 1e6
                    if loads:
                        # Seeding can raise load1 and populates the gopls cache by design.
                        loads["seedReferenceLoadBefore"] = loads.pop("referenceLoadBefore")
                        loads["referenceLoadBefore"] = benchmark.reference_load(args, arm)
                cpu_before = tree.read(False)["cpuSeconds"]
                clients = []
                attaches = []
                initial = []
                for target in probes:
                    started = time.monotonic_ns()
                    phase = "client-open"
                    try:
                        client = stack.enter_context(benchmark.agent(args, env, runtime, arm, target[0].root, tree))
                        phase = "client-initialize"
                        handshake, ready = client.initialize()
                        phase = "client-query"
                        answers, first_correct = benchmark.initial_queries(client, target, started)
                    except Exception as exc:  # noqa: BLE001 -- persist the failed observation.
                        failed = failed_cell(
                            args, arm, probes, tree, runtime, env, guard, seed, clients,
                            attaches, initial, None, phase, exc
                        )
                        return failed
                    clients.append(client)
                    attaches.append((time.monotonic_ns() - started) / 1e6)
                    attached = {"initializeMs": handshake, "workspaceReadyMs": ready,
                                "firstCorrectMs": first_correct, "queries": answers}
                    if operation:
                        attached["operationDigests"] = [
                            {operation: scale.semantic_digest(probe.expected[operation])} for probe in target
                        ]
                    initial.append(attached)
                attach_cpu = tree.read(False)["cpuSeconds"] - cpu_before
                cpu_before = tree.read(False)["cpuSeconds"]
                track_store = arm in benchmark.STORE_ARMS or (
                    arm == benchmark.INDEXED and getattr(args, "engine_single", None) == "default")
                if track_store:
                    store_before = benchmark.service_state(args, runtime, env).get("artifactStore")
                started = time.monotonic_ns()
                try:
                    with concurrent.futures.ThreadPoolExecutor(max_workers=len(clients)) as pool:
                        if operation:
                            gate = threading.Barrier(len(clients))
                            jobs = [
                                pool.submit(benchmark.operation_burst, client, target, operation, args.rounds, gate)
                                for client, target in zip(clients, probes, strict=True)
                            ]
                        else:
                            jobs = [
                                pool.submit(benchmark.burst, client, target, args.rounds)
                                for client, target in zip(clients, probes, strict=True)
                            ]
                        warm = [job.result() for job in jobs]
                except Exception as exc:  # noqa: BLE001 -- retain failed warm cells.
                    failed = failed_cell(
                        args, arm, probes, tree, runtime, env, guard, seed, clients,
                        attaches, initial, attach_cpu, "warm-query", exc
                    )
                    return failed
                warm_wall = (time.monotonic_ns() - started) / 1e6
                warm_cpu = tree.read(False)["cpuSeconds"] - cpu_before
                if track_store:
                    store_after = benchmark.service_state(args, runtime, env).get("artifactStore")
                time.sleep(1)
                steady = []
                for number in range(5):
                    if number:
                        time.sleep(0.5)
                    steady.append(tree.read(True))
                memory = [row["physicalFootprintBytes"] for row in steady]
                service = benchmark.service_state(args, runtime, env) if arm in benchmark.INDEXED_ARMS else None
                expected_contexts = len(probes) + (1 if seed_probes else 0)
                if service and (
                    service["indexedContexts"] != expected_contexts
                    or service["nativeBackends"]
                    or service["nativeSessions"]
                    or service["editorSessions"]
                ):
                    raise ValueError("unexpected indexed product topology")
                engine = None
                if arm == benchmark.ENGINE:
                    engine = benchmark.engine_state(args, runtime, env, len(clients), broker_sha256=args.broker_sha256)
                elif arm in benchmark.INDEXED_ARMS and benchmark.indexed_engine(args):
                    engine = benchmark.indexed_engine_state(args, runtime, env, service, len(clients))
                if benchmark.indexed_engine(args):
                    p50, p95 = benchmark.warm_percentiles(warm)
                else:
                    values = sorted(query["ms"] for client in warm for query in client)
                    p50, p95 = statistics.median(values), values[int(0.95 * (len(values) - 1))]
                warm_count = sum(map(len, warm))
                row = {
                    "mode": arm,
                    "requestedAgentClients": len(probes),
                    "agentClients": len(clients),
                    "editors": 0,
                    "seed": seed,
                    "attachMs": attaches,
                    "attachTreeCPUSeconds": attach_cpu,
                    "initial": initial,
                    "warm": warm,
                    "warmWallMs": warm_wall,
                    "warmTreeCPUSeconds": warm_cpu,
                    "warmP50Ms": p50,
                    "warmP95Ms": p95,
                    "steady": steady,
                    "steadyPhysicalFootprintBytes": statistics.median(memory),
                    "sampledPeakPhysicalFootprintBytes": max(
                        tree.peak, guard["peakSampledProductFootprintBytes"]
                    ),
                    "service": service,
                    "descriptorGuard": guard,
                    "verifiedQueryPairs": sum(len(item["queries"]) for item in initial) + (0 if operation else warm_count),
                }
                if operation:
                    row["verifiedOperations"] = warm_count
                if engine is not None:
                    row["engine"] = engine
                if track_store:
                    row["artifactStoreAroundWarm"] = {"before": store_before, "after": store_after}
                    # Writer activity can extend past the footprint samples.
                    # Confirm the save after capturing every timed phase.
                    if (service.get("artifactStore") or {}).get("pending", 0):
                        try:
                            service["artifactStore"] = benchmark.wait_for_saves(args, runtime, env)
                        except Exception as exc:  # noqa: BLE001 -- retain the measurement on drain failure.
                            row.update(failurePhase="store-writer-settle", failure=str(exc))
        except scale.ResourceGuardStop as exc:
            return {"mode": arm, "failurePhase": "resource-guard", "failure": str(exc),
                    "descriptorGuard": exc.record}
        except scale.MEASUREMENT_ERRORS as exc:
            if failed is None:
                raise
            # Clients of a broker that has exited also fail to shut down. Keep
            # the failure that ended the cell and note the cleanup failure.
            if getattr(args, "trace_log", None):
                traceback.print_exception(exc, file=sys.stderr)
            failed["cleanupFailure"] = scale_worktrees.failure(exc)["failure"]
            return failed
        if guard["validProductSamples"] == 0:
            raise RuntimeError("no owned-tree descriptor samples")
        return row


@contextlib.contextmanager
def worktree_targets(args, prepared, fixture, expected):
    if args.worktree_state == "identical":
        yield ([
            benchmark.shared.probes(prepared / f"w{number:02}", fixture, expected)
            for number in range(1, args.contexts + 1)
        ], None)
        return

    revision = oracle.verify_prepared(prepared, args.corpus, go=args.go)["revision"]
    with oracle.diverged_worktrees(prepared, args.go, revision, args.contexts, corpus=args.corpus) as roots:
        targets = [benchmark.shared.probes(root, fixture, expected) for root in roots]
        seed = benchmark.shared.probes(prepared / "w01", fixture, expected) if args.seed_clean_base else None
        yield targets, seed


def paired_engine_footprint(rows, repeats):
    observed = {(row["repeat"], row["mode"]): row.get("steadyPhysicalFootprintBytes")
                for row in rows if "failure" not in row}
    pairs = []
    for repeat in range(repeats):
        engine = observed.get((repeat, benchmark.ENGINE))
        shared = observed.get((repeat, benchmark.SHARED))
        valid = all(type(value) in (float, int) and math.isfinite(value) and value > 0 for value in (engine, shared))
        pairs.append({"repeat": repeat, "engineBytes": engine, "sharedGoplsBytes": shared,
                      "ratio": engine / shared if valid else None})
    ratios = [pair["ratio"] for pair in pairs if pair["ratio"] is not None]
    return {"pairs": pairs, "medianRatio": statistics.median(ratios) if ratios and len(ratios) == repeats else None}


def evaluate(args):
    if platform.system() != "Darwin":
        raise ValueError("this process-tree measurement requires Darwin")
    prepared = oracle.verify_prepared(args.prepared, args.corpus, go=args.go)
    expected = json.loads(args.oracle.read_text())
    fixture = oracle.query_fixture(args.corpus)
    if (expected["corpus"] != args.corpus or expected["manifestSHA256"] != prepared["manifestSHA256"]
            or expected.get("analysisTarget") is not None or expected.get("indexTests", False)):
        raise ValueError("prepared corpus and oracle differ")
    oracle.validate_tools(args, exact=True, expected=expected["tools"])
    args.workspace = fixture.get("workspace", False)
    guarded = benchmark.reference_checks(args)
    if benchmark.indexed_engine(args):
        args.engine = True
    args.cold_build_cache = getattr(args, "cold_build_cache", False)
    args.isolated_go_caches = guarded or args.cold_build_cache
    header = {
        "format": 1,
        "platform": {"os": "darwin", "architecture": os.uname().machine},
        "system": system_record(),
        "memoryMetric": "physical-footprint",
        "fixture": prepared,
        "tools": {
            "go": {"version": scale.run(args.go, "version"), "sha256": scale.digest(args.go)},
            "broker": executable_record(args.go, args.broker),
            "backend": executable_record(args.go, args.backend),
            "backendManifestSHA256": scale.digest(args.manifest),
            "oracleSHA256": scale.digest(args.oracle),
            "harnessSHA256": scale.digest(Path(__file__)),
            "samplerSHA256": scale.digest(Path(__file__).with_name("darwin_process_tree.py")),
        },
        "cache": {
            "goBuild": "prepared fixture cache",
            "goModule": "prepared offline cache",
            "goplsDisk": "empty per observation",
            "os": "uncontrolled",
        },
        "sourceScope": "saved non-test Go packages",
        "contexts": args.contexts,
        "clientsPerContext": 1,
        "roundsPerContext": args.rounds,
        "maxReferenceLoad1": getattr(args, "max_reference_load1", None),
        "operation": args.operation,
        "repetitions": args.repetitions,
        "arms": args.arms,
        "worktreeState": args.worktree_state,
        "seedCleanBase": args.seed_clean_base,
        "divergedChanges": {"modifiedFiles": [], "newFile": None, "uniquePerWorktree": False},
        "observations": [],
    }
    if getattr(args, "engine_batch", False):
        header["engineBatch"] = True
    if getattr(args, "engine_single", None):
        header.update(engineSingle=args.engine_single, warmSchedule="simultaneous-per-agent")
    if args.isolated_go_caches:
        header["cache"].update(
            goBuild="empty per observation" if args.cold_build_cache else "per-observation copy of prepared cache",
            goModule="per-observation copy of prepared offline cache",
        )
    if guarded:
        args.broker_sha256 = header["tools"]["broker"]["sha256"]
        profile = dict(oracle.manifest()["profile"]["environment"], GOMAXPROCS="4")
        if args.workspace:
            profile.pop("GOWORK", None)
        header.update(host=scale.host_info(), analysisProfile=profile, oracleSmoke=expected.get("smoke", False),
                      maxReferenceLoad1Before=args.max_reference_load1)
    if args.worktree_state == "diverged":
        header["divergedChanges"] = oracle.diverged_changes(args.corpus, args.contexts)
    if args.resume:
        result = json.loads(args.output.read_text())
        if (result.get("engineSingle") != header.get("engineSingle")
                or result.get("engineBatch", False) is not header.get("engineBatch", False)
                or any(result.get(key) != value for key, value in header.items() if key != "observations")):
            raise ValueError("resume output does not match this experiment")
    else:
        result = header
    with worktree_targets(args, args.prepared, fixture, expected["variants"]["identical"]) as (targets, seed_probes):
        completed = {(row["repeat"], row["mode"]) for row in result["observations"]}
        for repeat in range(args.repetitions):
            start = repeat % len(args.arms)
            order = args.arms[start:] + args.arms[:start]
            for arm in order:
                if (repeat, arm) in completed:
                    continue
                print(f"repeat {repeat + 1}/{args.repetitions} {arm}", flush=True)
                limit = header["maxReferenceLoad1"] if not guarded else None
                load_before = (os.getloadavg() if limit is None else
                               acceptance_runtime.reference_start(limit, args.timeout, arm))
                row = run_cell(args, arm, targets, args.prepared, seed_probes)
                row["repeat"] = repeat
                row["hostLoadBefore"] = load_before
                row["hostLoadAfter"] = os.getloadavg()
                result["observations"].append(row)
                if benchmark.ENGINE in args.arms and benchmark.SHARED in args.arms:
                    result["pairedEngineFootprint"] = paired_engine_footprint(result["observations"], args.repetitions)
                pending = args.output.with_suffix(".pending")
                pending.write_text(json.dumps(result, sort_keys=True, indent=2) + "\n")
                pending.replace(args.output)
                if row.get("failurePhase") == "reference-preflight":
                    print(f"BLOCKED: {row['failure']}", flush=True)
                    raise SystemExit(3)
                if row.get("failurePhase") in ("resource-guard", "observation"):
                    raise RuntimeError(f"{arm}: {row['failure']}")
                if "failure" in row:
                    print(f"{arm} FAIL admitted={row['agentClients']}/{row['requestedAgentClients']} "
                          f"reason={row['failure']}", flush=True)
                else:
                    print(f"{arm} PASS attach={sum(row['attachMs']):.1f} warm={row['warmP50Ms']:.1f}", flush=True)
    if guarded and any("failure" in row for row in result["observations"]):
        raise ValueError("one or more worktree observations failed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("corpus", choices=oracle.manifest()["corpora"])
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--go", type=scale.absolute_program, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--arms", nargs="+", choices=(*ARMS, *benchmark.STORE_ARMS, benchmark.ENGINE), default=list(ARMS))
    benchmark.engine_options(parser)
    parser.add_argument("--contexts", type=int, default=10)
    parser.add_argument("--repetitions", type=int, default=5)
    parser.add_argument("--rounds", type=int, default=8)
    parser.add_argument("--max-reference-load1", type=float,
                        help="wait for the one-minute host load to fall to this limit before each observation")
    parser.add_argument("--operation", choices=oracle.OPERATIONS, help="send only this operation in the warm phase")
    parser.add_argument("--cold-build-cache", action="store_true", help="seed downloaded modules and start with an empty Go build cache")
    parser.add_argument("--fd-limit", type=int, default=224)
    parser.add_argument("--start-fd-floor", type=int, default=50000)
    parser.add_argument("--stop-fd-floor", type=int, default=40000)
    parser.add_argument("--maximum-fd-drop", type=int, default=10000)
    parser.add_argument("--footprint-limit-gib", type=int, default=32)
    parser.add_argument("--runtime-parent", type=Path, default=Path("/private/tmp"))
    parser.add_argument("--worktree-state", choices=("identical", "diverged"), default="identical")
    parser.add_argument("--seed-clean-base", action="store_true",
                        help="attach and release one clean worktree before timing diverged worktrees")
    parser.add_argument("--trace-log", type=Path, help="preserve broker diagnostics for a non-timing investigation")
    parser.add_argument("--resume", action="store_true")
    args = parser.parse_args()
    if args.output.exists() != args.resume or min(args.repetitions, args.rounds, args.fd_limit) < 1:
        parser.error("select a new output (or --resume) and positive limits")
    if args.max_reference_load1 is not None and not (math.isfinite(args.max_reference_load1) and args.max_reference_load1 >= 0):
        parser.error("--max-reference-load1 must be nonnegative and finite")
    maximum = oracle.manifest()["comparison"]["initialWorktrees"]
    if not 1 <= args.contexts <= maximum:
        parser.error(f"context count must be between 1 and {maximum}")
    if len(args.arms) != len(set(args.arms)):
        parser.error("select unique arms")
    if args.operation and any(arm not in OPERATION_ARMS for arm in args.arms):
        parser.error("--operation requires single-query or direct gopls arms")
    if args.engine_single:
        benchmark.validate_single_schedule(parser, args, mac=True)
    elif args.engine_batch:
        if (args.corpus not in benchmark.INDEXED_CORPORA or set(args.arms) != {benchmark.INDEXED_BATCH, benchmark.SHARED}
                or args.worktree_state != "diverged" or args.seed_clean_base or args.cold_build_cache
                or (args.contexts, args.rounds, args.repetitions) != (10, 8, 5)
                or args.max_reference_load1 is None or args.trace_log):
            parser.error("--engine-batch requires the diverged Ptah or x/tools batch pair with warm caches and a load limit")
    elif args.max_reference_load1 is not None and not benchmark.reference_checks(args):
        parser.error("--max-reference-load1 requires an engine comparison or independent-gopls alone")
    if args.worktree_state == "diverged" and args.corpus not in oracle.ATTACH_EDITS:
        parser.error("diverged worktrees require a frozen edit plan")
    if args.seed_clean_base and args.worktree_state != "diverged":
        parser.error("--seed-clean-base requires --worktree-state=diverged")
    if args.cold_build_cache and args.seed_clean_base:
        parser.error("--cold-build-cache cannot run a warm-up checkout before the timed attachments")
    args.prepared = args.prepared.resolve()
    args.oracle = args.oracle.resolve()
    args.output = args.output.resolve()
    args.manifest = args.manifest.resolve()
    args.runtime_parent = args.runtime_parent.resolve()
    if args.trace_log:
        args.trace_log = args.trace_log.resolve()
    args.go = scale.resolve_go(args.go)
    args.mode = "ordinary"
    args.extended = True
    args.profiles = None
    args.timeout = 600
    resource.setrlimit(resource.RLIMIT_NOFILE, (args.fd_limit, args.fd_limit))
    evaluate(args)


if __name__ == "__main__":
    main()
