"""Exercise calibration and frozen replay with a real standalone broker and oracle."""

from contextlib import contextmanager
from datetime import datetime, timezone
import os
from pathlib import Path
import shutil
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_control
import acceptance_navigation
import acceptance_profiles
import acceptance_release
import acceptance_runtime
import acceptance_suite
import engine_upgrade_smoke
import release
import scale
import shared_index_oracle as oracle


CONTROL = "mini-error"


def write_fixture(root, go):
    """Meet the campaign's minimum coverage with a dependency-free local module."""
    source = root / "sources" / "mini"
    source.mkdir(parents=True)
    (source / "go.mod").write_text("module example.test/mini\n\ngo 1.27.0\n", encoding="utf-8")
    queries = []
    for package in range(4):
        directory = source / f"p{package}"
        directory.mkdir()
        lines = [f"package p{package}"]
        for index in range(3):
            token = f"Value{index}"
            anchor = f"return {token}()"
            lines.extend([f"func {token}() int {{ return {index} }}", f"func Read{index}() int {{ {anchor} }}"])
            queries.append({"id": f"q{package}{index}", "file": f"p{package}/a.go", "anchor": anchor, "token": token,
                            "scope": "workspace", "module": ".", "operations": ["definition", "references"],
                            "includeDeclaration": True})
        (directory / "a.go").write_text("\n".join(lines) + "\n", encoding="utf-8")

    env = scale.environment(root, go, offline=True)
    Path(env["HOME"]).mkdir()
    scale.git(source, "init", "--quiet", env=env)
    scale.git(source, "add", ".", env=env)
    scale.git(source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "Fixture", env=env)
    fixture = {"id": "mini", "revision": scale.git(source, "rev-parse", "HEAD", env=env), "licenseFiles": [],
               "rootModule": {"gitBlob": scale.git(source, "rev-parse", "HEAD:go.mod", env=env)},
               "sourceCounts": {"trackedFiles": 5, "trackedGoFiles": 4}}
    scale.dump(root / "sources.json", {"format": 1, "corpora": [fixture]})
    scale.dump(root / "queries.json", {"format": 1, "corpora": {"mini": {"queries": queries}}})
    defaults = {"target": "host", "sdk": scale.run(go, "env", "GOVERSION"), "moduleMode": "readonly",
                "indexTests": True, "tags": [], "cgo": False}
    scope = {"root": ".", "workspace": "off", "selection": "main-modules"}
    scale.dump(root / "profiles.json", {"format": 1, "defaults": defaults, "corpora": {"mini": {"root": scope}}})
    error = acceptance_profiles.load(acceptance_control.CONTROLS)["controls"]["x-tools-analysis-type-error"]
    control = dict(error, corpus="mini", profile="root", query="q00")
    scale.dump(root / "controls.json", {"format": 1, "controls": {CONTROL: control}})


def calibration_problem(directory, report):
    """Keep the failed step visible when the temporary oracle reports go away."""
    steps = []
    for section in ("baselines", "recoveryBaselines", "cells"):
        for name, row in report.get(section, {}).items():
            if row["status"] == "PASS":
                continue
            # The recovery summary only carries the status and digest.
            if section == "recoveryBaselines" and name == CONTROL:
                try:
                    detail = acceptance_profiles.load(directory / "controls" / f"{CONTROL}.json")
                except (OSError, ValueError):
                    detail = {}
                if isinstance(detail, dict) and detail.get("status") == row["status"]:
                    row = detail
            steps.append((name, row))
    if report.get("reason") or not steps:
        steps.insert(0, ("calibration", report))
    lines = []
    for name, row in steps:
        reason = " ".join(str(row.get("reason") or "").split()).replace(str(directory.parent), "<fixture>")
        lines.append(" ".join(filter(None, (name, row["status"], row.get("stage"), reason[-500:]))))
    return "\n".join(lines)


class CalibrationProblemTests(unittest.TestCase):
    def test_profile_and_recovery(self):
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "calibration"
            (path / "controls").mkdir(parents=True)
            report = {"status": "BLOCKED", "system": "omit",
                      "baselines": {"mini/root": {"status": "BLOCKED", "reason": f"missing {work}/a.go"}},
                      "recoveryBaselines": {"mini-error": {"status": "FAIL", "sha256": "omit"}}}
            control = {"status": "FAIL", "stage": "restore", "reason": "expected diagnostic missing", "tools": "omit"}
            scale.dump(path / "controls/mini-error.json", control)
            self.assertEqual(calibration_problem(path, report),
                             "mini/root BLOCKED missing <fixture>/a.go\nmini-error FAIL restore expected diagnostic missing")

    def test_suite_and_incomplete_control(self):
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "calibration"
            report = {"status": "BLOCKED", "cells": {"mini/root/lsp": {
                "status": "BLOCKED", "stage": "suite", "reason": "fixture missing"}}}
            self.assertEqual(calibration_problem(path, report), "mini/root/lsp BLOCKED suite fixture missing")
            report = {"status": "BLOCKED", "baselines": {"mini/root": {"status": "PASS"}},
                      "recoveryBaselines": {"mini-error": {"status": "BLOCKED"}}}
            self.assertEqual(calibration_problem(path, report), "mini-error BLOCKED")
            (path / "controls").mkdir(parents=True)
            for content in ("{", "null", '{"status":"PASS","reason":"unrelated"}'):
                (path / "controls/mini-error.json").write_text(content, encoding="utf-8")
                self.assertEqual(calibration_problem(path, report), "mini-error BLOCKED")

    def test_keep_the_end_of_a_command_failure(self):
        report = {"status": "BLOCKED", "reason": "x" * 800 + "\nfailed to read the package"}
        message = calibration_problem(Path("fixture/calibration"), report)
        self.assertTrue(message.endswith(" failed to read the package"))
        self.assertEqual(len(message), len("calibration BLOCKED ") + 500)


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class EnginePackageReplayTests(unittest.TestCase):
    @contextmanager
    def calibrated(self):
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"]).resolve(strict=True)
        backend = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
        go = scale.resolve_go(scale.absolute_program(os.environ.get("GO", "go")))
        args = ["--archive", str(archive), "--sha256", scale.digest(archive), "--go", str(go), "--engine",
                "--oracle-backend", str(backend), "--oracle-backend-manifest", str(backend) + ".manifest.json"]
        scratch = tempfile.TemporaryDirectory(prefix="engine-budget-")
        self.addCleanup(scratch.cleanup)
        root = Path(scratch.name).resolve()
        write_fixture(root, go)
        calibration = root / "calibration"
        with (patch.object(oracle, "ACCEPTANCE_SOURCES", root / "sources.json"),
              patch.object(oracle, "ACCEPTANCE_QUERIES", root / "queries.json"),
              patch.object(acceptance_profiles, "PROFILES", root / "profiles.json"),
              patch.object(acceptance_control, "CONTROLS", root / "controls.json")):
            code = acceptance_suite.main([*args, "--calibrate", "--sources", str(root / "sources"), "--warm-repeats", "1",
                                          "--keep-prepared", str(root / "prepared"), "--output", str(calibration)])
            report = acceptance_profiles.load(calibration / "report.json")
            if code != 0 or report["status"] != "PASS":
                self.fail(f"Oracle calibration exited with {code}\n{calibration_problem(calibration, report)}")
            yield args, root, calibration

    def test_standalone_answers_on_all_frontends_and_rejection_of_another_archive(self):
        with self.calibrated() as (args, root, calibration):
            output = root / "semantics"
            code = acceptance_suite.main([*args, "--sources", str(root / "sources"), "--corpus", "mini",
                                          "--output", str(output)])
            report = acceptance_profiles.load(output / "report.json")
            self.assertEqual((code, report["status"]), (0, "PASS"), report.get("reason", report.get("cells")))
            self.assertEqual(report["arm"], "shared-engine")
            profile = output / "mini" / "root"
            for frontend in ("indexed", "hybrid", "lsp", "native"):
                row = acceptance_profiles.load(profile / (frontend + "-replay.json"))
                self.assertEqual(row["arm"], report["arm"])
                self.assertTrue(acceptance_navigation.checked_engine(
                    row["runtime"], report["candidateSHA256"], "accepted"))
                self.assertEqual(row["status"], "PASS")
            plan = acceptance_profiles.load(output / "plan.json")
            for cell in plan["cells"]:
                self.assertEqual(cell["identity"]["arm"], report["arm"])
                for key in acceptance_suite.HOST_DIGESTS:
                    self.assertEqual(cell["identity"][key], report[key])
            fixtures = acceptance_profiles.load(oracle.ACCEPTANCE_SOURCES)
            digests = scale.manifest_entry_digests(oracle.ACCEPTANCE_SOURCES)
            acceptance_suite.verify_host_evidence(output / "report.json", report, ["mini/root"], fixtures, digests)
            with self.assertRaisesRegex(ValueError, "different native archive"):
                acceptance_suite.verify_host_evidence(output / "report.json", dict(report, archiveSHA256="0" * 64),
                                                      ["mini/root"], fixtures, digests)

    @unittest.skipUnless(os.environ.get("GOPLSD_TEST_RELEASE_ARCHIVE"), "requires the matching native archive")
    def test_release_uses_the_retained_standalone_zip_and_native_oracle(self):
        with self.calibrated() as (_, root, _):
            native = Path(os.environ["GOPLSD_TEST_RELEASE_ARCHIVE"])
            engine = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"])
            package = root / "package"
            package.mkdir()
            for archive in (native, engine):
                shutil.copyfile(archive, package / archive.name)
            manifest = release.verify_archive(native, release.digest(native))
            target = manifest["goos"] + "/" + manifest["goarch"]
            tag = target.replace("/", "-")
            revision = manifest["revision"]
            scale.dump(package / f"qualification-{tag}.json", {"target": target, "revision": revision,
                       "archive": native.name, "sha256": release.digest(native)})
            checksum = release.digest(engine)
            lifecycle = engine_upgrade_smoke.candidate_report(release.verify_archive(engine, checksum, engine=True),
                                                               checksum, tag, manifest["version"], revision)
            scale.dump(package / f"engine-lifecycle-{tag}.json", lifecycle)
            output = root / "released"
            with acceptance_release.engine_options(package, target, revision) as options:
                code = acceptance_suite.main([*options, "--sources", str(root / "sources"), "--corpus", "mini",
                                              "--output", str(output)])
            report = acceptance_profiles.load(output / "report.json")
            self.assertEqual((code, report["status"]), (0, "PASS"), report.get("reason", report.get("cells")))
            self.assertEqual(report["arm"], "shared-engine")
            self.assertEqual(report["archiveSHA256"], checksum)
            self.assertEqual(report["candidateSHA256"], lifecycle["brokerSHA256"])
            self.assertEqual(report["backendSHA256"], manifest["files"]["bin/gopls"]["sha256"])

    def test_unexpected_index_admission_preserves_the_comparison(self):
        with self.calibrated() as (_, root, calibration):
            baseline = acceptance_profiles.load(calibration / "report.json")
            inputs = baseline["baselines"]["mini/root"]["replayInputs"]
            archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"]).resolve(strict=True)
            backend = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
            candidate = SimpleNamespace(engine=True, archive=archive, sha256=scale.digest(archive),
                                        go=os.environ.get("GO", "go"), oracle_backend=backend,
                                        oracle_backend_manifest=Path(str(backend) + ".manifest.json"))
            _, go, _, identity = acceptance_suite.unpack_candidate(candidate, root)
            # Deliberately expect a refusal for an eligible package. A real
            # acceptance must fail on the expectation and keep the evidence.
            profile = acceptance_profiles.load(root / "prepared" / inputs["scope"])
            native = acceptance_profiles.load(calibration / inputs["oracle"])
            scope, reference, output = root / "scope.json", root / "reference.json", root / "observed.json"
            scale.dump(scope, dict(profile, indexedAdmission="unsupported_index_profile"))
            scale.dump(reference, dict(native, scopeSHA256=scale.digest(scope)))
            invocation = [
                "--frontend", "indexed", "--engine", "--broker", str(candidate.broker),
                "--prepared", str(root / "prepared" / inputs["prepared"]), "--scope", str(scope),
                "--oracle", str(reference), "--backend", str(backend), "--go", str(go),
                "--backend-manifest", str(candidate.backend_manifest), "--output", str(output),
            ]
            code = oracle.campaign_replay(invocation)
            result = acceptance_profiles.load(output)
            self.assertEqual((code, result["status"]), (1, "FAIL"))
            self.assertEqual(result.get("check"), "profile-admission", result.get("reason"))
            difference = result["differences"]["profile-admission"]
            self.assertEqual(difference["expected"]["errorCode"], "unsupported_index_profile")
            self.assertEqual(difference["actual"]["outcome"], "ACCEPTED")
            self.assertEqual(result["refusals"]["profile-admission"], difference["actual"])
            observed = result["runtime"]["engineCheck"]
            self.assertEqual(observed["candidateSHA256"], identity["candidateSHA256"])
            self.assertEqual(observed["admission"], "accepted")
            self.assertNotIn("reason", result)

            # Restore the matching profile. A trace from a different build
            # still fails even when every query answer matches the oracle.
            scale.dump(scope, profile)
            scale.dump(reference, native)
            record = acceptance_runtime.Trace.record

            def substituted(trace):
                row = record(trace)
                if "engineCheck" in row:
                    row["engineCheck"] = dict(row["engineCheck"], candidateSHA256="0" * 64)
                return row

            with patch.object(acceptance_runtime.Trace, "record", substituted):
                code = oracle.campaign_replay(invocation)
            result = acceptance_profiles.load(output)
            self.assertEqual((code, result["status"]), (1, "FAIL"))
            self.assertIn("engine trace", result["reason"])
            self.assertEqual(result["differences"], {})
            self.assertEqual(result["answers"], native["answers"])

    def test_correct_answers_and_repair_are_subject_to_both_limits(self):
        with self.calibrated() as (args, root, calibration):
            plan = root / "plan.json"
            template = acceptance_profiles.load(calibration / "performance-plan.template.json")
            # Extremes exercise both verdicts. Neither limit qualifies a reference host.
            for expected, limit in (("PASS", 120000), ("FAIL", 0)):
                with self.subTest(expected=expected):
                    template["cells"][0]["budget"].update(maxReferenceLoad1Before=10000, max={"firstCorrectAnswerMs": limit})
                    template["recoveryControls"]["mini-error"].update(maxReferenceLoad1Before=10000, maxFirstCorrectAfterRestoreMs=limit)
                    template["frozenAt"] = datetime.now(timezone.utc).isoformat()
                    scale.dump(plan, template)
                    output = root / expected
                    code = acceptance_suite.main([*args, "--calibration", str(calibration / "report.json"),
                                                  "--performance-plan", str(plan), "--output", str(output)])
                    report = acceptance_profiles.load(output / "report.json")
                    self.assertEqual(report["status"], expected, report.get("reason"))
                    self.assertEqual(code, 0 if expected == "PASS" else 1)
                    cell = report["cells"]["mini/root/indexed"]
                    self.assertEqual(cell["probes"]["accepted"], 12)
                    self.assertEqual(cell["status"], expected)
                    recovery = report["recoveryControls"]["mini-error"]
                    self.assertEqual(recovery["status"], expected)
                    self.assertGreater(recovery["firstCorrectAfterRestoreMs"], 0)
                    if expected == "FAIL":
                        self.assertEqual(cell["reason"], "performance limit exceeded")
