"""Focused regressions for the broker-binary A/B reducer."""

import copy
import unittest
from unittest.mock import patch

import scale_indexed_binary_ab_report as report


def observation(repeat, build, value):
    return {
        "repeat": repeat,
        "position": 0 if build == "baseline" else 1,
        "build": build,
        "hostLoadBefore": [1, 1, 1],
        "hostLoadAfter": [1, 1, 1],
        "freeSystemDescriptorsBefore": 100,
        "freeSystemDescriptorsAfter": 100,
        "observation": {"value": value},
    }


class BinaryABReportTests(unittest.TestCase):
    def raw(self, repeats=2):
        rows = [
            observation(repeat, build, repeat + (0 if build == "baseline" else 1))
            for repeat in range(repeats)
            for build in ("baseline", "candidate")
        ]
        return {
            "driverInputs": {"samples": {}},
            "workload": {"repeats": repeats, "contexts": 1, "requestsPerAgent": 1},
            "observations": rows,
            "platform": {},
            "filesystem": {},
            "descriptorGuard": {},
        }

    @patch.object(report.report, "validated")
    def test_accepts_the_recorded_repeat_count(self, validated):
        validated.side_effect = lambda value, _pseudo: {
            "warm": [[{"ms": value["value"] + 1}]],
            "initial": [{"elapsedMs": value["value"] + 2}],
            "attachCPUSeconds": value["value"] + 3,
            "warmWallMs": value["value"] + 4,
            "warmCPUSeconds": value["value"] + 5,
            "steadyPSSBytes": (value["value"] + 6) * (1 << 20),
            "warmService": {"indexedInventoryScanDelta": 1, "indexedProofAttemptsDelta": 1},
        }
        raw = self.raw()
        raw["observations"][0]["hostLoadBefore"][0] = 8
        raw["observations"][-1]["hostLoadAfter"][0] = .5
        summary = report.summarize(raw)
        self.assertEqual(len(summary["paired"]), 2)
        self.assertEqual(summary["environment"]["loadOneMinuteRange"], [.5, 8])

    @patch.object(report.report, "validated")
    def test_rejects_duplicate_repeat_build_cells(self, validated):
        validated.side_effect = lambda value, _pseudo: {
            "warm": [[{"ms": value["value"] + 1}]],
            "initial": [{"elapsedMs": 1}],
            "attachCPUSeconds": 1,
            "warmWallMs": 1,
            "warmCPUSeconds": 1,
            "steadyPSSBytes": 1 << 20,
        }
        raw = self.raw()
        raw["observations"][-1] = copy.deepcopy(raw["observations"][-2])
        with self.assertRaisesRegex(ValueError, "duplicate repeat/build"):
            report.summarize(raw)

    @patch.object(report.report, "validated")
    def test_rejects_completed_cell_without_steady_pss(self, validated):
        validated.return_value = {
            "warm": [[{"ms": 1}]],
            "initial": [{"elapsedMs": 1}],
            "attachCPUSeconds": 1,
            "warmWallMs": 1,
            "warmCPUSeconds": 1,
            "steadyPSSBytes": None,
        }
        with self.assertRaisesRegex(ValueError, "no steady PSS measurement"):
            report.summarize(self.raw())


if __name__ == "__main__":
    unittest.main()
