import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
REDUCER = ROOT / "research" / "method-reference-study" / "reduce.py"


def observation(label, round_number):
    complete = 7 if label == "baseline" else 12
    refused = 14 - complete
    reasons = {"baseline refusal": refused} if label == "baseline" else {
        "constraint interface identity": 1,
        "function-local named type identity": 1,
    }
    coverage = {
        "Total": 14,
        "Complete": complete,
        "Refused": refused,
        "refusalReasons": reasons,
    }
    return {
        "label": label,
        "revision": f"{label}-revision",
        "expectation": label,
        "corpus": {"Name": "fixed", "SHA256": "digest", "Queries": 14},
        "environment": {"GoVersion": "go1.test", "GOOS": "test", "GOARCH": "test", "CPUs": 1},
        "coverage": coverage,
        "artifact": {"fileBytes": 100 + (label == "candidate")},
        "attach": {"wallNanos": 1000 + round_number},
        "query": {
            "scope": "baseline queries",
            "iterations": 10,
            "calls": 70,
            "p50Nanos": 10,
            "p95Nanos": 20,
            "totalNanos": 100,
        },
        "update": {
            "wallNanos": 2000 + round_number,
            "work": {"stageNanos": {"fact-index": 50}},
            "coverage": coverage,
        },
    }


class MethodReferenceStudyReducerTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name)
        self.inputs = []
        for label in ("baseline", "candidate"):
            for round_number in range(1, 6):
                path = self.root / f"{label}-{round_number}.json"
                path.write_text(json.dumps(observation(label, round_number)), encoding="utf-8")
                self.inputs.append(path)

    def tearDown(self):
        self.temporary.cleanup()

    def run_reducer(self, output):
        return subprocess.run(
            [sys.executable, str(REDUCER), *(str(path) for path in self.inputs), "--output", str(output)],
            text=True,
            capture_output=True,
            check=False,
        )

    def test_reduces_five_paired_rounds(self):
        output = self.root / "summary.json"
        result = self.run_reducer(output)
        self.assertEqual(result.returncode, 0, result.stderr)
        summary = json.loads(output.read_text(encoding="utf-8"))
        self.assertEqual(summary["coverage"]["additionalCompleteQueries"], 5)
        self.assertEqual(summary["workload"]["pairedRounds"], 5)
        self.assertEqual(len(summary["rounds"]["candidate"]), 5)

    def test_rejects_unvalidated_expectation(self):
        path = self.root / "candidate-3.json"
        value = json.loads(path.read_text(encoding="utf-8"))
        value["expectation"] = "observe"
        path.write_text(json.dumps(value), encoding="utf-8")
        result = self.run_reducer(self.root / "summary.json")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("unvalidated expectation", result.stderr)

    def test_rejects_mismatched_query_workload(self):
        path = self.root / "candidate-3.json"
        value = json.loads(path.read_text(encoding="utf-8"))
        value["query"]["iterations"] = 2
        value["query"]["calls"] = 14
        path.write_text(json.dumps(value), encoding="utf-8")
        result = self.run_reducer(self.root / "summary.json")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("mismatched query workload", result.stderr)

    def test_rejects_mixed_revisions_within_an_arm(self):
        path = self.root / "baseline-5.json"
        value = json.loads(path.read_text(encoding="utf-8"))
        value["revision"] = "unexpected-baseline-revision"
        path.write_text(json.dumps(value), encoding="utf-8")
        result = self.run_reducer(self.root / "summary.json")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("mismatched baseline revision", result.stderr)


if __name__ == "__main__":
    unittest.main()
