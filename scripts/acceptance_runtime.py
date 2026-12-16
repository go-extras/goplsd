"""Record bounded operation and owned-process samples for a campaign cell."""

from collections import Counter
from contextlib import contextmanager
import os
import platform
from pathlib import Path
import tempfile
import threading
import time

import acceptance_verdict
import scale


SAMPLE_INTERVAL = 0.25
MAX_RESOURCE_SAMPLES = 4096
CACHE_STATES = {"module": "prepared", "goBuild": "empty", "memoryIndex": "empty", "sqlite": "off"}
NAVIGATION_OPERATIONS = {"definition": "Definition", "references": "References"}


def platform_target(system, machine):
    architecture = machine.lower()
    architecture = {"aarch64": "arm64", "x86_64": "amd64"}.get(architecture, architecture)
    return system.lower() + "/" + architecture


def host_target():
    return platform_target(platform.system(), platform.machine())


def observed_system(go, repository, *, reference=False):
    from scale_indexed_binary_ab import filesystem_type

    host = scale.host_info()
    target = "/".join(scale.run(go, "env", "GOHOSTOS", "GOHOSTARCH").splitlines())
    filesystem = filesystem_type(repository)
    if target != host_target() or filesystem == "unknown" or not host["memoryBytes"]:
        raise ValueError("missing native host identity, filesystem, or memory evidence")
    system = {"target": target, "filesystem": filesystem, "logicalCPUs": host["logicalCPUs"],
              "memoryBytes": host["memoryBytes"], "processor": host["processor"]}
    if os.name == "posix":
        import resource

        soft, hard = resource.getrlimit(resource.RLIMIT_NOFILE)
        system["fileDescriptorLimit"] = {"soft": soft, "hard": hard}
    if reference:
        scratch = filesystem_type(Path(tempfile.gettempdir()).resolve(strict=True))
        if scratch == "unknown" or not system["processor"]:
            raise ValueError("missing reference host processor or measurement filesystem")
        system.update(osRelease=host["release"], scratchFilesystem=scratch)
    return system


def reference_start(limit, timeout, arm):
    """Let preflight load settle without spending the timed operation budget."""
    before = os.getloadavg()
    if limit is None:
        return before
    if not acceptance_verdict.metric(limit):
        raise ValueError("missing or invalid reference host load1 limit")
    deadline = time.monotonic() + timeout
    while before[0] > limit and time.monotonic() < deadline:
        time.sleep(max(0, min(5, deadline - time.monotonic())))
        before = os.getloadavg()
    acceptance_verdict.require_reference_start(before, limit, arm)
    return before


class Trace:
    def __init__(self):
        self.started = None
        self.tree = None
        self.worker = None
        self.stop = threading.Event()
        self.operations = []
        self.round = 0
        self.resources = []
        self.resource_peaks = {}
        self.resource_samples = 0
        self.inventory_limit_bytes = None
        self.engine_check = None
        self.memory_kind = {"Linux": "pssBytes", "Darwin": "physicalFootprintBytes"}.get(platform.system())

    def __enter__(self):
        if self.memory_kind:
            from scale_index_restart_floor import CPUTree
            self.tree = CPUTree()
            self.tree.__enter__()
            self.worker = threading.Thread(target=self.sample, daemon=True)
        self.started = time.monotonic_ns()
        if self.worker:
            self.worker.start()
        return self

    def __exit__(self, *exc):
        if self.worker:
            self.stop.set()
            self.worker.join()
        if self.tree:
            self.tree.__exit__(*exc)

    def millis(self, instant):
        return (instant - self.started) / 1e6

    @contextmanager
    def own(self, pid, role):
        if self.tree:
            self.tree.add(pid, role)
        try:
            yield
        finally:
            if self.tree:
                self.tree.exited(pid, role)

    def call(self, kind, function, *args, probe=None, **kwargs):
        start = time.monotonic_ns()
        status = "returned"
        try:
            return function(*args, **kwargs)
        except Exception:
            status = "error"
            raise
        finally:
            self.operations.append({"operation": kind, "probe": probe, "round": self.round, "startMs": self.millis(start),
                                    "elapsedMs": (time.monotonic_ns() - start) / 1e6, "status": status})

    def sample(self):
        while not self.stop.is_set():
            with self.tree.lock:
                running = dict(self.tree.roots)
            if running:
                started = time.monotonic_ns()
                try:
                    cpu = self.tree.cpu_seconds()
                    memory = self.tree.memory_bytes()
                except (OSError, ValueError):
                    cpu = memory = None
                with self.tree.lock:
                    if self.tree.roots != running:
                        cpu = memory = None
                row = {"startMs": self.millis(started), "cpuSeconds": cpu, self.memory_kind: memory}
                self.resource_samples += 1
                if len(self.resources) < MAX_RESOURCE_SAMPLES:
                    self.resources.append(row)
                for field in ("cpuSeconds", self.memory_kind):
                    peak = self.resource_peaks.get(field)
                    if row[field] is not None and (peak is None or row[field] > peak[field]):
                        self.resource_peaks[field] = row
            self.stop.wait(SAMPLE_INTERVAL)

    def record(self):
        clipped = self.resource_samples > len(self.resources)
        result = {"operations": self.operations, "ownedProcessSamples": self.resources, "memoryKind": self.memory_kind,
                  "sampleIntervalSeconds": SAMPLE_INTERVAL, "resourceSampleLimitReached": clipped,
                  "logicalCPUs": os.cpu_count(), "inventoryLimitBytes": self.inventory_limit_bytes}
        if self.engine_check is not None:
            result["engineCheck"] = self.engine_check
        if clipped:
            # Keep the peak rows from the entire trace without treating the
            # clipped time series as complete for steady-state statistics.
            result.update(resourceSamplesObserved=self.resource_samples, resourcePeakSamples=self.resource_peaks)
        return result


def navigation_metrics(runtime, answers, repeats):
    """Require one returned timing per positive operation in every planned round."""
    if type(repeats) is not int or not 0 <= repeats <= 20 or not answers:
        raise ValueError("invalid frozen navigation workload")
    expected = Counter((round_number, probe, operation) for round_number in range(repeats + 1)
                       for probe, operations in answers.items() for operation in operations)
    seen = Counter()
    for row in runtime["operations"]:
        probe, operation = row["probe"], row["operation"]
        if probe not in answers or operation not in NAVIGATION_OPERATIONS:
            continue
        if (row["status"] != "returned" or type(row["round"]) is not int
                or not all(acceptance_verdict.metric(row[key]) for key in ("startMs", "elapsedMs"))):
            raise ValueError("the navigation trace contains an invalid timed operation")
        seen[(row["round"], probe, operation)] += 1
    if not expected or seen != expected:
        raise ValueError("the timing trace does not cover every navigation round exactly once")
    return metrics(runtime, answers)


def metrics(runtime, probes):
    """Reduce only successful navigation responses and complete resource samples."""
    memory_kind = runtime["memoryKind"]
    records = [row for row in runtime["operations"] if row["operation"] in NAVIGATION_OPERATIONS and
               row["status"] == "returned" and row["probe"] in probes]
    cold = [row["startMs"] + row["elapsedMs"] for row in records if row["round"] == 0]
    values = {"firstCorrectAnswerMs": min(cold)} if cold else {}
    for operation, title in NAVIGATION_OPERATIONS.items():
        warm = [row["elapsedMs"] for row in records if row["round"] > 0 and row["operation"] == operation]
        stats = scale.stats(warm)
        for percentile in ("p50", "p95"):
            if stats.get(percentile) is not None:
                values[f"warm{title}{percentile.upper()}Ms"] = stats[percentile]
    if memory_kind:
        samples = (runtime.get("resourcePeakSamples", {}).values() if runtime["resourceSampleLimitReached"]
                   else runtime["ownedProcessSamples"])
        cpu = [sample["cpuSeconds"] for sample in samples if sample.get("cpuSeconds") is not None]
        memory = [sample[memory_kind] for sample in samples if sample.get(memory_kind) is not None]
        if cpu:
            values["sampledCPUSeconds"] = max(cpu)
        if memory:
            values["peakSampledMemoryBytes"] = max(memory)
    return values
