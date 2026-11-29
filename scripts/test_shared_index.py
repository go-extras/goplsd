"""Focused regressions for the shared-index evidence path."""

from contextlib import ExitStack
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import scale
import scale_shared_index as measure
import shared_index_report as report


class EvidenceTests(unittest.TestCase):
    @staticmethod
    def proc_stat(waited):
        values = ["0"] * 22
        values[11] = "42"
        values[13] = str(waited)
        return "101 (native gopls) " + " ".join(values)

    def test_cpu_sample_rejects_reap_between_stat_reads(self):
        tree = measure.ProductTree(101)
        with patch.object(Path, "exists", return_value=True), patch.object(Path, "iterdir", return_value=[]):
            with patch.object(Path, "read_text", side_effect=[self.proc_stat(0), self.proc_stat(90)]):
                self.assertIsNone(tree.sample()["cpuSeconds"])
            with patch.object(Path, "read_text", return_value=self.proc_stat(90)):
                self.assertEqual(tree.sample()["cpuSeconds"], 132 / tree.ticks)

    def test_first_pair_stops_latency_clock_and_second_pair_is_verified(self):
        nanos = [0]
        probes = [SimpleNamespace(root=Path("/fixture")), SimpleNamespace(root=Path("/fixture"))]
        called = []

        def request(_client, probe):
            called.append(probe)
            duration = 125 if len(called) == 1 else 900
            nanos[0] += duration * 1_000_000
            return {}, duration

        tree = Mock()
        tree.cpu_seconds.side_effect = [100, 104]
        with ExitStack() as stack, patch.object(measure.time, "monotonic_ns", side_effect=lambda: nanos[0]):
            with patch.object(measure, "request", side_effect=request), patch.object(
                measure, "admitted", return_value=(object(), {})
            ), patch.object(measure, "verified_latency", side_effect=lambda _probe, _answer, ms: {"ms": ms}):
                result = measure.boundary(stack, None, None, None, "test", [], [], probes, tree, 1)
        self.assertEqual(result["firstCorrectMs"], 125)
        self.assertEqual(called, probes)
        self.assertEqual(len(result["added"]["firstQueries"]), 2)
        self.assertEqual(result["cpuSeconds"], 4)

    def test_stale_control_sends_both_operations(self):
        peer = Mock()
        peer.call.side_effect = [scale.RPCError("definition", measure.STALE_GENERATION),
                                 scale.RPCError("references", measure.STALE_GENERATION)]
        candidate = measure.Candidate(peer, Path("/fixture"), "check")
        request = {"file": "main.go", "includeDeclaration": True}
        candidate.reject_stale(request, 7, 1)
        self.assertEqual([args[0][0] for args in peer.call.call_args_list], ["definition", "references"])
        peer.call.side_effect = [scale.RPCError("definition", measure.STALE_GENERATION), {}]
        with self.assertRaisesRegex(ValueError, "references accepted"):
            candidate.reject_stale(request, 7, 1)
        peer.call.side_effect = scale.RPCError("definition", -32001)
        with self.assertRaises(scale.RPCError):
            candidate.reject_stale(request, 7, 1)

    def test_report_requires_active_manifest_digest(self):
        raw = {"manifestSHA256": "recorded", "candidateSHA256": "candidate", "smoke": False, "fixture": {"corpus": "ptah"}}
        controls = {"manifestSHA256": "recorded", "candidateSHA256": "candidate", "smoke": False}
        with self.assertRaisesRegex(ValueError, "decision manifest"):
            report.summarize(raw, controls, {}, "changed")


if __name__ == "__main__":
    unittest.main()
