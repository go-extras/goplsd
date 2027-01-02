"""Exercise the A11 driver's failure handling with an owned protocol peer."""

import argparse
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import scale_indexed_mcp as benchmark


@unittest.skipUnless(os.name == "posix", "uses the Unix measurement process tree")
class WorktreeCleanupTests(unittest.TestCase):
    def failed_start(self, behavior, expected):
        with tempfile.TemporaryDirectory() as parent:
            root = Path(parent).resolve()
            worktree = root / "w01"
            worktree.mkdir()
            backend = root / "peer"
            # Capture evidence outside the driver's temporary runtime. The
            # first line on stdin proves initialization reached this child.
            backend.write_text(
                "#!/bin/sh\n"
                "IFS= read -r line || exit 7\n"
                "printf '%s\\n' \"$$\" \"$HOME\" \"$line\" > started\n"
                + behavior + "\n"
            )
            backend.chmod(0o700)
            args = argparse.Namespace(
                arms=[benchmark.shared.INDEPENDENT], contexts=[1], repeats=1,
                scenarios=["navigation"], clients_per_worktree=1, timeout=1,
                prepared=root, backend=backend, go=root / "go", output=root / "result.json",
                analysis_target=None, workspace=False, shared_prepared_go_caches=True,
                profiles=None, trace_log=None, save_body=False, save_variant=None,
                reconnect_module=False, pss_by_role=False,
            )
            targets = [[argparse.Namespace(root=worktree)]]
            result = {"observations": []}
            with mock.patch.object(benchmark, "target_probes", return_value=targets), \
                    mock.patch.object(benchmark.shared, "oom", return_value=0):
                self.assertFalse(benchmark.run_cells(args, result, {}, {}, None))

            pid, home, header = (worktree / "started").read_text().splitlines()
            self.assertTrue(header.startswith("Content-Length:"))
            with self.assertRaises(ChildProcessError):
                os.waitpid(int(pid), os.WNOHANG)
            self.assertFalse(Path(home).parent.exists())
            self.assertFalse(args.output.with_suffix(".pending").exists())
            saved = json.loads(args.output.read_text())
            self.assertEqual(saved, result)
            row, = saved["observations"]
            self.assertFalse(row["complete"])
            self.assertEqual(row["failure"], expected)
            self.assertEqual(row["initial"], [])

    def test_deadline_reaps_unresponsive_peer_and_keeps_record(self):
        # Wait for the driver to close stdin without answering initialize.
        self.failed_start("while IFS= read -r line; do :; done", "deadline")

    def test_broken_peer_keeps_record_after_runtime_removal(self):
        self.failed_start("exit 9", "protocol stream closed")
