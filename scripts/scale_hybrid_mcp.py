#!/usr/bin/env python3
"""Compare opt-in hybrid MCP with lazy split MCP on linked x/tools worktrees."""

import argparse
import json
import os
import re
import resource
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from pathlib import Path

import scale
import scale_request_path as request_path
import shared_index_oracle as oracle
from scale_indexed_mcp import CONTEXT_META, ERROR_META, filesystem_evidence, service_state
from scale_shared_index import ProductTree
from scale_worktrees import failure


PROBE = """package goplsdbenchmark

type ReadConstraint interface { ~int; Read() int }

func HybridProbeRead[T ReadConstraint](value T) int { return value.Read() }
"""
FALLBACK = {"file": "goplsdbenchmark/probe.go", "anchor": "value.Read()",
            "token": "Read", "includeDeclaration": True}
ARMS = ("hybrid", "split")


def answers(args, env, runtime, root, indexed):
    expected = {}
    with scale.lsp(args, env, root, "independent", runtime, None) as peer:
        native = oracle.Native(peer, root, (), True)
        native.initialize()
        for label, query in (("indexed", indexed), ("fallback", FALLBACK)):
            _, point = oracle.query_point(root, query)
            result = native.query(query, point)
            for operation in (indexed["operations"] if label == "indexed" else ("references",)):
                locations = result[operation]
                if not locations:
                    raise ValueError(f"missing oracle result for {label} {operation}")
                selected = {oracle.location_path(item).relative_to(root).as_posix() for item in locations}
                expected[label, operation] = oracle.normalize(root, selected, locations)
    return expected


@contextmanager
def connect(args, env, runtime, root, tree, mode):
    command = [args.broker, "mcp", "--root", root, "--runtime-dir", runtime]
    if mode:
        command.append(mode)
    with scale.process(command, env, root, "mcp-launcher", tree) as process:
        peer = scale.Peer(process.stdout.fileno(), process.stdin.fileno(), args.timeout, lsp=False)
        peer.initialize(root)
        yield peer


def call(peer, name, arguments):
    result = peer.call("tools/call", {"name": name, "arguments": arguments})
    if result.get("isError"):
        code = result.get("_meta", {}).get(ERROR_META, {}).get("code", "unknown")
        print("MCP diagnostic:", result.get("content"), flush=True)
        raise ValueError(f"{name} failed: {code}")
    return result


def text(result):
    return "\n".join(block["text"] for block in result["content"] if block["type"] == "text")


class Agent:
    def __init__(self, args, env, runtime, root, tree, stack, arm, indexed, expected):
        self.root, self.arm, self.indexed, self.expected = root, arm, indexed, expected
        self.open_native = lambda: stack.enter_context(connect(args, env, runtime, root, tree, None))
        self.native = None
        flag = "--hybrid" if arm == "hybrid" else "--indexed"
        self.peer = stack.enter_context(connect(args, env, runtime, root, tree, flag))
        self.index_identity = None

    def native_peer(self):
        if self.arm == "hybrid":
            return self.peer
        if self.native is None:
            self.native = self.open_native()
        return self.native

    def query(self, label, operation):
        started = time.monotonic_ns()
        if label == "search":
            result = call(self.native_peer(), "go_search", {"query": "HybridProbeRead"})
            elapsed = request_path.millis(started)
            path = self.root / FALLBACK["file"]
            if not any("HybridProbeRead (" in line and f"`{path}`" in line for line in text(result).splitlines()):
                raise ValueError("native search failed checkout or symbol verification")
            return {"query": label, "operation": operation, "route": "native-mcp", "elapsedMs": elapsed}

        query = self.indexed if label == "indexed" else FALLBACK
        offset, _ = oracle.query_point(self.root, query)
        uri = (self.root / query["file"]).as_uri()
        expected = self.expected[label, operation]
        started = time.monotonic_ns()
        if self.arm == "split" and label == "fallback":
            path = self.root / FALLBACK["file"]
            result = call(self.native_peer(), "go_symbol_references", {"file": str(path), "symbol": "ReadConstraint.Read"})
            elapsed = request_path.millis(started)
            content = text(result)
            actual = sorted((Path(path).relative_to(self.root).as_posix(), int(line) - 1) for path, line in
                            re.findall(r"^Located in the file: (.+)\nThe reference is located on line (\d+),", content, re.M))
            if (actual != sorted((span[0], span[1]) for span in expected)
                    or not content.startswith(f"The object has {len(expected)} references.")):
                raise ValueError("split native references disagree with LSP")
            route = "native-mcp"
        else:
            tool = f"goplsd_{operation}" if self.arm == "hybrid" else f"goplsd_index_{operation}"
            arguments = {"uri": uri, "byteOffset": offset}
            if operation == "references":
                arguments["includeDeclaration"] = True
            result = call(self.peer, tool, arguments)
            elapsed = request_path.millis(started)
            response = result["structuredContent"]
            metadata = result["_meta"][CONTEXT_META]
            route = "shared-index" if label == "indexed" else "native-gopls"
            if (response["engine"] != route or metadata["fresh"] is not True
                    or bool(metadata.get("snapshot")) != (label == "indexed")):
                raise ValueError(f"{label} {operation} took {response['engine']}, expected {route}, "
                                 f"fresh={metadata['fresh']}, snapshot={bool(metadata.get('snapshot'))}")
            if label == "indexed":
                if response["coverage"] != "complete":
                    raise ValueError("indexed query did not claim complete coverage")
                identity = metadata["identity"]
                if self.index_identity is not None and self.index_identity != identity:
                    raise ValueError("unchanged workload changed index generation")
                self.index_identity = identity
            selected = {span[0] for span in expected}
            if oracle.normalize(self.root, selected, response["locations"]) != expected:
                raise ValueError(f"{label} {operation} disagrees with LSP")
        return {"query": label, "operation": operation, "route": route, "elapsedMs": elapsed,
                "locations": len(expected), "oracleSHA256": scale.semantic_digest(expected)}


def warm_agent(agent, number, rounds):
    samples = []
    for iteration in range(rounds):
        samples.append(agent.query("indexed", "definition"))
        samples.append(agent.query("indexed", "references"))
        if number == 0 and iteration % 4 == 0:
            samples.append(agent.query("fallback", "references"))
        if number == 0 and iteration % 4 == 2:
            samples.append(agent.query("search", "symbols"))
    return samples


def topology(args, runtime, env):
    state = service_state(args, runtime, env)
    manager = request_path.control(args, runtime, env, "status")["manager"]
    native = [context for context in manager["contexts"] if not context.get("indexed")]
    keys = ("indexedContexts", "mcpClients", "nativeBackends", "nativeSessions", "indexedProofAttempts",
            "indexedInventoryScans")
    return dict({key: state[key] for key in keys}, nativeContexts=len(native),
                nativeClients=sum(context["clients"] for context in native))


def isolated_home(env, runtime):
    home = runtime / "home"
    home.mkdir(mode=0o700)
    return dict(env, HOME=str(home), XDG_CACHE_HOME=str(home / ".cache"), GOPLSCACHE=str(home / ".cache" / "gopls"))


def cell(args, env, runtime, registration, roots, indexed, expected, row):
    with ProductTree(use_rss=args.memory_metric == "rss") as tree, tempfile.TemporaryFile() as log:
        try:
            with request_path.serve(args, runtime, env, log) as daemon:
                tree.add(daemon.pid, "broker")
                config = runtime / "project.json"
                profile = {"goos": "linux", "goarch": "amd64", "cgo": "0", "gowork": "off", "indexTests": True}
                scale.dump(config, {"root": str(registration), "discovery": "git", "profiles": {"default": profile}})
                request_path.control(args, runtime, env, "project", "add", "--config", config)
                with ExitStack() as stack:
                    clients = []
                    row["firstAnswers"] = []
                    for root in roots:
                        started = time.monotonic_ns()
                        agent = Agent(args, env, runtime, root, tree, stack, row["arm"], indexed, expected)
                        initialized = request_path.millis(started)
                        sample = agent.query("indexed", "definition")
                        row["firstAnswers"].append(dict(sample, initializeMs=initialized,
                                                         fromConnectMs=initialized + sample["elapsedMs"]))
                        clients.append(agent)
                    row["beforeNative"] = topology(args, runtime, env)
                    if (row["beforeNative"]["nativeSessions"] or row["beforeNative"]["indexedContexts"] != len(roots)
                            or len({agent.index_identity["contextId"] for agent in clients}) != len(roots)):
                        raise ValueError("indexed warmup did not preserve per-worktree topology")
                    row["firstNative"] = clients[0].query("fallback", "references")
                    row["initCPUSeconds"] = tree.cpu_seconds()
                    started = time.monotonic_ns()
                    with ThreadPoolExecutor(max_workers=len(clients)) as workers:
                        jobs = [workers.submit(warm_agent, agent, number, args.rounds)
                                for number, agent in enumerate(clients)]
                        row["warm"] = [job.result() for job in jobs]
                    row["warmWallMs"] = request_path.millis(started)
                    after = tree.cpu_seconds()
                    if after is None or row["initCPUSeconds"] is None:
                        raise ValueError("unstable CPU sample")
                    row["warmCPUSeconds"] = after - row["initCPUSeconds"]
                    row["throughWarmCPUSeconds"] = after
                    row["steady"] = []
                    for _ in range(5):
                        time.sleep(1)
                        row["steady"].append(tree.sample(memory=True))
                    row["retained"] = topology(args, runtime, env)
                    if (row["retained"]["nativeContexts"] != 1 or row["retained"]["nativeSessions"] != 1
                            or row["retained"]["nativeClients"] != int(row["arm"] == "split")):
                        raise ValueError("unexpected retained native lease or session count")
                row["afterDisconnect"] = topology(args, runtime, env)
        finally:
            steady = [sample[tree.memory_key] for sample in row.get("steady", ()) if sample[tree.memory_key] is not None]
            row["sampledPeakMemoryBytes"] = max((tree.peak or 0, *steady)) or None
            if "retained" not in row:
                log.seek(0)
                print(log.read()[-6000:].decode(errors="replace"), flush=True)


def run(args):
    manifest = json.loads((Path(__file__).resolve().parents[1] / "research/qualification/open-corpus.json").read_text())
    corpus = manifest["corpus"]
    env = scale.environment(args.source.parent, args.go, True)
    env.update(GOCACHE=scale.run(args.go, "env", "GOCACHE"), GOMODCACHE=scale.run(args.go, "env", "GOMODCACHE"),
               GOOS="linux", GOARCH="amd64", GOWORK="off", GOMAXPROCS="4", GOPACKAGESDRIVER="off")
    if scale.git(args.source, "rev-parse", "HEAD", env=env) != corpus["revision"]:
        raise ValueError("checkout is not the pinned public corpus")
    report = {"corpus": corpus["revision"], "probeSHA256": scale.semantic_digest(PROBE), "agents": args.agents,
              "rounds": args.rounds, "repetitions": args.repetitions, "profile": "linux/amd64, indexTests, GOWORK=off",
              "brokerSHA256": scale.digest(args.broker), "backendSHA256": scale.digest(args.backend),
              "backendManifestSHA256": scale.digest(args.manifest), "goVersion": scale.run(args.go, "version"),
              "goSHA256": scale.digest(args.go), "gomaxprocs": 4,
              "descriptorLimit": resource.getrlimit(resource.RLIMIT_NOFILE)[0], "memoryMetric": args.memory_metric,
              "goplsDiskCache": "fresh home per cell and oracle", "goBuildAndModuleCaches": "shared",
              "cells": []}
    for metric, file in (("cpuLimit", "cpu.max"), ("memoryLimitBytes", "memory.max")):
        path = Path("/sys/fs/cgroup") / file
        if path.is_file():
            report[metric] = path.read_text().strip()
    with (tempfile.TemporaryDirectory(prefix="hybrid-src-") as paths,
          tempfile.TemporaryDirectory(prefix="hybrid-run-") as sockets):
        sources = Path(paths).resolve()
        registration = sources / "main"
        scale.run("git", "-c", "advice.detachedHead=false", "clone", "--quiet", "--no-hardlinks",
                  args.source, registration, env=env)
        roots = [sources / f"w{number}" for number in range(args.agents)]
        for root in roots:
            scale.git(registration, "worktree", "add", "--quiet", "--detach", root, corpus["revision"], env=env)
            (root / FALLBACK["file"]).parent.mkdir()
            (root / FALLBACK["file"]).write_text(PROBE, encoding="utf-8")
        report["filesystem"] = filesystem_evidence(sources)
        indexed = corpus["queries"][0]
        socket_root = Path(sockets).resolve()
        expected = answers(args, isolated_home(env, socket_root), socket_root, roots[0], indexed)
        for repetition in range(args.repetitions):
            for arm in (ARMS if repetition % 2 == 0 else ARMS[::-1]):
                runtime = socket_root / f"{repetition}-{arm}"
                runtime.mkdir(mode=0o700)
                row = {"arm": arm, "repetition": repetition + 1}
                report["cells"].append(row)
                print(f"round {repetition + 1}: {arm}", flush=True)
                try:
                    cell(args, isolated_home(env, runtime), runtime,
                         registration, roots, indexed, expected, row)
                except scale.MEASUREMENT_ERRORS as exc:
                    row.update(failure(exc))
                    raise
                finally:
                    scale.dump(args.output, report)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--agents", type=int, default=3)
    parser.add_argument("--rounds", type=int, default=8)
    parser.add_argument("--repetitions", type=int, default=2)
    parser.add_argument("--memory-metric", choices=("pss", "rss"), default="pss",
                        help="use summed RSS when container policy denies reading smaps_rollup")
    args = parser.parse_args()
    if (os.uname().sysname, os.uname().machine) != ("Linux", "x86_64"):
        parser.error("requires the Linux amd64 product-tree sampler")
    if not 1 <= args.agents <= 3 or args.rounds < 1 or args.repetitions < 1 or args.output.exists():
        parser.error("select one to three agents, positive counts and a new output file")
    args.source = args.source.resolve()
    args.manifest = args.manifest.resolve()
    args.go = scale.resolve_go(args.go)
    args.timeout = 120
    args.mode = "ordinary"
    args.extended = False
    run(args)


if __name__ == "__main__":
    main()
