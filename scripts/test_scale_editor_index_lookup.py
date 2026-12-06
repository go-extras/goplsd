"""Regressions for the editor index fast-path verdict."""

import copy
import unittest

import scale_editor_index_lookup as lookup


def cell(arm, warm_ms, save_ms, memory, cpu, round_number=1):
    return {"arm": arm, "round": round_number,
            "warm": [{"probe": 0, "definition": warm_ms, "references": warm_ms * 2}] * 4,
            "afterSave": {"firstAfterSaveMs": save_ms}, "memoryBytes": memory, "cpuSeconds": cpu}


def result(native, index):
    return {"platform": {"os": "Linux", "arch": "arm64"}, "rounds": 2, "cells": [
        cell(lookup.NATIVE, *native, round_number=1), cell(lookup.INDEX, *index, round_number=1),
        cell(lookup.INDEX, *index, round_number=2), cell(lookup.NATIVE, *native, round_number=2),
    ]}


class VerdictTests(unittest.TestCase):
    def test_go_requires_every_criterion(self):
        summary = lookup.summarize(result((10, 100, 1000, 2.0), (7, 70, 1250, 2.0)))
        self.assertEqual(summary["verdict"], "GO")
        self.assertTrue(all(summary["criteria"]["latency"].values()))

    def test_each_threshold_alone_makes_no_go(self):
        cases = {
            "median above 70 percent": ((10, 100, 1000, 2.0), (7.1, 70, 1000, 2.0)),
            "after-save above 70 percent": ((10, 100, 1000, 2.0), (7, 71, 1000, 2.0)),
            "memory above 125 percent": ((10, 100, 1000, 2.0), (7, 70, 1251, 2.0)),
            "more CPU": ((10, 100, 1000, 2.0), (7, 70, 1000, 2.1)),
        }
        for name, (native, index) in cases.items():
            with self.subTest(name):
                self.assertEqual(lookup.summarize(result(native, index))["verdict"], "NO-GO")

    def test_higher_p95_is_no_go_even_with_a_lower_median(self):
        raw = result((10, 100, 1000, 2.0), (5, 50, 1000, 2.0))
        for item in raw["cells"]:
            if item["arm"] == lookup.INDEX:
                item["warm"] = copy.deepcopy(item["warm"]) + [{"probe": 0, "definition": 500, "references": 1}]
        summary = lookup.summarize(raw)
        self.assertFalse(summary["criteria"]["latency"]["warm definition"])
        self.assertEqual(summary["verdict"], "NO-GO")

    def test_incomplete_measurements_are_refused(self):
        raw = result((10, 100, 1000, 2.0), (7, 70, 1000, 2.0))
        missing = copy.deepcopy(raw)
        missing["cells"].pop()
        failed = copy.deepcopy(raw)
        failed["cells"][0]["failure"] = "EOFError"
        for name, item in (("missing round", missing), ("failed cell", failed), ("empty", dict(raw, cells=[]))):
            with self.subTest(name), self.assertRaises(ValueError):
                lookup.summarize(item)

    def test_percentile_uses_the_nearest_rank(self):
        self.assertEqual(lookup.percentile([1, 2, 3, 4, 5], .95), 5)
        self.assertEqual(lookup.percentile([3], .95), 3)
        with self.assertRaises(ValueError):
            lookup.percentile([], .5)


if __name__ == "__main__":
    unittest.main()
