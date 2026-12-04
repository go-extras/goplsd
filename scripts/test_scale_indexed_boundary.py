"""Focused regressions for the production 10-to-11 CPU evidence path."""

import threading
import unittest
from unittest.mock import patch

import scale_indexed_boundary as boundary
import scale_indexed_boundary_report as report


class BoundaryReportTests(unittest.TestCase):
    @patch.object(boundary.scale, "digest", return_value="digest")
    @patch.object(boundary.scale, "run", return_value="/private/build/goplsd: go1.27.4\n\tpath\tgithub.com/go-extras/goplsd/cmd/goplsd\n\tbuild\tvcs.revision=abc")
    def test_tool_record_omits_local_executable_path(self, _run, _digest):
        record = boundary.tool_record("go", "/private/build/goplsd")
        self.assertEqual(record["sha256"], "digest")
        self.assertNotIn("/private/build", record["build"])
        self.assertIn("vcs.revision=abc", record["build"])

    def test_summary_uses_only_complete_cells_and_keeps_ten_only(self):
        rows = []
        values = {
            "indexed-mcp": {"ten-only": (1, 3), "identical": (2, 4), "body": (3, 5), "api": (4, 6)},
            "shared-gopls": {"ten-only": (2, 4), "identical": (8, 12), "body": (10, 14), "api": (12, 16)},
        }
        for arm, scenarios in values.items():
            for scenario, samples in scenarios.items():
                rows.extend({
                    "arm": arm,
                    "scenario": scenario,
                    "repeat": repeat,
                    "complete": True,
                    "boundary": {"cpuSeconds": sample},
                } for repeat, sample in enumerate(samples))
                rows.append({
                    "arm": arm,
                    "scenario": scenario,
                    "repeat": 3,
                    "complete": False,
                    "boundary": {"cpuSeconds": 0},
                })

        rows.append({
            "arm": "indexed-mcp",
            "scenario": "identical",
            "repeat": 4,
            "complete": True,
            "boundary": {"cpuSeconds": None},
        })

        summary = boundary.summarize(rows)

        self.assertEqual(summary["indexed-mcp"]["ten-only"]["medianCPUSeconds"], 2)
        self.assertEqual(summary["shared-gopls"]["ten-only"]["rangeCPUSeconds"], [2, 4])
        self.assertEqual(summary["ratios"], {"identical": 0.3, "body": 1 / 3, "api": 5 / 14})
        self.assertEqual(summary["indexed-mcp"]["identical"]["incrementalCPUSeconds"], {
            "n": 2, "median": 1, "range": [1, 1],
        })
        self.assertEqual(summary["incrementalRatios"], {
            "identical": 1 / 7, "body": 2 / 9, "api": 3 / 11,
        })

    def test_report_rejects_an_incomplete_cohort(self):
        raw = {
            "repeats": 1,
            "arms": ["indexed-mcp"],
            "scenarios": ["ten-only"],
            "observations": [],
        }
        with self.assertRaisesRegex(ValueError, "incomplete"):
            report.summarize(raw)

    def test_report_rejects_cells_outside_the_declared_matrix(self):
        raw = {
            "repeats": 1,
            "arms": ["indexed-mcp"],
            "scenarios": ["ten-only"],
            "observations": [{
                "repeat": 1,
                "arm": "indexed-mcp",
                "scenario": "ten-only",
                "complete": True,
            }],
        }
        with self.assertRaisesRegex(ValueError, "declared cells"):
            report.summarize(raw)

    def test_summary_retains_negative_paired_cpu_without_emitting_a_ratio(self):
        rows = []
        for arm, baseline, added in (
            ("indexed-mcp", 2.0, 1.5),
            ("shared-gopls", 2.0, 3.0),
        ):
            for scenario, value in (("ten-only", baseline), ("identical", added)):
                rows.append({
                    "arm": arm,
                    "scenario": scenario,
                    "repeat": 0,
                    "complete": True,
                    "boundary": {"cpuSeconds": value},
                })

        summary = boundary.summarize(rows)

        self.assertEqual(
            summary["indexed-mcp"]["identical"]["incrementalCPUSeconds"]["median"],
            -0.5,
        )
        self.assertIsNone(summary["incrementalRatios"]["identical"])

    def test_initial_cpu_failure_releases_queued_work(self):
        class FailingTree:
            @staticmethod
            def cpu_seconds():
                raise RuntimeError("sample failed")

        begin = threading.Event()
        with self.assertRaisesRegex(RuntimeError, "sample failed"):
            boundary.begin_boundary(begin, FailingTree())
        self.assertTrue(begin.is_set())

    def test_cpu_change_rejects_missing_nonfinite_and_decreasing_samples(self):
        self.assertIsNone(boundary.cpu_change(None, 2))
        self.assertIsNone(boundary.cpu_change(1, float("nan")))
        self.assertIsNone(boundary.cpu_change(2, 1))
        self.assertEqual(boundary.cpu_change(1.25, 2), 0.75)


if __name__ == "__main__":
    unittest.main()
