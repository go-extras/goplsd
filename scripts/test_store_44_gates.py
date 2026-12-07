"""Verify that Darwin evidence uses the same #44 gates and its own memory metric."""

import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch


path = Path(__file__).resolve().parents[1] / "research/qualification/store_44_gates.py"
spec = importlib.util.spec_from_file_location("store_44_gates", path)
gates = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gates)


def darwin_raw(arms, *, operation=None, rounds=8):
    rows = []
    for arm in arms:
        for repeat in range(5):
            per_probe = [{"answerSHA256": str(probe)} for probe in range(2)]
            initial = {"queries": per_probe}
            warm = [{"ms": 100, **per_probe[n % 2]} for n in range(rounds)]
            if operation:
                initial["operationDigests"] = [{operation: str(probe)} for probe in range(2)]
                for n, result in enumerate(warm):
                    result.update(operation=operation, operationMs={operation: 100}, probeIndex=n % 2)
            footprint = 1024 if arm == gates.SHARED else 512
            service = None if arm == gates.SHARED else {
                "indexedContexts": 10, "mcpClients": 10, "nativeBackends": 0, "nativeSessions": 0, "editorSessions": 0,
            }
            if arm in (gates.BATCH_STORE, gates.SINGLE_STORE):
                service["artifactStore"] = {"saved": 1, "failed": 0, "dropped": 0, "pending": 0}
            rows.append({
                "mode": arm, "repeat": repeat, "agentClients": 10, "editors": 0,
                "attachMs": [1000] * 10, "initial": [initial] * 10, "warm": [warm] * 10, "service": service,
                "steady": [{"physicalFootprintBytes": footprint}] * 5,
                "steadyPhysicalFootprintBytes": footprint, "sampledPeakPhysicalFootprintBytes": footprint,
                "descriptorGuard": {"validProductSamples": 1, "minSampledFree": 50,
                                    "stopFloor": 50, "peakPerProcessFDs": 224},
            })
    return {
        "platform": {"os": "darwin", "architecture": "arm64"},
        "fixture": {"corpus": "ptah", "manifestSHA256": "fixture"},
        "tools": {"go": {"sha256": "go"}, "broker": {"sha256": "broker"}, "backend": {"sha256": "backend"},
                  "backendManifestSHA256": "manifest", "oracleSHA256": "oracle"},
        "contexts": 10, "clientsPerContext": 1, "repetitions": 5, "roundsPerContext": rounds,
        "worktreeState": "identical", "operation": operation, "memoryMetric": "physical-footprint",
        "observations": rows,
    }


class Store44GatesTests(unittest.TestCase):
    def test_batch_keeps_the_physical_footprint_metric_and_writer_check(self):
        raw = darwin_raw((gates.SHARED, gates.BATCH, gates.BATCH_STORE))
        result = gates.batch(raw, "clean")
        self.assertIn("steadyPhysicalFootprintMiB", result)
        self.assertNotIn("steadyPSSMiB", result)
        self.assertTrue(result["frozenGates"]["memoryReduction"])
        self.assertTrue(result["writerClean"])

        raw["observations"][-1]["service"]["artifactStore"]["pending"] = 1
        self.assertFalse(gates.batch(raw, "clean")["writerClean"])
        raw["observations"][-1]["steadyPhysicalFootprintBytes"] += 1
        with self.assertRaisesRegex(ValueError, "footprint or descriptor"):
            gates.batch(raw, "clean")

    def test_single_operation_uses_the_pool_and_retains_shared_gopls(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            raw = None
            for operation in ("definition", "references"):
                for rounds in (1, 8):
                    raw = darwin_raw((gates.SINGLE, gates.SINGLE_STORE, gates.SHARED), operation=operation, rounds=rounds)
                    name = f"store-s2-{operation}-{rounds}-ptah-darwin-arm64.json"
                    (base / name).write_text(json.dumps(raw), encoding="utf-8")
            inputs = gates.darwin_inputs(raw)
            result = gates.operations(base, "darwin-arm64", inputs)
            self.assertEqual(len(result), 4)
            for cohort in result:
                self.assertEqual(cohort["pooledP95Ms"][gates.SHARED]["n"], 50 * cohort["requestsPerAgent"])
                self.assertTrue(cohort["frozenGate"])
            raw["observations"][0]["warm"][0][0]["answerSHA256"] = "wrong"
            (base / name).write_text(json.dumps(raw), encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "differs from its verified oracle"):
                gates.operations(base, "darwin-arm64", inputs)

    def test_duplicate_cells_are_rejected(self):
        raw = darwin_raw((gates.SHARED, gates.BATCH, gates.BATCH_STORE))
        raw["observations"].append(raw["observations"][0])
        with self.assertRaisesRegex(ValueError, "duplicate cell"):
            gates.batch(raw, "clean")

    def test_darwin_boundary_requires_a_guard_observation(self):
        raw = darwin_raw((gates.SINGLE, gates.SHARED))
        raw.update(experimentalArtifactStore=False, observations=[{
            "arm": gates.SINGLE, "scenario": "ten-only", "complete": True,
            "boundary": {"cpuSeconds": 1},
        }])
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            path = base / "store-s2-boundary-off-1-ptah-darwin-arm64.json"
            path.write_text(json.dumps(raw), encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "lacks valid descriptor evidence"):
                gates.boundary(base, "darwin-arm64", gates.darwin_inputs(raw))

    def test_darwin_boundary_requires_a_clean_final_writer_snapshot(self):
        raw = darwin_raw((gates.SINGLE, gates.SHARED))
        guard = raw["observations"][0]["descriptorGuard"]
        settled = {"saved": 3, "pending": 0, "failed": 0, "dropped": 0}

        def load(_base, name, _target):
            enabled = "-on-" in name
            arms = (gates.SINGLE,) if enabled else (gates.SINGLE, gates.SHARED)
            return {**raw, "experimentalArtifactStore": enabled, "observations": [
                {"arm": arm, "scenario": scenario, "complete": True, "descriptorGuard": guard,
                 "serviceAfter": {"artifactStore": {**settled, "saved": 1, "pending": 2}},
                 "artifactStoreFinal": final, "boundary": {"cpuSeconds": seconds}}
                for arm in arms
                for scenario, seconds in (("ten-only", 1), ("identical", 2), ("body", 3))
            ]}

        with patch.object(gates, "load", side_effect=load):
            inputs = gates.darwin_inputs(raw)
            final = settled
            gates.boundary(None, "darwin-arm64", inputs)
            for final in (None, {**settled, "pending": 1}, {**settled, "failed": 1}, {**settled, "dropped": 1}):
                with self.subTest(final=final), self.assertRaisesRegex(ValueError, "lacks a clean settled writer"):
                    gates.boundary(None, "darwin-arm64", inputs)


if __name__ == "__main__":
    unittest.main()
