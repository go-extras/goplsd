"""Host and process counters for the worktree demo. Only macOS has a collector."""

import ctypes
import os
import platform
import resource
import subprocess
import threading
import time

UNAVAILABLE = "the process counters of this demo are collected on macOS only"


class HostCPU:
    """Busy seconds of all logical cores, from the Mach host counters."""

    class Load(ctypes.Structure):
        _fields_ = [(name, ctypes.c_uint32) for name in ("user", "system", "idle", "nice")]

    def __init__(self):
        self.library = ctypes.CDLL("/usr/lib/libSystem.B.dylib")
        self.library.mach_host_self.restype = ctypes.c_uint32
        self.host = self.library.mach_host_self()
        self.ticks = os.sysconf("SC_CLK_TCK")
        self.last, self.total = None, 0

    def busy(self):
        load, count = self.Load(), ctypes.c_uint32(4)
        if self.library.host_statistics(self.host, 3, ctypes.byref(load), ctypes.byref(count)) != 0:
            raise OSError("could not read the host CPU counters")
        now = load.user, load.system, load.nice
        # The counters have 32 bits and wrap on a host that has been up for weeks.
        if self.last:
            self.total += sum((new - old) % 2**32 for new, old in zip(now, self.last))
        self.last = now
        return self.total / self.ticks


def driver_seconds():
    usage = resource.getrusage(resource.RUSAGE_SELF)
    return usage.ru_utime + usage.ru_stime


class Collector:
    """Sample the product's process tree. Every value is a raw counter or a current level."""

    def __init__(self, trace, interval):
        self.trace, self.interval = trace, interval
        self.roots, self.lock = {}, threading.Lock()
        self.stopping = threading.Event()
        self.available = platform.system() == "Darwin"
        self.thread = threading.Thread(target=self.collect, daemon=True) if self.available else None
        self.spent = 0.0

    def add(self, pid, role):
        with self.lock:
            self.roots[pid] = role

    def remove(self, pid):
        with self.lock:
            self.roots.pop(pid, None)

    def start(self):
        if not self.available:
            self.trace.write("telemetry", available=False, reason=UNAVAILABLE)
            return
        from darwin_process_tree import DarwinProcessTree  # The library path exists on macOS only.
        self.tree, self.host, self.disk = DarwinProcessTree(), HostCPU(), {}
        self.host.busy()
        self.driver = driver_seconds()
        self.trace.write("telemetry", available=True, intervalMs=round(self.interval * 1000))
        self.thread.start()

    def sample(self):
        with self.lock:
            roots = dict(self.roots)
        if not roots:
            return {"unavailable": "no product process runs"}
        for _ in range(4):
            level = self.tree.sample(roots, memory=True, disk=self.disk)
            counters = level and self.tree.sample(roots, memory=False)
            if counters:
                return {
                    "cpuSeconds": round(counters["cpuSeconds"], 4), "footprintBytes": level["physicalFootprintBytes"],
                    "footprintByRole": level["physicalFootprintByRoleBytes"], "processes": level["processCount"],
                    "descriptors": level["descriptors"], "diskReadBytes": sum(pair[0] for pair in self.disk.values()),
                    "diskWrittenBytes": sum(pair[1] for pair in self.disk.values()),
                    "hostBusySeconds": round(self.host.busy(), 2), "driverSeconds": round(driver_seconds() - self.driver, 4),
                }
            time.sleep(.005)
        return {"unavailable": "the process tree changed during the sample"}

    def collect(self):
        due = time.monotonic()
        while not self.stopping.is_set():
            begun = time.thread_time()
            self.trace.write("sample", **self.sample())
            self.spent += time.thread_time() - begun
            due = max(due + self.interval, time.monotonic())
            self.stopping.wait(due - time.monotonic())

    def stop(self):
        if self.available and self.thread.is_alive():
            self.stopping.set()
            self.thread.join()
            self.trace.write("telemetry", collectorSeconds=round(self.spent, 3))


def command(*argv):
    return subprocess.run(argv, capture_output=True, text=True, timeout=20, check=False).stdout.strip()


def host_record():
    record = {"system": platform.system(), "architecture": platform.machine(), "logicalCPU": os.cpu_count()}
    if platform.system() == "Darwin":
        power, thermal = command("/usr/bin/pmset", "-g", "ps"), command("/usr/bin/pmset", "-g", "therm")
        record.update(
            model=command("/usr/sbin/sysctl", "-n", "hw.model"), cpu=command("/usr/sbin/sysctl", "-n", "machdep.cpu.brand_string"),
            memoryBytes=int(command("/usr/sbin/sysctl", "-n", "hw.memsize")), macOS=command("/usr/bin/sw_vers", "-productVersion"),
            build=command("/usr/bin/sw_vers", "-buildVersion"), acPower="AC Power" in power,
            lowPowerMode="lowpowermode         1" in command("/usr/bin/pmset", "-g"),
            thermalWarning="No thermal warning level" not in thermal,
        )
    return record


def quiet(limits, seconds):
    """Observe the host for one window. Return the readings and the limits they miss."""
    if platform.system() != "Darwin":
        return {"load1": round(os.getloadavg()[0], 2)}, []
    host = HostCPU()
    before, begun = host.busy(), time.monotonic()
    time.sleep(seconds)
    cores = (host.busy() - before) / (time.monotonic() - begun)
    free = command("/usr/bin/memory_pressure", "-Q").rsplit(":", 1)[-1].strip().rstrip("%")
    record = host_record()
    readings = {"foreignCores": round(cores, 2), "load1": round(os.getloadavg()[0], 2),
                "freePercent": int(free) if free.isdigit() else None, "acPower": record["acPower"],
                "lowPowerMode": record["lowPowerMode"], "thermalWarning": record["thermalWarning"]}
    missed = []
    if cores > limits["maximumForeignCores"]:
        missed.append("other processes use the CPU")
    if readings["load1"] > limits["maximumLoad1"]:
        missed.append("the load average is high")
    if readings["freePercent"] is None or readings["freePercent"] < limits["minimumFreePercent"]:
        missed.append("memory is short")
    if limits["maximumForeignCores"] < 100 and (not record["acPower"] or record["lowPowerMode"] or record["thermalWarning"]):
        missed.append("the power or thermal state limits the CPU")
    return readings, missed
