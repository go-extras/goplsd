#!/usr/bin/env python3
"""Sustain verified edits in ten indexed worktrees and measure retention."""

import argparse
from contextlib import ExitStack, contextmanager, nullcontext
import faulthandler
import json
import os
from pathlib import Path
import platform
import signal
import sqlite3
import statistics
import subprocess
import tempfile
import time

import scale
import scale_indexed_mcp as benchmark
import scale_request_path
import scale_shared_index as shared
import scale_worktrees
import shared_index_oracle as oracle

if platform.system() == "Darwin":
    import scale_agent_worktrees_darwin as darwin
else:
    darwin = None


CONTEXTS = 10
ARM = benchmark.INDEXED_BATCH


class ProductTree:
    def __init__(self, backend):
        self.darwin = platform.system() == "Darwin"
        self.tree = darwin.ProductTree(backend) if self.darwin else shared.ProductTree(pss_by_role=True)

    def __enter__(self):
        if not self.darwin:
            self.tree.__enter__()
        return self

    def __exit__(self, *exc):
        if not self.darwin:
            return self.tree.__exit__(*exc)
        return None

    def add(self, pid, role):
        self.tree.add(pid, role)

    def exited(self, pid, role):
        self.tree.exited(pid, role)

    def cpu_seconds(self):
        if self.darwin:
            return self.tree.read(False)["cpuSeconds"]
        return self.tree.cpu_seconds()

    def memory(self):
        for attempt in range(5):
            if self.darwin:
                raw = self.tree.read(True)
                value = raw["physicalFootprintBytes"]
                metric = "physicalFootprintBytes"
            else:
                raw = self.tree.sample(memory=True)
                value = raw["pssBytes"]
                metric = "pssBytes"
            if value is not None:
                return {"metric": metric, "bytes": value, "raw": raw}
            if attempt != 4:
                time.sleep(.05)
        return {"metric": metric, "bytes": value, "raw": raw}


@contextmanager
def disposable_worktrees(args, runtime, env):
    repository = args.prepared / "repository"
    roots = []
    try:
        for number in range(CONTEXTS):
            root = runtime / "worktrees" / f"w{number + 1:02}"
            root.parent.mkdir(parents=True, exist_ok=True)
            scale.git(repository, "worktree", "add", "--detach", "--quiet", str(root),
                      args.revision, env=env)
            roots.append(root)
        yield roots
    finally:
        for root in reversed(roots):
            subprocess.run(
                ["git", "-C", str(repository), "worktree", "remove", "--force", str(root)],
                env=env, timeout=args.timeout, check=False, stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
        subprocess.run(
            ["git", "-C", str(repository), "worktree", "prune"], env=env,
            timeout=args.timeout, check=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )


@contextmanager
def graceful_product(args, env, runtime, tree, registration_root):
    """Stop the benchmark broker through its public drain path before reaping it."""
    output = args.trace_log.open("xb") if args.trace_log else tempfile.TemporaryFile()
    with output as log, scale_request_path.serve(args, runtime, env, log) as daemon:
        tree.add(daemon.pid, "broker")
        try:
            config = runtime / "project.json"
            scale.dump(config, {"root": str(registration_root), "discovery": "git", "profiles": {
                "default": {"goos": "linux", "goarch": "amd64", "cgo": "0", "gowork": "off"},
            }})
            scale_request_path.control(args, runtime, env, "project", "add", "--config", config)
            yield
        finally:
            try:
                scale_request_path.control(args, runtime, env, "shutdown")
                # A failed shutdown, such as a store that could not close,
                # exits non-zero; the run is not complete then.
                if (code := daemon.wait(timeout=30)) != 0:
                    raise RuntimeError(f"broker exited with status {code}")
            finally:
                tree.exited(daemon.pid, "broker")


def open_clients(stack, args, env, runtime, tree, probes):
    clients = []
    initial = []
    for selected in probes:
        started = time.monotonic_ns()
        client = stack.enter_context(benchmark.agent(args, env, runtime, ARM, selected[0].root, tree))
        handshake, ready = client.initialize()
        answers = [benchmark.observe_query(client, probe) for probe in selected]
        clients.append(client)
        initial.append({
            "elapsedMs": scale_worktrees.ms(started),
            "initializeMs": handshake,
            "workspaceReadyMs": ready,
            "pairs": answers,
        })
    return clients, initial


def memory_phase(args, tree, name, elapsed, service=None, files=None):
    if args.settle_seconds:
        time.sleep(args.settle_seconds)
    samples = []
    for number in range(args.memory_samples):
        if number:
            time.sleep(args.memory_sample_spacing)
        samples.append(tree.memory())
    values = [sample["bytes"] for sample in samples]
    if any(value is None for value in values):
        raise RuntimeError(f"{name} memory sample is incomplete")
    phase = {
        "phase": name,
        "elapsedSeconds": elapsed,
        "metric": samples[0]["metric"],
        "medianBytes": statistics.median(values),
        "rangeBytes": [min(values), max(values)],
        "samples": samples,
        "service": service,
    }
    if files:
        phase["storeFiles"] = files.sizes()
    return phase


FILLER_KEYS = ("storefill/", "storefill0")
FULL_STORE_BYTES = 1 << 30
# The service removes payloads unused this long when it opens the store.
STORE_MAX_AGE_SECONDS = 14 * 24 * 3600


def store_payloads(database, *, closed=False):
    """Count the filler and the other payloads in a store database.

    A short read-only connection holds no snapshot after it returns. A store
    that no service has open is read as immutable, so that the read creates
    no WAL or shared-memory file beside it.
    """
    mode = "ro&immutable=1" if closed else "ro"
    connection = sqlite3.connect(f"{database.as_uri()}?mode={mode}", uri=True, timeout=10)
    try:
        query = """SELECT count(*), coalesce(sum(size), 0), min(used), max(used) FROM artifact_use
            WHERE {} (key >= ? AND key < ?)"""
        counts = {}
        for name, negate in (("filler", ""), ("other", "NOT")):
            payloads, size, oldest, newest = connection.execute(query.format(negate), FILLER_KEYS).fetchone()
            counts[name] = {"payloads": payloads, "bytes": size, "oldestUse": oldest, "newestUse": newest}
        return counts
    finally:
        connection.close()


def physical_sizes(database):
    sizes = {}
    for suffix in ("", "-wal", "-shm"):
        path = database.with_name(database.name + suffix)
        sizes["db" + suffix] = path.stat().st_size if path.exists() else 0
    return sizes


def fill_store(args):
    """Fill the new store to its payload limit before the service starts."""
    completed = subprocess.run(
        [args.prefill_store, "-dir", args.artifact_store, "-executable", args.broker,
         "-bytes", str(args.prefill_store_bytes)],
        capture_output=True, text=True, timeout=args.timeout, check=False,
    )
    if completed.returncode != 0:
        raise RuntimeError(f"the store fill failed: {completed.stderr.strip()[-500:]}")
    filled = json.loads(completed.stdout)
    database = Path(filled["database"])
    if database.parent != args.artifact_store or not database.name.startswith("artifacts-"):
        raise ValueError("the store fill wrote outside the run's store directory")
    if filled["namespace"] != "goplsd-executable-sha256:" + scale.digest(args.broker):
        raise ValueError("the store fill used another namespace than the broker's")
    physical = physical_sizes(database)
    counts = store_payloads(database, closed=True)
    if counts["filler"]["bytes"] != args.prefill_store_bytes or counts["other"]["payloads"]:
        raise ValueError("the filled store does not hold exactly the requested filler")
    return database, {"tool": scale.digest(Path(args.prefill_store)), "namespace": filled["namespace"],
                      "database": database.name, "requestedBytes": args.prefill_store_bytes,
                      "payloads": filled["payloads"],
                      "afterCloseBytes": physical, "afterClose": counts}


def write_result(path, result):
    temporary = path.with_suffix(path.suffix + ".pending")
    scale.dump(temporary, result)
    temporary.replace(path)


def edit_bytes(original, marker, iteration, active, kind="comment"):
    """Return the churn file's content for one edit.

    A worktree alternates between its original file and a marked one. A
    comment leaves the package's export data unchanged, so only the package
    itself is checked again. An exported function changes it, so every
    package that imports it is checked again too.
    """
    if not active:
        return original
    suffix = f"\n{marker} {iteration}\n"
    if kind == "api":
        suffix += f"func GoplsdSustainedEdit{iteration}() {{}}\n"
    return original.rstrip(b"\n") + suffix.encode()


def apply_edit(root, relative, original, marker, iteration, active, kind="comment"):
    path = root / relative
    path.write_bytes(edit_bytes(original, marker, iteration, active, kind))


def check_generation(client, previous):
    current = client.identity
    if previous is None or current is None:
        raise ValueError("indexed edit lacks generation provenance")
    if (current["contextId"] != previous["contextId"]
            or current["generation"] <= previous["generation"]):
        raise ValueError("indexed edit did not publish a successor generation")
    return current["backendEpoch"] == previous["backendEpoch"]


def validate_topology(state, clients, editor):
    if (state["indexedContexts"] != CONTEXTS or state["mcpClients"] != clients
            or state["editorSessions"] != int(editor)
            or state["nativeSessions"] != int(editor)
            or state["nativeBackends"] != int(editor)):
        raise ValueError("sustained run has an unexpected product topology")


def run(args):
    prepared = oracle.verify_prepared(args.prepared, args.corpus)
    expected = json.loads(args.oracle.read_text(encoding="utf-8"))
    tools = oracle.validate_tools(args, exact=True, expected=expected["tools"])
    if (expected["tools"] != tools or expected["corpus"] != args.corpus
            or expected["manifestSHA256"] != prepared["manifestSHA256"]):
        raise ValueError("fixture, oracle, and measured tools must match")
    fixture = oracle.query_fixture(args.corpus)
    churn = fixture.get("churn")
    if not isinstance(churn, dict) or not churn.get("file") or not churn.get("marker"):
        raise ValueError("qualification corpus has no churn file")

    result = {
        "format": 1,
        "status": "running",
        "corpus": args.corpus,
        "fixture": prepared,
        "manifestSHA256": scale.digest(oracle.MANIFEST),
        "baseManifestSHA256": scale.digest(oracle.BASE_MANIFEST),
        "platform": {
            "os": platform.system(),
            "arch": platform.machine(),
            "release": platform.release(),
            "logicalCPU": os.cpu_count(),
        },
        "tools": tools,
        "brokerSHA256": scale.digest(args.broker),
        "backendManifestSHA256": scale.digest(args.manifest),
        "harnessSHA256": scale.digest(Path(__file__)),
        "workload": {
            "contexts": CONTEXTS,
            "agents": CONTEXTS,
            "editors": 1,
            "durationSeconds": args.duration_seconds,
            "idleSeconds": args.idle_seconds,
            "editIntervalSeconds": args.edit_interval_seconds,
            "memorySampleIntervalSeconds": args.memory_interval_seconds,
            "freshness": "latest saved source; notifications are scheduling hints only",
            "artifactStore": args.experimental_artifact_store,
            "editKind": args.edit_kind,
        },
        "lifecycle": {},
        "edits": [],
        "memory": [],
        "idle": [],
        "failures": [],
    }
    if args.edit_count is not None:
        result["workload"]["editCount"] = args.edit_count
    if args.prefill_store:
        result["workload"]["storePrefillBytes"] = args.prefill_store_bytes
    write_result(args.output, result)
    started_run = time.monotonic()
    with tempfile.TemporaryDirectory(prefix="goplsd-churn-", dir=args.runtime_parent) as scratch:
        runtime = Path(scratch).resolve()
        env = oracle.environment(runtime, args.go, args.prepared)
        env.update(GOCACHE=str(args.prepared / "gocache"), GOMODCACHE=str(args.prepared / "modcache"))
        files = None
        if args.experimental_artifact_store:
            # The service accepts only an existing private directory. Every
            # edit saves the packages it type-checks, so the store's files
            # are sampled for the whole service, its final checkpoint
            # included.
            args.artifact_store = runtime / "artifacts"
            args.artifact_store.mkdir(mode=0o700)
            if args.prefill_store:
                # Outside the measurement: the fill is no part of the product
                # tree and ends before the store's files are sampled.
                filled_database, result["storeFill"] = fill_store(args)
                write_result(args.output, result)
            files = benchmark.StoreFiles(args.artifact_store)
        with disposable_worktrees(args, runtime, env) as roots, files or nullcontext():
            probes = [shared.probes(root, fixture, expected["variants"]["identical"]) for root in roots]
            originals = [(root / churn["file"]).read_bytes() for root in roots]
            active = [False] * CONTEXTS
            with ProductTree(args.backend) as tree, graceful_product(
                args, env, runtime, tree, args.prepared / "repository"
            ), benchmark.editor(args, env, runtime, ARM, tree, probes[0][0]) as (editor, editor_start):
                result["editor"] = editor_start
                first_stack = ExitStack()
                try:
                    first_clients, first_initial = open_clients(
                        first_stack, args, env, runtime, tree, probes
                    )
                    state = benchmark.service_state(args, runtime, env)
                    validate_topology(state, len(first_clients), True)
                    result["lifecycle"]["firstOpen"] = {"clients": first_initial, "service": state}
                    write_result(args.output, result)
                    print("lifecycle=first-open", flush=True)
                finally:
                    try:
                        first_stack.close()
                    except BaseException as exc:  # noqa: BLE001 -- preserve the failed lifecycle phase.
                        result["failures"].append({
                            "phase": "close-first-agents",
                            "type": type(exc).__name__,
                            "message": str(exc),
                        })
                        write_result(args.output, result)
                        raise
                time.sleep(args.close_settle_seconds)
                closed = benchmark.service_state(args, runtime, env)
                validate_topology(closed, 0, True)
                result["lifecycle"]["closed"] = {
                    "service": closed,
                    "memory": memory_phase(
                        args, tree, "agents-closed", time.monotonic() - started_run, closed, files
                    ),
                }
                write_result(args.output, result)
                print("lifecycle=agents-closed", flush=True)

                with ExitStack() as live:
                    clients, reopened = open_clients(live, args, env, runtime, tree, probes)
                    state = benchmark.service_state(args, runtime, env)
                    validate_topology(state, len(clients), True)
                    result["lifecycle"]["reopened"] = {"clients": reopened, "service": state}
                    write_result(args.output, result)
                    print("lifecycle=reopened", flush=True)
                    if args.prefill_store:
                        # The initial attach may still be evicting filler. Wait
                        # for its saves before taking the pre-edit inventory.
                        result["storeFill"]["writerBeforeEdits"] = benchmark.wait_for_saves(args, runtime, env)
                        result["storeFill"]["begin"] = store_payloads(filled_database)
                        result["storeFill"]["begin"]["unixTime"] = time.time()
                        state = benchmark.service_state(args, runtime, env)
                    churn_started = time.monotonic()
                    result["memory"].append(memory_phase(args, tree, "begin", 0, state, files))
                    cpu_before = tree.cpu_seconds()
                    next_memory = churn_started + args.memory_interval_seconds
                    next_flush = churn_started + args.flush_interval_seconds
                    iteration = 0
                    while (time.monotonic() - churn_started < args.duration_seconds
                           and (args.edit_count is None or iteration < args.edit_count)):
                        cycle_started = time.monotonic()
                        index = iteration % CONTEXTS
                        active[index] = not active[index]
                        apply_edit(roots[index], churn["file"], originals[index], churn["marker"],
                                   iteration, active[index], args.edit_kind)
                        previous = clients[index].identity
                        clients[index].identity = None
                        clients[index].snapshot = None
                        answer = benchmark.observe_query(clients[index], probes[index][0])
                        same_epoch = check_generation(clients[index], previous)
                        result["edits"].append({
                            "iteration": iteration,
                            "worktree": index,
                            "activeMarker": active[index],
                            "elapsedMs": (time.monotonic() - cycle_started) * 1000,
                            "answerSHA256": answer["answerSHA256"],
                            "generation": clients[index].identity["generation"],
                            "sameIndexEpoch": same_epoch,
                        })
                        iteration += 1
                        now = time.monotonic()
                        if now >= next_memory:
                            overlay_ms = editor.query()
                            state = benchmark.service_state(args, runtime, env)
                            validate_topology(state, len(clients), True)
                            result["memory"].append(memory_phase(
                                args, tree, "churn", now - churn_started, state, files
                            ))
                            result["memory"][-1]["overlayQueryMs"] = overlay_ms
                            next_memory = now + args.memory_interval_seconds
                        if now >= next_flush:
                            write_result(args.output, result)
                            next_flush = now + args.flush_interval_seconds
                        delay = args.edit_interval_seconds - (time.monotonic() - cycle_started)
                        if delay > 0:
                            time.sleep(delay)

                    if args.edit_count is not None and iteration != args.edit_count:
                        write_result(args.output, result)
                        raise RuntimeError(f"edit budget expired after {iteration} of {args.edit_count} verified edits")
                    for index, is_active in enumerate(active):
                        if not is_active:
                            continue
                        apply_edit(roots[index], churn["file"], originals[index], churn["marker"],
                                   iteration, False)
                        previous = clients[index].identity
                        clients[index].identity = None
                        clients[index].snapshot = None
                        benchmark.observe_query(clients[index], probes[index][0])
                        check_generation(clients[index], previous)
                    cpu_after = tree.cpu_seconds()
                    result["churnElapsedSeconds"] = time.monotonic() - churn_started
                    state = benchmark.service_state(args, runtime, env)
                    validate_topology(state, len(clients), True)
                    result["churnCPUSeconds"] = benchmark.cpu_change(cpu_before, cpu_after)
                    result["memory"].append(memory_phase(
                        args, tree, "end", time.monotonic() - churn_started, state, files
                    ))
                    if args.prefill_store:
                        # Finish observing the edits' saves before the idle
                        # window. Keep this drain separate from the timed edits.
                        drain_started = time.monotonic()
                        drain_cpu = tree.cpu_seconds()
                        result["storeFill"]["writerAfterEdits"] = benchmark.wait_for_saves(args, runtime, env)
                        result["storeFill"]["endWriterDrain"] = {
                            "wallSeconds": time.monotonic() - drain_started,
                            "cpuSeconds": benchmark.cpu_change(drain_cpu, tree.cpu_seconds()),
                        }
                        result["storeFill"]["end"] = store_payloads(filled_database)
                        result["storeFill"]["end"]["unixTime"] = time.time()

                    idle_started = time.monotonic()
                    next_idle_sample = idle_started
                    while time.monotonic() - idle_started < args.idle_seconds:
                        now = time.monotonic()
                        if now >= next_idle_sample:
                            sample = {
                                "elapsedSeconds": now - idle_started,
                                "memory": tree.memory(),
                                "service": benchmark.service_state(args, runtime, env),
                            }
                            if files:
                                sample["storeFiles"] = files.sizes()
                            result["idle"].append(sample)
                            write_result(args.output, result)
                            next_idle_sample = now + args.memory_interval_seconds
                        time.sleep(min(1, max(0, args.idle_seconds - (time.monotonic() - idle_started))))
                    result["idleElapsedSeconds"] = time.monotonic() - idle_started
                    idle_state = benchmark.service_state(args, runtime, env)
                    validate_topology(idle_state, len(clients), True)
                    result["memory"].append(memory_phase(
                        args, tree, "after-idle", time.monotonic() - churn_started, idle_state, files
                    ))
                    result["afterIdleQueries"] = [
                        benchmark.observe_query(client, selected[0])
                        for client, selected in zip(clients, probes, strict=True)
                    ]
                    result["afterIdleOverlayMs"] = editor.query()
                    result["finalService"] = benchmark.service_state(args, runtime, env)
                    write_result(args.output, result)
        # The broker stopped with status 0, so the store closed and
        # checkpointed its WAL.
        if files:
            result["storeFiles"] = files.report()
        if args.prefill_store:
            # A broker that named its store differently would have left a
            # second database beside the filled one.
            result["storeFill"]["databases"] = sorted(
                path.name for path in args.artifact_store.glob("artifacts-*.db"))
        result["status"] = "complete"
        result["elapsedSeconds"] = time.monotonic() - started_run
        write_result(args.output, result)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("corpus", choices=oracle.manifest()["corpora"])
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--go", type=scale.absolute_program, required=True)
    parser.add_argument("--duration-seconds", type=float, default=7200)
    parser.add_argument("--edit-count", type=int, help="stop after this many verified edits in a diagnostic run")
    parser.add_argument("--idle-seconds", type=float, default=900)
    parser.add_argument("--edit-interval-seconds", type=float, default=1)
    parser.add_argument("--memory-interval-seconds", type=float, default=60)
    parser.add_argument("--flush-interval-seconds", type=float, default=60)
    parser.add_argument("--settle-seconds", type=float, default=3)
    parser.add_argument("--memory-samples", type=int, default=5)
    parser.add_argument("--memory-sample-spacing", type=float, default=1)
    parser.add_argument("--close-settle-seconds", type=float, default=3)
    parser.add_argument("--runtime-parent", type=Path, default=Path(tempfile.gettempdir()))
    parser.add_argument("--trace-log", type=Path)
    parser.add_argument("--editor-log", type=Path)
    parser.add_argument("--smoke", action="store_true")
    parser.add_argument("--experimental-artifact-store", action="store_true",
                        help="run the service with a new artifact store and sample its files")
    parser.add_argument("--edit-kind", choices=("comment", "api"), default="comment",
                        help="append a comment, or an exported function that changes the package's API")
    parser.add_argument("--prefill-store", type=scale.absolute_program,
                        help="fill the new store with this build of research/storefill before the service starts")
    parser.add_argument("--prefill-store-bytes", type=int, default=FULL_STORE_BYTES,
                        help="filler payload bytes; the service keeps 1 GiB")
    args = parser.parse_args()
    if args.output.exists():
        parser.error("select a new output file")
    if args.prefill_store and (not args.experimental_artifact_store or args.prefill_store_bytes < 1):
        parser.error("--prefill-store needs --experimental-artifact-store and a positive byte count")
    if args.prefill_store and not args.smoke and (
            args.prefill_store_bytes != FULL_STORE_BYTES or args.edit_kind != "api"):
        parser.error("a full-store qualification needs 1 GiB of filler and --edit-kind api")
    if args.edit_count is not None and (not args.smoke or args.edit_count < 1):
        parser.error("a fixed edit count requires --smoke and a positive count")
    if args.smoke:
        if args.duration_seconds < 2 or args.idle_seconds < 1:
            parser.error("smoke duration and idle time are too short")
    elif args.duration_seconds < 7200 or args.idle_seconds < 600:
        parser.error("qualification requires at least two hours of edits and ten minutes idle")
    if (args.edit_interval_seconds < 0 or args.memory_interval_seconds <= 0
            or args.flush_interval_seconds <= 0 or args.settle_seconds < 0
            or args.memory_samples < 1 or args.memory_sample_spacing < 0
            or args.close_settle_seconds < 0):
        parser.error("sampling and pacing values must be non-negative")
    args.prepared = args.prepared.resolve()
    args.oracle = args.oracle.resolve()
    args.output = args.output.resolve()
    args.manifest = args.manifest.resolve()
    args.runtime_parent = args.runtime_parent.resolve()
    if args.trace_log:
        args.trace_log = args.trace_log.resolve()
    if args.editor_log:
        args.editor_log = args.editor_log.resolve()
    args.go = scale.resolve_go(args.go)
    args.revision = oracle.verify_prepared(args.prepared, args.corpus)["revision"]
    args.timeout = 600
    args.profiles = None
    args.mode = "ordinary"
    args.extended = True

    def interrupt(_signal, _frame):
        raise KeyboardInterrupt

    signal.signal(signal.SIGTERM, interrupt)
    if hasattr(signal, "SIGUSR1"):
        faulthandler.register(signal.SIGUSR1, all_threads=True)
    try:
        run(args)
    except BaseException as exc:  # noqa: BLE001 -- preserve a partial long-run artifact.
        if args.output.exists():
            try:
                partial = json.loads(args.output.read_text(encoding="utf-8"))
                partial["status"] = "interrupted" if isinstance(exc, KeyboardInterrupt) else "failed"
                partial.setdefault("failures", []).append({"type": type(exc).__name__, "message": str(exc)})
                write_result(args.output, partial)
            except Exception:
                pass
        raise


if __name__ == "__main__":
    main()
