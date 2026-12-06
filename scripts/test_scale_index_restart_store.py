"""Regressions for the persistent index end-to-end verdict."""

import copy
import unittest
from unittest import mock

import scale_index_restart_store as store


def arm(first, start=(1000, 1.0), hits=40, errors=0, checks=0, memory=100):
    return {"start": {"wallMs": start[0], "cpuSeconds": start[1]}, "steadyMemoryBytes": memory,
            "first": {"wallMs": first[0], "cpuSeconds": first[1],
                      "index": {"typeChecks": checks, "storeHits": hits, "storeErrors": errors}}}


def pair(disabled, enabled, disabled_memory=100, **kwargs):
    return {store.DISABLED: arm(disabled, memory=disabled_memory), store.ENABLED: arm(enabled, **kwargs)}


def result(pairs):
    return {"fixture": {"corpus": "ptah"}, "platform": {"os": "Linux", "arch": "x86_64"}, "pairs": pairs}


class VerdictTests(unittest.TestCase):
    def test_saving_counts_the_service_start_in_both_arms(self):
        # (1000 + 3000) / (1000 + 9000) leaves a 60% saving.
        row = pair((9000, 9.0), (3000, 3.0))
        self.assertAlmostEqual(store.saving(row, "wallMs"), 0.6)
        self.assertAlmostEqual(store.saving(row, "cpuSeconds"), 0.6)

    def test_pass_requires_both_wall_and_cpu_at_the_inclusive_threshold(self):
        # (1000 + 6000) / (1000 + 9000) is exactly a 30% saving.
        self.assertEqual(store.summarize(result([pair((9000, 9.0), (6000, 6.0))] * 5))["verdict"], "PASS")
        summary = store.summarize(result([pair((9000, 9.0), (6000, 7.5))] * 5))
        self.assertTrue(summary["criteria"]["wallSaving"])
        self.assertFalse(summary["criteria"]["cpuSaving"])
        self.assertEqual(summary["verdict"], "FAIL")

    def test_a_store_that_restores_nothing_invalidates_the_run(self):
        for name, broken in (("no hits", pair((9000, 9.0), (3000, 3.0), hits=0)),
                             ("errors", pair((9000, 9.0), (3000, 3.0), errors=2))):
            with self.subTest(name):
                rows = [pair((9000, 9.0), (3000, 3.0))] * 4 + [broken]
                summary = store.summarize(result(rows))
                self.assertFalse(summary["criteria"]["storeRestores"])
                self.assertEqual(summary["verdict"], "INVALID")

    def test_steady_memory_may_grow_by_at_most_ten_percent(self):
        within = store.summarize(result([pair((9000, 9.0), (3000, 3.0), memory=110)] * 5))
        self.assertTrue(within["criteria"]["steadyMemory"])
        self.assertAlmostEqual(within["steadyMemoryRatio"], 1.1)
        self.assertEqual(within["verdict"], "PASS")
        above = store.summarize(result([pair((9000, 9.0), (3000, 3.0), memory=111)] * 5))
        self.assertFalse(above["criteria"]["steadyMemory"])
        self.assertEqual(above["verdict"], "FAIL")

    def test_format_one_runs_report_memory_as_unsampled(self):
        rows = [pair((9000, 9.0), (3000, 3.0), memory=None)] * 5
        summary = store.summarize(result(rows))
        self.assertIsNone(summary["criteria"]["steadyMemory"])
        self.assertIsNone(summary["steadyMemoryBytes"])
        self.assertEqual(summary["steadyMemoryStatus"], "not sampled by format 1")
        self.assertEqual(summary["verdict"], "PASS")

    def test_one_missing_memory_sample_invalidates_a_current_run(self):
        rows = [pair((9000, 9.0), (3000, 3.0)) for _ in range(5)]
        rows[3][store.ENABLED]["steadyMemoryBytes"] = None
        summary = store.summarize({**result(rows), "format": 2})
        self.assertIsNone(summary["criteria"]["steadyMemory"])
        self.assertEqual(summary["steadyMemoryStatus"], "incomplete")
        self.assertEqual(summary["verdict"], "INVALID")

    def test_unreadable_memory_stops_the_run(self):
        class Tree:
            def __init__(self, values):
                self.values = iter(values)

            def memory_bytes(self):
                return next(self.values)

        with mock.patch.object(store.time, "sleep"):
            with self.assertRaises(RuntimeError):
                store.steady_memory(Tree([None] * store.MEMORY_SAMPLES))
            # A process that exits during one sample leaves the arm unmeasured.
            samples, median = store.steady_memory(Tree([5, None, 5, 5, 5]))
            self.assertEqual(len(samples), store.MEMORY_SAMPLES)
            self.assertIsNone(median)
            self.assertEqual(store.steady_memory(Tree([4, 6, 5, 7, 3]))[1], 5)

    def test_incomplete_measurements_are_refused(self):
        rows = [pair((9000, 9.0), (3000, 3.0))] * 5
        failed = copy.deepcopy(rows)
        failed[2]["failure"] = "EOFError"
        for name, item in (("four pairs", rows[:4]), ("failed pair", failed)):
            with self.subTest(name), self.assertRaises(ValueError):
                store.summarize(result(item))


if __name__ == "__main__":
    unittest.main()
