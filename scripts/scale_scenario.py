#!/usr/bin/env python3
"""Exercise broker worktree churn and compare fanout with explicit sequential calls."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import json
from pathlib import Path
import random
import shutil
import tempfile
import time

import scale


@contextmanager
def agent(args, env, runtime, root=None, multi=False):
    cmd = [args.broker, "mcp", "--runtime-dir", runtime]
    if multi:
        cmd.append("--multi")
    else:
        cmd.extend(["--root", root])
    with scale.process(cmd, env, runtime, "client", None) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=False)
        peer.initialize(runtime)
        yield peer


def tool(peer, name, args):
    result = peer.call("tools/call", {"name": name, "arguments": args})
    if result.get("isError", False):
        failure = result.get("_meta", {})
        raise ValueError(f"{name} failed: {failure!r}")
    return result


def text(result):
    return "".join(item.get("text", "") for item in result["content"])


def marker(peer, query, expected):
    result = text(tool(peer, "go_search", {"query": query}))
    if expected not in result:
        raise ValueError("search did not see the expected saved symbol")
    return result


def source(name):
    return f"package scale\n\nfunc {name}() int {{ return 1 }}\n"


def worktree(origin, root, name, env):
    scale.git(origin, "worktree", "add", "-q", "-b", name, str(root), env=env)
    (root / "scale.go").write_text(source("SiblingMarker"), encoding="utf-8")


def compare(peer, ids, variant):
    if variant == "fanout":
        result = tool(peer, "goplsd_search", {"contextIds": ids, "operation": "workspace_symbols", "query": "Marker"})
        report = result["structuredContent"]
        if not report["complete"] or [entry["contextId"] for entry in report["contexts"]] != ids:
            outcomes = [(entry["state"], entry.get("failure", {}).get("code")) for entry in report["contexts"]]
            raise ValueError(f"fanout missed a selected context: {outcomes}")
        return [text(entry["nativeResult"]) for entry in report["contexts"]]
    return [text(tool(peer, "goplsd_dispatch", {"contextId": context, "tool": "go_search", "arguments": {"query": "Marker"}})) for context in ids]


def select_ids(args, env, runtime, roots):
    value = json.loads(scale.run(args.broker, "context", "list", "--json", "--runtime-dir", runtime, env=env))
    selected = {item["root"]: item["contextId"] for item in value["result"]}
    return [selected[str(root)] for root in roots]


def isolated_return(results):
    own, sibling = results
    if "ScaleMarker" not in own or "SiblingMarker" in own or "SiblingMarker" not in sibling or "ScaleMarker" in sibling:
        raise ValueError("symbol search results mixed same-module worktrees")
    return ["ScaleMarker", "SiblingMarker"]


def compare_modes(args, env, main, child, generator, trials, record):
    for trial in range(trials):
        variants = ["sequential", "fanout"]
        generator.shuffle(variants)
        snapshots = {}
        for variant in variants:
            phase = "setup"
            try:
                with tempfile.TemporaryDirectory(prefix="gdcompare-") as directory:
                    runtime = Path(directory).resolve()
                    home = runtime / "home"
                    home.mkdir()
                    launch = dict(env, HOME=str(home))
                    with scale.session_mode(args, launch, "broker", runtime, [main, child], None):
                        ids = select_ids(args, launch, runtime, [main, child])
                        with agent(args, launch, runtime, multi=True) as peer:
                            for phase in ("cold_contexts", "retained_warm_contexts"):
                                started = time.monotonic_ns()
                                results = compare(peer, ids, variant)
                                elapsed = (time.monotonic_ns() - started) / 1e6
                                snapshots[variant, phase] = [scale.semantic_digest(value) for value in results]
                                record({"trial": trial, "mode": variant, "cacheState": phase, "ms": elapsed, "state": "complete",
                                        "semantic": isolated_return(results), "snapshot": snapshots[variant, phase]})
                            phase = "cleanup"
            except Exception as exc:
                record(dict(scale.observation_failure(exc), trial=trial, mode=variant, cacheState=phase))
                raise
        for phase in ("cold_contexts", "retained_warm_contexts"):
            if snapshots["fanout", phase] != snapshots["sequential", phase]:
                message = "fanout results differ from explicit sequential results"
                record({"trial": trial, "cacheState": phase, "state": "mismatch", "reason": message})
                raise ValueError(message)


def churn(args, env, origin, sandbox, record):
    runtime = sandbox / "run"
    runtime.mkdir(mode=0o700)
    origins = [origin]
    for index in range(4):
        idle = sandbox / f"idle{index}"
        idle.mkdir()
        (idle / "scale.go").write_text(source("IdleMarker"), encoding="utf-8")
        (idle / "go.mod").write_text(f"module example.com/idle{index}\n\ngo 1.26.11\n", encoding="utf-8")
        origins.append(idle)
    home = runtime / "home"
    home.mkdir()
    launch = dict(env, HOME=str(home))
    phase, index = "setup", None
    with record_churn_failures(record, lambda: (phase, index)), scale.session_mode(args, launch, "broker", runtime, origins, None):
        for index in range(2):
            phase = "worktree_churn"
            child = sandbox / f"churn{index}"
            started = time.monotonic_ns()
            worktree(origin, child, f"churn{index}", launch)
            scale.register(args, launch, runtime, child)
            with scale.lsp(args, launch, origin, "broker", runtime, None) as editor, agent(args, launch, runtime, origin) as main_agent, agent(args, launch, runtime, child) as child_agent:
                editor.initialize(origin)
                uri = (origin / "scale.go").as_uri()
                editor.send(method="textDocument/didOpen", params={"textDocument": {"uri": uri, "languageId": "go", "version": 1, "text": source("OverlayMarker")}})
                phase = "concurrent_editor_and_agents"
                seen = time.monotonic_ns()
                with ThreadPoolExecutor(max_workers=3) as group:
                    users = [
                        group.submit(marker, main_agent, "Marker", "ScaleMarker"),
                        group.submit(marker, child_agent, "Marker", "SiblingMarker"),
                        group.submit(scale.search, editor, origin, "OverlayMarker"),
                    ]
                    saved, sibling, overlay = [item.result() for item in users]
                    elapsed = (time.monotonic_ns() - seen) / 1e6
                if "OverlayMarker" in saved or "SiblingMarker" in saved or "ScaleMarker" in sibling:
                    raise ValueError("concurrent actor crossed its context")
                scale.prove(overlay, ["OverlayMarker", "scale.go"])
                status = json.loads(scale.run(args.broker, "status", "--json", "--runtime-dir", runtime, env=launch))["result"]
                if len(status["projects"]) <= status["manager"]["limits"]["maxContexts"] or len(status["manager"]["contexts"]) != 2:
                    raise ValueError("idle registrations or simultaneous context policy not exercised")
                record({"cacheState": phase, "cycle": index, "state": "complete", "ms": elapsed,
                        "registered": len(status["projects"]), "activeBudget": status["manager"]["limits"]["maxContexts"]})
                if index == 0:
                    phase = "changed_file"
                    current = origin / "scale.go"
                    before = current.stat()
                    current.write_text(source("OtherMarker"), encoding="utf-8")
                    after = current.stat()
                    if after.st_mtime_ns == before.st_mtime_ns:
                        raise ValueError("ordinary save did not advance the source modification time")
                    changed = time.monotonic_ns()
                    marker(main_agent, "Marker", "OtherMarker")
                    record({"cacheState": phase, "cycle": index, "state": "complete", "ms": (time.monotonic_ns() - changed) / 1e6,
                            "mtimeAdvanced": after.st_mtime_ns > before.st_mtime_ns})
                phase = "worktree_churn"
            status = json.loads(scale.run(args.broker, "project", "list", "--json", "--runtime-dir", runtime, env=launch))["result"]
            child_reg = next(item for item in status if item["root"] == str(child))
            scale.run(args.broker, "project", "remove", "--runtime-dir", runtime, "--id", child_reg["id"], "--revision", str(child_reg["revision"]), env=launch)
            scale.git(origin, "worktree", "remove", "--force", str(child), env=launch)
            (origin / "scale.go").write_text(scale.SMALL_SOURCE, encoding="utf-8")
            record({"cacheState": phase, "cycle": index, "state": "complete", "ms": (time.monotonic_ns() - started) / 1e6})
        phase = "cleanup"


@contextmanager
def record_churn_failures(record, current):
    try:
        yield
    except Exception as exc:
        phase, index = current()
        record(dict(scale.observation_failure(exc), cacheState=phase, cycle=index))
        raise


def evaluate(args):
    root = args.directory.resolve()
    env = scale.environment(root, args.go, offline=True)
    generator = random.Random(args.seed)
    report = {"format": 1, "host": scale.host_info(), "seed": args.seed, "backendSHA256": scale.digest(args.backend),
              "managerSHA256": scale.digest(args.broker), "goVersion": scale.run(args.go, "version", env=env),
              "fanout": [], "churn": []}
    scale.dump(args.output, report)

    def record(series, observation):
        report[series].append(observation)
        scale.dump(args.output, report)

    with tempfile.TemporaryDirectory(prefix="gds-") as directory:
        sandbox = Path(directory).resolve()
        origin = Path(shutil.copytree(root / "small", sandbox / "primary"))
        child = sandbox / "other"
        worktree(origin, child, "representative", env)
        compare_modes(args, env, origin, child, generator, args.trials, lambda row: record("fanout", row))
        scale.git(origin, "worktree", "remove", "--force", str(child), env=env)
        churn(args, env, origin, sandbox, lambda row: record("churn", row))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--go", type=scale.absolute_program, default=scale.absolute_program("go"))
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=30)
    parser.add_argument("--seed", type=int, default=8675309)
    parser.add_argument("--trials", type=int, default=3)
    args = parser.parse_args()
    if args.output.exists() or not 1 <= args.trials <= 20:
        parser.error("select a new output file and 1–20 trials")
    args.go = scale.resolve_go(args.go)
    evaluate(args)


if __name__ == "__main__":
    main()
