#!/usr/bin/env python3
"""Compare editor lookups through the native session with the shared-index floor.

The native arm attaches one editor through goplsd and times its definition and
references requests. The index arm keeps the same editor attached and times the
same probes through an indexed MCP session on the same checkout. Any editor
fast path would answer from that index, so its latency and memory cannot be
lower than the index arm's. See docs/editor-index-fast-path.md.
"""

import argparse
from contextlib import nullcontext
import json
import os
from pathlib import Path
import statistics
import tempfile
import threading
import time

import scale
import scale_indexed_mcp as mcp
import scale_shared_index as shared
import scale_worktrees
import shared_index_oracle as oracle

NATIVE = "editor-native"
INDEX = "editor-plus-index"
ARMS = (NATIVE, INDEX)
OPERATIONS = oracle.OPERATIONS
CONDITIONS = ("warm", "after-save")
SAVE_VARIANT = "body"
# The thresholds below were committed with docs/editor-index-fast-path.md
# before any measurement. Changing them needs a new experiment.
MEDIAN_RATIO = 0.70
MEMORY_RATIO = 1.25


class Tree:
    """Sample the product process tree: PSS on Linux, physical footprint on Darwin."""

    def __init__(self):
        self.linux = Path("/proc/self/stat").exists()
        self.inner = shared.ProductTree() if self.linux else None
        self.darwin = None
        if not self.linux:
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

    def cpu_seconds(self):
        return self.sample()["cpuSeconds"]

    def sample(self):
        for _ in range(10):
            if self.inner:
                memory = self.inner.sample(memory=True)["pssBytes"]
                cpu = self.inner.cpu_seconds()
            else:
                with self.lock:
                    roots = dict(self.roots)
                memory_sample = self.darwin.sample(roots, memory=True)
                cpu_sample = self.darwin.sample(roots, memory=False)
                memory = memory_sample and memory_sample["physicalFootprintBytes"]
                cpu = cpu_sample and cpu_sample["cpuSeconds"]
            if memory is not None and cpu is not None:
                return {"memoryBytes": memory, "cpuSeconds": cpu}
            time.sleep(.1)
        raise ValueError("the product process tree could not be sampled")


def open_saved(peer, probes):
    """Open each probe file with its saved text, as an editor showing it would."""
    opened = set()
    for probe in probes:
        path = probe.root / probe.query["file"]
        if path in opened:
            continue
        opened.add(path)
        peer.send(method="textDocument/didOpen", params={"textDocument": {
            "uri": path.as_uri(), "languageId": "go", "version": 1,
            "text": path.read_text(encoding="utf-8"),
        }})


def timed(client, probe):
    row = mcp.observe_query(client, probe)
    return {operation: row["operationMs"][operation] for operation in OPERATIONS}


def after_save(root, fixture, expected, editor, client):
    """Write a verified body edit, notify the editor, and time the next lookup.

    The corpus edit does not change the probe answers, so freshness is proved
    by provenance instead: the index must answer from a newer generation, and
    the editor's native session orders the change notification before the
    request on the same connection.
    """
    mutations = fixture["variants"][SAVE_VARIANT]
    previous = client.identity if isinstance(client, mcp.IndexedMCP) else None
    for mutation in mutations:
        oracle.replace(root, mutation)
    written = time.monotonic_ns()
    # The editor watches files in both arms; only the measured client differs.
    editor.peer.send(method="workspace/didChangeWatchedFiles", params={"changes": [
        {"uri": (root / mutation["file"]).as_uri(), "type": 2} for mutation in mutations
    ]})
    if previous:
        client.identity = None
    probe = shared.probes(root, fixture, expected[SAVE_VARIANT])[0]
    mcp.observe_query(client, probe)
    elapsed = scale_worktrees.ms(written)
    if previous:
        current = client.identity
        if current["contextId"] != previous["contextId"] or int(current["generation"]) <= int(previous["generation"]):
            raise ValueError("the index answered from a generation older than the saved edit")
    return {"firstAfterSaveMs": elapsed}


def run_cell(args, arm, fixture, expected):
    # Keep the prefix short. Darwin's temporary directory is long, and the
    # supervisor refuses a backend socket path (runtime/epoch-*/lsp.sock) over
    # 100 bytes with invalid_configuration when the editor attaches.
    with tempfile.TemporaryDirectory(prefix="ei-") as directory:
        # The service refuses symlinked runtime ancestors, such as Darwin's /var.
        runtime = Path(directory).resolve(strict=True)
        env = oracle.environment(runtime, args.go, runtime)
        shared.seed_caches(args.prepared, runtime)
        checkout = runtime / "checkout"
        scale.run("git", "-c", "advice.detachedHead=false", "clone", "-q", "--no-local",
                  args.prepared / "repository", checkout, env=env, timeout=args.timeout)
        probes = shared.probes(checkout, fixture, expected["identical"])
        row = {"arm": arm}
        with Tree() as tree, mcp.product(args, env, runtime, mcp.INDEXED, tree, checkout):
            with scale.lsp(args, env, checkout, "broker", runtime, tree, stderr_path=args.editor_log) as peer:
                handshake, ready = peer.initialize(checkout)
                row["editor"] = {"initializeMs": handshake, "workspaceReadyMs": ready}
                open_saved(peer, probes)
                editor = oracle.Native(peer, checkout, ())
                for probe in probes:
                    timed(editor, probe)
                agent = (mcp.agent(args, env, runtime, mcp.INDEXED, checkout, tree)
                         if arm == INDEX else nullcontext(None))
                with agent as index:
                    if index:
                        started = time.monotonic_ns()
                        index.initialize()
                        for probe in probes:
                            timed(index, probe)
                        row["indexAttachMs"] = scale_worktrees.ms(started)
                    client = index or editor
                    before = tree.sample()
                    row["warm"] = [{"probe": number, **timed(client, probe)}
                                   for _ in range(args.queries) for number, probe in enumerate(probes)]
                    after = tree.sample()
                    row["cpuSeconds"] = after["cpuSeconds"] - before["cpuSeconds"]
                    if args.memory_settle_seconds:
                        time.sleep(args.memory_settle_seconds)
                    samples = []
                    for number in range(5):
                        if number:
                            time.sleep(1)
                        samples.append(tree.sample()["memoryBytes"])
                    row["memoryBytes"] = statistics.median(samples)
                    row["memorySamples"] = samples
                    row["afterSave"] = after_save(checkout, fixture, expected, editor, client)
        return row


def percentile(values, fraction):
    ordered = sorted(values)
    if not ordered:
        raise ValueError("no samples")
    index = min(len(ordered) - 1, max(0, round(fraction * (len(ordered) - 1))))
    return ordered[index]


def summarize(result):
    """Reduce raw cells to per-arm statistics and the pre-registered verdict."""
    cells = result["cells"]
    if not cells or any(cell.get("failure") for cell in cells):
        raise ValueError("incomplete measurement")
    arms = {}
    for arm in ARMS:
        rows = [cell for cell in cells if cell["arm"] == arm]
        if len(rows) != result["rounds"]:
            raise ValueError(f"{arm} lacks rounds")
        latency = {}
        for operation in OPERATIONS:
            values = [sample[operation] for cell in rows for sample in cell["warm"]]
            latency[f"warm {operation}"] = {"median": statistics.median(values), "p95": percentile(values, .95),
                                            "samples": len(values)}
        saves = [cell["afterSave"]["firstAfterSaveMs"] for cell in rows]
        latency["after-save"] = {"median": statistics.median(saves), "p95": percentile(saves, .95),
                                 "samples": len(saves)}
        arms[arm] = {"latencyMs": latency,
                     "memoryBytes": statistics.median(cell["memoryBytes"] for cell in rows),
                     "cpuSeconds": statistics.median(cell["cpuSeconds"] for cell in rows)}
    native, index = arms[NATIVE], arms[INDEX]
    latency_pass = {}
    for key, values in native["latencyMs"].items():
        candidate = index["latencyMs"][key]
        latency_pass[key] = (candidate["median"] <= MEDIAN_RATIO * values["median"]
                             and candidate["p95"] <= values["p95"])
    criteria = {
        # Every observation was verified against the independent oracle.
        "answersMatchOracle": True,
        "latency": latency_pass,
        "memory": index["memoryBytes"] <= MEMORY_RATIO * native["memoryBytes"],
        "cpu": index["cpuSeconds"] <= native["cpuSeconds"],
    }
    go = criteria["memory"] and criteria["cpu"] and all(latency_pass.values())
    return {"platform": result["platform"], "rounds": result["rounds"], "arms": arms,
            "criteria": criteria, "verdict": "GO" if go else "NO-GO"}


def measure(args):
    prepared = oracle.verify_prepared(args.prepared, args.corpus)
    expected = json.loads(args.oracle.read_text(encoding="utf-8"))
    tools = oracle.validate_tools(args, exact=False, expected=expected["tools"])
    if expected["tools"] != tools or expected["corpus"] != args.corpus \
            or expected["manifestSHA256"] != prepared["manifestSHA256"]:
        raise ValueError("fixture, oracle, and measured tools must match")
    fixture = oracle.query_fixture(args.corpus)
    answers = expected["variants"]
    if SAVE_VARIANT not in fixture["variants"] or SAVE_VARIANT not in answers:
        raise ValueError("the corpus lacks a verified body edit")
    result = {"format": 1, "fixture": prepared, "tools": tools, "brokerSHA256": scale.digest(args.broker),
              "backendManifestSHA256": scale.digest(args.manifest), "harnessSHA256": scale.digest(Path(__file__)),
              "oracleSHA256": scale.digest(args.oracle),
              "platform": {"os": os.uname().sysname, "arch": os.uname().machine},
              "rounds": args.rounds, "queriesPerProbe": args.queries, "cells": []}
    for round_number in range(args.rounds):
        # Alternate the first arm so warm-up and host drift fall on both arms.
        order = ARMS if round_number % 2 == 0 else tuple(reversed(ARMS))
        for arm in order:
            started = time.monotonic_ns()
            cell = run_cell(args, arm, fixture, answers)
            cell.update(round=round_number + 1, elapsedMs=scale_worktrees.ms(started))
            result["cells"].append(cell)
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
    run.add_argument("--queries", type=int, default=20, help="warm queries per probe and cell")
    run.add_argument("--memory-settle-seconds", type=float, default=3)
    run.add_argument("--timeout", type=int, default=600)
    run.add_argument("--editor-log", type=Path, help="keep the editor launcher's stderr in this private file")
    run.add_argument("--service-log", type=Path, help="keep the service log of a one-round diagnosis in a new private file")
    report = commands.add_parser("report")
    report.add_argument("raw", type=Path)
    args = parser.parse_args()
    if args.command == "report":
        print(json.dumps(summarize(json.loads(args.raw.read_text(encoding="utf-8"))), indent=2))
        return
    if args.output.exists():
        parser.error("--output already exists")
    if args.rounds < 2 or args.rounds % 2:
        parser.error("--rounds must be even and at least 2, so both arms lead equally often")
    args.go = scale.resolve_go(args.go)
    args.extended = False
    args.mode = "editor-index"
    args.trace_log = args.service_log
    if args.service_log and args.rounds != 2:
        parser.error("--service-log records one diagnostic pair of cells")
    args.workspace = False
    args.index_tests = False
    args.smoke = False
    measure(args)
    print(json.dumps(summarize(json.loads(args.output.read_text(encoding="utf-8"))), indent=2))


if __name__ == "__main__":
    main()
