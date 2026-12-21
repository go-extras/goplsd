#!/usr/bin/env python3
"""Measure the indexed MCP service and direct gopls on the frozen query corpus."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager, nullcontext
import copy
import json
import math
import os
from pathlib import Path
import tempfile
import threading
import time

import acceptance_navigation
import acceptance_runtime
import scale
import scale_request_path
import scale_shared_index as shared
import scale_worktrees
import shared_index_oracle as oracle

INDEXED = "indexed-mcp"
INDEXED_BATCH = "indexed-batch"
INDEXED_SNAPSHOT = "indexed-snapshot"
# The single-query and batch workloads with the experimental artifact store
# enabled, for #122's regression criteria. The store is empty at service start
# unless --after-restart fills it in a previous service life.
INDEXED_STORE = "indexed-batch-store"
INDEXED_SINGLE_STORE = "indexed-mcp-store"
STORE_ARMS = (INDEXED_STORE, INDEXED_SINGLE_STORE)
SINGLE_QUERY_ARMS = (INDEXED, INDEXED_SINGLE_STORE)
INDEXED_ARMS = (INDEXED, INDEXED_BATCH, INDEXED_SNAPSHOT, *STORE_ARMS)
SHARED = "shared-gopls"
# The shared engine candidate of #341: goplsd serve --engine with package
# sharing, queried over LSP like the shared-gopls arm. It is not a default
# arm; docs/shared-engine-qualification.md selects it.
ENGINE = "shared-engine"
INDEXED_CORPORA = ("ptah", "x-tools")
ARMS = (shared.INDEPENDENT, SHARED, INDEXED)
SCENARIOS = ("saved", "mixed-editor")
CONTEXT_META = "go-extras.github.io/goplsd/context"
ERROR_META = "go-extras.github.io/goplsd/error"
SNAPSHOT_JOURNAL_FILESYSTEMS = frozenset(("ext4", "xfs", "btrfs", "tmpfs"))


def linux_filesystem_type(path, mountinfo=Path("/proc/self/mountinfo")):
    if os.uname().sysname != "Linux" or not mountinfo.exists():
        return None
    selected = None
    for line in mountinfo.read_text(encoding="utf-8").splitlines():
        left, right = line.split(" - ", 1)
        fields = left.split()
        mount = Path(fields[4].replace("\\040", " ").replace("\\134", "\\"))
        try:
            path.relative_to(mount)
        except ValueError:
            continue
        if selected is None or len(mount.parts) > len(selected[0].parts):
            selected = mount, right.split()[0]
    return selected[1] if selected else "unknown"


def filesystem_evidence(path):
    filesystem = linux_filesystem_type(path)
    if filesystem is None:
        return {"prepared": "not recorded", "snapshotJournal": "not applicable"}
    return {
        "prepared": filesystem,
        "snapshotJournal": ("eligible" if filesystem in SNAPSHOT_JOURNAL_FILESYSTEMS else "unsupported"),
    }


class IndexedMCP:
    def __init__(self, peer, root, arm, analysis_target=None):
        self.peer = peer
        self.root = root
        self.arm = arm
        self.analysis_target = tuple(analysis_target.split("/")) if analysis_target else None
        self.identity = None
        self.snapshot = None

    def initialize(self):
        return self.peer.initialize(self.root)

    def query(self, probe):
        queries = {operation: self.query_arguments(probe, operation) for operation in oracle.OPERATIONS}
        if self.arm not in SINGLE_QUERY_ARMS:
            arguments = {"queries": [
                {"operation": operation, **arguments} for operation, arguments in queries.items()
            ]}
            if self.snapshot:
                arguments["snapshot"] = self.snapshot
            payload = self.call("goplsd_index_batch", arguments)
            return {operation: result["locations"] for operation, result in zip(queries, payload["results"], strict=True)}
        answers = {}
        operation_ms = {}
        for operation, arguments in queries.items():
            started = time.monotonic_ns()
            answers[operation] = self.call(f"goplsd_index_{operation}", arguments)["locations"]
            operation_ms[operation] = scale_worktrees.ms(started)
        answers["operationMs"] = operation_ms
        return answers

    def call(self, name, arguments):
        return self.decode_call(self.peer.call("tools/call", {"name": name, "arguments": arguments}))

    def call_many(self, name, arguments):
        requests = [("tools/call", {"name": name, "arguments": item}) for item in arguments]
        return [(self.decode_call(result), elapsed) for result, elapsed in self.peer.call_many(requests)]

    def query_arguments(self, probe, operation):
        arguments = {"uri": (self.root / probe.query["file"]).as_uri(), "byteOffset": probe.offset}
        if operation == "references":
            arguments["includeDeclaration"] = probe.query["includeDeclaration"]
        return arguments

    def decode_call(self, result):
        metadata = result.get("_meta", {})
        if result.get("isError"):
            raise ValueError(f"indexed query failed: {metadata.get(ERROR_META, {}).get('code', 'unknown')}")
        context = metadata.get(CONTEXT_META, {})
        identity = context.get("identity", {})
        if context.get("fresh") is not (self.snapshot is None) or not context.get("profileKey") or not all(identity.get(key) for key in
                ("contextId", "backendEpoch", "generation")):
            raise ValueError("indexed query lacks fresh generation provenance")
        if self.identity is None:
            self.identity = identity
        if self.identity != identity:
            raise ValueError("unchanged workload changed index generation")
        payload = result.get("structuredContent", {})
        if payload.get("engine") != "shared-index" or payload.get("coverage") != "complete":
            raise ValueError("indexed query lacks complete coverage")
        if self.analysis_target:
            scope = payload.get("scope", {})
            if (scope.get("goos"), scope.get("goarch")) != self.analysis_target:
                raise ValueError("indexed result uses a different analysis target")
        if self.arm == INDEXED_SNAPSHOT:
            snapshot = context.get("snapshot")
            if not snapshot or self.snapshot is not None and self.snapshot != snapshot:
                raise ValueError("snapshot query changed its published version")
            self.snapshot = snapshot
        return payload


def indexed_engine(args):
    return getattr(args, "engine_batch", False) or getattr(args, "engine_single", None) is not None


def reference_checks(args):
    """Apply the same preflight when measuring independent servers on their own."""
    arms = getattr(args, "arms", ())
    return (ENGINE in arms or indexed_engine(args)
            or (list(arms) == [shared.INDEPENDENT] and getattr(args, "max_reference_load1", None) is not None))


def engine_options(parser):
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--engine-batch", action="store_true",
                       help="run the Ptah or x/tools batch pair with a standalone engine and no artifact store")
    modes.add_argument("--engine-single", choices=("default", "off"), metavar="STORE",
                       help="run one Ptah or x/tools indexed operation with the standalone engine and default or off storage")


def validate_single_schedule(parser, args, *, mac):
    if mac:
        valid = args.contexts == 10 and args.repetitions == 5 and not args.seed_clean_base
    else:
        valid = (args.contexts == [10] and args.repeats == 5 and args.extended and args.scenarios == ["saved"]
                 and not args.shared_prepared_go_caches and args.service_request_timeout is None
                 and args.variant == "identical" and not args.smoke and not args.index_tests and not args.analysis_target)
    if (not valid or args.corpus not in INDEXED_CORPORA or set(args.arms) != {INDEXED, SHARED}
            or not args.operation or args.rounds not in (1, 8) or args.cold_build_cache or args.trace_log
            or args.max_reference_load1 is None or not math.isfinite(args.max_reference_load1)
            or args.max_reference_load1 < 0):
        parser.error("--engine-single requires the Ptah or x/tools indexed pair with one operation, 1 or 8 requests per agent, "
                     "ten worktrees, five repetitions, warm caches and a load limit")
    args.engine = True


@contextmanager
def product(args, env, runtime, arm, tree, registration_root):
    if arm == ENGINE:
        args = copy.copy(args)
        args.engine = True
    if arm not in INDEXED_ARMS and arm != ENGINE:
        if arm == SHARED:
            endpoint = runtime / "stock.sock"
            command = [args.backend, "serve", f"-listen=unix;{endpoint}", "-listen.timeout=10m"]
            with scale.process(command, env, runtime, "shared-backend", tree) as process:
                scale.wait_for_socket(endpoint, process, args.timeout)
                yield
        else:
            yield
        return

    if arm == INDEXED and getattr(args, "engine_single", None) == "default":
        # scale.environment disables the store for historical comparisons.
        # Let this daemon select its platform default in the fresh runtime.
        env = env.copy()
        env.pop("GOPLSD_ARTIFACT_STORE", None)
    if arm in STORE_ARMS or arm in INDEXED_ARMS and getattr(args, "experimental_artifact_store", False):
        store = runtime / "artifacts"
        # After a restart the measured service reopens the previous life's store.
        store.mkdir(mode=0o700, exist_ok=getattr(args, "after_restart", False))
        args = copy.copy(args)
        args.artifact_store = store
    output = args.trace_log.open("xb") if args.trace_log else tempfile.TemporaryFile()
    with output as log, scale_request_path.serve(args, runtime, env, log) as daemon:
        tree.add(daemon.pid, "broker")
        try:
            config = runtime / "project.json"
            if arm == ENGINE:
                # The retained gopls daemon inherits the prepared target.
                profile = {"goos": env["GOOS"], "goarch": env["GOARCH"], "cgo": "0", "gowork": "off"}
            else:
                goos, goarch = (getattr(args, "analysis_target", None) or "linux/amd64").split("/")
                profile = {"goos": goos, "goarch": goarch, "cgo": "0", "gowork": "off"}
            if getattr(args, "workspace", False):
                del profile["gowork"]
            if getattr(args, "index_tests", False):
                profile["indexTests"] = True
            scale.dump(config, {"root": str(registration_root), "discovery": "git", "profiles": {
                "default": profile,
            }})
            scale_request_path.control(args, runtime, env, "project", "add", "--config", config)
            yield
        finally:
            tree.exited(daemon.pid, "broker")


@contextmanager
def agent(args, env, runtime, arm, root, tree):
    if arm in INDEXED_ARMS:
        command = [args.broker, "mcp", "--indexed", "--root", root, "--runtime-dir", runtime]
        with scale.process(command, env, root, "mcp-launcher", tree) as launch:
            peer = scale.Peer(launch.stdout.fileno(), launch.stdin.fileno(), args.timeout, lsp=False)
            yield IndexedMCP(peer, root, arm, getattr(args, "analysis_target", None))
    else:
        mode = {SHARED: "retained", ENGINE: "broker"}.get(arm, "independent")
        with scale.lsp(args, env, root, mode, runtime, tree) as peer:
            yield oracle.Native(peer, root, (), getattr(args, "index_tests", False),
                                workspace=getattr(args, "workspace", False), managed_profile=arm == ENGINE)


class StoreFiles:
    """Sample the artifact store's files while a service runs.

    SQLite's WAL grows while a save commits and is reset or truncated later,
    so its size after the service stops does not show its peak. Sizes are
    summed per file kind (db, db-wal, db-shm, lock) over every database in
    the directory, and the largest sum of each kind is kept.
    """

    def __init__(self, directory, interval=.05):
        self.directory = Path(directory)
        self.interval = interval
        self.samples = 0
        self.peak = {}
        self.stopped = threading.Event()
        self.thread = threading.Thread(target=self.run, daemon=True)

    def sizes(self):
        sizes = {}
        try:
            entries = list(os.scandir(self.directory))
        except FileNotFoundError:
            # The service creates the directory when it starts.
            entries = []
        for entry in entries:
            kind = entry.name.partition(".")[2]
            try:
                size = entry.stat(follow_symlinks=False).st_size
            except FileNotFoundError:
                continue
            sizes[kind] = sizes.get(kind, 0) + size
        sizes["total"] = sum(sizes.values())
        return sizes

    def sample(self):
        for kind, size in self.sizes().items():
            self.peak[kind] = max(size, self.peak.get(kind, 0))
        self.samples += 1

    def run(self):
        while not self.stopped.wait(self.interval):
            self.sample()

    def __enter__(self):
        self.sample()
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.stopped.set()
        self.thread.join()
        self.sample()

    def report(self):
        """Return the peaks and the sizes now, after the service stopped."""
        return {"peakBytes": dict(sorted(self.peak.items())), "afterStopBytes": dict(sorted(self.sizes().items())),
                "samples": self.samples, "intervalSeconds": self.interval}


def wait_for_saves(args, runtime, env):
    deadline = time.monotonic() + args.timeout
    while True:
        store = service_state(args, runtime, env).get("artifactStore") or {}
        if store.get("pending", 0) == 0:
            return store
        if time.monotonic() > deadline:
            raise TimeoutError("the artifact store did not finish saving")
        time.sleep(.2)


def previous_life(args, env, runtime, arm, targets, registration_root):
    """Run and stop one unmeasured service, as the daemon before a restart.

    Every worktree is attached and queried once, so a store arm saves the
    artifacts of all contexts. The service stops only after its saves finish.
    """
    started = time.monotonic_ns()
    life = {}
    # Sampling covers the whole service, so the checkpoint at Close counts.
    files = StoreFiles(runtime / "artifacts") if arm in STORE_ARMS else None
    with files or nullcontext(), shared.ProductTree() as tree, product(args, env, runtime, arm, tree, registration_root):
        with ExitStack() as stack:
            for probes in targets:
                client = stack.enter_context(agent(args, env, runtime, arm, probes[0].root, tree))
                client.initialize()
                for probe in probes:
                    observe_query(client, probe)
        if arm in STORE_ARMS:
            life["artifactStore"] = wait_for_saves(args, runtime, env)
    if files:
        life["storeFiles"] = files.report()
    life["elapsedMs"] = scale_worktrees.ms(started)
    return life


def observe_query(client, probe):
    started = time.monotonic_ns()
    answer = client.query(probe) if isinstance(client, IndexedMCP) else client.query(probe.query, probe.point)
    return shared.verified_latency(probe, answer, scale_worktrees.ms(started))


def initial_queries(client, probes, started):
    """Stop the first-result clock as soon as the first pair is verified."""
    answers = [observe_query(client, probes[0])]
    first_correct = scale_worktrees.ms(started)
    answers.extend(observe_query(client, probe) for probe in probes[1:])
    return answers, first_correct


def burst(client, probes, rounds):
    return [observe_query(client, probes[number % len(probes)]) for number in range(rounds)]


def warm_percentiles(warm):
    """Nearest-rank p50 and p95 across all clients in one observation."""
    values = sorted(query["ms"] for client in warm for query in client)
    return values[math.ceil(.50 * len(values)) - 1], values[math.ceil(.95 * len(values)) - 1]


def verified_operation(probe, operation, locations, elapsed, probe_index, excluded=0):
    normalized = oracle.normalize(probe.root, probe.selected, locations)
    if normalized != probe.expected[operation]:
        raise ValueError(f"{operation} differs from the independent oracle")
    row = {"operation": operation, "probeIndex": probe_index, "ms": elapsed,
           "operationMs": {operation: elapsed}, "answerSHA256": scale.semantic_digest(normalized)}
    if excluded:
        row["excludedNativeTestReferences"] = excluded
    return row


def operation_burst(client, probes, operation, count, gate):
    gate.wait()
    selected = [probes[number % len(probes)] for number in range(count)]
    if isinstance(client, IndexedMCP):
        responses = client.call_many(
            f"goplsd_index_{operation}",
            [client.query_arguments(probe, operation) for probe in selected],
        )
        return [
            verified_operation(probe, operation, payload["locations"], elapsed, number % len(probes))
            for number, (probe, (payload, elapsed)) in enumerate(zip(selected, responses, strict=True))
        ]
    method = f"textDocument/{operation}"
    requests = []
    for probe in selected:
        params = {"textDocument": {"uri": (client.root / probe.query["file"]).as_uri()},
                  "position": probe.point}
        if operation == "references":
            params["context"] = {"includeDeclaration": probe.query["includeDeclaration"]}
        requests.append((method, params))
    responses = client.peer.call_many(requests)
    rows = []
    for number, (probe, (locations, elapsed)) in enumerate(zip(selected, responses, strict=True)):
        excluded = 0
        if operation == "definition" and isinstance(locations, dict):
            locations = [locations]
        if operation == "references":
            locations, excluded = oracle.project_native_references(client.root, locations, client.include_tests)
        rows.append(verified_operation(
            probe, operation, locations, elapsed, number % len(probes), excluded,
        ))
    return rows


class Editor:
    def __init__(self, peer, probe):
        self.peer = peer
        self.uri = (probe.root / probe.query["file"]).as_uri()
        data = (probe.root / probe.query["file"]).read_text(encoding="utf-8").rstrip() + "\n"
        self.line = data.count("\n") + 1
        marker = "goplsdScaleOverlayMarker"
        text = data + f"\nfunc {marker}() {{}}\nfunc goplsdScaleOverlayUse() {{ {marker}() }}\n"
        peer.send(method="textDocument/didOpen", params={"textDocument": {
            "uri": self.uri, "languageId": "go", "version": 1, "text": text,
        }})
        self.params = {"textDocument": {"uri": self.uri},
                       "position": {"line": self.line + 1, "character": len("func goplsdScaleOverlayUse() { ")}}

    def query(self):
        started = time.monotonic_ns()
        locations = self.peer.call("textDocument/definition", self.params)
        elapsed = scale_worktrees.ms(started)
        if isinstance(locations, dict):
            locations = [locations]
        if not locations or len(locations) != 1:
            raise ValueError("editor did not find its unsaved declaration")
        location, = locations
        interval = location.get("targetSelectionRange") or location["range"]
        if (location.get("targetUri") or location["uri"]) != self.uri or interval["start"]["line"] != self.line:
            raise ValueError("editor returned an unexpected overlay location")
        return elapsed


@contextmanager
def editor(args, env, runtime, arm, tree, probe):
    mode = "broker" if arm in INDEXED_ARMS or arm == ENGINE else {SHARED: "retained", shared.INDEPENDENT: "independent"}[arm]
    started = time.monotonic_ns()
    with scale.lsp(args, env, probe.root, mode, runtime, tree,
                   stderr_path=getattr(args, "editor_log", None)) as peer:
        handshake, ready = peer.initialize(probe.root)
        overlay = Editor(peer, probe)
        latency = overlay.query()
        yield overlay, {"handshakeMs": handshake, "workspaceReadyMs": ready,
                        "firstOverlayQueryMs": latency, "elapsedMs": scale_worktrees.ms(started)}


def cpu_change(before, after):
    return after - before if before is not None and after is not None and after >= before else None


def engine_state(args, runtime, env, expected_sessions, *, broker_sha256=None):
    status = scale_request_path.control(args, runtime, env, "status")
    engine = validate_engine_state(status.get("backendProcesses"), expected_sessions)
    if broker_sha256 is not None:
        digest = acceptance_navigation.embedded_binary(status.get("backend"))
        if digest != broker_sha256:
            raise ValueError("the running engine differs from the measured broker")
        return dict(engine, brokerSHA256=digest)
    return engine


def validate_indexed_store(service, storage):
    store = service.get("artifactStore")
    if storage == "default":
        valid = (isinstance(store, dict) and type(store.get("saved")) is int and store["saved"] > 0
                 and all(type(store.get(k)) is int and store[k] == 0
                         for k in ("pending", "dropped", "failed", "graphsFailed"))
                 and type(service.get("storeErrors")) is int and service["storeErrors"] == 0)
    else:
        valid = storage == "off" and store is None and not service.get("storeErrors")
    if not valid or service.get("artifactStoreUnavailable"):
        raise ValueError(f"the indexed engine expected storage {storage}, but the reported store state disagrees")


def indexed_engine_state(args, runtime, env, service, clients):
    # Check the writer only after the timed calls and process samples.
    storage = getattr(args, "engine_single", None) or "off"
    if storage == "default" and (service.get("artifactStore") or {}).get("pending"):
        wait_for_saves(args, runtime, env)
        service.update(service_state(args, runtime, env))
    validate_indexed_store(service, storage)
    if service["mcpClients"] != clients:
        raise ValueError("the indexed engine requires one indexed client per worktree")
    return engine_state(args, runtime, env, 0, broker_sha256=args.broker_sha256)


def validate_engine_state(engine, expected_sessions):
    """Apply the same session check at capture and when reading raw observations."""
    if not isinstance(engine, dict) or engine.get("engine") != "embedded":
        raise ValueError("the candidate did not use the embedded engine")
    sessions = engine.get("sessions")
    if (not isinstance(sessions, dict) or type(sessions.get("editors")) is not int
            or type(sessions.get("opened")) is not int or sessions["editors"] != expected_sessions or sessions["opened"] != 0):
        raise ValueError("the embedded engine has an unexpected session count")
    return engine


def service_state(args, runtime, env):
    status = scale_request_path.control(args, runtime, env, "status")
    contexts = (status["manager"].get("contexts") or [])
    backends = status.get("backendProcesses") or []
    if getattr(args, "engine", False):
        if not isinstance(backends, dict) or backends.get("engine") != "embedded":
            raise ValueError("the indexed campaign expected the embedded engine")
        backends = []
    elif not isinstance(backends, list):
        raise ValueError("the native campaign expected a backend process list")
    state = {"indexedContexts": sum(item.get("indexed", False) for item in contexts),
             "mcpClients": sum(item["clients"] for item in contexts), "editorSessions": len(status.get("editors") or []),
             "nativeBackends": len(backends), "nativeSessions": sum(item["sessions"] for item in backends),
             "indexedInventoryScans": status["manager"].get("indexedInventoryScans", 0),
             "indexedInventorySeeds": status["manager"].get("indexedInventorySeeds", 0),
             "indexedProofAttempts": status["manager"].get("indexedProofAttempts", 0),
             "indexedCohortWaits": status["manager"].get("indexedCohortWaits", 0),
             "indexedCohortJoins": status["manager"].get("indexedCohortJoins", 0),
             "indexedCohortTimeouts": status["manager"].get("indexedCohortTimeouts", 0)}
    state["indexedContextProofs"] = {
        item["contextId"]: {key: item.get(key, 0) for key in (
            "indexedInventoryScans", "indexedProofAttempts", "indexedCohortWaits", "indexedCohortJoins",
            "indexedCohortTimeouts"
        )}
        for item in contexts if item.get("indexed")
    }
    index = status.get("index") or {}
    workspace = status.get("workspace") or {}
    state.update({key: workspace[key] for key in ("profileEvidenceHits", "profileEvidenceMisses") if key in workspace})
    for key in ("externalBytes", "externalHashedBytes", "externalGoCandidates", "externalObservationReuses",
                "externalObservations", "externalObservedHashedBytes", "externalObservedReusedBytes",
                "metadataJobs", "metadataReuses", "speculativeMetadataReuses", "typeChecks", "artifactEntries", "artifactHits", "groups",
                "compilerExportLoads", "compilerExportBytes", "retainedGraphBytes",
                "retainedExternalInventories", "retainedExternalFiles", "retainedExternalBytes", "stageNanos",
                "storeHits", "storeMisses", "storeErrors", "storedGraphs", "storedGraphMisses",
                "artifactStore", "artifactStoreUnavailable"):
        if key in index:
            state[key] = index[key]
    return state


def source_save(row, root, fixture, expected, client, tree, variant="body"):
    before, after = expected["identical"]["answers"], expected[variant]["answers"]
    witness = next((i for i, (old, new) in enumerate(zip(before, after, strict=True)) if old != new), None)
    if witness is None:
        raise ValueError("saved source fixture has no distinguishable semantic answer")
    previous = client.identity if isinstance(client, IndexedMCP) else None
    mutations = fixture["variants"][variant]
    cpu = tree.cpu_seconds()
    before_write = time.monotonic_ns()
    for mutation in mutations:
        oracle.replace(root, mutation)
    written = time.monotonic_ns()
    row["save"] = saved = {"writeMs": (written - before_write) / 1e6, "failedAttempts": []}
    if not isinstance(client, IndexedMCP):
        client.peer.send(method="workspace/didChangeWatchedFiles", params={"changes": [
            {"uri": (root / mutation["file"]).as_uri(), "type": 2} for mutation in mutations
        ]})
    probe = shared.probes(root, fixture, expected[variant])[witness]
    for _ in range(3):
        started = time.monotonic_ns()
        if previous:
            client.identity = None
            client.snapshot = None
        try:
            answer = observe_query(client, probe)
            if previous:
                identity = client.identity
                if identity["contextId"] != previous["contextId"] or identity["generation"] <= previous["generation"]:
                    raise ValueError("saved edit did not publish a current generation")
                saved["sameIndexEpoch"] = identity["backendEpoch"] == previous["backendEpoch"]
        except scale.MEASUREMENT_ERRORS as exc:
            saved["failedAttempts"].append(dict(scale_worktrees.failure(exc), elapsedMs=scale_worktrees.ms(started)))
            continue
        saved["firstCorrectMs"] = scale_worktrees.ms(written)
        saved["cpuSeconds"] = cpu_change(cpu, tree.cpu_seconds())
        saved["answerSHA256"] = answer["answerSHA256"]
        return
    raise ValueError("saved edit did not return its oracle answer")


def module_reconnect(args, env, runtime, tree, row, client, probe):
    previous = client.identity if isinstance(client, IndexedMCP) else None
    declaration = probe.root / "go.mod"
    before = declaration.read_bytes()
    before_write = time.monotonic_ns()
    declaration.write_bytes(before + b"\n// goplsd rebind benchmark, same package graph.\n")
    written = time.monotonic_ns()
    row["save"] = saved = {"writeMs": (written - before_write) / 1e6, "failedAttempts": []}
    cpu = tree.cpu_seconds()
    try:
        with agent(args, env, runtime, row["arm"], probe.root, tree) as replacement:
            handshake, ready = replacement.initialize()
            answer = observe_query(replacement, probe)
            if previous:
                identity = replacement.identity
                if identity["contextId"] == previous["contextId"]:
                    raise ValueError("declaration edit did not require a new binding")
                saved["sameIndexEpoch"] = identity["backendEpoch"] == previous["backendEpoch"]
            saved["reconnectCPUSeconds"] = cpu_change(cpu, tree.cpu_seconds())
            saved.update(firstCorrectMs=scale_worktrees.ms(written), initializeMs=handshake,
                         workspaceReadyMs=ready, answerSHA256=answer["answerSHA256"])
    except scale.MEASUREMENT_ERRORS as exc:
        saved["failedAttempts"].append(dict(scale_worktrees.failure(exc), elapsedMs=scale_worktrees.ms(written)))
        raise


class ReferenceBlocked(RuntimeError):
    """The host or caches were not ready for a timed launch."""


def reference_start(args, env, arm):
    if args.max_reference_load1 is not None and args.corpus != "small":
        def populated(key):
            path = Path(env[key])
            return path.is_dir() and next(path.iterdir(), None) is not None

        if not populated("GOMODCACHE") or populated("GOCACHE") == args.cold_build_cache or populated("GOPLSCACHE"):
            raise ReferenceBlocked("the prepared Go caches or empty gopls cache do not match the requested run")
    return reference_load(args, arm)


def reference_load(args, arm):
    """Wait for an idle host without checking the contents of already seeded caches."""
    try:
        return list(acceptance_runtime.reference_start(args.max_reference_load1, args.timeout, arm))
    except ValueError as exc:
        raise ReferenceBlocked(str(exc)) from exc


def execute_cell(args, runtime, targets, row, fixture, expected):
    env = oracle.environment(runtime, args.go, runtime, analysis_target=args.analysis_target)
    if args.workspace:
        env.pop("GOWORK", None)
    if args.shared_prepared_go_caches:
        env.update(GOCACHE=str(args.prepared / "gocache"), GOMODCACHE=str(args.prepared / "modcache"))
    if args.trace_log:
        env["GOPLSD_EXPERIMENT_TRACE"] = "1"
    if args.profiles:
        env["GOPLSD_EXPERIMENT_PROFILES"] = str(args.profiles)
    if not args.shared_prepared_go_caches:
        shared.seed_caches(args.prepared, runtime, build=not args.cold_build_cache)
    registration_root = args.prepared / "repository"
    if args.save_body or args.save_variant or args.reconnect_module:
        checkout = runtime / "checkout"
        scale.run("git", "-c", "advice.detachedHead=false", "clone", "-q", "--no-local", registration_root, checkout,
                  env=env, timeout=args.timeout)
        registration_root = checkout
        targets = [shared.probes(checkout, fixture, expected["identical"])]
    arm = row["arm"]
    if getattr(args, "after_restart", False):
        # Same runtime directory, environment, and caches: the index profile
        # covers them, and a restarted daemon keeps them.
        row["previousLife"] = previous_life(args, env, runtime, arm, targets, registration_root)
    guarded = reference_checks(args)
    if guarded:
        row["referenceLoadBefore"] = reference_start(args, env, arm)
    with shared.ProductTree(pss_by_role=args.pss_by_role, resources=True) as tree:
        try:
            started = time.monotonic_ns()
            with product(args, env, runtime, arm, tree, registration_root):
                row["productStartAndRegistrationMs"] = scale_worktrees.ms(started)
                overlay = (editor(args, env, runtime, arm, tree, targets[0][0])
                           if row["scenario"] == "mixed-editor" else nullcontext((None, None)))
                with overlay as (view, editor_start):
                    if editor_start:
                        row["editor"] = editor_start
                    attach = tree.cpu_seconds()
                    client_targets = [probes for probes in targets for _ in range(args.clients_per_worktree)]
                    with ExitStack() as stack:
                        clients = []
                        for probes in client_targets:
                            started = time.monotonic_ns()
                            client = stack.enter_context(agent(args, env, runtime, arm, probes[0].root, tree))
                            handshake, ready = client.initialize()
                            initial, first_correct = initial_queries(client, probes, started)
                            clients.append(client)
                            attached = {"elapsedMs": scale_worktrees.ms(started), "firstCorrectMs": first_correct,
                                        "initializeMs": handshake, "workspaceReadyMs": ready,
                                        "pairs": initial}
                            if args.operation:
                                attached["operationDigests"] = [
                                    {operation: scale.semantic_digest(probe.expected[operation])
                                     for operation in oracle.OPERATIONS}
                                    for probe in probes
                                ]
                            row["initial"].append(attached)
                        warm = tree.cpu_seconds()
                        row["attachCPUSeconds"] = cpu_change(attach, warm)
                        warm_state_before = service_state(args, runtime, env) if arm in INDEXED_ARMS else None
                        started = time.monotonic_ns()
                        if args.trace_log:
                            row["warmTraceStartUnixNs"] = time.time_ns()
                        with ThreadPoolExecutor(max_workers=len(clients) + int(view is not None)) as pool:
                            if args.operation:
                                gate = threading.Barrier(len(clients))
                                jobs = [pool.submit(operation_burst, client, probes, args.operation, args.rounds, gate)
                                        for client, probes in zip(clients, client_targets, strict=True)]
                            else:
                                jobs = [pool.submit(burst, client, probes, args.rounds)
                                        for client, probes in zip(clients, client_targets, strict=True)]
                            view_job = pool.submit(lambda: [view.query() for _ in range(args.rounds)]) if view else None
                            row["warm"] = [job.result() for job in jobs]
                            if view_job:
                                row["editor"]["warmOverlayMs"] = view_job.result()
                        if args.trace_log:
                            row["warmTraceEndUnixNs"] = time.time_ns()
                        row["warmWallMs"] = scale_worktrees.ms(started)
                        row["warmCPUSeconds"] = cpu_change(warm, tree.cpu_seconds())
                        if warm_state_before is not None:
                            warm_state_after = service_state(args, runtime, env)
                            counters = ("indexedInventoryScans", "indexedProofAttempts", "indexedCohortWaits",
                                        "indexedCohortJoins", "indexedCohortTimeouts")
                            deltas = {key + "Delta": warm_state_after[key] - warm_state_before[key]
                                      for key in counters}
                            deltas["indexedInventoryScanDelta"] = deltas.pop("indexedInventoryScansDelta")
                            if arm in STORE_ARMS or getattr(args, "engine_single", None) == "default":
                                # Saves run in the background after a publication;
                                # these show whether they overlapped the warm phase.
                                row["artifactStoreAroundWarm"] = {
                                    "before": warm_state_before.get("artifactStore"),
                                    "after": warm_state_after.get("artifactStore"),
                                }
                            row["warmService"] = {
                                "before": {key: warm_state_before[key] for key in counters},
                                "after": {key: warm_state_after[key] for key in counters},
                                **deltas,
                            }
                            before_contexts = warm_state_before["indexedContextProofs"]
                            after_contexts = warm_state_after["indexedContextProofs"]
                            row["warmService"]["contexts"] = {
                                context_id: {
                                    key + "Delta": values[key] - before_contexts.get(context_id, {}).get(key, 0)
                                    for key in values
                                }
                                for context_id, values in after_contexts.items()
                            }
                        row["steady"], row["steadyPSSBytes"] = shared.steady(args, tree, retry_exited=guarded)
                        if arm == ENGINE:
                            row["engine"] = engine_state(
                                args, runtime, env, len(clients) + int(view is not None), broker_sha256=args.broker_sha256,
                            )
                        if arm in INDEXED_ARMS:
                            state = service_state(args, runtime, env)
                            row["service"] = state
                            if indexed_engine(args):
                                row["engine"] = indexed_engine_state(args, runtime, env, state, len(clients))
                            requested = len(targets)
                            expected_editor_sessions = int(view is not None)
                            if (state["indexedContexts"] != requested or state["mcpClients"] != len(client_targets)
                                    or any(state[name] != expected_editor_sessions for name in
                                           ("editorSessions", "nativeSessions", "nativeBackends"))):
                                raise ValueError("indexed MCP did not preserve the requested service topology")
                            context_ids = [client.identity["contextId"] for client in clients]
                            by_worktree = context_ids[::args.clients_per_worktree]
                            expected_ids = [identity for identity in by_worktree for _ in range(args.clients_per_worktree)]
                            if len(set(by_worktree)) != requested or context_ids != expected_ids:
                                raise ValueError("indexed client identities do not match the requested worktrees")
                        if args.save_body or args.save_variant:
                            source_save(row, registration_root, fixture, expected, clients[0], tree,
                                        args.save_variant or "body")
                            if arm in INDEXED_ARMS:
                                saved_state = service_state(args, runtime, env)
                                for key in ("externalObservationReuses", "externalObservations",
                                            "externalObservedHashedBytes", "externalObservedReusedBytes",
                                            "metadataJobs", "metadataReuses", "speculativeMetadataReuses"):
                                    if key in state:
                                        row["save"][key] = saved_state[key] - state[key]
                        if args.reconnect_module:
                            module_reconnect(args, env, runtime, tree, row, clients[0], client_targets[0][0])
                    row["afterAgentsExit"] = tree.sample(memory=True)
        finally:
            memory = [sample["pssBytes"] for sample in row.get("steady", [])]
            peaks = [value for value in (tree.peak, *memory) if value is not None]
            row["peakPSSBytes"] = max(peaks) if peaks else None
            row["sampledResources"] = tree.resources


def target_probes(args, expected, fixture, count):
    targets = [shared.probes(args.prepared / f"w{number:02}", fixture, expected["identical"])
               for number in range(1, count + 1)]
    if args.variant != "identical":
        targets[-1] = shared.probes(args.prepared / args.variant, fixture, expected[args.variant])
    return targets


def evaluate(args):
    prepared = oracle.verify_prepared(args.prepared, args.corpus, args.analysis_target, go=args.go)
    if args.worktree_state == "diverged":
        with oracle.diverged_worktrees(args.prepared, args.go, prepared["revision"], max(args.contexts),
                                        corpus=args.corpus) as roots:
            return evaluate_prepared(args, prepared, roots)
    return evaluate_prepared(args, prepared)


def resume_observations(path, header):
    result = json.loads(path.read_text(encoding="utf-8"))
    # Older clean results omitted worktreeState. Older diverged results
    # always carried it alongside the divergence description.
    result.setdefault("worktreeState", "identical")
    if (any(key not in result or result[key] != value for key, value in header.items())
            or result.get("maxReferenceLoad1Before") != header.get("maxReferenceLoad1Before")
            or result.get("engineBatch", False) is not header.get("engineBatch", False)
            or result.get("engineSingle") != header.get("engineSingle")
            or result.get("divergedChanges") != header.get("divergedChanges")):
        raise ValueError("resume requires the same tools and workload")
    return result


def evaluate_prepared(args, prepared, diverged_roots=None):
    expected = json.loads(args.oracle.read_text(encoding="utf-8"))
    tools = oracle.validate_tools(args, exact=not args.smoke, expected=expected["tools"])
    # A platform oracle may have been created with --smoke only because the
    # experiment manifest pins another platform's executables. Exact replay is
    # still valid when the recorded tool digests are enforced above.
    if (expected["tools"] != tools or expected.get("layoutProbeSHA256")
            or expected.get("analysisTarget") != args.analysis_target
            or expected.get("indexTests", False) != args.index_tests
            or expected["corpus"] != args.corpus or expected["manifestSHA256"] != prepared["manifestSHA256"]):
        raise ValueError("fixture, oracle, and measured tools must match")
    fixture = oracle.query_fixture(args.corpus)
    args.workspace = fixture.get("workspace", False)
    build_info = scale.run(args.go, "version", "-m", args.broker)
    broker_vcs = dict(line.removeprefix("\tbuild\t").split("=", 1) for line in build_info.splitlines()
                      if line.startswith("\tbuild\tvcs.") and "=" in line)
    backend_info = scale.run(args.go, "version", "-m", args.backend)
    backend_vcs = dict(line.removeprefix("\tbuild\t").split("=", 1) for line in backend_info.splitlines()
                       if line.startswith("\tbuild\tvcs.") and "=" in line)
    header = {"format": 1, "fixture": prepared, "tools": tools, "brokerSHA256": scale.digest(args.broker),
              "brokerVCS": broker_vcs, "backendVCS": backend_vcs,
              "backendManifestSHA256": scale.digest(args.manifest), "harnessSHA256": scale.digest(Path(__file__)),
              "oracleSHA256": scale.digest(args.oracle), "platform": {"os": os.uname().sysname, "arch": os.uname().machine},
              "filesystem": filesystem_evidence(args.prepared),
              "samples": {"memoryIntervalSeconds": .5, "warmRoundsPerContext": args.rounds,
                          "clientsPerWorktree": args.clients_per_worktree,
                          "operation": args.operation,
                          "warmSchedule": ("simultaneous-per-agent" if args.operation else "sequential-per-agent"),
                          "memorySettleSeconds": (args.memory_settle_seconds if args.memory_settle_seconds is not None
                                                  else (0 if args.smoke or args.corpus == "small" else 3))},
              "cache": {"goBuild": ("shared prepared fixture cache" if args.shared_prepared_go_caches
                                    else "copied prepared fixture cache"),
                        "goModule": ("shared prepared offline cache" if args.shared_prepared_go_caches
                                     else "copied offline cache"),
                        "goplsDisk": "empty per cell", "os": "uncontrolled"},
              "requestedContexts": args.contexts, "scenarios": args.scenarios, "arms": args.arms, "repeats": args.repeats,
              "variant": args.variant, "worktreeState": args.worktree_state,
              "smoke": args.smoke, "limits": "extended" if args.extended else "default",
              "serviceRequestTimeoutSeconds": args.service_request_timeout, "indexTests": args.index_tests}
    if args.cold_build_cache:
        header["cache"]["goBuild"] = "empty per cell"
    guarded = reference_checks(args)
    if getattr(args, "engine_batch", False):
        header["engineBatch"] = True
    if getattr(args, "engine_single", None):
        header["engineSingle"] = args.engine_single
    if guarded:
        args.broker_sha256 = header["brokerSHA256"]
        profile = dict(oracle.manifest()["profile"]["environment"])
        if args.analysis_target:
            profile["GOOS"], profile["GOARCH"] = args.analysis_target.split("/")
        if args.workspace:
            profile.pop("GOWORK", None)
        header.update(host=scale.host_info(), analysisProfile=profile, oracleSmoke=expected.get("smoke", False),
                      maxReferenceLoad1Before=args.max_reference_load1)
    if getattr(args, "after_restart", False):
        header["afterRestart"] = True
    if args.trace_log:
        header["trace"] = {"profiles": bool(args.profiles)}
    header["samples"]["samplerSHA256"] = scale.digest(Path(shared.__file__))
    if args.pss_by_role:
        header["samples"]["pssByRole"] = True
    if args.save_body or args.save_variant:
        header["saveVariant"] = args.save_variant or "body"
    if args.reconnect_module:
        header["saveVariant"] = "module-comment-reconnect"
    if diverged_roots is not None:
        header["divergedChanges"] = oracle.diverged_changes(args.corpus, len(diverged_roots))
    cgroup = scale_worktrees.CGROUP
    if (cgroup / "cpu.max").exists():
        header["cgroup"] = {name: (cgroup / name).read_text().strip()
                            for name in ("cpu.max", "memory.max", "memory.swap.max")}
    result = dict(header, observations=[])
    if args.resume:
        result = resume_observations(args.output, header)
    return run_cells(args, result, fixture, expected["variants"], diverged_roots)


def run_cells(args, result, fixture, variants, diverged_roots):
    if any(row.get("oomKills") for row in result["observations"]):
        print("The prior record shows a change in the OOM kill count. Check memory and use a new output.", flush=True)
        return False
    guarded = reference_checks(args)
    completed = {(row["repeat"], row["scenario"], row["contexts"], row["arm"])
                 for row in result["observations"] if row["complete"] or guarded}
    for repeat in range(args.repeats):
        start = repeat % len(args.arms)
        arms = args.arms[start:] + args.arms[:start]
        for scenario in args.scenarios:
            for count in args.contexts:
                if diverged_roots is None:
                    targets = target_probes(args, variants, fixture, count)
                else:
                    targets = [shared.probes(root, fixture, variants["identical"])
                               for root in diverged_roots[:count]]
                for arm in arms:
                    key = repeat, scenario, count, arm
                    if key in completed:
                        continue
                    row = {"repeat": repeat, "scenario": scenario, "contexts": count, "arm": arm, "initial": []}
                    print(f"run {repeat + 1}/{args.repeats} {scenario} {count} {arm}", flush=True)
                    before_oom = shared.oom()
                    load_before = os.getloadavg() if guarded else None
                    with tempfile.TemporaryDirectory(prefix="sim-") as scratch:
                        try:
                            execute_cell(args, Path(scratch).resolve(), targets, row, fixture, variants)
                        except ReferenceBlocked as exc:
                            row.update(failurePhase="reference-preflight", failure=str(exc))
                        except scale.MEASUREMENT_ERRORS as exc:
                            row.update(scale_worktrees.failure(exc))
                    after_oom = shared.oom()
                    if load_before is not None:
                        row.update(hostLoadBefore=list(load_before), hostLoadAfter=list(os.getloadavg()))
                    row["oomKills"] = after_oom - before_oom if before_oom is not None and after_oom is not None else None
                    row["complete"] = ("failure" not in row and len(row["initial"]) == count * args.clients_per_worktree
                                       and not row["oomKills"])
                    result["observations"].append(row)
                    temporary = args.output.with_suffix(".pending")
                    scale.dump(temporary, result)
                    temporary.replace(args.output)
                    print(f"complete={row['complete']}", flush=True)
                    if row["oomKills"]:
                        print(f"Stopping after a change in the cgroup OOM kill count ({row['oomKills']:+d}). "
                              "The observation is saved. Check available memory before a new run.", flush=True)
                        return False
                    if row.get("failurePhase") == "reference-preflight":
                        print(f"BLOCKED: {row['failure']}", flush=True)
                        raise SystemExit(3)
    succeeded = {(row["repeat"], row["scenario"], row["contexts"], row["arm"])
                 for row in result["observations"] if row["complete"]}
    return len(succeeded) == args.repeats * len(args.arms) * len(args.contexts) * len(args.scenarios)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    protocol = oracle.manifest()
    parser.add_argument("corpus", choices=protocol["corpora"])
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--analysis-target", choices=oracle.ANALYSIS_TARGETS,
                        help="use a fixture and oracle qualified for this analysis target")
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--arms", nargs="+", choices=(*ARMS, INDEXED_BATCH, INDEXED_SNAPSHOT, *STORE_ARMS, ENGINE),
                        default=list(ARMS))
    engine_options(parser)
    parser.add_argument("--scenarios", nargs="+", choices=SCENARIOS, default=list(SCENARIOS))
    parser.add_argument("--contexts", nargs="+", type=int, default=[1, 5, 10])
    parser.add_argument("--clients-per-worktree", type=int, default=1, metavar="N",
                        help="connect N independent indexed MCP clients to every worktree")
    parser.add_argument("--variant", default="identical")
    parser.add_argument("--worktree-state", choices=("identical", "diverged"), default="identical",
                        help="apply the fixed per-agent edits to every worktree of the primary corpus")
    parser.add_argument("--repeats", type=int, default=5)
    parser.add_argument("--rounds", type=int, default=8)
    parser.add_argument("--operation", choices=oracle.OPERATIONS,
                        help="measure this one operation; --rounds requests are sent concurrently per agent")
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--max-reference-load1", type=float,
                        help="starting load limit for an engine comparison or independent gopls control")
    parser.add_argument("--service-request-timeout", type=int,
                        help="override the measured service's end-to-end request budget in seconds")
    parser.add_argument("--extended", action="store_true")
    parser.add_argument("--smoke", action="store_true")
    parser.add_argument("--resume", action="store_true")
    parser.add_argument("--trace-log", type=Path, help="capture private service traces for one indexed trial")
    parser.add_argument("--profiles", type=Path, help="write profiles into a new private directory during a trace trial")
    parser.add_argument("--pss-by-role", action="store_true", help="attribute steady process-tree PSS to roots and descendants")
    parser.add_argument("--memory-settle-seconds", type=float,
                        help="override the pre-sampling memory settle interval")
    caches = parser.add_mutually_exclusive_group()
    caches.add_argument("--shared-prepared-go-caches", action="store_true",
                        help="reuse prepared Go build and module cache paths across cells")
    caches.add_argument("--cold-build-cache", action="store_true",
                        help="copy only the prepared offline module cache into each new cell")
    parser.add_argument("--after-restart", action="store_true",
                        help="run and stop one unmeasured service in each indexed cell before the measured one")
    parser.add_argument("--index-tests", action="store_true",
                        help="include ordinary, augmented internal-test, and external-test package variants in indexed arms")
    mutation = parser.add_mutually_exclusive_group()
    mutation.add_argument("--save-body", action="store_true", help="time an oracle-verified body edit in an owned clone")
    mutation.add_argument("--save-variant", metavar="NAME",
                          help="time an oracle-verified named source variant in an owned clone")
    mutation.add_argument("--reconnect-module", action="store_true", help="time a verified reconnect after a go.mod comment edit")
    args = parser.parse_args()
    maximum = protocol["comparison"]["initialWorktrees"]
    fixture = protocol["corpora"][args.corpus]
    variants = fixture["variants"]
    if any(not 1 <= count <= maximum for count in args.contexts) or min(args.repeats, args.rounds, args.timeout) <= 0:
        parser.error(f"context counts must be between 1 and {maximum}; repeats, rounds, and timeout must be positive")
    limit = args.max_reference_load1
    if limit is not None and (not math.isfinite(limit) or limit < 0):
        parser.error("--max-reference-load1 must be nonnegative and finite")
    if args.engine_single:
        validate_single_schedule(parser, args, mac=False)
    elif args.engine_batch:
        if (args.corpus not in INDEXED_CORPORA or set(args.arms) != {INDEXED_BATCH, SHARED} or args.scenarios != ["saved"]
                or args.contexts != [10] or (args.rounds, args.repeats) != (8, 5) or not args.extended
                or args.max_reference_load1 is None or args.cold_build_cache or args.shared_prepared_go_caches
                or args.service_request_timeout is not None or args.variant != "identical" or args.smoke
                or args.index_tests or args.analysis_target):
            parser.error("--engine-batch requires the extended Ptah or x/tools batch pair with warm caches and a load limit")
        args.engine = True
    elif args.max_reference_load1 is not None:
        if not reference_checks(args):
            parser.error("--max-reference-load1 requires an engine comparison or independent-gopls alone")
        if args.arms == [shared.INDEPENDENT] and args.shared_prepared_go_caches:
            parser.error("the independent reference requires isolated Go caches")
    if args.service_request_timeout is not None and args.service_request_timeout <= 0:
        parser.error("service request timeout must be positive")
    if args.memory_settle_seconds is not None and args.memory_settle_seconds < 0:
        parser.error("memory settle seconds must be non-negative")
    if any(len(values) != len(set(values)) for values in (args.arms, args.scenarios, args.contexts)):
        parser.error("select unique arms, scenarios, and context counts")
    if args.operation and (args.scenarios != ["saved"] or args.save_body or args.save_variant
                           or args.reconnect_module or args.trace_log
                           or any(arm in (INDEXED_BATCH, INDEXED_SNAPSHOT, INDEXED_STORE) for arm in args.arms)):
        parser.error("an operation cohort requires saved files, latest single-query arms, and no edit or trace workload")
    if not 1 <= args.clients_per_worktree <= 16 or (args.clients_per_worktree > 1 and
                                                   (any(arm not in INDEXED_ARMS for arm in args.arms)
                                                    or args.save_body or args.save_variant
                                                    or args.reconnect_module or args.trace_log)):
        parser.error("multiple clients require 2–16 clients per worktree and an indexed-only timing run")
    if args.after_restart and (any(arm not in INDEXED_ARMS for arm in args.arms) or args.scenarios != ["saved"]
                               or args.save_body or args.save_variant or args.reconnect_module or args.trace_log):
        parser.error("--after-restart requires indexed arms, saved files, and no edit or trace workload")
    if args.output.exists() != args.resume:
        parser.error("select a new output file or use --resume")
    if args.shared_prepared_go_caches and any(not (args.prepared / name).is_dir() for name in ("gocache", "modcache")):
        parser.error("shared prepared Go caches require prepared gocache and modcache directories")
    if args.worktree_state == "diverged" and (args.corpus not in oracle.ATTACH_EDITS or args.variant != "identical"
                                             or args.save_body or args.save_variant or args.reconnect_module):
        parser.error("diverged worktrees require a frozen edit plan and no single-worktree variant or edit trial")
    if (args.save_body or args.save_variant or args.reconnect_module) and (args.contexts != [1] or args.variant != "identical"):
        parser.error("an edit trial starts from one unchanged checkout")
    save_variant = args.save_variant or ("body" if args.save_body else None)
    if save_variant is not None:
        if save_variant not in variants:
            parser.error("the selected source variant is absent from the frozen corpus")
        if any(Path(edit["file"]).name in ("go.work", "go.mod") for edit in variants[save_variant]):
            parser.error("a saved source variant must leave go.work and go.mod unchanged")
    if args.variant not in variants:
        parser.error("the selected checkout variant is absent from the frozen corpus")
    if args.reconnect_module and fixture.get("workspace"):
        parser.error("--reconnect-module requires a single-module corpus with a root go.mod")
    if args.reconnect_module and args.scenarios != ["saved"]:
        parser.error("the module reconnect uses saved-file clients")
    if args.trace_log and (args.resume or len(args.arms) != 1 or args.arms[0] not in INDEXED_ARMS or args.contexts != [1]
                           or len(args.scenarios) != 1 or args.repeats != 1):
        parser.error("trace requires one indexed MCP trial with one worktree")
    if args.profiles:
        if not args.trace_log:
            parser.error("profiles require --trace-log")
        args.profiles = args.profiles.resolve()
        args.profiles.mkdir(mode=0o700)
    args.mode = "control"
    args.prepared = args.prepared.resolve()
    args.manifest = args.manifest.resolve()
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    if not evaluate(args):
        raise SystemExit(1)


if __name__ == "__main__":
    main()
