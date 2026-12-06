"""Focused tests for sustained indexed-churn evidence."""

from contextlib import contextmanager
import copy
import hashlib
import json
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import types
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

                code = 0

                def wait(self, *, timeout):
                    order.append(("wait", timeout))
                    return self.code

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

        # A broker that fails its shutdown does not complete the run.
        serve_failing = serve

        @contextmanager
        def serve(*args):
            with serve_failing(*args) as daemon:
                daemon.code = 1
                yield daemon

        with patch.object(churn.scale_request_path, "serve", serve), patch.object(
            churn.scale_request_path, "control", side_effect=lambda *_args: None
        ), patch.object(churn.scale, "dump"):
            with self.assertRaisesRegex(RuntimeError, "status 1"):
                with churn.graceful_product(args, {}, Path("/runtime"), Tree(), Path("/repository")):
                    pass

    def test_edit_bytes_alternates_without_accumulating_markers(self):
        original = b"package sample\n"
        changed = churn.edit_bytes(original, "// marker", 7, True)
        self.assertEqual(changed, b"package sample\n// marker 7\n")
        self.assertEqual(churn.edit_bytes(original, "// marker", 8, False), original)
        self.assertEqual(churn.edit_bytes(original, "// marker", 7, True, "api"),
                         b"package sample\n// marker 7\nfunc GoplsdSustainedEdit7() {}\n")
        self.assertEqual(churn.edit_bytes(original, "// marker", 8, False, "api"), original)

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
                {"phase": "begin", "elapsedSeconds": 0, "bytes": {"db": 100, "db-wal": 50, "total": 150},
                 "counters": {**writer, "saved": 6}},
                {"phase": "end", "elapsedSeconds": 4, "bytes": {"db": 130, "db-wal": 75, "total": 205}, "counters": writer},
                {"phase": "after-idle", "elapsedSeconds": 5, "bytes": {"db": 150, "db-wal": 60, "total": 210}, "counters": writer},
            ],
            "peakBytes": {"db": 150, "db-wal": 100, "total": 200},
            "afterStopBytes": {"db": 150, "total": 150},
            "samples": 20,
            "intervalSeconds": 0.05,
        }
        raw = {"artifactStoreDisk": disk, "finalService": {"artifactStore": writer, "storeErrors": 0}}
        summary = report.standalone_store_summary(raw, [{}] * 4)
        self.assertEqual(summary["maxObservedTotalBytes"], 210)
        self.assertEqual(summary["peakBytes"]["total"], 200)
        self.assertEqual(summary["beginSaved"], 6)
        self.assertEqual(summary["afterStopBytes"], {"db": 150, "total": 150})

        disk["observations"][1]["bytes"]["total"] = 250
        with self.assertRaisesRegex(ValueError, "total does not match"):
            report.standalone_store_summary(raw, [{}] * 4)
        disk["observations"].pop()
        with self.assertRaisesRegex(ValueError, "ordered begin, end, and post-idle"):
            report.standalone_store_summary(raw, [{}] * 4)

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

    def test_report_summarizes_the_store_files_and_writer(self):
        service = {
            "indexedContexts": 10,
            "mcpClients": 10,
            "editorSessions": 1,
            "nativeSessions": 1,
            "nativeBackends": 1,
        }
        writer = {"saved": 100, "dropped": 0, "failed": 0, "pending": 0}

        def phase(name, elapsed, database, saved):
            return {"phase": name, "elapsedSeconds": elapsed, "metric": "pssBytes", "medianBytes": 100,
                    "rangeBytes": [100, 100], "storeFiles": {"db": database, "db-wal": 0, "total": database},
                    "service": dict(service, artifactStore=dict(writer, saved=saved))}

        final = dict(service, artifactStore=dict(writer, saved=140), storeHits=3)
        raw = {
            "status": "complete",
            "corpus": "sample",
            "fixture": {"revision": "sample-revision"},
            "manifestSHA256": "a" * 64,
            "baseManifestSHA256": "b" * 64,
            "platform": {"os": "Test"},
            "tools": {"backend": "sample-backend", "go": "sample-go"},
            "brokerSHA256": "c" * 64,
            "backendManifestSHA256": "d" * 64,
            "harnessSHA256": "e" * 64,
            "workload": {"contexts": 10, "agents": 10, "editors": 1,
                         "durationSeconds": 4, "idleSeconds": 1, "artifactStore": True},
            "churnElapsedSeconds": 4.1,
            "idleElapsedSeconds": 1.1,
            "lifecycle": {
                "firstOpen": {"clients": [{}] * 10, "service": service},
                "closed": {"service": dict(service, mcpClients=0)},
                "reopened": {"clients": [{}] * 10, "service": service},
            },
            "edits": [{"worktree": index % 10, "generation": str(index + 2), "answerSHA256": "a" * 64}
                      for index in range(20)],
            "memory": [phase("begin", 0, 1 << 20, 100), phase("churn", 1800, 2 << 20, 120),
                       phase("end", 3600, 3 << 20, 140), phase("after-idle", 4000, 3 << 20, 140)],
            "idle": [{"memory": {"metric": "pssBytes", "bytes": 100}, "service": service}],
            "afterIdleQueries": [{"answerSHA256": "b" * 64}] * 10,
            "finalService": final,
            "storeFiles": {"peakBytes": {"db": 3 << 20, "db-wal": 1 << 20, "total": 4 << 20},
                           "afterStopBytes": {"db": 3 << 20, "total": 3 << 20},
                           "samples": 20, "intervalSeconds": 0.05},
        }
        store = report.summarize(raw, smoke=True)["artifactStore"]
        self.assertAlmostEqual(store["databaseSlopeMiBPerHour"], 2)
        self.assertEqual(store["savedDuringChurn"], 40)
        self.assertEqual(store["savedPerEdit"], 2)
        self.assertEqual(store["peakBytes"]["db-wal"], 1 << 20)
        self.assertEqual(store["restore"], {"storeHits": 3, "storeMisses": 0, "storeErrors": 0})

        baseline = copy.deepcopy(raw)
        baseline["workload"]["artifactStore"] = False
        baseline["churnCPUSeconds"] = 10
        for edit in baseline["edits"]:
            edit["elapsedMs"] = 100
        raw["churnCPUSeconds"] = 10.5
        for index, edit in enumerate(raw["edits"]):
            edit["elapsedMs"] = 200 if index == 19 else 100
        comparison = report.compare(raw, baseline, smoke=True)
        self.assertEqual(comparison["withStore"]["editP95Ms"], 100)
        self.assertAlmostEqual(comparison["ratios"]["cpuSecondsPerEdit"], 1.05)
        self.assertEqual(comparison["verdict"], "PASS")

        full, full_baseline = copy.deepcopy(raw), copy.deepcopy(baseline)
        full_bytes = churn.FULL_STORE_BYTES
        full["workload"].update(editKind="api", storePrefillBytes=full_bytes)
        full_baseline["workload"]["editKind"] = "api"
        full["storeFill"] = {
            "database": "store.db", "databases": ["store.db"], "requestedBytes": full_bytes,
            "afterClose": {"filler": {"bytes": full_bytes, "payloads": 2, "oldestUse": 100, "newestUse": 100},
                           "other": {"payloads": 0}},
            "afterCloseBytes": {"db": full_bytes},
            "begin": {"filler": {"bytes": full_bytes - 4, "payloads": 2},
                      "other": {"bytes": 4, "oldestUse": 200}, "unixTime": 300},
            "end": {"filler": {"bytes": full_bytes - 8, "payloads": 1},
                    "other": {"bytes": 8, "oldestUse": 200}, "unixTime": 400},
            "writerBeforeEdits": {"pending": 0}, "writerAfterEdits": {"pending": 0},
        }
        self.assertEqual(report.compare(full, full_baseline, smoke=True)["verdict"], "PASS")
        full["storeFill"]["writerBeforeEdits"]["pending"] = 1
        self.assertEqual(report.compare(full, full_baseline, smoke=True)["verdict"], "INVALID")
        full["storeFill"]["writerBeforeEdits"]["pending"] = 0
        full["storeFill"]["end"] = full["storeFill"]["begin"]
        self.assertEqual(report.compare(full, full_baseline, smoke=True)["verdict"], "INVALID")
        del full["storeFill"]
        with self.assertRaisesRegex(ValueError, "lacks its prefill evidence"):
            report.compare(full, full_baseline, smoke=True)

        raw["churnCPUSeconds"] = 12
        self.assertEqual(report.compare(raw, baseline, smoke=True)["verdict"], "FAIL")
        # A memory phase above the limit counts even when the sampled peak is lower.
        raw["memory"][3]["storeFiles"] = {"db": report.STORE_FILE_LIMIT_BYTES,
                                         "db-wal": 0, "total": report.STORE_FILE_LIMIT_BYTES}
        self.assertFalse(report.compare(raw, baseline, smoke=True)["criteria"]["storeFilesBelowLimit"])
        for key, value in (("corpus", "other"), ("platform", {"os": "Other"}), ("harnessSHA256", "b" * 64)):
            different = copy.deepcopy(baseline)
            different[key] = value
            with self.assertRaisesRegex(ValueError, f"differ in {key}"):
                report.compare(raw, different, smoke=True)
        different = copy.deepcopy(baseline)
        different["workload"]["editIntervalSeconds"] = 2
        with self.assertRaisesRegex(ValueError, "different workloads"):
            report.compare(raw, different, smoke=True)
        different = copy.deepcopy(baseline)
        for phase in different["memory"]:
            phase["metric"] = "physicalFootprintBytes"
        different["idle"][0]["memory"]["metric"] = "physicalFootprintBytes"
        with self.assertRaisesRegex(ValueError, "memory metrics"):
            report.compare(raw, different, smoke=True)
        different = copy.deepcopy(baseline)
        del different["fixture"]
        with self.assertRaisesRegex(ValueError, "lack comparison metadata for fixture"):
            report.compare(raw, different, smoke=True)
        with self.assertRaisesRegex(ValueError, "without the store"):
            report.compare(baseline, raw, smoke=True)
        with self.assertRaisesRegex(ValueError, "standalone store observation"):
            report.compare({**raw, "artifactStoreDisk": {}}, baseline, smoke=True)
        raw["finalService"]["artifactStore"]["pending"] = 1
        self.assertFalse(report.compare(raw, baseline, smoke=True)["criteria"]["writerClean"])

        raw["memory"][1] = {key: value for key, value in raw["memory"][1].items() if key != "storeFiles"}
        with self.assertRaisesRegex(ValueError, "file samples"):
            report.summarize(raw, smoke=True)

    def test_store_fill_is_checked_and_counted(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            broker = root / "broker"
            broker.write_bytes(b"broker")
            store = root / "artifacts"
            store.mkdir(mode=0o700)
            database = store / "artifacts-0123456789abcdef.db"

            def fake_tool(command, **_kwargs):
                connection = sqlite3.connect(database)
                connection.execute("CREATE TABLE artifact_use(key TEXT PRIMARY KEY, size INTEGER, used INTEGER)")
                connection.executemany("INSERT INTO artifact_use VALUES (?, ?, ?)",
                                       [(f"storefill/{n:09}", 4, 100) for n in range(3)])
                connection.commit()
                connection.close()
                namespace = "goplsd-executable-sha256:" + hashlib.sha256(b"broker").hexdigest()
                output = json.dumps({"namespace": namespace, "database": str(database),
                                     "payloads": 3, "payloadBytes": 12})
                return subprocess.CompletedProcess(command, 0, output, "")

            args = types.SimpleNamespace(prefill_store=Path("/tool"), prefill_store_bytes=12,
                                         artifact_store=store, broker=broker, timeout=10)
            with patch.object(churn.subprocess, "run", fake_tool), patch.object(churn.scale, "digest",
                    side_effect=lambda path: hashlib.sha256(Path(path).read_bytes()).hexdigest()
                    if Path(path) == broker else "tool"):
                filled, record = churn.fill_store(args)
            self.assertEqual(filled, database)
            self.assertEqual(record["afterClose"]["filler"], {"payloads": 3, "bytes": 12,
                                                              "oldestUse": 100, "newestUse": 100})
            # The closed read leaves no WAL or shared-memory file.
            self.assertEqual(sorted(path.name for path in store.iterdir()), [database.name])

            # The initial attach has written a package before the timed edits.
            with sqlite3.connect(database) as connection:
                connection.execute("INSERT INTO artifact_use VALUES ('base', 9, 200)")
            connection.close()
            begin = churn.store_payloads(database)
            with sqlite3.connect(database) as connection:
                connection.execute("DELETE FROM artifact_use WHERE key = 'storefill/000000000'")
                connection.execute("INSERT INTO artifact_use VALUES ('engine', 9, 350)")
            connection.close()
            end = churn.store_payloads(database)
            raw = {"workload": {"editKind": "api", "storePrefillBytes": 12},
                   "storeFill": dict(record, begin=dict(begin, unixTime=300), end=dict(end, unixTime=400),
                                     writerBeforeEdits={"pending": 0}, writerAfterEdits={"pending": 0},
                                     databases=[database.name])}
            fill = report.store_fill(raw)
            self.assertEqual([name for name, passed in fill["checks"].items() if not passed], ["exactFillAfterClose"])
            self.assertFalse(fill["proceed"])
            self.assertEqual(fill["fillerBytes"], {"afterClose": 12, "begin": 12, "end": 8})

            # A second database means the broker named its store differently.
            raw["storeFill"]["databases"] = [database.name, "artifacts-other.db"]
            self.assertFalse(report.store_fill(raw)["checks"]["onlyTheFilledDatabase"])
            raw["storeFill"]["databases"] = [database.name]
            # No filler removed during the edits stops the pair.
            raw["storeFill"]["end"] = dict(begin, unixTime=400)
            self.assertFalse(report.store_fill(raw)["checks"]["fillerShrankDuringEdits"])

            # A broker with another namespace is refused before the run.
            with patch.object(churn.subprocess, "run", fake_tool), patch.object(churn.scale, "digest",
                                                                               return_value="other"):
                database.unlink()
                with self.assertRaisesRegex(ValueError, "namespace"):
                    churn.fill_store(args)


if __name__ == "__main__":
    unittest.main()
