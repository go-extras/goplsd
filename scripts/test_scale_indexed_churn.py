"""Focused tests for sustained indexed-churn evidence."""

from contextlib import contextmanager
from pathlib import Path
import unittest
from unittest.mock import patch

import scale_indexed_churn as churn
import scale_indexed_churn_report as report


class ChurnTests(unittest.TestCase):
    def test_product_uses_public_shutdown_before_context_exit(self):
        order = []

        @contextmanager
        def serve(*_args):
            class Daemon:
                pid = 123

                def wait(self, *, timeout):
                    order.append(("wait", timeout))

            order.append("start")
            yield Daemon()
            order.append("exit")

        class Tree:
            def add(self, *_args):
                order.append("add")

            def exited(self, *_args):
                order.append("removed")

        args = type("Args", (), {"trace_log": None})()
        with patch.object(churn.scale_request_path, "serve", serve), patch.object(
            churn.scale_request_path, "control", side_effect=lambda *_args: order.append(_args[3])
        ), patch.object(churn.scale, "dump", side_effect=lambda *_args: order.append("config")):
            with churn.graceful_product(args, {}, Path("/runtime"), Tree(), Path("/repository")):
                order.append("body")
        self.assertEqual(order, ["start", "add", "config", "project", "body", "shutdown",
                                 ("wait", 30), "removed", "exit"])

    def test_edit_bytes_alternates_without_accumulating_markers(self):
        original = b"package sample\n"
        changed = churn.edit_bytes(original, "// marker", 7, True)
        self.assertEqual(changed, b"package sample\n// marker 7\n")
        self.assertEqual(churn.edit_bytes(original, "// marker", 8, False), original)

    def test_generation_requires_same_context_and_a_successor(self):
        class Client:
            identity = {"contextId": "one", "generation": "3", "backendEpoch": "epoch"}

        previous = {"contextId": "one", "generation": "2", "backendEpoch": "epoch"}
        self.assertTrue(churn.check_generation(Client(), previous))
        Client.identity = {"contextId": "other", "generation": "4", "backendEpoch": "epoch"}
        with self.assertRaisesRegex(ValueError, "successor generation"):
            churn.check_generation(Client(), previous)

    def test_store_peak_uses_concurrent_file_sizes(self):
        writer = {"saved": 12, "failed": 0, "dropped": 0, "pending": 0}
        disk = {
            "observations": [
                {"phase": "begin", "bytes": {"db": 100, "db-wal": 50, "total": 150},
                 "counters": {**writer, "saved": 6}},
                {"phase": "end", "bytes": {"db": 130, "db-wal": 75, "total": 205}, "counters": writer},
                {"phase": "after-idle", "bytes": {"db": 150, "db-wal": 60, "total": 210}, "counters": writer},
            ],
            "peakBytes": {"db": 150, "db-wal": 100, "total": 200},
            "afterStopBytes": {"db": 150, "total": 150},
            "samples": 20,
            "intervalSeconds": 0.05,
        }
        service = {"artifactStore": writer, "storeErrors": 0}
        summary = report.summarize_store(disk, service)
        self.assertEqual(summary["observedPeakTotalBytes"], 210)
        self.assertEqual(summary["periodicPeakBytes"]["total"], 200)
        self.assertEqual(summary["beginSaved"], 6)
        self.assertEqual(summary["afterStopBytes"], {"db": 150, "total": 150})

        disk["observations"][1]["bytes"]["total"] = 250
        with self.assertRaisesRegex(ValueError, "total does not match"):
            report.summarize_store(disk, service)
        disk["observations"].pop()
        with self.assertRaisesRegex(ValueError, "ordered begin, end, and post-idle"):
            report.summarize_store(disk, service)

    def test_report_requires_every_worktree_and_summarizes_memory(self):
        service = {
            "indexedContexts": 10,
            "mcpClients": 10,
            "editorSessions": 1,
            "nativeSessions": 1,
            "nativeBackends": 1,
            "retainedGraphBytes": 64,
        }
        closed = dict(service, mcpClients=0)
        raw = {
            "status": "complete",
            "corpus": "sample",
            "platform": {"os": "Test"},
            "workload": {"contexts": 10, "agents": 10, "editors": 1,
                         "durationSeconds": 4, "idleSeconds": 1},
            "churnElapsedSeconds": 4.1,
            "idleElapsedSeconds": 1.1,
            "lifecycle": {
                "firstOpen": {"clients": [{}] * 10, "service": service},
                "closed": {"service": closed},
                "reopened": {"clients": [{}] * 10, "service": service},
            },
            "edits": [{"worktree": index, "generation": "2", "answerSHA256": "a" * 64,
                       "sameIndexEpoch": True} for index in range(10)],
            "memory": [
                {"phase": "begin", "elapsedSeconds": 0, "metric": "pssBytes",
                 "medianBytes": 100, "rangeBytes": [99, 101], "service": service},
                {"phase": "end", "elapsedSeconds": 4, "metric": "pssBytes",
                 "medianBytes": 120, "rangeBytes": [119, 121], "service": service},
                {"phase": "after-idle", "elapsedSeconds": 5, "metric": "pssBytes",
                 "medianBytes": 110, "rangeBytes": [109, 111], "service": service},
            ],
            "idle": [{"memory": {"metric": "pssBytes", "bytes": 115}, "service": service}],
            "afterIdleQueries": [{"answerSHA256": "b" * 64}] * 10,
            "finalService": service,
        }
        summary = report.summarize(raw, smoke=True)
        self.assertFalse(summary["qualified"])
        self.assertEqual(summary["edits"]["total"], 10)
        self.assertEqual(summary["memory"]["endDeltaMiB"], 20 / report.MIB)
        self.assertEqual(summary["memory"]["peakObservedMiB"], 121 / report.MIB)
        self.assertEqual(summary["postIdle"]["verifiedAgents"], 10)

        raw["edits"] = raw["edits"][:-1]
        with self.assertRaisesRegex(ValueError, "every worktree"):
            report.summarize(raw, smoke=True)


if __name__ == "__main__":
    unittest.main()
