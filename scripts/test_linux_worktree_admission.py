"""Replay the three Linux x/tools admission measurements without a running service."""

import gzip
import hashlib
import json
from pathlib import Path
import tempfile
import unittest

import scale_indexed_boundary as boundary
import scale_indexed_boundary_report as report


EVIDENCE = Path(__file__).resolve().parents[1] / "research/qualification/results"


class LinuxWorktreeAdmission(unittest.TestCase):
    def test_paired_observations(self):
        for build, status in (("022ce56c", "FAIL"), ("5d6e02e4", "PASS"), ("a0c73030", "PASS")):
            with self.subTest(build=build), tempfile.TemporaryDirectory() as work:
                folder = EVIDENCE / f"worktrees-{build}/linux-amd64"
                data = gzip.decompress((folder / "boundary-x-tools.json.gz").read_bytes())
                raw = json.loads(data)
                result = json.loads((folder / "boundary-x-tools-summary.json").read_bytes())
                self.assertEqual(hashlib.sha256(data).hexdigest(), result["observationSHA256"])
                self.assertTrue(result["candidateRevision"].startswith(build))
                self.assertEqual(result["brokerSHA256"], raw["broker"]["sha256"])
                self.assertEqual(raw["fixture"]["corpus"], "x-tools")
                self.assertEqual(raw["maxReferenceLoad1Before"], 1.5)
                oracle = Path(work) / "oracle.json"
                oracle.write_bytes(gzip.decompress((folder / "x-tools-oracle.json.gz").read_bytes()))
                answers, protocol, source = report.verify_inputs(raw, oracle, folder / "backend.json")
                rows = raw["observations"]
                expected = [(n, arm, case) for n in range(5)
                            for arm in boundary.arm_order(raw["arms"], n) for case in boundary.SCENARIOS]
                self.assertEqual([(r["repeat"], r["arm"], r["scenario"]) for r in rows], expected)
                self.assertEqual(len(rows), 40)
                self.assertTrue(all(r["complete"] is True and "failure" not in r for r in rows))
                self.assertEqual(report.reference_load_gate(raw, rows, 40), result["referenceLoadGate"])
                self.assertEqual(result["referenceLoadGate"]["status"], "PASS")
                report.verify_answers(rows, answers, protocol, source["queries"])
                report.verified_engine_work(raw, rows, 10)
                for case, limit in (("identical", 0.5), ("body", 0.5), ("api", 1.0)):
                    costs = report.gate(boundary.paired_engine_cpu(rows, case, range(5)), limit)
                    times = report.gate(report.paired_first_answer(rows, case, range(5)), 1.1)
                    self.assertEqual(costs, result["incrementalCPUGates"][case])
                    self.assertEqual(times, result["firstCorrectAnswerGates"][case])
                    self.assertEqual(costs["status"], "PASS" if case == "api" else status)
                    self.assertEqual(times["status"], "PASS")
                self.assertEqual(result["status"], status)
