"""Measure a paced, live 10-to-11 worktree comparison."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from dataclasses import dataclass, field
import json
import os
from pathlib import Path
import shutil
import socket
import statistics
import subprocess
import tempfile
import threading
import time

import scale
import scale_worktrees
import shared_index_oracle as oracle

INDEPENDENT = "independent-gopls"
STALE_GENERATION = -32002
MEASUREMENT_METHOD = "first-pair-and-stable-process-cpu-v1"


@dataclass(frozen=True)
class Probe:
    root: Path
    query: dict
    selected: set
    expected: dict
    offset: int
    point: dict

    def verify(self, answer):
        return oracle.verify(self.root, self.selected, answer, self.expected)


def disk_counters(path):
    """Read kernel storage counters, including waited-for children."""
    try:
        fields = dict(line.split() for line in (path / "io").read_text().splitlines())
        values = tuple(int(fields[key]) for key in ("read_bytes:", "write_bytes:"))
        return values if min(values) >= 0 else None
    except (OSError, KeyError, ValueError):
        return None


def linux_executable(path):
    try:
        return os.readlink(path / "exe")
    except OSError:
        return None


@dataclass
class _PSSWalk:
    # Linux process start ticks distinguish a reused PID between walks.
    roots: dict = field(default_factory=dict)
    can_retry: bool = True


def child_disappeared(path, error):
    if not isinstance(error, (FileNotFoundError, ProcessLookupError)):
        return False
    # A missing counters file in a live process is still a failed sample.
    try:
        path.stat()
    except (FileNotFoundError, ProcessLookupError):
        return True
    except OSError:
        pass
    return False


class ProductTree:
    """Sample only the owned product root and descendants, never the harness."""

    def __init__(self, pid=None, *, sample_interval=.5, pss_by_role=False, use_rss=False, resources=False,
                 darwin=None, backend_names=()):
        self.roots = {pid: "product"} if pid is not None else {}
        self.lock = threading.Lock()
        self.ticks = os.sysconf("SC_CLK_TCK")
        self.sample_interval = sample_interval
        self.pss_by_role = pss_by_role
        self.darwin = darwin
        self.disk = {}
        self.memory_key = "rssBytes" if use_rss else "pssBytes"
        self.memory_peak = "peakSampledRSSBytes" if use_rss else "peakSampledPSSBytes"
        if darwin is not None:
            self.memory_key = "physicalFootprintBytes"
            self.memory_peak = "peakSampledPhysicalFootprintBytes"
        self.page_size = os.sysconf("SC_PAGE_SIZE") if use_rss else None
        self.peak = None
        self.resources = {
            "validProductSamples": 0, "validDiskSamples": 0,
            self.memory_peak: None, "peakSampledProductFDs": None,
            "peakSampledDiskReadBytes": None, "peakSampledDiskWrittenBytes": None,
        } if resources else None
        self.backend_names = backend_names
        if resources and backend_names:
            self.resources.update(validBackendSamples=0, missingBackendSamples=0,
                                  minSampledBackends=None, maxSampledBackends=None)
        self.stop = threading.Event()
        self.worker = threading.Thread(target=self.poll, daemon=True)

    def __enter__(self):
        self.worker.start()
        return self

    def __exit__(self, *_):
        self.stop.set()
        self.worker.join()

    def add(self, pid, role):
        with self.lock:
            self.roots[pid] = role

    def exited(self, pid, _role):
        with self.lock:
            self.roots.pop(pid, None)

    def poll(self):
        while not self.stop.is_set():
            self.sample_resources()
            self.stop.wait(self.sample_interval)

    def sample_resources(self):
        # A window can end while the reader is walking a tree. Never charge
        # an in-flight setup sample to the subsequent measured workload.
        with self.lock:
            window = self.resources
        sample = self.sample(memory=True, disk=window is not None)
        with self.lock:
            if self.resources is not window:
                return
            if sample[self.memory_key] is not None:
                self.peak = max(self.peak or 0, sample[self.memory_key])
            if window is not None and "memorySamplesBytes" in window:
                window["memorySamplesBytes"].append(sample.get(self.memory_key) if sample["processCount"] else None)
            if window is not None and self.backend_names:
                count = sample.get("backendProcesses")
                if count is None:
                    window["missingBackendSamples"] += 1
                else:
                    window["validBackendSamples"] += 1
                    for key, bound in (("minSampledBackends", min), ("maxSampledBackends", max)):
                        window[key] = count if window[key] is None else bound(window[key], count)
            if window is not None and sample["processCount"] and sample.get(self.memory_key) is not None:
                self.record_resources(sample)

    def record_resources(self, sample):
        # A parent inherits a reaped child's I/O. Sum only within a stable
        # sample, then keep the peak across samples, never a sum over time.
        record = self.resources
        record["validProductSamples"] += 1
        for field, peak in ((self.memory_key, self.memory_peak), ("descriptors", "peakSampledProductFDs"),
                            ("diskReadBytes", "peakSampledDiskReadBytes"),
                            ("diskWrittenBytes", "peakSampledDiskWrittenBytes")):
            if sample.get(field) is not None:
                record[peak] = max(record[peak] or 0, sample[field])
        if sample.get("diskReadBytes") is not None:
            record["validDiskSamples"] += 1

    def cpu_seconds(self):
        for _ in range(3):
            cpu = self.sample()["cpuSeconds"]
            if cpu is not None:
                return cpu
        return None

    def sample(self, *, memory=False, disk=False, retry_exited=False):
        with self.lock:
            roles = self.roots.copy()
        # Inspect only the broker subtree during resource sampling. CPU
        # snapshots and stand-alone client trees do not need executable names.
        names = self.backend_names if disk and "broker" in roles.values() else ()
        if self.darwin is not None:
            row = self.darwin.sample(roles, memory=memory, disk=self.disk if disk else None, backend_names=names)
            if row is not None:
                # The reader updates these lifetime counters only after
                # validating the full tree. Count each process incarnation once.
                if disk:
                    row["diskReadBytes"] = sum(pair[0] for pair in self.disk.values())
                    row["diskWrittenBytes"] = sum(pair[1] for pair in self.disk.values())
                row.pop("cpuOwnByIncarnation", None)
                return row
        if self.darwin is not None or not Path("/proc/self/stat").exists():
            return {"cpuSeconds": None, self.memory_key: None, "processCount": None, "rootProcessCount": None, "descriptors": None}
        if not (retry_exited and memory and not disk and self.page_size is None):
            return self._linux_sample(roles, names, memory, disk)
        # One steady PSS slot may restart immediately if a child vanished
        # during the walk. Never mix processes or counters from two walks.
        attempt = _PSSWalk()
        first = self._linux_sample(roles, names, memory, disk, attempt)
        if first["pssBytes"] is not None or not attempt.can_retry:
            return first
        retry = _PSSWalk()
        second = self._linux_sample(roles, names, memory, disk, retry)
        with self.lock:
            if self.roots != roles or attempt.roots != retry.roots:
                return first
        second["exitedChildAttempt"] = first
        return second

    def _linux_sample(self, roles, names, memory, disk, walk=None):
        visited = set()
        pending = list(roles.items())
        roots = len(pending)
        if not roots:
            return {"cpuSeconds": 0.0, self.memory_key: 0 if memory else None, "processCount": 0,
                    "rootProcessCount": 0, "descriptors": 0 if memory else None}
        ticks = memory_bytes = descriptors = count = 0
        by_role = {}
        missing = False
        waited = {}
        executables = {}
        backend_tree_known = bool(names)
        io_complete = disk
        read_bytes = written_bytes = 0
        while pending:
            pid, family = pending.pop()
            if pid in visited:
                continue
            visited.add(pid)
            family = roles.get(pid, family)
            path = Path("/proc") / str(pid)
            try:
                stat = (path / "stat").read_text().rpartition(")")[2].split()
                if walk is not None and pid in roles:
                    walk.roots[pid] = stat[19]
                if not memory or disk:
                    waited[path / "stat"] = (stat[13:15], stat[19])
                if names and family == "broker" and pid not in roles:
                    executables[path] = linux_executable(path)
                if io_complete:
                    counters = disk_counters(path)
                    if counters is None:
                        io_complete = False
                    else:
                        read_bytes += counters[0]
                        written_bytes += counters[1]
                # Include waited descendants, whose ticks are no longer visible.
                ticks += sum(int(stat[field]) for field in (11, 12, 13, 14))
                count += 1
                for task in (path / "task").iterdir():
                    try:
                        pending.extend((int(child), family) for child in (task / "children").read_text().split())
                    except FileNotFoundError:
                        # An exited thread or missing procfs children file
                        # cannot establish that the broker had no backend.
                        if names and family == "broker":
                            backend_tree_known = False
                if memory:
                    if self.page_size is not None:
                        resident = int((path / "statm").read_text().split()[1]) * self.page_size
                    else:
                        resident = next(int(line.split()[1]) * 1024 for line in
                                        (path / "smaps_rollup").read_text().splitlines() if line.startswith("Pss:"))
                    memory_bytes += resident
                    if self.pss_by_role and self.page_size is None:
                        role = family if pid in roles else family + "-descendants"
                        by_role[role] = by_role.get(role, 0) + resident
                    descriptors += len(list((path / "fd").iterdir()))
            except (PermissionError, ProcessLookupError, FileNotFoundError, StopIteration) as error:
                if walk is not None and (pid in roles or not child_disappeared(path, error)):
                    walk.can_retry = False
                missing = True
        stable = not missing
        for path, previous in waited.items():
            try:
                if names and path.parent in executables and linux_executable(path.parent) != executables[path.parent]:
                    executables[path.parent] = None
                stat = path.read_text().rpartition(")")[2].split()
                if (stat[13:15], stat[19]) != previous:
                    stable = False
                    break
            except (PermissionError, FileNotFoundError, ProcessLookupError):
                stable = False
                break
        result = {"cpuSeconds": ticks / self.ticks if count and not memory and stable else None,
                  self.memory_key: memory_bytes if memory and count and not missing else None, "processCount": count,
                  "rootProcessCount": roots, "descriptors": descriptors if memory and not missing else None}
        if self.pss_by_role and self.page_size is None and memory and not missing:
            result["pssByRoleBytes"] = by_role
        if backend_tree_known and stable and all(executables.values()):
            result["backendProcesses"] = sum(os.path.basename(exe).removesuffix(" (deleted)") in names
                                             for exe in executables.values())
        if io_complete and stable and count:
            result.update(diskReadBytes=read_bytes, diskWrittenBytes=written_bytes)
        return result


class Candidate:
    def __init__(self, peer, root, context, *, layout_study=False):
        self.peer = peer
        self.root = root
        self.context = context
        self.layout_study = layout_study
        self.generation = None
        self.tags = []
        self.work = None

    def initialize(self):
        started = time.monotonic_ns()
        self.publish("attach", {"root": str(self.root), "tags": self.tags})
        return None, scale_worktrees.ms(started)

    def publish(self, method, fields):
        answer = self.peer.call(method, dict(fields, checkout=self.context))
        if answer["checkout"] != self.context or answer["generation"] == self.generation:
            raise ValueError("candidate returned invalid publication provenance")
        self.generation = answer["generation"]
        self.tags = answer["tags"]
        self.work = answer["work"]

    def update(self, tags=None):
        fields = {"generation": self.generation}
        if tags is not None:
            fields["tags"] = tags
        self.publish("update", fields)

    def query_params(self, query, offset, generation, historical):
        return {"checkout": self.context, "generation": generation, "file": query["file"],
                "offset": offset, "includeDeclaration": query["includeDeclaration"], "historical": historical}

    def reject_stale(self, query, offset, generation, *, historical=False):
        params = self.query_params(query, offset, generation, historical)
        for op in oracle.OPERATIONS:
            try:
                self.peer.call(op, params)
            except scale.RPCError as error:
                if error.code == STALE_GENERATION:
                    continue
                raise
            raise ValueError(f"{op} accepted a stale generation")

    def query(self, query, offset, *, generation=None, history_tags=None, operations=oracle.OPERATIONS):
        answers = {}
        operation_ms = {}
        number = self.generation if generation is None else generation
        historical = history_tags is not None
        for op in operations:
            if self.layout_study:
                started = time.monotonic_ns()
            answer = self.peer.call(op, self.query_params(query, offset, number, historical))
            if self.layout_study:
                operation_ms[op] = scale_worktrees.ms(started)
            tags = history_tags if historical else self.tags
            if (answer["checkout"] != self.context or answer["generation"] != number
                    or answer["coverage"] != "complete" or answer["tags"] != tags
                    or answer["historical"] != historical):
                raise ValueError("candidate returned invalid snapshot provenance")
            answers[op] = [oracle.as_location(self.root, span) for span in answer["locations"]]
        if operation_ms:
            answers["operationMs"] = operation_ms
        return answers


@contextmanager
def connect(args, env, runtime, arm, root, context, tree=None):
    if arm in ("shared-gopls", INDEPENDENT):
        mode = "independent" if arm == INDEPENDENT else "retained"
        sampler = tree if arm == INDEPENDENT else None
        with scale.lsp(args, env, root, mode, runtime, sampler) as peer:
            yield oracle.Native(peer, root, ())
    else:
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as conn:
            conn.settimeout(args.timeout)
            conn.connect(str(runtime / "index.sock"))
            peer = scale.Peer(conn.fileno(), conn.fileno(), args.timeout, lsp=False)
            client = Candidate(peer, root, context, layout_study=getattr(args, "layout_study", False))
            try:
                yield client
            finally:
                if client.generation is not None:
                    peer.call("release", {"checkout": context, "generation": client.generation})


@contextmanager
def product(args, env, runtime, arm, row=None):
    if arm == INDEPENDENT:
        if row is not None:
            row["workerStartupMs"] = None  # Each measured attach starts its own native server.
        with ProductTree() as tree:
            yield tree
        return
    if arm == "shared-gopls":
        endpoint = runtime / "stock.sock"
        command = [args.backend, "serve", f"-listen=unix;{endpoint}", "-listen.timeout=10m"]
    else:
        endpoint = runtime / "index.sock"
        command = [args.candidate, "--socket", endpoint, "--go", args.go,
                   "--reuse=" + arm.rsplit("-", 1)[-1], "--layout", args.layout]
    started = time.monotonic_ns()
    stderr = None
    if row is not None and args.diagnostics:
        stderr = args.diagnostics / f"{row['repeat']}-{row['arm']}-{row['scenario']}.log"
    with scale.process(command, env, runtime, "product", None, stderr_path=stderr) as process:
        scale.wait_for_socket(endpoint, process, args.timeout)
        if row is not None:
            row["workerStartupMs"] = scale_worktrees.ms(started)
        with ProductTree(process.pid) as tree:
            yield tree


def probes(root, fixture, expected):
    selected = set(expected["selected"])
    return [Probe(root, query, selected, result, *oracle.query_point(root, query))
            for query, result in zip(fixture["queries"], expected["answers"], strict=True)]


def request(client, probe):
    started = time.monotonic_ns()
    answer = client.query(probe.query, probe.offset if isinstance(client, Candidate) else probe.point)
    elapsed = scale_worktrees.ms(started)
    return answer, elapsed


def verified_request(client, probe):
    answer, elapsed = request(client, probe)
    return verified_latency(probe, answer, elapsed)


def verified_latency(probe, answer, elapsed):
    answer = oracle.project_answer(probe.root, answer)
    row = {"ms": elapsed, "answerSHA256": scale.semantic_digest(probe.verify(answer))}
    if "excludedNativeReferences" in answer:
        row["excludedNativeTestReferences"] = answer["excludedNativeReferences"]
    if "operationMs" in answer:
        row["operationMs"] = answer["operationMs"]
        row["referenceSpans"] = len(answer["references"])
    return row


def admitted(stack, args, env, runtime, arm, root, context, tree):
    started = time.monotonic_ns()
    client = stack.enter_context(connect(args, env, runtime, arm, root, context, tree))
    connected = scale_worktrees.ms(started)
    handshake, ready = client.initialize()
    row = {"checkout": context, "connectedMs": connected,
           "initializeMs": handshake, "loadedMs": ready, "elapsedMs": scale_worktrees.ms(started)}
    if isinstance(client, Candidate):
        row["work"] = client.work
    return client, row


def initial_cell(stack, args, env, runtime, arm, initial, protocol, row, tree):
    spacing = 0 if qualification(args) else protocol["scheduledInitialAdmissionSpacingSeconds"]
    started = time.monotonic()
    clients = []
    for number, target in enumerate(initial):
        scheduled = number * spacing
        time.sleep(max(0, started + scheduled - time.monotonic()))
        offset = time.monotonic() - started
        client, readiness = admitted(stack, args, env, runtime, arm, target[0].root, f"w{number + 1:02}", tree)
        readiness["firstQueries"] = [verified_request(client, probe) for probe in target]
        readiness["scheduledOffsetMs"] = scheduled * 1000
        readiness["actualStartOffsetMs"] = offset * 1000
        row["initial"].append(readiness)
        clients.append(client)
        if number == 0:
            row["oneWorktreeSteady"], row["oneWorktreePSSBytes"] = steady(args, tree)
    return clients


def warm_burst(client, probes, rounds):
    return [verified_request(client, probes[round_number % len(probes)]) for round_number in range(rounds)]


def boundary(stack, args, env, runtime, arm, initial, clients, added, tree, workers):
    def background(client, probe):
        begin.wait()
        return request(client, probe)

    def load():
        begin.wait()
        started = time.monotonic_ns()
        client, readiness = admitted(stack, args, env, runtime, arm, added[0].root, "w11", tree)
        replies = []
        first = None
        for probe in added:
            replies.append(request(client, probe))
            if first is None:
                first = scale_worktrees.ms(started)
        return readiness, replies, first

    begin = threading.Event()
    with ThreadPoolExecutor(max_workers=workers + bool(added)) as pool:
        addition = pool.submit(load) if added else None
        tasks = [pool.submit(background, client, target[0]) for client, target in zip(clients, initial, strict=True)]
        started = time.monotonic_ns()
        before = tree.cpu_seconds()
        begin.set()
        background_replies = [task.result() for task in tasks]
        added_reply = addition.result() if addition else None
        elapsed = scale_worktrees.ms(started)
        after = tree.cpu_seconds()
    observation = {"elapsedMs": elapsed, "cpuBeforeSeconds": before, "cpuAfterSeconds": after,
                   "cpuSeconds": after - before if before is not None and after is not None else None}
    observation["background"] = [
        verified_latency(target[0], answer, latency)
        for target, (answer, latency) in zip(initial, background_replies, strict=True)]
    if added_reply:
        readiness, replies, elapsed = added_reply
        observation.update(firstCorrectMs=elapsed, added=readiness)
        readiness["firstQueries"] = [
            verified_latency(probe, answer, latency)
            for probe, (answer, latency) in zip(added, replies, strict=True)]
    return observation


def seed_caches(prepared, runtime, *, build=True):
    for name in ("gocache", "modcache") if build else ("modcache",):
        source = prepared / name
        if source.exists():
            # Copy the seed directory even when preparation put it on a
            # separate volume. Copying that symlink would share the cache.
            source = source.resolve(strict=True)
            if os.uname().sysname == "Linux":
                # Copy-on-write when the fixture filesystem supports it.
                subprocess.run(["cp", "-a", "--reflink=auto", source, runtime / name], check=True)
            else:
                shutil.copytree(source, runtime / name)


def qualification(args):
    return args.smoke or args.corpus == "small"


def steady(args, tree, *, retry_exited=False):
    settle = getattr(args, "memory_settle_seconds", None)
    if settle is None:
        settle = 0 if qualification(args) else 3
    if settle:
        time.sleep(settle)
    samples = []
    for number in range(1 if qualification(args) else 5):
        if number:
            time.sleep(1)
        samples.append(tree.sample(memory=True, retry_exited=retry_exited))
    memory = [item["pssBytes"] for item in samples if item["pssBytes"] is not None]
    return samples, statistics.median(memory) if len(memory) == len(samples) else None


@contextmanager
def layout_phase(args, tree, row, label):
    if not args.layout_study or row["arm"] != "prototype-reuse-on":
        yield
        return
    with tree.lock:
        pid, = tree.roots
    with ProductTree(pid, sample_interval=.05) as phase:
        cpu_before = phase.cpu_seconds()
        yield
        cpu_after = phase.cpu_seconds()
        last = phase.sample(memory=True)["pssBytes"]
    peaks = [item for item in (phase.peak, last) if item is not None]
    row.setdefault("layoutPhases", {})[label] = {
        "cpuSeconds": cpu_after - cpu_before if None not in (cpu_before, cpu_after) else None,
        "sampledPeakPSSBytes": max(peaks) if peaks else None,
        "sampleIntervalSeconds": phase.sample_interval,
    }


def baseline_cell(args, arm, initial, added, runtime, protocol, row):
    env = oracle.environment(runtime, args.go, runtime)
    seed_caches(args.prepared, runtime)
    workers = protocol["queryWorkers"]
    with product(args, env, runtime, arm, row) as tree:
        with ExitStack() as stack:
            startup = time.monotonic_ns()
            initialized = tree.cpu_seconds()
            try:
                clients = initial_cell(stack, args, env, runtime, arm, initial, protocol, row, tree)
            except scale.MEASUREMENT_ERRORS:
                row["admissionFailureSample"] = tree.sample(memory=True)
                row["peakPSSBytes"] = tree.peak
                raise
            settled = tree.cpu_seconds()
            row["initialWallMs"] = scale_worktrees.ms(startup)
            row["initialCPUSeconds"] = settled - initialized if None not in (settled, initialized) else None
            rounds = 2 if qualification(args) else protocol["warmRoundsPerWorktree"]
            with layout_phase(args, tree, row, "warmLookup"), ThreadPoolExecutor(max_workers=workers) as pool:
                futures = [pool.submit(warm_burst, client, target, rounds)
                           for client, target in zip(clients, initial, strict=True)]
                row["warm"] = [result.result() for result in futures]
            row["steady"], row["steadyPSSBytes"] = steady(args, tree)
            # A separate fresh process is used for the ten-only control.
            row["boundary"] = boundary(stack, args, env, runtime, arm, initial, clients, added, tree, workers)
            if added:
                row["addedSteady"], row["addedPSSBytes"] = steady(args, tree)
                if row["addedPSSBytes"] is not None and row["steadyPSSBytes"] is not None:
                    row["deltaPSSBytes"] = row["addedPSSBytes"] - row["steadyPSSBytes"]
            if arm in ("prototype-reuse-on", "prototype-reuse-off"):
                row["candidateStats"] = candidate_stats(runtime, args.timeout)
                if args.wire:
                    with layout_phase(args, tree, row, "serialize"):
                        row["layoutWire"] = candidate_stats(runtime, args.timeout, "measureLayoutWire")
        row["peakPSSBytes"] = tree.peak


def candidate_stats(runtime, timeout, method="stats"):
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as conn:
        conn.settimeout(timeout)
        conn.connect(str(runtime / "index.sock"))
        return scale.Peer(conn.fileno(), conn.fileno(), timeout, lsp=False).call(method, {})


def validate(args, protocol):
    fixture = oracle.verify_prepared(args.prepared, args.corpus, go=args.go)
    expected = json.loads(args.oracle.read_text())
    tools = oracle.validate_tools(args, exact=not args.smoke)
    layout_probe = scale.digest(oracle.LAYOUT_PROBE) if args.layout_study else None
    if expected["tools"] != tools or expected["smoke"] != args.smoke or expected.get("layoutProbeSHA256") != layout_probe:
        raise ValueError("oracle executable identity or smoke setting differs")
    digest = scale.digest(oracle.MANIFEST)
    if any(item["corpus"] != args.corpus or item["manifestSHA256"] != digest for item in (fixture, expected)):
        raise ValueError("oracle or prepared workspace differs from the manifest")
    if not args.smoke:
        platform = protocol["platform"]
        cgroup = scale_worktrees.CGROUP
        quota, period = (cgroup / "cpu.max").read_text().split()
        if (os.uname().sysname.lower() != platform["os"] or os.uname().machine != "x86_64"
                or int(quota) / int(period) != platform["cpuQuota"]
                or int((cgroup / "memory.max").read_text()) != platform["memoryLimitBytes"]
                or int((cgroup / "memory.swap.max").read_text()) != platform["swapExtraBytes"]):
            raise ValueError("Linux cgroup platform differs from the frozen protocol")
    return expected["variants"], {"fixture": fixture, "tools": tools, "smoke": args.smoke,
                                  "layout": args.layout, "candidateSHA256": scale.digest(args.candidate)
                                  if args.candidate else None, "manifestSHA256": digest}


def measure(args):
    protocol = oracle.manifest()
    expected, header = validate(args, protocol)
    comparison = protocol["comparison"]
    header["platform"] = {"os": os.uname().sysname, "arch": os.uname().machine, "release": os.uname().release}
    header["cpuClockTicksPerSecond"] = os.sysconf("SC_CLK_TCK")
    header["oracleSHA256"] = scale.digest(args.oracle)
    header["harnessSHA256"] = scale.digest(Path(__file__))
    header["oracleDriverSHA256"] = scale.digest(Path(oracle.__file__))
    header["supportScriptsSHA256"] = {Path(module.__file__).name: scale.digest(Path(module.__file__))
                                      for module in (scale, scale_worktrees)}
    header["measurementMethod"] = MEASUREMENT_METHOD
    header["measureWire"] = args.wire
    if not args.smoke:
        header["cgroup"] = protocol["platform"]
    arms = args.arms or comparison["arms"]
    if any(arm in ("prototype-reuse-on", "prototype-reuse-off") for arm in arms) and not args.candidate:
        raise ValueError("candidate arm requires --candidate")
    fixture = oracle.query_fixture(args.corpus, args.layout_study)
    count = 2 if args.smoke else comparison["initialWorktrees"]
    initial = [probes(args.prepared / f"w{number:02}", fixture, expected["identical"])
               for number in range(1, count + 1)]
    results = dict(header, observations=[])
    if args.resume:
        prior = json.loads(args.output.read_text())
        if {k: v for k, v in prior.items() if k not in ("observations", "earlierAttempts")} != header:
            raise ValueError("resume requires the same inputs")
        results = prior
    def row_key(row):
        return row["repeat"], row["scenario"], row["arm"]

    positions = {row_key(row): i for i, row in enumerate(results["observations"])}
    if len(positions) != len(results["observations"]):
        raise ValueError("duplicate active observations")
    recorded = {row_key(row) for row in results["observations"] if row["complete"]}
    for repeat, order in enumerate(comparison["order"][:1] if qualification(args) else comparison["order"]):
        if args.repeat is not None and repeat != args.repeat:
            continue
        for arm in (item for item in (*order, INDEPENDENT) if item in arms):
            for scenario in [*fixture["variants"], "ten-only"]:
                if (args.scenarios and scenario not in args.scenarios) or (repeat, scenario, arm) in recorded:
                    continue
                added = probes(args.prepared / scenario, fixture, expected[scenario]) if scenario in expected else None
                with tempfile.TemporaryDirectory(prefix="si-run-") as scratch:
                    runtime = Path(scratch)
                    row = {"repeat": repeat, "arm": arm, "scenario": scenario, "initial": []}
                    print(f"run {repeat} {arm} {scenario}", flush=True)
                    before_oom = oom()
                    try:
                        baseline_cell(args, arm, initial, added, runtime, comparison, row)
                    except (ValueError, OSError, EOFError, RuntimeError, subprocess.SubprocessError) as exc:
                        row.update(scale_worktrees.failure(exc))
                    after_oom = oom()
                    row["oomKills"] = after_oom - before_oom if before_oom is not None and after_oom is not None else None
                    row["complete"] = "failure" not in row and len(row["initial"]) == count and not row["oomKills"]
                    previous = positions.get(row_key(row))
                    if previous is None:
                        results["observations"].append(row)
                    else:
                        results.setdefault("earlierAttempts", []).append(results["observations"][previous])
                        results["observations"][previous] = row
                    pending = args.output.with_suffix(".pending")
                    scale.dump(pending, results)
                    pending.replace(args.output)
                    print(f"complete={row['complete']}", flush=True)
    return all(row["complete"] for row in results["observations"])


def oom():
    try:
        return scale_worktrees.counters("memory.events")["oom_kill"]
    except FileNotFoundError:
        return None


def cli():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("corpus", choices=oracle.manifest()["corpora"])
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--candidate", type=scale.absolute_program)
    parser.add_argument("--layout", default="plain", choices=("plain", "dense", "postings"))
    parser.add_argument("--arms", choices=(*oracle.manifest()["comparison"]["arms"], INDEPENDENT), nargs="+")
    parser.add_argument("--scenarios", choices=("identical", "body", "api", "ten-only"), nargs="+")
    parser.add_argument("--repeat", type=int, choices=range(oracle.manifest()["comparison"]["repetitions"]))
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--resume", action="store_true")
    parser.add_argument("--smoke", action="store_true")
    parser.add_argument("--wire", action="store_true", help="serialize a layout outside the timing gates")
    parser.add_argument("--layout-study", action="store_true", help="use the fixed frequent-reference probe")
    parser.add_argument("--diagnostics", type=Path, help="store private backend logs outside published evidence")
    args = parser.parse_args()
    args.prepared = args.prepared.resolve()
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    if args.output.exists() != args.resume:
        parser.error("select a new output file or use --resume")
    if args.diagnostics:
        args.diagnostics.mkdir(parents=True, exist_ok=True)
        args.diagnostics = args.diagnostics.resolve()
    if not measure(args):
        raise SystemExit(1)


if __name__ == "__main__":
    cli()
