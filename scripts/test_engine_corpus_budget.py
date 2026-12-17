"""Check the frozen budgets of shared-engine cells on new corpora."""

from datetime import datetime, timezone
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import engine_corpus_budget as budget
import scale


def navigation_row(repeat, mac, memory, first):
    row = {"repeat": repeat, "initial": [{"firstCorrectMs": first + i} for i in range(3)]}
    if mac:
        row.update(mode=budget.BASELINE, steadyPhysicalFootprintBytes=memory)
    else:
        row.update(arm=budget.BASELINE, complete=True, oomKills=0, steadyPSSBytes=memory)
    return row


def boundary_rows():
    rows = []
    for repeat, base in enumerate((10, 12, 11)):
        for scenario, extra in (("ten-only", 0), ("identical", 1), ("body", 2), ("api", 5)):
            rows.append({"repeat": repeat, "arm": budget.BASELINE, "scenario": scenario, "complete": True,
                         "boundary": {"cpuSeconds": base + extra}})
    return rows


class CorpusBudgetTests(unittest.TestCase):
    def write(self, directory, name, observations, corpus="tailscale"):
        path = Path(directory) / name
        path.write_text(json.dumps({"fixture": {"corpus": corpus}, "observations": observations}))
        return path

    def test_freeze_records_the_baseline_calibration(self):
        now = datetime(2026, 12, 17, tzinfo=timezone.utc)
        for mac in (False, True):
            with self.subTest(mac=mac), tempfile.TemporaryDirectory() as directory:
                rows = [navigation_row(r, mac, memory, 100 * r) for r, memory in enumerate((5, 9, 7))]
                nav = self.write(directory, "nav.json", rows)
                edge = self.write(directory, "edge.json", boundary_rows())
                record = budget.freeze("tailscale", "linux-amd64", nav, edge, now=now)
                self.assertEqual(record["limits"], budget.LIMITS)
                self.assertEqual(record["frozenAt"], now.isoformat())
                calibration = record["calibration"]
                self.assertEqual(calibration["navigation"]["steadyMemoryBytes"], 7)
                self.assertEqual(calibration["navigation"]["firstCorrectMs"], [100, 101, 102])
                self.assertEqual(calibration["navigation"]["memoryMetric"],
                                 "physicalFootprintBytes" if mac else "pssBytes")
                self.assertEqual(calibration["boundary"]["incrementalCPUSeconds"],
                                 {"identical": 1, "body": 2, "api": 5})
                self.assertEqual(calibration["navigationSHA256"], scale.digest(nav))
                self.assertFalse(calibration["brokerStarted"])

    def test_calibration_runs_only_the_baseline(self):
        with tempfile.TemporaryDirectory() as directory:
            rows = [navigation_row(0, False, 5, 100)]
            edge = self.write(directory, "edge.json", boundary_rows())
            mixed = rows + [dict(rows[0], arm="shared-engine")]
            for observations, message in ((mixed, "only the baseline"),
                                          ([dict(rows[0], complete=False)], "observation failed"),
                                          ([dict(rows[0], failure="deadline")], "observation failed")):
                with self.subTest(message=message):
                    nav = self.write(directory, "nav.json", observations)
                    with self.assertRaisesRegex(ValueError, message):
                        budget.freeze("tailscale", "linux-amd64", nav, edge)
            nav = self.write(directory, "nav.json", rows, corpus="kubernetes")
            with self.assertRaisesRegex(ValueError, "different corpus"):
                budget.freeze("tailscale", "linux-amd64", nav, edge)
            nav = self.write(directory, "nav.json", rows)
            edge = self.write(directory, "edge.json", boundary_rows()[1:])
            with self.assertRaisesRegex(ValueError, "lacks a CPU reading"):
                budget.freeze("tailscale", "linux-amd64", nav, edge)

    def test_load_accepts_only_the_frozen_limits_for_its_corpus_and_platform(self):
        record = {"format": 1, "corpus": "kubernetes", "platform": "darwin-arm64", "frozenAt": "2026-12-17T00:00:00+00:00",
                  "rule": "docs/shared-engine-qualification.md#budgets", "limits": budget.LIMITS,
                  "calibration": {"navigationSHA256": "1" * 64, "boundarySHA256": "2" * 64}}
        recorded = {"os": "darwin", "architecture": "arm64"}
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(budget, "BUDGETS", Path(directory)):
            limits, state = budget.frozen_limits("kubernetes", recorded)
            self.assertIsNone(limits)
            self.assertEqual(state["status"], "BLOCKED")
            path = budget.budget_path("kubernetes", "darwin-arm64")
            scale.dump(path, record)
            limits, state = budget.frozen_limits("kubernetes", recorded)
            self.assertEqual(limits, budget.LIMITS)
            self.assertEqual(state["sha256"], scale.digest(path))
            self.assertIsNone(budget.frozen_limits("kubernetes", {"os": "Linux", "arch": "x86_64"})[0])
            for change in ({"corpus": "tailscale"}, {"platform": "linux-amd64"},
                           {"limits": dict(budget.LIMITS, steadyMemory=0.8)}, {"calibration": {}}):
                with self.subTest(change=change):
                    scale.dump(path, dict(record, **change))
                    with self.assertRaisesRegex(ValueError, "invalid frozen budget"):
                        budget.frozen_limits("kubernetes", recorded)

    def test_platform_names(self):
        self.assertEqual(budget.platform_name({"os": "Linux", "arch": "x86_64"}), "linux-amd64")
        self.assertEqual(budget.platform_name({"os": "Darwin", "arch": "arm64"}), "darwin-arm64")
        self.assertEqual(budget.platform_name({"os": "darwin", "architecture": "arm64"}), "darwin-arm64")
        self.assertIsNone(budget.platform_name({"os": "Darwin", "arch": "x86_64"}))


if __name__ == "__main__":
    unittest.main()
