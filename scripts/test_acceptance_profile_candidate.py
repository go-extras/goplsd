"""The prepared profile stories share a candidate, while their oracle always uses private gopls."""

import io
import json
import os
import sys
import unittest
from contextlib import redirect_stderr
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import acceptance_cilium as cilium
import acceptance_go_ethereum as geth
import acceptance_grafana as grafana
import acceptance_hugo as hugo
import acceptance_prometheus as prometheus
import acceptance_tailscale as tailscale
import test_release


STORIES = (tailscale, prometheus, hugo, cilium, grafana, geth)


class ArchiveFixture(unittest.TestCase):
    def setUp(self):
        fixture = test_release.ReleaseTests()
        self.addCleanup(fixture.doCleanups)
        fixture.setUp()
        self.archive, _, self.manifest = fixture.engine_bundle()
        self.root = self.archive.parent
        self.sha = tailscale.scale.digest(self.archive)
        self.oracle = self.root / "private-gopls"
        self.oracle.write_bytes(b"independent oracle")
        self.provenance = self.root / "private-gopls.manifest.json"
        self.provenance.write_text("{}")
        self.sdk = self.root / "go"
        self.sdk.write_bytes(b"analysis SDK")
        self.engine = ["--engine", "--archive", str(self.archive), "--sha256", self.sha,
                       "--oracle-backend", str(self.oracle), "--oracle-backend-manifest", str(self.provenance)]
        self.native = ["--broker", sys.executable, "--backend", str(self.oracle),
                       "--backend-manifest", str(self.provenance)]
        for stub in (patch.object(tailscale.scale, "resolve_go", return_value=self.sdk),
                     patch.object(tailscale.runtime, "observed_system", return_value={"target": "linux/amd64"})):
            stub.start()
            self.addCleanup(stub.stop)


class ProfileCandidateTests(ArchiveFixture):
    def argv(self, module, options, *, calibration=False):
        folder = self.root / module.CORPUS
        folder.mkdir(exist_ok=True)
        mode = (["--calibrate", "--budget-output", str(folder / "budget")] if calibration
                else ["--log-dir", str(folder / "logs")])
        return ["--prepared", str(self.root), "--scope", "scope.json", "--oracle", "oracle.json",
                "--go", str(self.sdk), "--output", str(folder / "result"), *options, *mode]

    def test_six_drivers_share_the_two_mutually_exclusive_interfaces(self):
        for module in STORIES:
            with self.subTest(driver=module.CORPUS), redirect_stderr(io.StringIO()):
                self.assertFalse(module.parse_args(self.argv(module, self.native)).engine)
                self.assertTrue(module.parse_args(self.argv(module, self.engine)).engine)
                for mixed in (self.native + self.engine, self.engine[:-2], self.native + self.engine[1:5], []):
                    with self.assertRaises(SystemExit):
                        module.parse_args(self.argv(module, mixed))
                for path in (self.archive, self.oracle, self.provenance, self.sdk,
                             self.root / "repository" / "report", Path("scope.json")):
                    for flag in ("--output", "--budget-output"):
                        with self.assertRaises(SystemExit):
                            module.parse_args([*self.argv(module, self.engine, calibration=True), flag, str(path)])

    def test_candidate_uses_the_archive_while_oracle_keeps_its_own_binary(self):
        for module in STORIES:
            with self.subTest(driver=module.CORPUS):
                def inspect(args, work, result):
                    self.assertEqual(list(args.broker.parent.iterdir()), [args.broker])
                    self.assertEqual(args.backend, self.oracle)
                    self.assertEqual(args.manifest, self.provenance.resolve())
                    self.assertEqual(result["arm"], "shared-engine")
                    self.assertEqual(result["inputs"]["broker"], self.manifest["files"]["bin/goplsd"]["sha256"])
                    self.assertEqual(result["backendSHA256"], tailscale.scale.digest(self.oracle))
                    self.assertEqual(result["sdkSHA256"], tailscale.scale.digest(self.sdk))
                    self.assertEqual(result["candidateRevision"], self.manifest["revision"])
                    self.assertEqual(result["archiveSHA256"], self.sha)
                    self.broker = args.broker

                with patch.object(module, "run", side_effect=inspect) as run, \
                        patch.object(module, "reduce_cells", return_value=("PASS", {})):
                    rc = module.main(self.argv(module, self.engine))
                run.assert_called_once()
                record = json.loads((self.root / module.CORPUS / "result").read_text())
                self.assertEqual(rc, 0, record)
                self.assertEqual(record["candidateSHA256"], self.manifest["files"]["bin/goplsd"]["sha256"])
                self.assertFalse(self.broker.exists())

    def test_calibration_never_serves_or_publishes_after_an_archive_change(self):
        for module in STORIES:
            with self.subTest(driver=module.CORPUS):
                archive = self.archive.read_bytes()
                with patch.object(tailscale.scale_request_path, "serve") as serve, \
                        patch.object(module, "calibrate", side_effect=lambda *_: self.archive.write_bytes(b"changed")) as capture:
                    rc = module.main(self.argv(module, self.engine, calibration=True))
                self.archive.write_bytes(archive)
                serve.assert_not_called()
                capture.assert_called_once()
                self.assertEqual(rc, 1)
                result = json.loads((self.root / module.CORPUS / "result").read_text())
                self.assertEqual(result["status"], "BLOCKED")
                self.assertIn("archiveSHA256", result["reason"])
                self.assertFalse((self.root / module.CORPUS / "budget").exists())

    def test_grafana_samples_count_processes_and_reject_a_backend_in_engine_mode(self):
        story = object.__new__(grafana.Story)
        story.args = SimpleNamespace(engine=True, candidate_sha256="b" * 64)
        story.daemon = SimpleNamespace(pid=11, args=["broker", "serve", "--engine", "--share-packages"])
        status = {"backend": "embedded:github.com/go-extras/golang-tools/gopls@v0.25.0-goplsd.2:go1.27.5:sha256:" + "b" * 64,
                  "backendProcesses": {"engine": "embedded"}}
        with patch.object(story, "control", return_value=status), \
                patch.object(tailscale.navigation, "process_tree", return_value=[]) as children:
            self.assertEqual(story.service_sample(1)["backends"], 0)
            children.return_value = [(20, "gopls")]
            with self.assertRaisesRegex(tailscale.navigation.CandidateFailure, "backend process"):
                story.service_sample(2)
            story.args.engine = False
            status["backendProcesses"] = [{}, {}]
            self.assertEqual(story.service_sample(3)["backends"], 2)


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class PackagedProfileTests(unittest.TestCase):
    def test_both_lifetimes_report_the_selected_engine(self):
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"]).resolve(strict=True)
        oracle = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
        for module in STORIES:
            with self.subTest(driver=module.CORPUS):
                args = module.parse_args([
                    "--prepared", str(archive.parent), "--scope", "scope.json", "--oracle", "oracle.json",
                    "--engine", "--archive", str(archive), "--sha256", tailscale.scale.digest(archive),
                    "--oracle-backend", str(oracle), "--oracle-backend-manifest", str(oracle) + ".manifest.json",
                    "--go", os.environ.get("GO", "go"), "--log-dir", "logs", "--output", "result.json",
                ])
                result = {"cells": {}}
                with tailscale.bound_candidate(args, result) as work, tailscale.restart.owned_runtime() as runtime:
                    args.mode, args.extended, args.log_dir = "wall", True, work / "logs"
                    args.log_dir.mkdir()
                    options = {"plan": []} if module is grafana else {}
                    story = module.Story(args, work, work, {}, {}, {}, result, **options)
                    story.directory = runtime
                    for n in (1, 2):
                        with story.service(n):
                            if module is grafana:
                                self.assertEqual(story.service_sample(0)["backends"], 0)
                self.assertEqual([(row["lifetime"], row["phase"]) for row in result["engineChecks"]],
                                 [(1, "start"), (1, "finish"), (2, "start"), (2, "finish")])
                for check in result["engineChecks"]:
                    self.assertEqual(check["candidateSHA256"], result["candidateSHA256"])
                    self.assertEqual(check["backendProcesses"], [])


if __name__ == "__main__":
    unittest.main()
