"""Replay the Linux measurements for adding an eleventh worktree without a running service."""

import gzip
import hashlib
from pathlib import Path
import tempfile
import unittest

import scale
import scale_indexed_boundary as boundary
import scale_indexed_boundary_report as report


EVIDENCE = Path(__file__).resolve().parents[1] / "research/qualification/results"


class LinuxWorktreeAdmission(unittest.TestCase):
    def check_run(self, folder, corpus, build, load_limit, *, inputs=None, backend="backend.json"):
        inputs = inputs or folder
        stem = f"boundary-{corpus}"
        data = gzip.decompress((folder / f"{stem}.json.gz").read_bytes())
        raw = scale.parse_manifest(data.decode(), stem)
        result = scale.read_manifest(folder / f"{stem}-summary.json")
        self.assertEqual(hashlib.sha256(data).hexdigest(), result["observationSHA256"])
        self.assertTrue(result["candidateRevision"].startswith(build))
        self.assertEqual(result["brokerSHA256"], raw["broker"]["sha256"])
        self.assertEqual(raw["fixture"]["corpus"], corpus)
        self.assertEqual(raw["maxReferenceLoad1Before"], load_limit)
        self.assertEqual(raw["platform"], {"os": "Linux", "arch": "x86_64"})
        with tempfile.TemporaryDirectory() as work:
            oracle = Path(work) / "oracle.json"
            oracle.write_bytes(gzip.decompress((inputs / f"{corpus}-oracle.json.gz").read_bytes()))
            answers, protocol, source = report.verify_inputs(raw, oracle, inputs / backend)
        rows = raw["observations"]
        expected = [(n, arm, case) for n in range(5)
                    for arm in boundary.arm_order(raw["arms"], n) for case in boundary.SCENARIOS]
        self.assertEqual([(r["repeat"], r["arm"], r["scenario"]) for r in rows], expected)
        self.assertEqual((len(rows), result["cellsCompleted"], result["cellsExpected"]), (40, 40, 40))
        self.assertTrue(all(r["complete"] is True and "failure" not in r and "failurePhase" not in r for r in rows))
        self.assertEqual(report.reference_load_gate(raw, rows, 40), result["referenceLoadGate"])
        self.assertEqual(result["referenceLoadGate"]["status"], "PASS")
        report.verify_answers(rows, answers, protocol, source["queries"])
        self.assertEqual(result["oracleAnswerGate"], {"status": "PASS"})
        work = report.verified_engine_work(raw, rows, 10)
        if "engineWork" in result:
            self.assertEqual(work, result["engineWork"])
        cpu, time = report.ENGINE_CPU_LIMITS, report.FIRST_ANSWER_LIMIT
        if corpus == "kubernetes":
            limits, budget = report.engine_corpus_budget.frozen_limits(corpus, raw["platform"], inputs=raw)
            self.assertEqual(budget, result["corpusBudget"])
            self.assertIsNotNone(limits)
            self.assertEqual((cpu, time), (limits["incrementalCPU"], limits["firstCorrect"]))
        for case, limit in cpu.items():
            costs = report.gate(boundary.paired_engine_cpu(rows, case, range(5)), limit)
            times = report.gate(report.paired_first_answer(rows, case, range(5)), time)
            self.assertEqual(costs, result["incrementalCPUGates"][case])
            self.assertEqual(times, result["firstCorrectAnswerGates"][case])
        self.assertEqual(report.overall_status(result, rows), result["status"])
        return result

    def test_paired_observations(self):
        for build, status in (("022ce56c", "FAIL"), ("5d6e02e4", "PASS"), ("a0c73030", "PASS")):
            with self.subTest(build=build):
                folder = EVIDENCE / f"worktrees-{build}/linux-amd64"
                result = self.check_run(folder, "x-tools", build, 1.5)
                for case, cost in result["incrementalCPUGates"].items():
                    self.assertEqual(cost["status"], "PASS" if case == "api" else status)
                    self.assertEqual(result["firstCorrectAnswerGates"][case]["status"], "PASS")
                self.assertEqual(result["status"], status)

    def test_vendored_kubernetes_workspace(self):
        base = EVIDENCE / "worktrees-linux-kubernetes"
        all_cases = {"identical", "body", "api"}
        for build, cpu_misses, time_misses in (
            ("09b45cee", all_cases, all_cases),
            ("625a0b9b", {"identical", "body"}, set()),
            ("07d6af99", set(), set()),
        ):
            with self.subTest(build=build):
                result = self.check_run(base / build, "kubernetes", build, 3.0, inputs=base,
                                        backend="gopls.manifest.json")
                for key, missed in (("incrementalCPUGates", cpu_misses), ("firstCorrectAnswerGates", time_misses)):
                    self.assertEqual({name for name, gate in result[key].items() if gate["status"] == "FAIL"}, missed)
                self.assertEqual(result["status"], "FAIL" if cpu_misses or time_misses else "PASS")
                counts = [(row["delta"]["Loads"], row["delta"]["LoadedPackages"]) for row in result["engineWork"]
                          if row["scenario"] != "ten-only"]
                self.assertEqual(counts, [(0, 0) if build == "07d6af99" else (1, 6573)] * 15)
