"""Focused regressions for the production 10-to-11 CPU evidence path."""

import unittest

import scale_indexed_boundary as boundary


class BoundaryReportTests(unittest.TestCase):
    def test_summary_uses_only_complete_cells_and_keeps_ten_only(self):
        rows = []
        values = {
            "indexed-mcp": {"ten-only": (1, 3), "identical": (2, 4), "body": (3, 5)},
            "shared-gopls": {"ten-only": (2, 4), "identical": (8, 12), "body": (10, 14)},
        }
        for arm, scenarios in values.items():
            for scenario, samples in scenarios.items():
                rows.extend(
                    {"arm": arm, "scenario": scenario, "complete": True,
                     "boundary": {"cpuSeconds": sample}}
                    for sample in samples
                )
                rows.append({
                    "arm": arm,
                    "scenario": scenario,
                    "complete": False,
                    "boundary": {"cpuSeconds": 0},
                })

        summary = boundary.summarize(rows)

        self.assertEqual(summary["indexed-mcp"]["ten-only"]["medianCPUSeconds"], 2)
        self.assertEqual(summary["shared-gopls"]["ten-only"]["rangeCPUSeconds"], [2, 4])
        self.assertEqual(summary["ratios"], {"identical": 0.3, "body": 1 / 3})


if __name__ == "__main__":
    unittest.main()
