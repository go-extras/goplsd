"""Exercise the admission reducer through its command-line contract."""

import gzip
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import scale
import scale_indexed_boundary_report as report


RECORD = Path(__file__).resolve().parents[1] / "research/qualification/results/shared-engine-ptah-d37dfdd-linux-amd64"


class BoundaryVerdictTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        self.source = root / "observations.json"
        self.output = root / "report.json"
        self.raw = json.loads(gzip.decompress(RECORD.with_suffix(".json.gz").read_bytes()))
        oracle = root / "answers.json"
        oracle.write_bytes(gzip.decompress(Path(str(RECORD) + "-oracle.json.gz").read_bytes()))
        backend = Path(str(RECORD) + "-backend.json")
        summary = scale.read_manifest(Path(str(RECORD) + "-summary.json"))
        self.flags = ["--candidate", summary["candidateRevision"], "--oracle", str(oracle),
                      "--backend-manifest", str(backend)]

    def run_report(self, code, qualify=True):
        scale.dump(self.source, self.raw)
        args = [sys.executable, "-B", report.__file__, str(self.source), "--output", str(self.output)]
        if qualify:
            args.extend(self.flags)
        result = subprocess.run(args, timeout=30, capture_output=True, text=True)
        self.assertEqual(result.returncode, code, result.stderr)
        self.assertNotIn("Traceback", result.stderr)
        if code == 2:
            self.assertFalse(self.output.exists())
            return
        verdict = scale.read_manifest(self.output)
        self.assertEqual(verdict["observationSHA256"], scale.digest(self.source))
        return verdict

    def test_failed_gates_win_over_the_missing_historical_load_limit(self):
        verdict = self.run_report(1)
        self.assertEqual(verdict["status"], "FAIL")
        self.assertEqual(verdict["referenceLoadGate"]["status"], "BLOCKED")
        self.assertEqual(verdict["cellsCompleted"], 40)
        for key in ("incrementalCPUGates", "firstCorrectAnswerGates"):
            self.assertEqual([gate["status"] for gate in verdict[key].values()], ["FAIL"] * 3)

    def test_missing_cells_block_qualification(self):
        self.raw["observations"] = self.raw["observations"][:2]
        verdict = self.run_report(3)
        self.assertEqual(verdict["status"], "BLOCKED")
        self.assertEqual(verdict["cellsCompleted"], 2)

    def test_measurement_failure_is_not_an_unrun_cell(self):
        row = self.raw["observations"][0]
        self.raw["observations"] = [dict(row, complete=False, failure="deadline")]
        self.assertEqual(self.run_report(1)["status"], "FAIL")

    def test_invalid_evidence_is_distinct_from_a_failed_measurement(self):
        self.raw["observations"][0]["complete"] = 0
        self.run_report(2)

    def test_failed_rows_cannot_claim_completion(self):
        self.raw["observations"][0]["failure"] = "deadline"
        self.run_report(2)

    def test_empty_candidate_cannot_request_a_summary(self):
        self.flags = ["--candidate", ""]
        self.run_report(2)

    def test_a_preflight_stop_is_not_a_measured_failure(self):
        row = self.raw["observations"][0]
        self.raw["observations"] = [dict(row, complete=False, failurePhase="reference-preflight")]
        self.assertEqual(self.run_report(3)["status"], "BLOCKED")

    def test_summary_does_not_grade_a_candidate(self):
        result = self.run_report(0, qualify=False)
        self.assertIn("summary", result)
        self.assertNotIn("status", result)

    def test_every_gate_participates(self):
        verdict = {"referenceLoadGate": {"status": "PASS"}, "oracleAnswerGate": {"status": "PASS"},
                   "corpusBudget": {"status": "PASS"}}
        for name in ("incrementalCPUGates", "firstCorrectAnswerGates"):
            verdict[name] = {case: {"status": "PASS"} for case in report.ENGINE_CPU_LIMITS}
        self.assertEqual(report.overall_status(verdict, []), "PASS")
        for gate in (verdict["referenceLoadGate"], verdict["oracleAnswerGate"], verdict["corpusBudget"],
                     *verdict["incrementalCPUGates"].values(), *verdict["firstCorrectAnswerGates"].values()):
            for status in ("BLOCKED", "FAIL"):
                gate["status"] = status
                self.assertEqual(report.overall_status(verdict, []), status)
            gate["status"] = "PASS"
