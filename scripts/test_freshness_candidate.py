"""Standalone freshness uses the checkout itself as its oracle."""

from contextlib import redirect_stderr
import io
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import acceptance_freshness as freshness
import scale
import test_acceptance_profile_candidate as profiles


class FreshnessCandidateTests(profiles.ArchiveFixture):
    def setUp(self):
        super().setUp()
        self.output = self.root / "report.json"
        self.flags = ["--engine", "--archive", str(self.archive), "--sha256", self.sha]
        self.common = ["--output", str(self.output), "--go", str(self.sdk), "--scenario", "branch-switch"]

    def test_require_exactly_one_mode_and_keep_inputs_intact(self):
        for options in ([], self.native[:2], self.flags[1:], self.flags[:-2],
                        self.engine, self.flags + self.native):
            with self.subTest(options=options), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                freshness.main(self.common + options)
        link = self.root / "linked"
        os.link(self.archive, link)
        for path in (self.archive, link, self.sdk):
            with self.subTest(path=path), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                freshness.main(self.common + self.flags + ["--output", str(path)])
        self.assertEqual(scale.digest(self.archive), self.sha)

    def test_wrong_archive_never_reaches_a_service(self):
        with patch.object(freshness, "run") as run:
            self.assertEqual(freshness.main(self.common + self.flags[:-1] + ["0" * 64]), 1)
            run.assert_not_called()
        self.assertEqual(scale.read_manifest(self.output)["status"], "BLOCKED")

    def test_verification_runs_again_after_the_scenarios(self):
        for field in ("broker", "archive", "go"):
            def change(args, work, result):
                self.assertIsNone(args.backend)
                self.assertIsNone(args.manifest)
                self.assertEqual(list(args.broker.parent.iterdir()), [args.broker])
                self.assertEqual(args.candidate_sha256, self.manifest["files"]["bin/goplsd"]["sha256"])
                result["scenarios"]["branch-switch"] = {"status": "PASS"}
                getattr(args, field).write_bytes(b"changed")
            with self.subTest(field=field), patch.object(freshness, "run", change):
                saved = self.archive.read_bytes()
                self.assertEqual(freshness.main(self.common + self.flags), 1)
                row = scale.read_manifest(self.output)
                self.assertEqual(row["status"], "BLOCKED")
                self.assertIn("changed", row["reason"])
                self.assertEqual(row["arm"], "shared-engine")
                self.assertNotIn("backendSHA256", row)
                self.archive.write_bytes(saved)

    def test_native_keeps_the_private_backend(self):
        with patch.object(freshness, "run") as run:
            freshness.main(self.common + self.native)
        args = run.call_args.args[0]
        self.assertFalse(args.engine)
        self.assertEqual(args.backend, self.oracle)
        self.assertEqual(args.manifest, self.provenance.resolve())


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class PackagedFreshnessTests(unittest.TestCase):
    def test_package_needs_no_external_language_server(self):
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"])
        with tempfile.TemporaryDirectory() as work:
            output = Path(work) / "result.json"
            rc = freshness.main(["--output", str(output), "--engine", "--go", os.environ.get("GO", "go"),
                                 "--archive", str(archive), "--sha256", scale.digest(archive)])
            row = scale.read_manifest(output)
            self.assertEqual(rc, 0, row.get("reason") or
                             {s: r.get("reason") for s, r in row["scenarios"].items() if r["status"] != "PASS"})
            self.assertEqual(row["status"], "PASS")
            self.assertEqual(row["archiveSHA256"], scale.digest(archive))
            self.assertNotIn("backendSHA256", row)
            self.assertEqual(set(row["scenarios"]), set(freshness.SCENARIOS))
            for name, result in row["scenarios"].items():
                with self.subTest(scenario=name):
                    self.assertEqual(result["status"], "PASS")
                    self.assertEqual(result["engineChecks"], [
                        {"engine": "embedded", "candidateSHA256": row["candidateSHA256"],
                         "backendProcesses": [], "service": "freshness", "phase": phase}
                        for phase in ("start", "finish")
                    ])
