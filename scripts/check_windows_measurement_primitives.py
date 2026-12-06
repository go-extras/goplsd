#!/usr/bin/env python3
"""Calibrate Windows process accounting and packaged broker readiness."""

import argparse
from contextlib import contextmanager
import ctypes as c
from ctypes import wintypes as w
import json
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time
import _winapi


kernel = c.WinDLL("kernel32", use_last_error=True)


def api(name, result, *args):
    function = getattr(kernel, name)
    function.restype = result
    function.argtypes = args
    return function


create_job = api("CreateJobObjectW", w.HANDLE, w.LPVOID, w.LPCWSTR)
assign = api("AssignProcessToJobObject", w.BOOL, w.HANDLE, w.HANDLE)
resume = api("ResumeThread", w.DWORD, w.HANDLE)
terminate_job = api("TerminateJobObject", w.BOOL, w.HANDLE, w.UINT)
query_job = api("QueryInformationJobObject", w.BOOL, w.HANDLE, c.c_int, w.LPVOID, w.DWORD, w.LPVOID)
get_times = api("GetProcessTimes", w.BOOL, w.HANDLE, *([c.POINTER(w.FILETIME)] * 4))
get_memory = api("K32GetProcessMemoryInfo", w.BOOL, w.HANDLE, w.LPVOID, w.DWORD)


class Accounting(c.Structure):
    _fields_ = [(name, c.c_int64) for name in ("user", "kernel", "period_user", "period_kernel")] + [
        (name, w.DWORD) for name in ("page_faults", "processes", "active", "limit_terminated")
    ]


class Memory(c.Structure):
    _fields_ = [("cb", w.DWORD), ("page_faults", w.DWORD)] + [(name, c.c_size_t) for name in (
        "peak_working_set", "working_set", "peak_paged_pool", "paged_pool", "peak_nonpaged_pool",
        "nonpaged_pool", "pagefile_usage", "peak_pagefile_usage", "private_usage", "private_working_set",
    )] + [("shared_commit", c.c_uint64)]


def require_ok(result):
    if not result:
        raise c.WinError(c.get_last_error())
    return result


def ticks(filetime):
    return (filetime.dwHighDateTime << 32) + filetime.dwLowDateTime


def process_ticks(process):
    created, stopped, system, user = (w.FILETIME() for _ in range(4))
    require_ok(get_times(process, c.byref(created), c.byref(stopped), c.byref(system), c.byref(user)))
    return ticks(system) + ticks(user)


def accounting(job, process):
    info = Accounting()
    require_ok(query_job(job, 1, c.byref(info), c.sizeof(info), None))
    return {"totalProcesses": info.processes, "activeProcesses": info.active,
            "jobCPUSeconds": (info.user + info.kernel) / 10_000_000,
            "rootCPUSeconds": process_ticks(process) / 10_000_000}


def memory_snapshot(process):
    info = Memory()
    info.cb = c.sizeof(info)
    require_ok(get_memory(process, c.byref(info), c.sizeof(info)))
    assert 0 < info.private_working_set <= info.working_set
    return {"workingSetBytes": info.working_set, "privateCommitBytes": info.private_usage,
            "privateWorkingSetBytes": info.private_working_set}


@contextmanager
def start_in_job(argv):
    job = require_ok(create_job(None, None))
    try:
        # CREATE_SUSPENDED makes it impossible for the root to spawn before assignment.
        process, thread, _, _ = _winapi.CreateProcess(argv[0], subprocess.list2cmdline(argv),
                                                       None, None, False, 4, None, None, subprocess.STARTUPINFO())
        try:
            require_ok(assign(job, process))
            if resume(thread) == 0xFFFFFFFF:
                raise c.WinError(c.get_last_error())
            yield int(job), int(process)
        finally:
            if _winapi.WaitForSingleObject(process, 0) != _winapi.WAIT_OBJECT_0:
                _winapi.TerminateProcess(process, 1)
            terminate_job(job, 1)
            _winapi.CloseHandle(thread)
            _winapi.CloseHandle(process)
    finally:
        _winapi.CloseHandle(job)


def wait_clean(process, seconds):
    result = _winapi.WaitForSingleObject(process, seconds * 1000)
    assert result == _winapi.WAIT_OBJECT_0, "process did not exit"
    assert _winapi.GetExitCodeProcess(process) == 0, "process exited unsuccessfully"


def calibrate_child_accounting():
    with start_in_job([sys.executable, __file__, "--calibration-parent"]) as (job, process):
        wait_clean(process, 20)
        stats = accounting(job, process)
        assert stats["totalProcesses"] == 2, "the CPU-consuming child was not included"
        assert stats["jobCPUSeconds"] - stats["rootCPUSeconds"] >= 0.15, "the exited child CPU was lost"
        return stats


def check_broker(broker, backend, go):
    with tempfile.TemporaryDirectory(prefix="gpm-") as temp:
        base = Path(temp).resolve()
        runtime = base / "r"
        endpoint = runtime / "broker.sock"
        command = [broker, "serve", "--runtime-dir", str(runtime), "--config-dir", str(base / "c"),
                   "--backend", backend, "--backend-manifest", backend + ".manifest.json", "--go", go]
        with start_in_job(command) as (job, process):
            deadline = time.monotonic() + 30
            while True:
                if _winapi.WaitForSingleObject(process, 0) == _winapi.WAIT_OBJECT_0:
                    raise RuntimeError(f"packaged broker exited before readiness: {_winapi.GetExitCodeProcess(process)}")
                if endpoint.exists():
                    status = subprocess.run([broker, "status", "--runtime-dir", str(runtime), "--json"],
                                            capture_output=True, timeout=5)
                    if status.returncode == 0:
                        assert isinstance(json.loads(status.stdout)["result"]["manager"], dict)
                        break
                if time.monotonic() >= deadline:
                    raise TimeoutError("packaged broker readiness expired")
                time.sleep(.05)
            transport = {"pathIsSocket": endpoint.is_socket(), "cliStatusReady": True}
            try:
                with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as probe:
                    probe.settimeout(2)
                    probe.connect(str(endpoint))
                transport["pythonAFUnixConnect"] = True
            except (AttributeError, OSError) as exc:
                transport["pythonAFUnixConnect"] = False
                transport["pythonAFUnixError"] = type(exc).__name__
            live = {"transport": transport, "memory": memory_snapshot(process), "job": accounting(job, process)}
            assert live["job"]["totalProcesses"] > 1, "the broker's startup child was not counted"
            subprocess.run([broker, "shutdown", "--runtime-dir", str(runtime)],
                           check=True, timeout=20, capture_output=True)
            wait_clean(process, 20)
            return {"live": live, "afterStop": accounting(job, process)}


def main():
    if sys.argv[1:] == ["--calibration-parent"]:
        subprocess.run([sys.executable, __file__, "--calibration-leaf"], check=True, timeout=10)
        return
    if sys.argv[1:] == ["--calibration-leaf"]:
        deadline = time.process_time() + 0.25
        while time.process_time() < deadline:
            pass
        return
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--broker", required=True)
    parser.add_argument("--backend", required=True)
    parser.add_argument("--go", required=True)
    args = parser.parse_args()
    print(json.dumps({"synthetic": calibrate_child_accounting(),
                      "broker": check_broker(args.broker, args.backend, args.go)}, indent=2))


if __name__ == "__main__":
    main()
