"""Validate product resource samples independently of the workload runner."""

import ctypes
import os
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

from darwin_process_tree import DarwinProcessTree, Usage
from scale_shared_index import ProductTree


class ProductResourceTests(unittest.TestCase):
    def test_darwin_disk_samples_hold_each_process_once(self):
        reader = DarwinProcessTree.__new__(DarwinProcessTree)
        reader.native = None
        reader.seconds_per_tick = 1
        reader.count_fds = lambda _pid: 2
        usage = {1: Usage(start=100, disk_read=10, disk_written=20),
                 2: Usage(start=200, disk_read=30, disk_written=40)}
        reader.usage = usage.get
        reader.children = lambda pid: {2} if pid == 1 and 2 in usage else set()
        disk = {}

        def capture():
            return reader.sample({1: "broker"}, memory=True, disk=disk)

        self.assertEqual(capture()["descriptors"], 4)
        usage[1].disk_read += 5
        del usage[2]
        self.assertEqual(capture()["descriptors"], 2)
        usage[2] = Usage(start=300, disk_read=1, disk_written=2)
        self.assertEqual(capture()["processCount"], 2)
        self.assertEqual(disk, {(1, 100): (15, 20), (2, 200): (30, 40), (2, 300): (1, 2)})

        # A child exited during validation. No counter from the sample is valid.
        usage[1].disk_read = 999
        with patch.object(reader, "children", side_effect=[{2}, set(), set()]):
            self.assertIsNone(capture())
        self.assertEqual(disk[1, 100], (15, 20))

    @unittest.skipUnless(sys.platform == "darwin", "requires libproc")
    def test_darwin_uses_the_v2_rusage_layout(self):
        self.assertEqual(ctypes.sizeof(Usage), 160)
        reader = DarwinProcessTree()
        disk = {}
        row = reader.sample({os.getpid(): "fixture"}, memory=True, disk=disk)
        self.assertIsNotNone(row)
        self.assertGreater(row["physicalFootprintBytes"], 0)
        self.assertEqual(len(disk), row["processCount"])
        self.assertIn(os.getpid(), {pid for pid, _ in disk})

    def test_darwin_fork_inherits_a_name_but_is_not_a_second_server(self):
        reader = DarwinProcessTree.__new__(DarwinProcessTree)
        reader.native = None
        reader.usage = lambda pid: Usage(start=pid, footprint=100)
        reader.children = {1: {2}, 2: {3}, 3: set()}.get
        reader.count_fds = lambda _pid: 2

        def pid_path(pid, path, size):
            path.value = b"/bin/gopls"
            return len(path.value)

        def info(pid, flavor, arg, buffer, size):
            self.assertEqual(flavor, 3)
            ctypes.c_uint32.from_buffer(buffer).value = flags[pid]
            return 136

        reader.pid_path, reader.fdinfo = pid_path, info
        flags = {2: 0x4000, 3: 0x10}
        before = reader.sample({1: "broker"}, memory=True, backend_names={"gopls"})
        self.assertNotIn("backendProcesses", before)
        self.assertEqual(before["physicalFootprintBytes"], 300)
        self.assertEqual(before["descriptors"], 6)
        flags[3] |= 0x4000
        after = reader.sample({1: "broker"}, memory=True, backend_names={"gopls"})
        self.assertEqual(after["backendProcesses"], 2)

    def test_darwin_observes_only_broker_descendants_with_stable_names(self):
        reader = DarwinProcessTree.__new__(DarwinProcessTree)
        reader.native = None
        reader.usage = lambda pid: Usage(start=pid)
        reader.children = {1: {2}, 2: {3}, 3: set(), 4: {5}, 5: set()}.get
        reader.count_fds = lambda _pid: 2

        def observe():
            return reader.sample({1: "broker", 4: "client"}, memory=True, backend_names={"gopls"})

        reader.executable = {2: b"/bin/go", 3: b"/bin/gopls", 5: b"/bin/gopls"}.get
        self.assertEqual(observe()["backendProcesses"], 1)
        for last in (None, b"/bin/go"):
            with patch.object(reader, "executable", side_effect=[b"/bin/go", b"/bin/gopls", b"/bin/go", last]):
                self.assertNotIn("backendProcesses", observe())

    def test_linux_backend_count_requires_stable_executables_and_pids(self):
        with patch.object(os, "sysconf", return_value=100, create=True):
            tree = ProductTree(resources=True, backend_names={"gopls"})
        tree.add(101, "broker")
        tree.add(104, "client")
        children = {"101": "102", "102": "103", "104": "105"}

        def entries(path):
            return [path / path.parent.name] if path.name == "task" else []

        def capture(last, start=1, missing_children=False):
            starts = iter([1, start])

            def read(path):
                if path.name == "children":
                    if missing_children and path.parent.name == "101":
                        raise FileNotFoundError
                    return children.get(path.parent.name, "")
                if path.name == "stat":
                    fields = ["0"] * 22
                    if path.parent.name == "103":
                        fields[19] = str(next(starts))
                    return "pid (fixture) " + " ".join(fields)
                if path.name == "smaps_rollup":
                    return "Pss: 100 kB"
                self.assertEqual(path.name, "io")
                return "read_bytes: 0\nwrite_bytes: 0\n"

            executables = iter(["/bin/gopls (deleted)", last])

            def executable(path):
                self.assertIn(path.parent.name, {"102", "103"})
                if path.parent.name == "102":
                    return "/bin/go"
                value = next(executables)
                if value is None:
                    raise PermissionError
                return value

            with (patch.object(Path, "exists", return_value=True), patch.object(Path, "iterdir", entries),
                  patch.object(Path, "read_text", read), patch.object(os, "readlink", executable)):
                return tree.sample(memory=True, disk=True)

        self.assertEqual(capture("/bin/gopls (deleted)")["backendProcesses"], 1)
        self.assertNotIn("backendProcesses", capture("/bin/go"))
        self.assertNotIn("backendProcesses", capture(None, missing_children=True))
        self.assertNotIn("backendProcesses", capture(None))
        self.assertNotIn("backendProcesses", capture("/bin/gopls (deleted)", start=2))

    def test_linux_io_does_not_add_waited_children_twice(self):
        with patch.object(os, "sysconf", return_value=100, create=True):
            tree = ProductTree(101, resources=True)
        observed = {101: (100, 200), 102: (50, 60)}
        starts = iter([1, 2])

        def entries(path):
            if path.name == "task":
                return [path / path.parent.name]
            return [path / "1", path / "2"]

        def read(path):
            if path.name == "stat":
                fields = ["0"] * 22
                fields[19] = str(next(starts, 3))
                return "101 (owned fixture) " + " ".join(fields)
            if path.name == "children":
                return "102" if path.parent.name == "101" and 102 in observed else ""
            if path.name == "smaps_rollup":
                return "Pss: 100 kB"
            self.assertEqual(path.name, "io")
            counters = observed[int(path.parent.name)]
            if counters is None:
                raise PermissionError
            return f"rchar: 5000\nread_bytes: {counters[0]}\nwrite_bytes: {counters[1]}\n"

        def capture():
            with (patch.object(Path, "exists", return_value=True),
                  patch.object(Path, "iterdir", entries), patch.object(Path, "read_text", read)):
                tree.record_resources(tree.sample(memory=True, disk=True))

        capture()  # PID changed during the first sample.
        self.assertEqual(tree.resources["validDiskSamples"], 0)
        self.assertIsNone(tree.resources["peakSampledDiskReadBytes"])
        capture()
        del observed[102]
        observed[101] = (150, 260)
        capture()
        observed[101] = None
        capture()
        self.assertEqual(tree.resources, {
            "validProductSamples": 4, "validDiskSamples": 2, "peakSampledPSSBytes": 204800,
            "peakSampledProductFDs": 4, "peakSampledDiskReadBytes": 150, "peakSampledDiskWrittenBytes": 260,
        })

    @unittest.skipUnless(sys.platform.startswith("linux"), "requires procfs")
    def test_linux_reads_its_own_tree(self):
        tree = ProductTree(os.getpid(), resources=True)
        row = tree.sample(memory=True, disk=True)
        self.assertGreater(row["descriptors"], 0)
        self.assertGreater(row["pssBytes"], 0)
        self.assertGreaterEqual(row["diskReadBytes"], 0)
        self.assertGreaterEqual(row["diskWrittenBytes"], 0)
