"""Focused regressions for the editor-attached-agent A/B reducer."""

import copy
import unittest

import scale_editor_attached_ab_report as report


def observation(repeat, build, position):
    value = 10 + repeat + position
    return {
        "repeat": repeat,
        "position": position,
        "build": build,
        "brokerSHA256": build,
        "phase": {
            "phase": "attached_editor_agents",
            "requestedAgents": 2,
            "connect": [{"ms": value}, {"ms": value + 1}],
            "rounds": [{
                "burstMs": value + 2,
                "queries": [
                    {"ms": value + 3, "generation": 1, "sequence": 1},
                    {"ms": value + 4, "generation": 1, "sequence": 1},
                ],
            }],
            "cpuSeconds": value / 10,
            "diskProofCounters": [{
                "diskProofs": 2, "diskScans": 1, "diskHashedBytes": 1024, "diskReusedBytes": 2048,
            }],
            "resources": {"processes": [{"pssBytes": 1 << 20}]},
        },
    }


class EditorAttachedABReportTests(unittest.TestCase):
    def raw(self):
        return {
            "purpose": "test",
            "platform": {},
            "workload": {"attachedAgents": 2, "rounds": 1, "repeats": 2},
            "brokers": {"baseline": "baseline", "candidate": "candidate"},
            "backendSHA256": "backend",
            "observations": [
                observation(0, "baseline", 0), observation(0, "candidate", 1),
                observation(1, "candidate", 0), observation(1, "baseline", 1),
            ],
        }

    def test_accepts_complete_balanced_pairs(self):
        summary = report.summarize(self.raw())
        self.assertEqual(len(summary["paired"]), 2)
        self.assertEqual(summary["builds"]["candidate"]["queryMs"]["n"], 4)

    def test_rejects_an_unverified_answer(self):
        raw = self.raw()
        del raw["observations"][0]["phase"]["rounds"][0]["queries"][0]["generation"]
        with self.assertRaisesRegex(ValueError, "unverified semantic answer"):
            report.summarize(raw)

    def test_rejects_duplicate_repeat_build(self):
        raw = self.raw()
        raw["observations"][-1] = copy.deepcopy(raw["observations"][-2])
        with self.assertRaisesRegex(ValueError, "duplicate repeat/build"):
            report.summarize(raw)


if __name__ == "__main__":
    unittest.main()
