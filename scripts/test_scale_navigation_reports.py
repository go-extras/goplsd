"""Navigation report regressions for shared LSP and the Ptah batch latency gate."""

import copy
import gzip
import json
from pathlib import Path
import tempfile
import unittest

import scale_agent_worktrees_report as darwin
import scale_indexed_mcp as benchmark
import scale_indexed_report as linux


RESULTS = Path(__file__).resolve().parents[1] / "research/qualification/results"
MAC = RESULTS / "indexed-vendor-idle-diverged-darwin-arm64.json.gz"
LINUX = RESULTS / "indexed-vendor-post-diverged-linux-amd64.json"


class BatchReportTests(unittest.TestCase):
    @staticmethod
    def engine_recording(mac):
        # Add synthetic engine status to the archived pre-engine comparisons.
        with (gzip.open(MAC) if mac else LINUX.open()) as handle:
            raw = json.load(handle)
        raw["engineBatch"] = True
        broker = raw["tools"]["broker"]["sha256"] if mac else raw["brokerSHA256"]
        for row in raw["observations"]:
            if row["mode" if mac else "arm"] == benchmark.INDEXED_BATCH:
                row["engine"] = dict(engine="embedded", brokerSHA256=broker, sessions=dict(editors=0, opened=0))
        return raw

    def test_engine_batch_reports_check_the_running_broker_and_process_samples(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "raw.json"

            def mac_summary(raw):
                path.write_text(json.dumps(raw))
                return darwin.summarize(*darwin.load([path], 224))

            for mac in (False, True):
                original = self.engine_recording(mac)
                summary = mac_summary if mac else linux.summarize
                summary(original)
                linux.paired_warm_batch(original)
                for case in ("missing", "broker", "editor", "process", "baseline", "count", "store", "clients",
                             "header", "truncated", "swapped"):
                    raw = copy.deepcopy(original)
                    candidate, baseline = raw["observations"][:2]
                    self.assertEqual(candidate["mode" if mac else "arm"], benchmark.INDEXED_BATCH)
                    if case == "missing":
                        del candidate["engine"]
                    elif case == "broker":
                        candidate["engine"]["brokerSHA256"] = "a" * 64
                    elif case == "editor":
                        candidate["engine"]["sessions"]["editors"] = 1
                    elif case == "process":
                        candidate["steady"][-1]["processCount"] = 10
                    elif case == "baseline":
                        baseline["steady"][-1]["processCount"] = 0
                    elif case == "count":
                        candidate["steady"][0]["processCount"] = float("nan")
                    elif case == "store":
                        candidate["service"]["artifactStore"] = {}
                    elif case == "header":
                        del raw["engineBatch"]
                    elif case == "truncated":
                        candidate["steady"].pop()
                    elif case == "swapped":
                        baseline["engine"] = candidate["engine"]
                    else:
                        candidate["service"]["mcpClients"] = 9
                    for reduce in (summary, linux.paired_warm_batch):
                        with self.subTest(mac=mac, case=case, report=reduce.__name__), self.assertRaises(ValueError):
                            reduce(raw)

    def test_engine_batch_summary_recomputes_both_arms_from_the_warm_requests(self):
        raw = self.engine_recording(True)
        for row in raw["observations"]:
            factor = 1 if row["mode"] == benchmark.INDEXED_BATCH else 2
            samples = [sample for client in row["warm"] for sample in client]
            for sample, value in zip(samples, range(80, 0, -1), strict=True):
                sample["ms"] = factor * value
            # Earlier recordings stored the midpoint of the two central samples.
            row.update(warmP50Ms=factor * 40.5, warmP95Ms=999)
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "raw.json"
            path.write_text(json.dumps(raw))
            for paired in (False, True):
                result = darwin.summarize(*darwin.load([path], 224, paired_batch=paired))
                for arm, factor in [(benchmark.INDEXED_BATCH, 1), (benchmark.SHARED, 2)]:
                    summary = result["arms"][arm]
                    self.assertEqual(summary["warmP50Ms"]["median"], factor * 40)
                    self.assertEqual(summary["warmP95Ms"]["median"], factor * 76)
                    if paired:
                        cell = result["pairedWarmBatch"]["pairs"][0]["cells"][arm]
                        self.assertEqual(cell["p50Ms"], summary["warmP50Ms"]["median"])
                        self.assertEqual(cell["p95Ms"], summary["warmP95Ms"]["median"])

    def test_idle_reference_keeps_the_p50_failure_separate(self):
        result = darwin.summarize(*darwin.load([MAC], 224, paired_batch=True))
        paired = result.pop("pairedWarmBatch")
        self.assertEqual(result, json.loads((RESULTS / "indexed-vendor-idle-diverged-darwin-arm64-summary.json").read_text()))
        self.assertEqual(paired["p50"]["status"], "FAIL")
        self.assertAlmostEqual(paired["p50"]["medianRatio"], 1.3161648194)
        self.assertEqual(paired["p95"]["status"], "PASS")
        self.assertAlmostEqual(paired["p95"]["medianRatio"], .5173237155)
        self.assertEqual([round(pair["ratios"]["p50"], 3) for pair in paired["pairs"]],
                         [1.374, 1.357, 1.316, 1.147, 1.108])

    def test_older_cohort_does_not_invent_inventory_seed_counts(self):
        path = RESULTS.parents[1] / "performance-evidence/darwin-agent-worktrees-batch-five.json.gz"
        common, arms, rows = darwin.load([path], 224)
        stats = darwin.summarize(common, arms, rows)["arms"][benchmark.INDEXED_BATCH]
        self.assertIn("indexedInventoryScans", stats)
        self.assertNotIn("indexedInventorySeeds", stats)
        rows[0]["service"]["indexedInventorySeeds"] = 0
        with self.assertRaisesRegex(ValueError, "incomplete indexedInventorySeeds"):
            darwin.summarize(common, arms, rows)

    def test_linux_record_and_threshold(self):
        raw = json.loads(LINUX.read_text())
        self.assertAlmostEqual(linux.paired_warm_batch(raw)["p50"]["medianRatio"], .268388981)
        for row in raw["observations"]:
            for client in row["warm"]:
                for sample in client:
                    sample["ms"] = 110 if row["arm"] == benchmark.INDEXED_BATCH else 100
        self.assertEqual(linux.paired_warm_batch(raw)["p50"]["status"], "PASS")
        raw["observations"][0]["complete"] = False
        with self.assertRaisesRegex(ValueError, "complete alternating"):
            linux.paired_warm_batch(raw)

    def test_rejects_missing_or_incomparable_evidence(self):
        with gzip.open(MAC) as handle:
            original = json.load(handle)
        for case in ("missing", "order", "digest", "time", "store", "session", "engine", "seed", "rounds"):
            with self.subTest(case=case):
                raw = copy.deepcopy(original)
                rows = raw["observations"]
                first = rows[0]
                if case == "missing":
                    rows.pop()
                elif case == "order":
                    rows[2], rows[3] = rows[3], rows[2]
                elif case == "digest":
                    for client in rows[1]["initial"]:
                        client["queries"].reverse()
                    for client in rows[1]["warm"]:
                        client.reverse()
                elif case == "time":
                    first["warm"][0][0]["ms"] = float("nan")
                elif case == "store":
                    first["service"]["artifactStore"] = {}
                elif case == "session":
                    first["service"]["nativeSessions"] = 1
                elif case == "engine":
                    raw["arms"][0] = benchmark.ENGINE
                elif case == "seed":
                    raw["seedCleanBase"] = True
                else:
                    raw["roundsPerContext"] = 7
                with self.assertRaises(ValueError):
                    linux.paired_warm_batch(raw)
        with self.assertRaisesRegex(ValueError, "interleaved"):
            darwin.load([MAC, MAC], 224, paired_batch=True)


class EngineReportTests(unittest.TestCase):
    def test_linux_saved_and_mixed_include_lsp_launchers(self):
        for mixed in (False, True):
            with self.subTest(mixed=mixed):
                sessions = 2 + int(mixed)
                roots = sessions + 1
                probe = {"answerSHA256": "a" * 64, "ms": 5}
                row = {
                    "scenario": "mixed-editor" if mixed else "saved", "contexts": 1, "arm": benchmark.ENGINE,
                    "engine": {"engine": "embedded", "brokerSHA256": "d" * 64,
                               "sessions": {"editors": sessions, "opened": 0}},
                    "complete": True, "repeat": 0, "initial": [{"elapsedMs": 100, "pairs": [probe]}] * 2,
                    "warm": [[probe], [probe]], "steady": [{"pssBytes": 1 << 20, "rootProcessCount": roots,
                                                             "processCount": roots + 1}],
                    "steadyPSSBytes": 1 << 20, "peakPSSBytes": 1 << 20, "attachCPUSeconds": .1,
                    "warmWallMs": 7, "warmCPUSeconds": .1,
                }
                if mixed:
                    row["editor"] = {"warmOverlayMs": [2]}
                raw = {"samples": {"warmRoundsPerContext": 1, "clientsPerWorktree": 2}, "observations": [row],
                       "brokerSHA256": "d" * 64}
                report, = linux.summarize(raw)
                self.assertEqual(report["steadyPSSMiB"]["median"], 1)
                self.assertIn(benchmark.ENGINE, linux.STYLE)
                self.assertEqual(report["brokerSHA256"], "d" * 64)
                for header, running in [(None, None), ("bad", "bad"), ("d" * 64, None), ("d" * 64, "e" * 64)]:
                    changed = dict(row, engine=dict(row["engine"], brokerSHA256=running))
                    with self.assertRaisesRegex(ValueError, "measured broker"):
                        linux.summarize(dict(raw, brokerSHA256=header, observations=[changed]))
                for bad in (None, roots - 1):
                    row["steady"][0]["rootProcessCount"] = bad
                    with self.assertRaisesRegex(ValueError, "launcher"):
                        linux.summarize(raw)
                row["steady"][0]["rootProcessCount"] = roots
                for bad in (None, {"engine": "native"}, {"engine": "embedded", "sessions": {"editors": sessions, "opened": 1}}):
                    row["engine"] = bad
                    with self.assertRaisesRegex(ValueError, "embedded"):
                        linux.summarize(raw)

    def test_darwin_reports_embedded_sessions_and_operations(self):
        probe = {"answerSHA256": "b" * 64, "ms": 3}
        single = dict(probe, operation="definition", operationMs={"definition": 3}, probeIndex=0)
        row = {
            "mode": benchmark.ENGINE, "agentClients": 1, "editors": 0, "verifiedQueryPairs": 1,
            "verifiedOperations": 1, "initial": [{"queries": [probe], "operationDigests": [{"definition": "b" * 64}]}],
            "warm": [[single]],
            "engine": {"engine": "embedded", "brokerSHA256": "d" * 64, "sessions": {"editors": 1, "opened": 0}},
            "descriptorGuard": {"validProductSamples": 1, "minSampledFree": 50, "stopFloor": 40, "peakPerProcessFDs": 10},
            "attachMs": [10], "attachTreeCPUSeconds": .01, "warmTreeCPUSeconds": .02, "warmP50Ms": 3, "warmP95Ms": 3,
            "steady": [{"physicalFootprintBytes": 1 << 20, "rootProcessCount": 2, "processCount": 2}] * 5,
            "steadyPhysicalFootprintBytes": 1 << 20, "sampledPeakPhysicalFootprintBytes": 2 << 20,
        }
        raw = {
            "format": 1, "platform": {"os": "darwin"}, "memoryMetric": "physical-footprint", "fixture": {},
            "sourceScope": "saved non-test Go packages", "contexts": 1, "clientsPerContext": 1, "roundsPerContext": 1,
            "operation": "definition", "repetitions": 5, "arms": [benchmark.ENGINE],
            "tools": {"broker": {"sha256": "d" * 64}},
            "observations": [dict(row, repeat=i) for i in range(5)],
        }
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "observations.json"
            path.write_text(json.dumps(raw))
            result = darwin.summarize(*darwin.load([path], 224))
            self.assertEqual(result["arms"][benchmark.ENGINE]["verifiedOperations"], 5)
            self.assertIn("Shared engine (LSP)", darwin.svg(result))
            self.assertIn("Warm definition", darwin.svg(result))
            self.assertEqual(result["tools"]["broker"]["sha256"], "d" * 64)
            for tools in ({}, {"broker": {"sha256": "e" * 64}}):
                path.write_text(json.dumps(dict(raw, tools=tools)))
                with self.assertRaisesRegex(ValueError, "measured broker"):
                    darwin.load([path], 224)
            for bad in ({"verifiedOperations": 0}, {"engine": None}, {"steadyPhysicalFootprintBytes": 1},
                        {"engine": dict(row["engine"], brokerSHA256=None)},
                        {"engine": dict(row["engine"], brokerSHA256="e" * 64)},
                        {"steady": []}, {"warm": [[dict(single, answerSHA256="c" * 64)]]}):
                with self.subTest(bad=bad):
                    raw["observations"][0] = dict(row, repeat=0, **bad)
                    path.write_text(json.dumps(raw))
                    with self.assertRaises(ValueError):
                        darwin.load([path], 224)
