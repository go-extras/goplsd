"""Record bounded operation and owned-process samples for a campaign cell."""

from contextlib import contextmanager
import os
import platform
from pathlib import Path
import tempfile
import threading
import time

import scale


SAMPLE_INTERVAL = 0.25
MAX_RESOURCE_SAMPLES = 4096
CACHE_STATES = {"module": "prepared", "goBuild": "empty", "memoryIndex": "empty", "sqlite": "off"}


def host_target():
    architecture = platform.machine().lower()
    architecture = {"aarch64": "arm64", "x86_64": "amd64"}.get(architecture, architecture)
    return platform.system().lower() + "/" + architecture


def observed_system(go, repository, *, reference=False):
    from scale_indexed_binary_ab import filesystem_type

    host = scale.host_info()
    target = "/".join(scale.run(go, "env", "GOHOSTOS", "GOHOSTARCH").splitlines())
    filesystem = filesystem_type(repository)
    if target != host_target() or filesystem == "unknown" or not host["memoryBytes"]:
        raise ValueError("missing native host identity, filesystem, or memory evidence")
    system = {"target": target, "filesystem": filesystem, "logicalCPUs": host["logicalCPUs"],
              "memoryBytes": host["memoryBytes"], "processor": host["processor"]}
    if reference:
        scratch = filesystem_type(Path(tempfile.gettempdir()).resolve(strict=True))
        if scratch == "unknown" or not system["processor"]:
            raise ValueError("missing reference host processor or measurement filesystem")
        system.update(osRelease=host["release"], scratchFilesystem=scratch)
    return system


class Trace:
    def __init__(self):
        self.started = None
        self.tree = None
        self.worker = None
        self.stop = threading.Event()
        self.operations = []
        self.round = 0
        self.resources = []
        self.inventory_limit_bytes = None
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
        while not self.stop.is_set() and len(self.resources) < MAX_RESOURCE_SAMPLES:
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
                self.resources.append({"startMs": self.millis(started), "cpuSeconds": cpu, self.memory_kind: memory})
            self.stop.wait(SAMPLE_INTERVAL)

    def record(self):
        return {"operations": self.operations, "ownedProcessSamples": self.resources, "memoryKind": self.memory_kind,
                "sampleIntervalSeconds": SAMPLE_INTERVAL, "resourceSampleLimitReached": len(self.resources) == MAX_RESOURCE_SAMPLES,
                "logicalCPUs": os.cpu_count(), "inventoryLimitBytes": self.inventory_limit_bytes}


def metrics(runtime, probes):
    """Reduce only successful navigation responses and complete resource samples."""
    memory_kind = runtime["memoryKind"]
    operations = {"definition": "Definition", "references": "References"}
    records = [row for row in runtime["operations"] if row["operation"] in operations and
               row["status"] == "returned" and row["probe"] in probes]
    cold = [row["startMs"] + row["elapsedMs"] for row in records if row["round"] == 0]
    values = {"firstCorrectAnswerMs": min(cold)} if cold else {}
    for operation, title in operations.items():
        warm = [row["elapsedMs"] for row in records if row["round"] > 0 and row["operation"] == operation]
        stats = scale.stats(warm)
        for percentile in ("p50", "p95"):
            if stats.get(percentile) is not None:
                values[f"warm{title}{percentile.upper()}Ms"] = stats[percentile]
    if memory_kind and not runtime["resourceSampleLimitReached"]:
        samples = runtime["ownedProcessSamples"]
        cpu = [sample["cpuSeconds"] for sample in samples if sample.get("cpuSeconds") is not None]
        memory = [sample[memory_kind] for sample in samples if sample.get(memory_kind) is not None]
        if cpu:
            values["sampledCPUSeconds"] = max(cpu)
        if memory:
            values["peakSampledMemoryBytes"] = max(memory)
    return values
