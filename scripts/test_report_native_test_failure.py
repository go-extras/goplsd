"""Exercise the CI log reporter with failures followed by passing packages."""

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class NativeTestFailureReportTests(unittest.TestCase):
    def report(self, events):
        script = Path(__file__).with_name("report-native-test-failure.py")
        with tempfile.TemporaryDirectory() as temporary:
            log = Path(temporary) / "native-tests.jsonl"
            log.write_text("\n".join(json.dumps(event) if isinstance(event, dict) else event for event in events), encoding="utf-8")
            return subprocess.check_output([sys.executable, str(script), str(log)], encoding="utf-8")

    def test_reports_earlier_failed_test_and_package_output(self):
        bad = {"Package": "example.test/backend", "Test": "TestProbe/flood"}
        output = self.report([
            dict(bad, Action="output", Output="the failing assertion"), dict(bad, Action="fail"),
            {"Package": "example.test/backend", "Action": "fail"},
            *[{"Package": "example.test/service", "Action": "output", "Output": "passing output"}] * 125,
        ])
        self.assertIn("TestProbe/flood", output)
        self.assertIn("the failing assertion", output)
        self.assertNotIn("passing output", output)

    def test_reports_panic_from_an_interrupted_test(self):
        package = {"Package": "example.test/backend"}
        active = dict(package, Test="TestWorkspace/didSave")
        output = self.report([
            dict(active, Action="run"),
            *[dict(active, Action="output", Output="earlier active output")] * 100,
            dict(active, Action="output", Output="panic: overlapping token.Pos ranges"),
            dict(active, Action="output", Output="go/token.(*FileSet).AddExistingFiles"),
            *[dict(active, Action="output", Output="later stack frames")] * 100,
            dict(package, Action="fail"),
        ])
        self.assertIn("TestWorkspace/didSave", output)
        self.assertIn("panic: overlapping token.Pos ranges", output)
        self.assertIn("go/token.(*FileSet).AddExistingFiles", output)
        self.assertNotIn("earlier active output", output)
        self.assertLessEqual(output.count("later stack frames"), 60)

    def test_reports_build_failure_output(self):
        output = self.report([
            {"ImportPath": "example.test/pkg", "Action": "build-output", "Output": "compiler stopped"},
            {"ImportPath": "example.test/pkg", "Action": "build-fail"},
        ])
        self.assertIn("example.test/pkg", output)
        self.assertIn("compiler stopped", output)

    def test_preserves_bounded_fallback_when_log_has_no_failure_event(self):
        output = self.report(["outside the last 100", *["recent event"] * 99, "plain command error"])
        self.assertIn("without a structured failure event", output)
        self.assertIn("plain command error", output)
        self.assertNotIn("outside the last 100", output)
