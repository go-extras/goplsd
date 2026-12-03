#!/usr/bin/env python3
"""Sample CPU, physical footprint, and descriptors for an owned Darwin process tree."""

import ctypes
import os


# RUSAGE_INFO_V1 has a UUID followed by sixteen unsigned 64-bit counters.
class Usage(ctypes.Structure):
    _fields_ = [("uuid", ctypes.c_uint8 * 16)] + [
        (name, ctypes.c_uint64) for name in (
            "user", "system", "package_wakeups", "interrupts", "pageins",
            "wired", "resident", "footprint", "start", "exit",
            "child_user", "child_system", "child_wakeups", "child_interrupts",
            "child_pageins", "child_elapsed",
        )
    ]


class Timebase(ctypes.Structure):
    _fields_ = [("numerator", ctypes.c_uint32), ("denominator", ctypes.c_uint32)]


class DarwinProcessTree:
    """Read a stable sample without charging the Python measurement process."""

    def __init__(self, native_executable=None):
        self.native = os.fsencode(os.path.realpath(native_executable)) if native_executable else None
        system = ctypes.CDLL("/usr/lib/libSystem.B.dylib")
        timebase_info = system.mach_timebase_info
        timebase_info.argtypes = (ctypes.POINTER(Timebase),)
        timebase_info.restype = ctypes.c_int
        timebase = Timebase()
        if timebase_info(ctypes.byref(timebase)) != 0 or timebase.denominator == 0:
            raise RuntimeError("could not read the Mach timebase")
        self.seconds_per_tick = timebase.numerator / timebase.denominator / 1e9

        proc = ctypes.CDLL("/usr/lib/libproc.dylib", use_errno=True)
        self.rusage = proc.proc_pid_rusage
        self.rusage.argtypes = (ctypes.c_int, ctypes.c_int, ctypes.POINTER(Usage))
        self.rusage.restype = ctypes.c_int
        self.pid_path = proc.proc_pidpath
        self.pid_path.argtypes = (ctypes.c_int, ctypes.c_void_p, ctypes.c_uint32)
        self.pid_path.restype = ctypes.c_int
        self.fdinfo = proc.proc_pidinfo
        self.fdinfo.argtypes = (ctypes.c_int, ctypes.c_int, ctypes.c_uint64, ctypes.c_void_p, ctypes.c_int)
        self.fdinfo.restype = ctypes.c_int
        self.list_children = proc.proc_listchildpids
        self.list_children.argtypes = (ctypes.c_int, ctypes.POINTER(ctypes.c_int), ctypes.c_int)
        self.list_children.restype = ctypes.c_int

    def count_fds(self, pid):
        size = 8 * 64
        while size <= 8 * 65536:
            buffer = ctypes.create_string_buffer(size)
            used = self.fdinfo(pid, 1, 0, buffer, size)
            if used <= 0 or used % 8:
                return None
            if used < size:
                return used // 8
            size *= 2
        return None

    def executable(self, pid):
        path = ctypes.create_string_buffer(4096)
        count = self.pid_path(pid, path, ctypes.sizeof(path))
        return path.value if count > 0 else None

    def usage(self, pid):
        usage = Usage()
        if self.rusage(pid, 1, ctypes.byref(usage)) != 0:
            return None
        return usage

    def children(self, pid):
        capacity = 32
        while capacity <= 4096:
            children = (ctypes.c_int * capacity)()
            ctypes.set_errno(0)
            count = self.list_children(pid, children, ctypes.sizeof(children))
            if count < 0 or count == 0 and ctypes.get_errno() != 0:
                return None
            if count < capacity:
                return frozenset(children[index] for index in range(count) if children[index] > 0)
            capacity *= 2
        return None

    def sample(self, roots, *, memory):
        pending = list(roots.items())
        captured = {}
        by_role = {}
        own = {}
        native_roots = set()
        cpu = footprint = 0
        descriptors = 0
        while pending:
            pid, family = pending.pop()
            if pid in captured:
                continue
            if memory and descriptors is not None:
                count = self.count_fds(pid)
                descriptors = None if count is None else descriptors + count
            usage = self.usage(pid)
            children = self.children(pid)
            if usage is None or children is None:
                return None
            captured[pid] = usage, children
            cpu += usage.user + usage.system + usage.child_user + usage.child_system
            footprint += usage.footprint
            family = roots.get(pid, family)
            if self.native and family == "broker" and pid not in roots and self.executable(pid) == self.native:
                family = "native-backend"
                native_roots.add(pid)
            role = family if pid in roots or pid in native_roots else family + "-descendants"
            if memory:
                by_role[role] = by_role.get(role, 0) + usage.footprint
            else:
                own[pid, usage.start] = role, (usage.user + usage.system) * self.seconds_per_tick
            pending.extend((child, family) for child in children)

        # A reaped child moves into its parent's child counters. Reject a sample
        # if that transfer overlaps the tree walk instead of double-counting it.
        for pid, (before, children) in captured.items():
            if self.children(pid) != children or pid in native_roots and self.executable(pid) != self.native:
                return None
            after = self.usage(pid)
            if after is None or after.start != before.start or after.exit != before.exit:
                return None
            if not memory and (after.child_user, after.child_system) != (before.child_user, before.child_system):
                return None
        return {
            "cpuSeconds": None if memory else cpu * self.seconds_per_tick,
            "cpuOwnByIncarnation": own if not memory else None,
            "physicalFootprintBytes": footprint if memory else None,
            "physicalFootprintByRoleBytes": by_role if memory else None,
            "pssBytes": None,
            "processCount": len(captured),
            "rootProcessCount": len(roots),
            "descriptors": descriptors if memory else None,
        }
