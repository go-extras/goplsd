"""Exercise editor isolation and interruption checks on standalone archives."""

from contextlib import redirect_stderr
import io
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_freshness as freshness
import acceptance_navigation as navigation
import acceptance_overlays as overlays
import scale
import test_acceptance_profile_candidate as profiles


class OverlayCandidateTests(profiles.ArchiveFixture):
    def test_selects_exactly_one_mode(self):
        output = self.root / "report.json"
        common = ["--output", str(output), "--go", str(self.sdk), "--scenario", "edit-scope"]
        engine = ["--engine", "--archive", str(self.archive), "--sha256", self.sha]
        for flags in ([], self.native[:2], engine[:-2], self.native + engine, self.engine):
            with self.subTest(flags=flags), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                overlays.main(common + flags)
        with patch.object(overlays, "run") as run:
            overlays.main(common + self.native)
            self.assertEqual(run.call_args.args[0].backend, self.oracle)
            self.assertFalse(run.call_args.args[0].engine)
        with patch.object(overlays, "run") as run:
            self.assertEqual(overlays.main(common + engine + ["--sha256", "0" * 64]), 1)
            run.assert_not_called()
            self.assertEqual(scale.read_manifest(output)["status"], "BLOCKED")

    def test_missing_lifetime_cannot_pass(self):
        args = SimpleNamespace(engine=True, scenario=None)
        result = {"scenarios": {}}

        def incomplete():
            args.engine_checks.extend([{"phase": "start"}, {"phase": "finish"}] * 2)
            return {"status": "PASS"}

        def mismatch():
            raise navigation.CandidateFailure("wrong executable")

        freshness.run_scenarios(args, result, {"interruptions": incomplete, "edit": mismatch},
                                lifetimes={"interruptions": 3})
        self.assertEqual(result["scenarios"]["interruptions"]["status"], "BLOCKED")
        self.assertEqual(result["scenarios"]["edit"]["status"], "FAIL")
        self.assertEqual(result["scenarios"]["edit"]["engineChecks"], [])

    def test_context_close_requires_a_unique_embedded_keeper_and_a_drain(self):
        scenario = overlays.Scenarios(SimpleNamespace(engine=True), {}, self.root)
        keeper = {"contextId": "c1"}
        index = {"contextId": "c1", "indexed": True}
        for contexts in ([], [index], [{}], [keeper, {"contextId": "c2"}]):
            status = {"manager": {"contexts": contexts}}
            with self.subTest(contexts=contexts), patch.object(overlays.scale_request_path, "control",
                                                                return_value=status) as control:
                with self.assertRaises(overlays.Blocked):
                    scenario.close_fallback(self.root)
                self.assertEqual(control.call_count, 1)
        status = {"manager": {"contexts": [index, keeper]}}
        for action in ["drained", "unknown"]:
            with self.subTest(action=action), patch.object(overlays.scale_request_path, "control",
                                                           side_effect=[status, {"action": action}]) as control:
                if action == "drained":
                    self.assertEqual(scenario.close_fallback(self.root), "c1")
                else:
                    with self.assertRaises(overlays.Blocked):
                        scenario.close_fallback(self.root)
                self.assertEqual(control.call_args.args[3:], ("context", "close", "--id", "c1"))

    def test_recovery_requires_matching_references_and_route(self):
        for engine in (True, False):
            answer = {"kind": "ok", "engine": navigation.fallback_engine(engine), "generation": 2,
                      "coverage": "native-workspace", "scope": {"testScope": "included"},
                      "locations": [("api.go", 4, 1), ("api.go", 7, 61)]}
            self.assertTrue(overlays.recovered_fallback(answer, engine))
            self.assertFalse(overlays.recovered_fallback(answer, not engine))
            self.assertFalse(overlays.recovered_fallback(None, engine))
            for key in answer:
                with self.subTest(key=key):
                    self.assertFalse(overlays.recovered_fallback(dict(answer, **{key: None}), engine))


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class PackagedOverlayTests(unittest.TestCase):
    def test_all_scenarios_through_the_packaged_cli(self):
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"])
        with tempfile.TemporaryDirectory() as work:
            output = Path(work) / "report.json"
            rc = overlays.main(["--output", str(output), "--engine", "--archive", str(archive),
                                "--sha256", scale.digest(archive), "--go", os.environ.get("GO", "go")])
            row = scale.read_manifest(output)
            scenarios = row["scenarios"]
            self.assertEqual(rc, 0, row.get("reason") or
                             {s: r.get("reason") for s, r in scenarios.items() if r["status"] != "PASS"})
            self.assertEqual(row["status"], "PASS")
            self.assertNotIn("backendSHA256", row)
            self.assertEqual(row["archiveSHA256"], scale.digest(archive))
            self.assertEqual(set(scenarios), set(overlays.SCENARIOS))
            for name, result in scenarios.items():
                with self.subTest(scenario=name):
                    self.assertEqual(result["status"], "PASS")
                    count = 3 if name == "hybrid-interruptions" else 1
                    self.assertEqual(result["engineChecks"], [
                        {"engine": "embedded", "candidateSHA256": row["candidateSHA256"],
                         "backendProcesses": [], "service": "overlays", "phase": phase}
                        for phase in ("start", "finish")
                    ] * count)
            faults = scenarios["hybrid-interruptions"]["cases"]
            self.assertEqual(set(faults), {"cancel", "deadline", "context-close"})
            closed = faults["context-close"]
            self.assertTrue(closed["heldLoads"] and closed["released"])
            self.assertEqual(closed["outcome"], ["error", "stale_generation"])
            self.assertIsNone(closed["late"])
            self.assertEqual(closed["retiredClient"]["code"], "stale_generation")
            self.assertEqual(closed["followUp"]["engine"], "goplsd-engine")
            self.assertEqual(closed["followUp"]["locations"], [["api.go", 4, 1], ["api.go", 7, 61]])
