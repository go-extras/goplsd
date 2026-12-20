"""Candidate and evidence boundaries for the overload scenarios."""

from contextlib import nullcontext, redirect_stderr
import io
import json
import os
from pathlib import Path
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_capacity as capacity
import acceptance_restart as restart
import scale
import test_acceptance_profile_candidate as profiles


class CapacityCandidateTests(profiles.ArchiveFixture):
    def arguments(self, options):
        return ["--prepared", str(self.root), "--scope", str(self.root / "scope.json"),
                "--oracle", str(self.root / "oracle.json"),
                "--main-modules", "1", "--output", str(self.root / "result.json"), *options]

    def test_candidate_flags(self):
        self.assertFalse(capacity.parse_args(self.arguments(self.native)).engine)
        self.assertTrue(capacity.parse_args(self.arguments(self.engine)).engine)
        for invalid in (self.native + self.engine, self.engine[:-2], self.engine[1:],
                        self.engine + ["--output", str(self.archive)], self.engine + ["--timeout", "60"]):
            with self.subTest(invalid=invalid), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                capacity.parse_args(self.arguments(invalid))

    def test_archive_mismatch_blocks_before_preparing_a_workspace(self):
        with patch.object(restart, "bound_profile") as profile:
            self.assertEqual(capacity.main(self.arguments(self.engine) + ["--sha256", "0" * 64]), 1)
        profile.assert_not_called()
        result = json.loads((self.root / "result.json").read_text())
        self.assertEqual(result["status"], "BLOCKED")
        self.assertEqual(result["scenarios"], {})

    def test_a_second_scenario_cannot_reuse_the_first_lifetime(self):
        def admission(scenarios, contexts):
            if scenarios.args.engine and contexts == capacity.DEFAULT_CONTEXTS:
                for phase in ("start", "finish"):
                    scenarios.args.engine_checks.append({
                        "service": "admission-default", "phase": phase, "engine": "embedded", "backendProcesses": [],
                        "candidateSHA256": scenarios.args.candidate_sha256})
            return {"status": "PASS"}

        for name in ("scope.json", "oracle.json"):
            (self.root / name).write_text("{}")
        bound = SimpleNamespace(env={}, tree=[self.root], source={"corpus": "sample", "revision": "abc"},
                                repository=self.root, observed={})
        for options, status in ((self.native, "PASS"), (self.engine, "BLOCKED")):
            with self.subTest(status=status), patch.object(restart, "bound_profile", return_value=nullcontext(bound)), \
                    patch.object(capacity.Scenarios, "admission", admission):
                args = self.arguments(options) + ["--scenario", "admission-default", "--scenario", "admission-raised"]
                capacity.main(args)
                result = json.loads((self.root / "result.json").read_text())
                self.assertEqual(result["scenarios"]["admission-default"]["status"], "PASS")
                self.assertEqual(result["scenarios"]["admission-raised"]["status"], status)
                self.assertEqual(result["status"], status)


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class PackagedCapacityTests(unittest.TestCase):
    def test_isolated_admission_and_recovery(self):
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"]).resolve(strict=True)
        oracle = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
        with tempfile.TemporaryDirectory() as work:
            folder, result = Path(work).resolve(), {}
            args = capacity.parse_args([
                "--prepared", str(folder), "--scope", "scope.json", "--oracle", "oracle.json",
                "--main-modules", "1", "--output", str(folder / "result.json"), "--engine",
                "--archive", str(archive), "--sha256", scale.digest(archive),
                "--oracle-backend", str(oracle), "--oracle-backend-manifest", str(oracle) + ".manifest.json",
                "--go", os.environ.get("GO", "go")])
            with restart.workspace_candidate(args, folder, result):
                env = scale.environment(folder / "env", args.go, offline=True)
                Path(env["HOME"]).mkdir(parents=True)
                goos, goarch = scale.run(args.go, "env", "GOOS", "GOARCH", env=env, timeout=60).split()
                env = capacity.fixture_env(dict(env, GOOS=goos, GOARCH=goarch))
                root = capacity.make_fixture(folder / "responsive", env)
                bound = SimpleNamespace(env=env, tree=[root], spec={})
                scenarios = capacity.Scenarios(args, bound, folder)
                scenarios.name = "admission"

                # A tiny module supplies its own expected definition in this smoke test.
                def probe(client, trace, directory, phase):
                    start = time.monotonic()
                    response = client.peer.call("tools/call", capacity.definition_request(root))
                    outcome = capacity.definition_outcome(response, root)
                    self.assertTrue(outcome["correct"], (phase, outcome))
                    return (time.monotonic() - start) * 1000

                with patch.object(scenarios, "probe", probe):
                    row = scenarios.admission(2)
                self.assertEqual(row["status"], "PASS", row.get("reason"))
            self.assertEqual(result["engineChecks"], [
                {"service": "admission", "phase": phase, "engine": "embedded", "backendProcesses": [],
                 "candidateSHA256": result["candidateSHA256"]} for phase in ("start", "finish")])


if __name__ == "__main__":
    unittest.main()
