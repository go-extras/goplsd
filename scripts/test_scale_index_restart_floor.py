"""Regressions for the persistent index restart floor verdict."""

import copy
import unittest

import scale_index_restart_floor as floor


def round_row(first, sibling, start=(1000, 1.0), type_checks=0):
    def phase(values, checks):
        return {"wallMs": values[0], "cpuSeconds": values[1], "index": {"typeChecks": checks}}
    return {"start": {"wallMs": start[0], "cpuSeconds": start[1]},
            "first": phase(first, 500), "sibling": phase(sibling, type_checks)}


def result(rows):
    return {"fixture": {"corpus": "ptah"}, "platform": {"os": "Linux", "arch": "x86_64"}, "rounds": rows}


class VerdictTests(unittest.TestCase):
    def test_saving_counts_the_service_start_in_both_phases(self):
        # (1000 + 3000) / (1000 + 9000) leaves a 60% wall saving.
        row = round_row((9000, 9.0), (3000, 3.0))
        self.assertAlmostEqual(floor.saving(row, "wallMs"), 0.6)
        self.assertAlmostEqual(floor.saving(row, "cpuSeconds"), 0.6)

    def test_pass_requires_both_wall_and_cpu(self):
        passing = [round_row((9000, 9.0), (5000, 5.0))] * 5
        self.assertEqual(floor.summarize(result(passing))["verdict"], "PASS")
        cpu_short = [round_row((9000, 9.0), (5000, 6.5))] * 5
        summary = floor.summarize(result(cpu_short))
        self.assertTrue(summary["criteria"]["wallSaving"])
        self.assertFalse(summary["criteria"]["cpuSaving"])
        self.assertEqual(summary["verdict"], "FAIL")

    def test_threshold_is_inclusive(self):
        # (1000 + 6000) / (1000 + 9000) is exactly a 30% saving.
        rows = [round_row((9000, 9.0), (6000, 6.0))] * 5
        self.assertEqual(floor.summarize(result(rows))["verdict"], "PASS")

    def test_a_sibling_that_type_checks_does_not_bound_a_restore(self):
        rows = [round_row((9000, 9.0), (1000, 1.0))] * 4 + [round_row((9000, 9.0), (1000, 1.0), type_checks=3)]
        summary = floor.summarize(result(rows))
        self.assertFalse(summary["criteria"]["siblingSkipsTypeChecks"])
        self.assertEqual(summary["verdict"], "INVALID-FLOOR")

    def test_incomplete_measurements_are_refused(self):
        rows = [round_row((9000, 9.0), (1000, 1.0))] * 5
        failed = copy.deepcopy(rows)
        failed[2]["failure"] = "EOFError"
        for name, item in (("four rounds", rows[:4]), ("failed round", failed)):
            with self.subTest(name), self.assertRaises(ValueError):
                floor.summarize(result(item))

    def test_counters_report_only_changed_stages(self):
        before = {"typeChecks": 10, "artifactHits": 1, "stageNanos": {"parse": 2_000_000, "discovery": 1_000_000}}
        after = {"typeChecks": 10, "artifactHits": 41, "metadataJobs": 1,
                 "stageNanos": {"parse": 2_000_000, "discovery": 4_000_000}}
        delta = floor.counters(before, after)
        self.assertEqual(delta["typeChecks"], 0)
        self.assertEqual(delta["artifactHits"], 40)
        self.assertEqual(delta["metadataJobs"], 1)
        self.assertEqual(delta["stageMs"], {"discovery": 3.0})


if __name__ == "__main__":
    unittest.main()
