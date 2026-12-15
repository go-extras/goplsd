"""Check the frozen restart pair reducer and the two service modes."""

import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

import acceptance_edits as edits
import acceptance_navigation as navigation
import acceptance_restart_pairs as pairs
import scale_request_path


def arm(mode, wall=100, cpu=2, memory=1000):
    return {"status": "PASS", "mode": mode, "startup": {"wallMs": wall, "cpuSeconds": cpu}, "steadyMemoryBytes": memory}


def comparisons():
    return [{"pair": i, "order": pairs.order(i),
             "arms": {pairs.DISABLED: arm(pairs.DISABLED), pairs.DEFAULT: arm(pairs.DEFAULT, 60, 1, 1050)}}
            for i in range(1, pairs.PAIRS + 1)]


class PairTests(unittest.TestCase):
    def test_one_outlier_does_not_replace_the_median_paired_saving(self):
        rows = comparisons()
        rows[0]["arms"][pairs.DEFAULT] = arm(pairs.DEFAULT, 200, 3, 1350)
        observed = pairs.summarize(rows)
        self.assertEqual(observed["comparisonVerdict"], "PASS")
        self.assertAlmostEqual(observed["medianSaving"]["wallMs"], .40)
        self.assertAlmostEqual(observed["medianSaving"]["cpuSeconds"], .50)
        self.assertEqual(observed["steadyMemoryRatio"], 1.05)

    def test_each_of_the_three_frozen_gates_is_required(self):
        for wall, cpu, memory, failed in ((71, 1, 1000, "wallSaving"), (60, 1.42, 1000, "cpuSaving"),
                                          (60, 1, 1101, "steadyMemory")):
            with self.subTest(failed=failed):
                rows = comparisons()
                for row in rows:
                    row["arms"][pairs.DEFAULT] = arm(pairs.DEFAULT, wall, cpu, memory)
                observed = pairs.summarize(rows)
                self.assertEqual(observed["comparisonVerdict"], "FAIL")
                self.assertFalse(observed["criteria"][failed])

    def test_incomplete_pairs_missing_physical_memory_and_wrong_order_are_refused(self):
        with self.assertRaisesRegex(ValueError, "five complete pairs"):
            pairs.summarize(comparisons()[:-1])
        rows = comparisons()
        rows[0]["arms"][pairs.DEFAULT]["steadyMemoryBytes"] = None
        with self.assertRaisesRegex(ValueError, "physical memory"):
            pairs.summarize(rows)
        rows = comparisons()
        rows[1]["order"] = rows[0]["order"]
        with self.assertRaisesRegex(ValueError, "alternate"):
            pairs.summarize(rows)

    def test_diagnostic_pairs_keep_the_comparison_without_a_reference_verdict(self):
        with tempfile.TemporaryDirectory() as work:
            output = Path(work) / "raw.json"
            args = SimpleNamespace(max_reference_load1=None, output=output)
            seen = []

            def restart(mode):
                seen.append(mode)
                return arm(mode, 60, 1) if mode == pairs.DEFAULT else arm(mode)

            result = {}
            pairs.measure(args, SimpleNamespace(paired_restart=restart), result)
            self.assertEqual(seen, [mode for i in range(1, pairs.PAIRS + 1) for mode in pairs.order(i)])
            self.assertEqual(result["status"], "BLOCKED")
            self.assertEqual(result["storePairs"]["summary"]["comparisonVerdict"], "PASS")

    def test_idle_wait_and_unchanged_gate_are_recorded_before_timing(self):
        with tempfile.TemporaryDirectory() as work:
            output = Path(work) / "raw.json"
            args = SimpleNamespace(max_reference_load1=1.5, reference_wait_seconds=600,
                                   go=Path("go"), output=output)

            def restart(_):
                plan = json.loads(output.read_text(encoding="utf-8"))["storePairs"]["plan"]
                self.assertEqual(plan["maxReferenceLoad1Before"], 1.5)
                self.assertEqual(plan["referenceWaitSeconds"], 600)
                raise navigation.CandidateFailure("stop after inspecting the frozen plan")

            scenarios = SimpleNamespace(paired_restart=restart, layout=SimpleNamespace(repository=Path(work)))
            with mock.patch.object(pairs.runtime, "observed_system", return_value={"target": "darwin/arm64"}):
                result = {}
                pairs.measure(args, scenarios, result)
            self.assertEqual(result["status"], "FAIL")

    def test_a_wrong_answer_is_written_as_a_failed_arm(self):
        with tempfile.TemporaryDirectory() as work:
            output = Path(work) / "raw.json"
            args = SimpleNamespace(max_reference_load1=None, output=output)

            def restart(_):
                raise navigation.CandidateFailure("wrong answer")

            pairs.measure(args, SimpleNamespace(paired_restart=restart), {})
            report = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(report["status"], "FAIL")
            self.assertEqual(report["storePairs"]["pairs"][0]["arms"][pairs.DISABLED]["reason"], "wrong answer")

    def test_measured_startup_stops_at_the_verified_answer_boundary(self):
        events = []
        answers = {"probe": {"definition": [["checkout", "x.go", 1, 0, 1, 4]]}}
        expected = {"answers": answers, "checkoutSHA256": "checkout"}
        trace = SimpleNamespace(operations=[], millis=lambda _: 25)

        def sample_cpu():
            events.append("owned CPU")
            return 0.75

        trace.tree = SimpleNamespace(cpu_seconds=sample_cpu)

        def batch(*_):
            events.append("frozen answer")
            trace.operations.append({"startMs": 18, "elapsedMs": 3})
            return answers, {"identity": {}, "scope": {"mainModules": 1}}

        def digest(_):
            events.append("post-run checkout scan")
            return {"sha256": "checkout"}

        with mock.patch.object(edits.navigation, "indexed_batches", side_effect=batch), \
                mock.patch.object(edits.guard, "snapshot_checkout", side_effect=digest), \
                mock.patch.object(edits.indexed_scale, "service_state", return_value={"storeHits": 2}):
            output = edits.read_index(SimpleNamespace(timeout=2), None, trace, (Path("checkout"), {}, None, set()), None,
                                      {}, [], expected, 1, 20, measure_startup=True)
        self.assertEqual(events, ["frozen answer", "owned CPU", "post-run checkout scan"])
        self.assertEqual(output["startup"], {"wallMs": 25, "cpuSeconds": 0.75})
        self.assertEqual(output["firstCorrectAtMs"], 21)

    def test_disabled_is_an_explicit_service_flag_and_default_is_unconfigured(self):
        args = SimpleNamespace(broker="goplsd", engine=True, go="go", no_artifact_store=False)
        command = scale_request_path.serve_command(args, Path("runtime"))
        self.assertNotIn("--experimental-artifact-store", command)
        self.assertNotIn("--no-artifact-store", command)
        args.no_artifact_store = True
        self.assertEqual(scale_request_path.serve_command(args, Path("runtime")), [*command, "--no-artifact-store"])
