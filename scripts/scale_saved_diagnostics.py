#!/usr/bin/env python3
"""Measure the native cost of diagnostics after saves in a hybrid workload."""

import argparse
import json
import os
import re
import resource
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from pathlib import Path

import scale
import scale_request_path as request_path
import shared_index_oracle as oracle
from scale_agent_worktrees_darwin import ProductTree, descriptor_headroom, guard_product, system_record
from scale_hybrid_mcp import call, connect, isolated_home, text, topology


ARMS = ("navigation", "diagnostics")
STATES = ("syntax", "clean", "type", "clean", "import", "clean")
INITIAL_PHASE_SECONDS = 15
SAVE_PHASE_SECONDS = 6
PROBE = Path("goplsddiagnosticprobe/probe.go")
CORPUS = Path(__file__).resolve().parents[1] / "research/qualification/open-corpus.json"
CLEAN = "package goplsddiagnosticprobe\n\nfunc Value() int { return 1 }\n"
IMPORTED_CLEAN = ('package goplsddiagnosticprobe\n\nimport "go/token"\n\n'
                  'func Value() int { return int(token.Pos(1)) }\n')
EXPERIMENT_TOOL = "goplsd_experiment_file_diagnostics"


def variant(state, agent, use_import=False):
    clean = IMPORTED_CLEAN if use_import else CLEAN
    expression = "int(token.Pos(1))" if use_import else "1"
    if state == "syntax":
        marker = f"SyntaxWorktree{agent}"
        return clean.replace(f"return {expression}", f"return {expression} {marker}"), marker
    if state == "type":
        marker = f"UndefinedWorktree{agent}"
        replacement = f"{expression} + {marker}" if use_import else marker
        return clean.replace(f"return {expression}", f"return {replacement}"), marker
    if state == "import":
        marker = f"goplsd-probe-worktree{agent}"
        source = clean.replace("\n\n", f'\n\nimport _ "example.invalid/{marker}"\n\n', 1)
        return source, marker
    return clean, "No diagnostics"


def definition_oracle(args, env, runtime, root, query):
    _, point = oracle.query_point(root, query)
    with scale.lsp(args, env, root, "independent", runtime, None) as peer:
        native = oracle.Native(peer, root, (), True)
        native.initialize()
        locations = native.query(dict(query, operations=["definition"]), point)["definition"]
    selected = {oracle.location_path(item).relative_to(root).as_posix() for item in locations}
    if not selected:
        raise ValueError("empty navigation oracle")
    return selected, oracle.normalize(root, selected, locations)


def navigate(peer, root, query, expected):
    selected, locations = expected
    offset, _ = oracle.query_point(root, query)
    started = time.monotonic_ns()
    response = call(peer, "goplsd_definition", {"uri": (root / query["file"]).as_uri(), "byteOffset": offset})
    elapsed = request_path.millis(started)
    payload = response["structuredContent"]
    if payload["engine"] != "shared-index" or payload["coverage"] != "complete":
        raise ValueError(f"navigation used {payload['engine']} with {payload['coverage']} coverage")
    if oracle.normalize(root, selected, payload["locations"]) != locations:
        raise ValueError("indexed navigation disagreed with the native oracle")
    return elapsed


def diagnose(peer, path, state, agent, args, marker):
    if args.tool == EXPERIMENT_TOOL:
        return diagnose_candidate(peer, path, state, marker)
    started = time.monotonic_ns()
    arguments = {"file": str(path)} if args.tool == "go_file_diagnostics" else {"files": [str(path)]}
    result = call(peer, args.tool, arguments)
    elapsed = request_path.millis(started)
    output = text(result)
    foreign = [variant(case, other)[1] for case in ("syntax", "type", "import")
               for other in range(1, args.agents + 1) if other != agent]
    if marker not in output or any(item in output for item in foreign):
        raise ValueError(f"native diagnostics disagreed with the {state} fixture for agent {agent}")
    normalized = output.replace(path.as_uri(), PROBE.as_posix()).replace(str(path), PROBE.as_posix())
    spans = [list(span) for span in re.findall(r"^(\d+):(\d+)-(\d+):(\d+): \[([^\]]+)\]", output, re.MULTILINE)]
    return {"callMs": elapsed, "resultSHA256": scale.semantic_digest(normalized), "spans": spans}


def diagnose_candidate(peer, path, state, marker):
    started = time.monotonic_ns()
    result = call(peer, EXPERIMENT_TOOL, {"uri": path.as_uri()})
    elapsed = request_path.millis(started)
    body = result["structuredContent"]
    if body["engine"] != "shared-index" or body["coverage"] != "syntax-undefined-and-missing-import":
        raise ValueError(f"unexpected experimental diagnostics route for {state}")
    payload = body["result"]
    diagnostics = payload["diagnostics"]
    kind = {"syntax": "syntax", "type": "type", "import": "missing-import"}.get(state)
    if kind is None:
        if diagnostics:
            raise ValueError("the candidate reported a diagnostic after recovery")
    elif len(diagnostics) != 1 or diagnostics[0]["kind"] != kind or marker not in diagnostics[0]["message"]:
        raise ValueError(f"the candidate returned the wrong {state} diagnostic")
    if state in ("clean", "type") and payload["borrowedImports"] != 1:
        raise ValueError("the candidate did not borrow the selected dependency export")
    spans = []
    for diagnostic in diagnostics:
        span = diagnostic["span"]
        if span["File"] != PROBE.as_posix():
            raise ValueError("the candidate returned a diagnostic outside the requested file")
        spans.append([str(span[key]) for key in ("StartLine", "StartColumn", "EndLine", "EndColumn")] + ["Error"])
    return {"callMs": elapsed, "resultSHA256": scale.semantic_digest(payload),
            "spans": spans, "borrowedImports": payload["borrowedImports"],
            "compilerExports": payload["compilerExports"]}


def failed_request(stage, error, started):
    failure = {"stage": stage, "type": type(error).__name__, "elapsedMs": request_path.millis(started)}
    if match := re.fullmatch(r"[a-z0-9_]+ failed: ([a-z0-9_]+)", str(error)):
        failure["code"] = match[1]
    return failure


def edit(peer, diagnostic_peer, root, query, expected, state, agent, args):
    source, marker = variant(state, agent, args.candidate_broker is not None)
    path = root / PROBE
    started = time.monotonic_ns()
    path.write_text(source, encoding="utf-8")
    sample = {"agent": agent, "state": state}
    if diagnostic_peer is not None:
        try:
            sample["diagnostic"] = diagnose(diagnostic_peer, path, state, agent, args, marker)
        except scale.MEASUREMENT_ERRORS as exc:
            sample["failure"] = failed_request("diagnostics", exc, started)
            return sample
        sample["diagnostic"]["saveToAnswerMs"] = request_path.millis(started)
    if state == "clean":
        navigation_start = time.monotonic_ns()
        try:
            sample["navigationMs"] = navigate(peer, root, query, expected)
        except scale.MEASUREMENT_ERRORS as exc:
            sample["failure"] = failed_request("navigation", exc, navigation_start)
    return sample


def cpu_sample(tree):
    for _ in range(30):
        with tree.lock:
            roots = dict(tree.roots)
        row = tree.reader.sample(roots, memory=False)
        if row:
            native = sum(seconds for role, seconds in row["cpuOwnByIncarnation"].values() if role == "native-backend")
            return {"treeCPUSeconds": row["cpuSeconds"], "nativeSelfCPUSeconds": native}
        time.sleep(0.01)
    raise RuntimeError("could not sample product CPU")


def finish_phase(started, minimum_seconds):
    remaining = minimum_seconds - (time.monotonic_ns() - started) / 1e9
    time.sleep(max(0, remaining))
    return max(0, -remaining * 1_000)


def cell(args, env, runtime, registration, roots, query, expected, row):
    tree = ProductTree(args.backend)
    row["loadAverageBefore"] = os.getloadavg()
    free = descriptor_headroom()
    guard = {"stopFloor": 4_096, "maximumDrop": 3_072, "minSampledFree": free,
             "productFootprintLimitBytes": 3 * 2**30, "peakPerProcessFDs": 0,
             "validProductSamples": 0, "peakSampledProductFDs": 0, "peakSampledProductFootprintBytes": 0}
    if free < guard["stopFloor"] + guard["maximumDrop"]:
        raise RuntimeError("insufficient initial descriptor headroom")
    row["guard"] = guard
    stop = threading.Event()
    monitor = threading.Thread(target=guard_product, args=(tree, stop, guard, free, args.backend))
    monitor.start()
    try:
        with tempfile.TemporaryFile() as log, request_path.serve(args, runtime, env, log) as daemon, ExitStack() as stack:
            tree.add(daemon.pid, "broker")
            config = runtime / "project.json"
            profile = {"goos": "linux", "goarch": "amd64", "cgo": "0", "gowork": "off", "indexTests": True}
            split = args.tool == "go_file_diagnostics"
            profiles = {"default": profile}
            if split:
                profiles["diagnostics"] = dict(profile, settings={"mcpTools": {args.tool: True}})
            scale.dump(config, {"root": str(registration), "discovery": "git", "profiles": profiles})
            request_path.control(args, runtime, env, "project", "add", "--config", config)
            clients = [stack.enter_context(connect(args, env, runtime, root, tree, "--hybrid")) for root in roots]
            row["attachNavigationMs"] = [navigate(peer, root, query, expected)
                                         for peer, root in zip(clients, roots, strict=True)]
            row["beforeNative"] = topology(args, runtime, env)
            if row["beforeNative"]["nativeSessions"] or row["beforeNative"]["indexedContexts"] != len(roots):
                raise ValueError("unexpected initial hybrid topology")
            row["cpuBeforeNative"] = cpu_sample(tree)
            diagnostics = row["arm"] != "navigation"
            diagnostic_clients = [None] * len(roots)
            started = time.monotonic_ns()
            if diagnostics:
                row["firstDiagnostics"] = []
                for agent, (peer, root) in enumerate(zip(clients, roots, strict=True), 1):
                    opening = time.monotonic_ns()
                    if split:
                        peer = stack.enter_context(connect(args, env, runtime, root, tree, "--profile=diagnostics"))
                    diagnostic_clients[agent - 1] = peer
                    sample = diagnose(peer, root / PROBE, "clean", agent, args, "No diagnostics")
                    sample["fromConnectMs"] = request_path.millis(opening)
                    row["firstDiagnostics"].append(sample)
            row["firstPhaseOverrunMs"] = finish_phase(started, INITIAL_PHASE_SECONDS)
            row["cpuBeforeEdits"] = cpu_sample(tree)
            row["edits"] = []
            row["phaseOverrunMs"] = []
            started = time.monotonic_ns()
            with ThreadPoolExecutor(max_workers=len(roots)) as executor:
                for state in STATES:
                    phase = time.monotonic_ns()
                    jobs = [executor.submit(edit, peer, diagnostic_peer, root, query, expected, state, agent, args)
                            for agent, (peer, diagnostic_peer, root) in enumerate(zip(clients, diagnostic_clients, roots, strict=True), 1)]
                    samples = [job.result() for job in jobs]
                    row["edits"].extend(samples)
                    if any("failure" in sample for sample in samples):
                        row["failedPhase"] = state
                        try:
                            row["cpuAtFailure"] = cpu_sample(tree)
                            row["topologyAtFailure"] = topology(args, runtime, env)
                        except scale.MEASUREMENT_ERRORS as exc:
                            row["failureSample"] = type(exc).__name__
                        raise ValueError(f"saved-file phase failed: {state}")
                    row["phaseOverrunMs"].append(finish_phase(phase, SAVE_PHASE_SECONDS))
            row["editsWallMs"] = request_path.millis(started)
            row["cpuAfterEdits"] = cpu_sample(tree)
            row["beforeIdle"] = topology(args, runtime, env)
            native = diagnostics and args.tool != EXPERIMENT_TOOL
            if (row["beforeIdle"]["nativeSessions"] != len(roots) * native
                    or row["beforeIdle"]["nativeClients"] != len(roots) * native * split):
                raise ValueError("unexpected native session or client count after churn")
            row["idle"] = []
            for _ in range(5):
                time.sleep(1)
                sample = tree.read(True)
                sample.pop("pssBytes", None)
                row["idle"].append(sample)
            row["cpuAfterIdle"] = cpu_sample(tree)
        row["outcome"] = "verified"
    finally:
        stop.set()
        monitor.join()
        row["loadAverageAfter"] = os.getloadavg()


def run(args):
    corpus = json.loads(CORPUS.read_text())["corpus"]
    env = scale.environment(args.source.parent, args.go, True)
    env.update(GOCACHE=scale.run(args.go, "env", "GOCACHE"), GOMODCACHE=scale.run(args.go, "env", "GOMODCACHE"),
               GOOS="linux", GOARCH="amd64", GOWORK="off", GOMAXPROCS="2")
    if scale.git(args.source, "rev-parse", "HEAD", env=env) != corpus["revision"]:
        raise ValueError("checkout is not the pinned public corpus")
    report = {"corpus": corpus["revision"], "brokerSHA256": scale.digest(args.broker),
              "brokerBuild": scale.run(args.go, "version", "-m", args.broker).split("\n", 1)[1].splitlines()[-3:],
              "backendSHA256": scale.digest(args.backend), "backendManifestSHA256": scale.digest(args.manifest),
              "goVersion": scale.run(args.go, "version"), "goSHA256": scale.digest(args.go), "gomaxprocs": 2,
              "descriptorLimit": resource.getrlimit(resource.RLIMIT_NOFILE)[0], "machine": system_record(),
              "agents": args.agents, "repetitions": args.repetitions, "states": STATES,
              "tool": args.tool, "diagnosticConnection": "split" if args.tool == "go_file_diagnostics" else "hybrid",
              "initialPhaseSeconds": INITIAL_PHASE_SECONDS, "savePhaseSeconds": SAVE_PHASE_SECONDS,
              "freshNativeDiskCachePerCell": True, "profile": "linux/amd64, indexTests, GOWORK=off", "cells": []}
    arms = ARMS
    if args.candidate_broker:
        report["candidateBrokerSHA256"] = scale.digest(args.candidate_broker)
        arms = ("diagnostics", "candidate")
    with tempfile.TemporaryDirectory(prefix="gd-", dir="/private/tmp") as directory:
        temporary = Path(directory)
        registration = temporary / "main"
        scale.run("git", "clone", "--quiet", "--no-hardlinks", args.source, registration, env=env)
        roots = [temporary / f"w{number}" for number in range(args.agents)]
        for root in roots:
            scale.git(registration, "worktree", "add", "--quiet", "--detach", root, corpus["revision"], env=env)
            (root / PROBE).parent.mkdir()
            (root / PROBE).write_text(variant("clean", 1, args.candidate_broker is not None)[0], encoding="utf-8")
        oracle_runtime = temporary / "oracle"
        oracle_runtime.mkdir(mode=0o700)
        query = corpus["queries"][0]
        expected = definition_oracle(args, isolated_home(env, oracle_runtime), oracle_runtime, roots[0], query)
        if args.reverse_first:
            arms = arms[::-1]
        for repetition in range(args.repetitions):
            for arm in (arms if repetition % 2 == 0 else arms[::-1]):
                runtime = temporary / f"{repetition}-{arm}"
                runtime.mkdir(mode=0o700)
                clean = variant("clean", 1, args.candidate_broker is not None)[0]
                for root in roots:
                    path = root / PROBE
                    if path.read_text(encoding="utf-8") != clean:
                        path.write_text(clean, encoding="utf-8")
                row = {"arm": arm, "repetition": repetition + 1}
                report["cells"].append(row)
                print(f"round {repetition + 1}: {arm}", flush=True)
                try:
                    selected = args
                    if arm == "candidate":
                        selected = argparse.Namespace(**(vars(args) | {"broker": args.candidate_broker, "tool": EXPERIMENT_TOOL}))
                    cell(selected, isolated_home(env, runtime), runtime, registration, roots, query, expected, row)
                except KeyboardInterrupt as exc:
                    row.update(outcome="failed", failure=type(exc).__name__)
                    raise
                except scale.MEASUREMENT_ERRORS as exc:
                    row.update(outcome="failed", failure=type(exc).__name__)
                    if not args.candidate_broker:
                        raise
                finally:
                    scale.dump(args.output, report)
            if args.candidate_broker:
                first, second = report["cells"][-2:]
                if any(row["outcome"] != "verified" for row in (first, second)):
                    continue
                if [row["diagnostic"]["spans"] for row in first["edits"]] != [row["diagnostic"]["spans"] for row in second["edits"]]:
                    report["oracleMismatch"] = repetition + 1
                    scale.dump(args.output, report)
                    raise ValueError("the candidate and the native diagnostic ranges differed")
        if any(row["outcome"] != "verified" for row in report["cells"]):
            raise ValueError("one or more measurements failed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for flag in ("source", "manifest", "output"):
        parser.add_argument("--" + flag, type=Path, required=True)
    for flag in ("broker", "backend"):
        parser.add_argument("--" + flag, type=scale.absolute_program, required=True)
    parser.add_argument("--candidate-broker", type=scale.absolute_program)
    parser.add_argument("--go", default="go")
    parser.add_argument("--agents", type=int, choices=(1, 3), default=3)
    parser.add_argument("--repetitions", type=int, choices=(1, 2), default=2)
    parser.add_argument("--reverse-first", action="store_true", help="start with the second arm in the first pair")
    parser.add_argument("--tool", choices=("go_diagnostics", "go_file_diagnostics"), default="go_diagnostics")
    args = parser.parse_args()
    if (os.uname().sysname, os.uname().machine) != ("Darwin", "arm64"):
        parser.error("requires the Darwin ARM64 process-tree sampler")
    if args.output.exists() or resource.getrlimit(resource.RLIMIT_NOFILE)[0] > 512:
        parser.error("select a new output file and set the soft descriptor limit to 512 or fewer")
    if args.candidate_broker and args.tool != "go_file_diagnostics":
        parser.error("compare the candidate against the file-scoped native control")
    args.source = args.source.resolve()
    args.manifest = args.manifest.resolve()
    args.go = scale.resolve_go(args.go)
    args.timeout = 120
    args.extended = False
    args.mode = "ordinary"
    run(args)


if __name__ == "__main__":
    main()
