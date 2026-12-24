#!/usr/bin/env python3
"""Measure saved and attached MCP, editor reconnect, and warm retention on Linux."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
import json
import os
from pathlib import Path
import random
import re
import subprocess
import tempfile
import time

import scale
import scale_scenario
import scale_worktrees

META = "go-extras.github.io/goplsd/context"


def millis(start):
    return (time.monotonic_ns() - start) / 1e6


def control(args, runtime, env, *words):
    return json.loads(scale.run(args.broker, *words, "--runtime-dir", runtime, "--json", env=env,
                                timeout=args.timeout))["result"]


def serve_command(args, runtime, *, inventory_bytes=None):
    """Select the same backend for normal starts and expected startup refusals."""
    command = [args.broker, "serve", "--runtime-dir", runtime, "--config-dir", runtime / "config"]
    no_store = getattr(args, "no_artifact_store", False)
    if getattr(args, "engine", False):
        # The shared engine candidate of #341 runs in the broker process.
        command.extend(("--engine", "--share-packages", "--go", args.go))
        no_store = no_store or getattr(args, "engine_batch", False) or getattr(args, "engine_single", None) == "off"
    else:
        command.extend(("--backend", args.backend, "--backend-manifest", args.manifest, "--go", args.go))
    if inventory_bytes is not None:
        command.extend(("--max-inventory-bytes", str(inventory_bytes)))
    if startup := getattr(args, "service_initialization_timeout", None):
        command.extend(("--initialization-timeout", f"{startup}s"))
    if timeout := getattr(args, "service_request_timeout", None):
        command.extend(("--request-timeout", f"{timeout}s"))
    if idle := getattr(args, "service_idle_ttl", None):
        command.extend(("--idle-ttl", f"{idle}s"))
    if store := getattr(args, "artifact_store", None):
        command.extend(("--experimental-artifact-store", store))
    if no_store:
        command.append("--no-artifact-store")
    if getattr(args, "extended", False):
        command.extend(("--max-contexts", "24", "--max-initializing", "6"))
    return command


@contextmanager
def serve(args, runtime, env, log, *, inventory_bytes=None):
    command = serve_command(args, runtime, inventory_bytes=inventory_bytes)
    if args.mode == "syscalls":
        command = ["strace", "-f", "-ttt", "-qq", "-e", "trace=execve", "-o", runtime / "exec.log", "--", *command]
    service = subprocess.Popen(command, env=env, cwd=runtime if runtime.exists() else runtime.parent, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                               stderr=log, start_new_session=True)
    try:
        scale.wait_for_socket(runtime / "broker.sock", service, args.timeout)
        yield service
    finally:
        try:
            if service.poll() is None:
                try:
                    control(args, runtime, env, "shutdown")
                except scale.MEASUREMENT_ERRORS:
                    try:
                        scale.stop_process(service)
                    except (PermissionError, ProcessLookupError):
                        pass
        finally:
            try:
                service.wait(timeout=30)
            except subprocess.TimeoutExpired:
                try:
                    service.kill()
                except PermissionError:
                    raise RuntimeError("broker shutdown was denied") from None
                try:
                    service.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    raise RuntimeError("broker did not exit after SIGKILL") from None


@contextmanager
def connect(args, runtime, env, root=None, handle=None):
    command = [args.broker, "mcp", "--runtime-dir", runtime]
    command.extend(("--editor-session", handle) if handle else ("--root", root))
    started = time.monotonic_ns()
    with scale.process(command, env, runtime, "client", None) as child:
        peer = scale.Peer(child.stdout.fileno(), child.stdin.fileno(), args.timeout, lsp=False)
        peer.initialize(runtime)
        yield peer, millis(started)


def semantic(peer, expected, forbidden=(), query="Probe"):
    start = time.monotonic_ns()
    result = scale_scenario.tool(peer, "go_search", {"query": query})
    value = scale_scenario.text(result)
    if expected not in value or any(name in value for name in forbidden):
        raise ValueError("semantic mismatch against fixture")
    meta = result.get("_meta", {}).get(META, {})
    # Report stable counters only. Epoch numbers and root/document IDs are private.
    return {"ms": millis(start), "generation": meta.get("generation", meta.get("identity", {}).get("generation")),
            "sequence": meta.get("sequence")}


def snapshot(args, runtime, env):
    result = control(args, runtime, env, "status")
    state = result["manager"]
    contexts = state.get("contexts") or []
    backends = result.get("backendProcesses") or []
    roles = {name: name for name in ("goplsd", "gopls", "go", "compile", "cgo", "gcc", "asm", "link")}
    # Linux comm truncates the filenames of both research executables.
    roles[args.broker.name[:15]] = "goplsd"
    roles[args.backend.name[:15]] = "gopls"
    processes = []
    for path in Path("/proc").iterdir():
        try:
            if not path.name.isdecimal() or (name := (path / "comm").read_text().strip()) not in roles:
                continue
            memory = {}
            for line in (path / "smaps_rollup").read_text().splitlines():
                if line.startswith(("Rss:", "Pss:")):
                    field, size, _ = line.split()
                    memory[field[:-1].lower() + "Bytes"] = int(size) * 1024
            io = {key.rstrip(":"): int(value) for key, value in
                  (line.split() for line in (path / "io").read_text().splitlines())}
            extra = {key[:-1]: int(line.split()[1]) for line in (path / "status").read_text().splitlines()
                     if (key := line.split(maxsplit=1)[0] if line.strip() else "") == "Threads:"}
            processes.append(dict(memory, role=roles[name], descriptors=len(list((path / "fd").iterdir())),
                                  readBytes=io["read_bytes"], logicalReadBytes=io["rchar"], **extra))
        except (OSError, KeyError, ValueError):
            continue
    return {"contextStates": dict(Counter(item["state"] for item in contexts)),
            "editorSessions": len(result.get("editors") or []), "backendProcesses": len(backends),
            "nativeSessions": sum(item.get("sessions", 0) for item in backends),
            "mcpClients": sum(item["clients"] for item in contexts),
            "inventoryBytes": sum(item["inventoryBytes"] for item in contexts),
            "inventoryFiles": sum(item["inventoryFiles"] for item in contexts),
            "cgroupCPUSeconds": scale_worktrees.counters("cpu.stat")["usage_usec"] / 1e6,
            "processes": processes}


def create_module(path, name):
    path.mkdir(parents=True)
    (path / "go.mod").write_text(f"module example.com/{name.lower()}\n\ngo 1.26.11\n", encoding="utf-8")
    (path / "probe.go").write_text(f"package fixture\nfunc {name}Probe() int {{ return 1 }}\n", encoding="utf-8")
    return path


def attach_cell(args, runtime, env, targets, samples, generator):
    with ExitStack() as sessions:
        opens, clients, loads = [], [], []
        for root, expected in targets:
            try:
                peer, elapsed = sessions.enter_context(connect(args, runtime, env, root=root))
                opens.append({"ms": elapsed})
                clients.append((peer, expected))
            except scale.MEASUREMENT_ERRORS as exc:
                opens.append({"failure": type(exc).__name__})
        with ThreadPoolExecutor(max_workers=min(8, max(1, len(clients)))) as pool:
            for _ in range(samples):
                actors = clients.copy()
                generator.shuffle(actors)
                for answer in pool.map(lambda actor: measured_semantic(*actor), actors):
                    loads.append(answer)
        return {"requestedClients": len(targets), "connected": len(clients), "connect": opens, "queries": loads,
                "resources": snapshot(args, runtime, env)}


def measured_semantic(peer, expected):
    try:
        return semantic(peer, expected)
    except scale.MEASUREMENT_ERRORS as exc:
        return {"failure": type(exc).__name__}


def launch_editor(args, env, runtime, root, marker, relative=Path("probe.go"), text=None):
    @contextmanager
    def opened():
        start = time.monotonic_ns()
        with scale.lsp(args, env, root, "broker", runtime, None) as editor:
            init, ready = editor.initialize(root)
            if text is None:
                content = f"package fixture\nfunc {marker}() int {{ return 1 }}\n"
            else:
                content = text
            editor.send(method="textDocument/didOpen", params={"textDocument": {
                "uri": (root / relative).as_uri(), "languageId": "go", "version": 1,
                "text": content}})
            scale.prove(scale.search(editor, root, marker), [marker, relative.name])
            infos = control(args, runtime, env, "editor", "list")
            if isinstance(infos, dict):
                infos = infos.get("editors", [])
            if len(infos) != 1:
                raise ValueError("expected one owned editor handle")
            yield editor, infos[0]["handle"], {"initializeMs": init, "loadMs": ready, "validatedMs": millis(start)}
    return opened()


def save_probe(peer, path, marker, preserve_mtime, package="fixture", query="Probe"):
    before = path.stat()
    start = time.monotonic_ns()
    path.write_text(f"package {package}\nfunc {marker}() int {{ return 1 }}\n", encoding="utf-8")
    if preserve_mtime:
        os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))
        if before.st_size != path.stat().st_size or before.st_mtime_ns != path.stat().st_mtime_ns:
            raise ValueError("equal-size and mtime control changed file metadata")
    row = semantic(peer, marker, query=query)
    return dict(row, saveToCorrectMs=millis(start), preservedSizeAndMtime=preserve_mtime)


def measure_saves(args, peer, path, record):
    record("ordinary_save", lambda: save_probe(peer, path, "SaveProbe", False))
    if args.include_same_stat:
        record("same_size_mtime_save", lambda: save_probe(peer, path, "DiskProbe", True))
        return
    # The optional same-stat control used to restore the baseline fixture as a
    # side effect. Keep later reconnect/editor phases independent of that
    # research-only flag and wait until the ordinary supported save is visible.
    save_probe(peer, path, "DiskProbe", False)


def request_suite(args, runtime, env, roots, record):
    main = roots[0]
    generator = random.Random(args.seed)
    # Alternate repeated client families while keeping each phase observable.
    for count in (1, 5):
        items = [("same_checkout_agents", [(main, "DiskProbe")] * count),
                 ("independent_projects", [(root, f"Other{n:02}Probe") for n, root in enumerate(roots[1:count + 1])])]
        generator.shuffle(items)
        for name, targets in items:
            record(name, lambda: attach_cell(args, runtime, env, targets, args.rounds, generator))
    if args.extended:
        targets = [(root, f"Other{n:02}Probe") for n, root in enumerate(roots[1:21])]
        record("independent_projects", lambda: attach_cell(args, runtime, env, targets, args.rounds, generator))
    with connect(args, runtime, env, root=main) as (peer, _):
        record("warm_request", lambda: {"queries": [semantic(peer, "DiskProbe") for _ in range(args.rounds * 5)]})
        measure_saves(args, peer, main / "probe.go", record)

    def reconnect():
        rows = []
        for _ in range(args.rounds):
            start = time.monotonic_ns()
            with connect(args, runtime, env, root=main) as (peer, ready):
                query = semantic(peer, "DiskProbe")
            rows.append({"initializeMs": ready, "query": query, "cycleMs": millis(start)})
        return {"samples": rows, "resources": snapshot(args, runtime, env)}

    record("agent_reconnect", reconnect)

    def combined():
        with launch_editor(args, env, runtime, main, "OverlayProbe") as (editor, handle, started):
            with connect(args, runtime, env, root=main) as (disk, disk_ms), connect(args, runtime, env, handle=handle) as (attached, attach_ms):
                rows = []
                with ThreadPoolExecutor(max_workers=2) as pool:
                    for _ in range(args.rounds):
                        saved = pool.submit(semantic, disk, "DiskProbe", ["OverlayProbe"])
                        unsaved = pool.submit(semantic, attached, "OverlayProbe", ["DiskProbe"])
                        rows.append({"saved": saved.result(), "overlay": unsaved.result()})
                return {"editor": started, "savedConnectMs": disk_ms, "attachedConnectMs": attach_ms,
                        "queries": rows, "resources": snapshot(args, runtime, env)}

    record("editor_and_agents", combined)
    def reopen():
        with launch_editor(args, env, runtime, main, "ReopenProbe") as (editor, _, started):
            symbols = scale.search(editor, main, "OverlayProbe")
            if any(symbol[0] == "OverlayProbe" for symbol in symbols):
                raise ValueError("reopened editor retained a previous session overlay")
            return started

    record("editor_reconnect", reopen)

    def configuration_change():
        with connect(args, runtime, env, root=main) as (old, _):
            start = time.monotonic_ns()
            with (main / "go.mod").open("a", encoding="utf-8") as module:
                module.write("\n// A new workspace declaration revision.\n")
            try:
                result = old.call("tools/call", {"name": "go_search", "arguments": {"query": "Probe"}})
                refused = bool(result.get("isError"))
            except (EOFError, BrokenPipeError):
                refused = True
            if not refused:
                raise ValueError("previous context accepted a changed workspace declaration")
            with connect(args, runtime, env, root=main) as (fresh, _):
                semantic(fresh, "DiskProbe")
            return {"previousBindingRefused": refused, "saveToCorrectMs": millis(start)}

    record("configuration_change", configuration_change)


def idle_suite(args, runtime, env, roots, record):
    main, second = roots[:2]
    with connect(args, runtime, env, root=second) as (peer, _):
        semantic(peer, "Other00Probe")
    with connect(args, runtime, env, root=main) as (peer, _):
        semantic(peer, "DiskProbe")
        start = time.monotonic()
        for at in range(0, args.idle_seconds + 1, 30):
            time.sleep(max(0, start + at - time.monotonic()))
            record("idle", lambda: {"seconds": at, **snapshot(args, runtime, env)})
        record("after_idle", lambda: semantic(peer, "DiskProbe"))


def capacity_suite(args, runtime, env, roots, record):
    def attempt():
        targets = [(root, f"Other{n:02}Probe") for n, root in enumerate(roots[1:])]
        row = attach_cell(args, runtime, env, targets, args.rounds, random.Random(args.seed))
        row["expectedConnected"] = len(targets) if args.extended else 8
        row["refused"] = row["requestedClients"] - row["connected"]
        return row

    record("capacity", attempt)


def residency_suite(args, runtime, env, main, record):
    def observations():
        time.sleep(3)
        samples = []
        for _ in range(5):
            samples.append(snapshot(args, runtime, env))
            time.sleep(1)
        return {"snapshots": samples}

    with connect(args, runtime, env, root=main) as (first, _):
        semantic(first, "DiskProbe")
        record("one_same_checkout_agent", observations)
        with ExitStack() as additional:
            for _ in range(4):
                peer, _ = additional.enter_context(connect(args, runtime, env, root=main))
                semantic(peer, "DiskProbe")
            record("five_same_checkout_agents", observations)
        record("four_agents_disconnected", observations)


def large_suite(args, runtime, env, root, record):
    package_dir = root / args.probe_package_dir
    if not package_dir.is_dir():
        raise ValueError("probe package directory is absent")
    file = package_dir / "zz_goplsd_perf_probe.go"
    query = "GoplsdPerfProbe"
    marker = query + "0000"
    file.write_text(f"package {args.probe_package_name}\nfunc {marker}() int {{ return 1 }}\n", encoding="utf-8")
    with ExitStack() as clients:
        peers = []

        def cold():
            peer, initialization = clients.enter_context(connect(args, runtime, env, root=root))
            peers.append(peer)
            return {"initializeMs": initialization, "query": semantic(peer, marker, query=query),
                    "resources": snapshot(args, runtime, env)}

        record("cold_large_checkout", cold)
        if not peers:
            return
        peer = peers[0]
        record("warm_large_checkout", lambda: {"queries": [semantic(peer, marker, query=query) for _ in range(20)],
                                               "resources": snapshot(args, runtime, env)})

        def attached_agents():
            resources_before = snapshot(args, runtime, env)
            overlay = query + "EditorOverlay"
            relative = file.relative_to(root)
            content = f"package {args.probe_package_name}\nfunc {overlay}() int {{ return 1 }}\n"
            with launch_editor(args, env, runtime, root, overlay, relative=relative, text=content) as (_, handle, editor):
                with ExitStack() as attached:
                    peers = []
                    connects = []
                    for _ in range(args.attached_agents):
                        attached_peer, elapsed = attached.enter_context(connect(args, runtime, env, handle=handle))
                        peers.append(attached_peer)
                        connects.append({"ms": elapsed})
                    rows = []
                    with ThreadPoolExecutor(max_workers=len(peers)) as pool:
                        for _ in range(args.rounds):
                            started = time.monotonic_ns()
                            calls = [pool.submit(semantic, item, overlay, (), query) for item in peers]
                            answers = [call.result() for call in calls]
                            rows.append({"burstMs": millis(started), "queries": answers})
                    infos = control(args, runtime, env, "editor", "list")
                    if isinstance(infos, dict):
                        infos = infos.get("editors", [])
                    counters = [{key: info.get(key, 0) for key in (
                        "diskProofs", "diskScans", "diskHashedBytes", "diskReusedBytes"
                    )} for info in infos]
                    resources = snapshot(args, runtime, env)
                    return {"editor": editor, "requestedAgents": args.attached_agents, "connect": connects,
                            "rounds": rows, "diskProofCounters": counters,
                            "cpuSeconds": resources["cgroupCPUSeconds"] - resources_before["cgroupCPUSeconds"],
                            "resources": resources}

        record("attached_editor_agents", attached_agents)
        generator = random.Random(args.seed)
        for cycle in range(args.rounds):
            cases = [("ordinary_save", False)]
            if args.include_same_stat:
                cases.append(("same_size_mtime_save", True))
            generator.shuffle(cases)
            for order, (kind, preserve) in enumerate(cases, start=1):
                marker = f"{query}{cycle * 2 + order:04}"
                record(kind, lambda: save_probe(peer, file, marker, preserve,
                                                package=args.probe_package_name, query=query))
        def independent_oracle():
            with scale.lsp(args, env, root, "independent", runtime, None) as reference:
                reference.initialize(root, scale.profile(root))
                scale.prove(scale.search(reference, root, query), [marker, file.relative_to(root).as_posix()])
                return {"verified": True}
        record("large_reference", independent_oracle)


@contextmanager
def disposable_checkout(repository, revision, runtime, env):
    root = runtime / "ptah"
    scale.git(repository, "worktree", "add", "--quiet", "--detach", str(root), revision, env=env)
    try:
        yield root
    finally:
        scale.git(repository, "worktree", "remove", "--force", str(root), env=env)


def go_exec_records(path, origin):
    pattern = re.compile(r'^\d+\s+(\d+\.\d+)\s+execve\("(?:[^\"]*/)?go", \[[^,]+, "([a-z]+)"')
    for line in path.read_text(encoding="utf-8", errors="replace").splitlines():
        match = pattern.match(line)
        if match:
            yield {"startMs": (float(match[1]) - origin / 1e9) * 1000, "command": match[2]}


def profiles(args, env, directory):
    data = {}
    for name in ("cpu", "heap", "allocs", "mutex", "block", "goroutine"):
        path = directory / f"{name}.pb.gz"
        if path.is_file():
            orders = [(name, [])]
            if name in ("allocs", "cpu"):
                orders.append((f"{name}Cumulative", ["-cum"]))
            for label, options in orders:
                lines = scale.run(args.go, "tool", "pprof", "-top", "-nodecount=16", *options,
                                  args.broker, path, env=env).splitlines()
                index = next((i for i, line in enumerate(lines) if line.startswith("Showing nodes")), len(lines))
                data[label] = lines[index:]
    return data


def completed(row):
    if "failure" in row or any("failure" in query for query in row.get("queries", [])):
        return False
    if row["phase"] == "capacity":
        return row["connected"] == row["expectedConnected"]
    return all("failure" not in attempt for attempt in row.get("connect", []))


def run(args):
    env = scale.environment(args.prepared, args.go, offline=True)
    report = {"format": 1, "mode": args.mode, "extended": args.extended, "seed": args.seed,
              "backendSHA256": scale.digest(args.backend), "brokerSHA256": scale.digest(args.broker),
              "goSDKExecutableSHA256": scale.digest(args.go), "go": scale.run(args.go, "version", env=env),
              "cgroupMemoryLimit": (scale_worktrees.CGROUP / "memory.max").read_text().strip(),
              "cgroupCPUQuota": (scale_worktrees.CGROUP / "cpu.max").read_text().strip(), "phases": []}
    with tempfile.TemporaryDirectory(prefix="gdreq-", ignore_cleanup_errors=True) as directory:
        runtime = Path(directory)
        env.update(HOME=str(runtime / "home"), GOPLSCACHE=str(runtime / "cache"))
        env.pop("XDG_CACHE_HOME", None)
        profile_dir = runtime / "profiles"
        if args.mode == "profile":
            profile_dir.mkdir(mode=0o700)
            env["GOPLSD_EXPERIMENT_PROFILES"] = str(profile_dir)
        if args.mode in ("trace", "large-trace"):
            env["GOPLSD_EXPERIMENT_TRACE"] = "1"
        origin = time.time_ns()
        with tempfile.TemporaryFile(mode="w+", encoding="utf-8", errors="replace") as log:
            with ExitStack() as stack:
                if args.checkout_repository:
                    roots = [stack.enter_context(disposable_checkout(
                        args.checkout_repository, args.checkout_revision, runtime, env))]
                else:
                    roots = [create_module(runtime / "disk", "Disk")]
                    roots += [create_module(runtime / f"other{index:02}", f"Other{index:02}")
                              for index in range(20 if args.extended or args.mode == "capacity" else 5)]
                stack.enter_context(serve(args, runtime, env, log))
                for root in roots:
                    scale.register(args, env, runtime, root)

                def record(name, action):
                    start = time.time_ns()
                    row = {"phase": name, "startMs": (start - origin) / 1e6}
                    try:
                        row.update(action())
                    except scale.MEASUREMENT_ERRORS as exc:
                        row["failure"] = type(exc).__name__
                    row["wallMs"] = (time.time_ns() - start) / 1e6
                    report["phases"].append(row)
                    scale.dump(args.output, report)
                    print(name, "failed" if "failure" in row else "complete", flush=True)

                if args.checkout_repository:
                    large_suite(args, runtime, env, roots[0], record)
                elif args.mode == "idle":
                    idle_suite(args, runtime, env, roots, record)
                elif args.mode == "capacity":
                    capacity_suite(args, runtime, env, roots, record)
                elif args.mode == "residency":
                    residency_suite(args, runtime, env, roots[0], record)
                else:
                    request_suite(args, runtime, env, roots, record)
            # Detach retained data from the disposable logs, paths, and wall clock.
            if args.mode in ("trace", "large-trace"):
                log.seek(0)
                report["trace"] = list(scale.trace_records(log, origin))
            if args.mode == "profile":
                report["profiles"] = profiles(args, env, profile_dir)
            if args.mode == "syscalls":
                report["goExecutions"] = list(go_exec_records(runtime / "exec.log", origin))
            report["complete"] = all(completed(row) for row in report["phases"])
            scale.dump(args.output, report)
            if not report["complete"]:
                raise SystemExit("request measurements contain failed phases; inspect the retained report")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mode", choices=("control", "trace", "profile", "syscalls", "idle", "capacity", "residency", "large", "large-trace"),
                        required=True)
    parser.add_argument("--checkout-repository", type=Path)
    parser.add_argument("--checkout-revision", default=scale_worktrees.REVISION)
    parser.add_argument("--probe-package-dir", type=Path, default=Path("atlascompat"))
    parser.add_argument("--probe-package-name", default="atlascompat")
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--go", type=scale.absolute_program, default=scale.absolute_program("go"))
    parser.add_argument("--seed", type=int, default=8675309)
    parser.add_argument("--rounds", type=int, default=6)
    parser.add_argument("--timeout", type=int, default=60)
    parser.add_argument("--idle-seconds", type=int, default=720)
    parser.add_argument("--attached-agents", type=int, default=8)
    parser.add_argument("--include-same-stat", action="store_true",
                        help="reproduce the superseded equal-size/equal-mtime research control")
    parser.add_argument("--extended", action="store_true")
    args = parser.parse_args()
    if args.output.exists() or not 4 <= args.rounds <= 20 or not 30 <= args.idle_seconds <= 900 or not 1 <= args.attached_agents <= 16:
        parser.error("select a new output file with bounded rounds and idle duration")
    if args.probe_package_dir.is_absolute() or ".." in args.probe_package_dir.parts:
        parser.error("probe package directory must stay below the checkout")
    if not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", args.probe_package_name):
        parser.error("probe package name must be a Go identifier")
    if bool(args.checkout_repository) != args.mode.startswith("large"):
        parser.error("select a fixture repository for the large-checkout workload")
    args.go = scale.resolve_go(args.go)
    args.prepared = args.prepared.resolve()
    if args.checkout_repository:
        args.checkout_repository = args.checkout_repository.resolve()
    args.manifest = args.manifest.absolute()
    run(args)


if __name__ == "__main__":
    main()
