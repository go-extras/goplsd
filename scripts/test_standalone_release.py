"""Verify the standalone distribution set with synthetic, offline publisher records."""

import copy
import hashlib
import json
from pathlib import Path
import subprocess
import unittest
from unittest import mock

import acceptance_release
import acceptance_suite as suite
import engine_cli_smoke
import engine_upgrade_smoke as lifecycle
import release
import release_provenance
import test_release


VERSION = "v1.0.0-rc.1"
REVISION = "a" * 40


class StandaloneAssets(unittest.TestCase):
    def setUp(self):
        def read_at_revision(revision, path):
            self.assertEqual(revision, REVISION)
            return path.read_bytes()

        pin = mock.patch.object(acceptance_release, "manifest_bytes", side_effect=read_at_revision)
        pin.start()
        self.addCleanup(pin.stop)
        self.fixture = test_release.ReleaseTests()
        self.fixture.setUp()
        self.addCleanup(self.fixture.doCleanups)
        self.root = self.fixture.root
        self.inventory, self.notes = self.fixture.candidate(signed_macos=True)
        self.jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}

    def add_inputs(self, *, changed=None, packages=None):
        for target in sorted(packages or release.STANDALONE_TARGETS):
            tag = target.replace("/", "-")
            work = self.root / ("standalone-" + tag)
            work.mkdir()
            self.fixture.root = work
            proof = None
            if target.startswith("darwin/"):
                name = release.standalone_name(VERSION, target)
                archive, _, manifest = self.fixture.signed_bundle(target, name, engine=True)
                proof = work / f"engine-auth-{tag}.json"
            else:
                archive, contents, manifest = self.fixture.engine_bundle(target, "engine.zip")
                if changed and target == "linux/amd64":
                    changed(contents, manifest)
                    release.write_archive(archive, contents, manifest, 1795910400)
            self.fixture.root = self.root
            previous = release.read_json(self.root / f"qualification-{tag}.json")["previousRelease"]
            result = lifecycle.candidate_report(manifest, release.digest(archive), tag, VERSION, REVISION)
            result.update(cli="pass", install="pass", upgradeAndRollback=previous)
            if proof:
                result["macosAuthentication"] = {"file": proof.name, "sha256": release.digest(proof)}
            lifecycle.retain_package(archive, manifest, result, self.root, proof=proof)
            (self.root / f"engine-lifecycle-{tag}.json").write_bytes(release.encoded(result))

    def campaign(self, engine):
        catalog = suite.acceptance_profiles.load(suite.acceptance_profiles.PROFILES)
        profiles = suite.matrix(catalog, None)
        groups = suite.profiles_by_corpus(profiles)
        excluded = suite.excluded_cells(catalog, profiles, suite.FRONTENDS)
        digests = suite.pinned_digests()
        reports = []
        for host in suite.CAMPAIGN_HOSTS:
            tag = host.replace("/", "-")
            native = release.read_json(self.root / f"qualification-{tag}.json")
            oracle = self.root / native["archive"]
            backend = release.read_json(oracle.with_suffix(".manifest.json"))["files"]["bin/gopls"]
            archive = self.root / release.standalone_name(VERSION, host) if engine else oracle
            manifest = release.read_json(archive.with_suffix(".manifest.json"))
            for corpus, selected in groups.items():
                cells = {f"{profile}/{frontend}": {"status": "PASS"} for profile in selected for frontend in suite.FRONTENDS}
                cells.update({key: value for key, value in excluded.items() if key in cells})
                row = {"host": host, "corpus": corpus, "selection": "corpus", "candidateRevision": REVISION,
                       "cells": cells, "archiveSHA256": release.digest(archive), "backendSHA256": backend["sha256"],
                       "candidateSHA256": manifest["files"]["bin/goplsd"]["sha256"], "sdkSHA256": "1" * 64,
                       **suite.corpus_bindings([corpus], digests)}
                if engine:
                    row["arm"] = suite.ENGINE_ARM
                reports.append(row)
        summary = suite.combine(REVISION, profiles, reports, digests, excluded, matrix_result="success", engine=engine)
        self.assertEqual(summary["status"], "PASS")
        path = self.root / ("engine-campaign-report.json" if engine else "campaign-report.json")
        path.write_bytes(release.encoded(summary))
        return path

    def collect(self):
        return release.collect_evidence(self.root, self.jobs, REVISION, require_macos_signing=True,
                                        include_standalone=True, campaign=self.campaign(False), engine_campaign=self.campaign(True))

    def stage(self, **kwargs):
        return release.stage_release(self.root, self.inventory, VERSION, REVISION, self.notes, self.root / "staged",
                                     require_macos_signing=True, **kwargs)

    def test_standalone_collection_requires_both_semantic_reports(self):
        self.add_inputs()
        native, engine = self.campaign(False), self.campaign(True)
        for missing in ({}, {"campaign": native}, {"engine_campaign": engine},
                        {"campaign": native, "engine_campaign": native}):
            with self.subTest(reports=missing), self.assertRaisesRegex(ValueError, "both semantic"):
                release.collect_evidence(self.root, self.jobs, REVISION, require_macos_signing=True,
                                         include_standalone=True, **missing)
        with self.assertRaisesRegex(ValueError, "requires standalone distribution"):
            release.collect_evidence(self.root, self.jobs, REVISION, campaign=native, engine_campaign=engine)

    def test_release_campaign_selects_the_lifecycle_zip_and_unpackaged_oracle(self):
        self.add_inputs()
        output = self.root / "host"
        for host in suite.CAMPAIGN_HOSTS:
            tag = host.replace("/", "-")
            engine = self.root / release.standalone_name(VERSION, host)
            native = release.read_json(self.root / f"qualification-{tag}.json")
            package = self.root / native["archive"]
            files = release.read_json(package.with_suffix(".manifest.json"))["files"]

            def capture(command):
                def option(flag):
                    return command[command.index(flag) + 1]

                self.assertIn("--engine", command)
                self.assertEqual(option("--archive"), str(engine))
                self.assertEqual(option("--sha256"), release.digest(engine))
                self.assertEqual(option("--revision"), REVISION)
                for flag in ("--oracle-backend", "--oracle-backend-manifest"):
                    path = Path(option(flag))
                    self.assertFalse(path.is_relative_to(self.root))
                    self.assertEqual(release.digest(path), files["bin/" + path.name]["sha256"])
                return 1

            with self.subTest(host=host), mock.patch.object(suite, "host_run", side_effect=capture) as run:
                self.assertEqual(acceptance_release.run_engine(self.root, host, REVISION, output), 1)
                args = run.call_args.args[0]
                self.assertFalse(Path(args[args.index("--oracle-backend") + 1]).exists())
                with self.assertRaises(ValueError):
                    acceptance_release.run_engine(self.root, host, "b" * 40, output)
                path = self.root / f"engine-lifecycle-{tag}.json"
                record = release.read_json(path)
                path.write_bytes(release.encoded(dict(record, brokerSHA256="0" * 64)))
                with self.assertRaisesRegex(ValueError, "lifecycle record"):
                    acceptance_release.run_engine(self.root, host, REVISION, output)
                run.assert_called_once()

    def test_release_campaign_rejects_substitutions_and_incomplete_verdicts(self):
        self.add_inputs()
        native = self.campaign(False)
        engine = self.campaign(True)
        initial = release.read_json(engine)
        host = "linux/amd64"
        row = initial["hosts"][host]
        cell = next(key for key, value in row["cells"].items() if value["status"] == "PASS")
        excluded = next(key for key, value in row["cells"].items() if value["status"] == "NOT APPLICABLE")
        corpus = cell.split("/")[0]
        changes = [
            ("arm", None), ("candidateRevision", "b" * 40), ("scope", "native host semantic matrix"),
            ("matrixJobResult", "failure"), ("status", "BLOCKED"), ("hosts", {host: row}),
            ("sourceManifestSHA256ByCorpus", {}), ("queryCatalogSHA256ByCorpus", {}),
            ("profileManifestSHA256ByCorpus", {}), ("hosts", host, "status", "FAIL"),
            ("hosts", host, "corpora", corpus, "sdkSHA256", "0" * 64),
            ("hosts", host, "corpora", corpus, "status", "FAIL"),
            ("hosts", host, "cells", cell, "status", "BLOCKED"),
            ("hosts", host, "cells", excluded, {"status": "PASS"}),
            ("hosts", host, "cells", {cell: {"status": "PASS"}}),
        ]
        for change in changes:
            with self.subTest(path=change[:-1]):
                report = copy.deepcopy(initial)
                target = report
                for field in change[:-2]:
                    target = target[field]
                target[change[-2]] = change[-1]
                engine.write_bytes(release.encoded(report))
                with self.assertRaises(ValueError):
                    release.collect_evidence(self.root, self.jobs, REVISION, require_macos_signing=True,
                                             include_standalone=True, campaign=native, engine_campaign=engine)

        for key in suite.HOST_DIGESTS:
            with self.subTest(identity=key):
                report = copy.deepcopy(initial)
                changed = report["hosts"][host]
                for part in [changed, *changed["corpora"].values()]:
                    part[key] = "0" * 64
                engine.write_bytes(release.encoded(report))
                with self.assertRaisesRegex(ValueError, "host identity"):
                    release.collect_evidence(self.root, self.jobs, REVISION, require_macos_signing=True,
                                             include_standalone=True, campaign=native, engine_campaign=engine)

    def test_agreeing_reports_cannot_substitute_the_sdk_used_in_native_smoke(self):
        self.add_inputs()
        native = self.campaign(False)
        engine = self.campaign(True)
        for path in (native, engine):
            report = release.read_json(path)
            row = report["hosts"]["darwin/arm64"]
            for part in [row, *row["corpora"].values()]:
                part["sdkSHA256"] = "0" * 64
            path.write_bytes(release.encoded(report))
        with self.assertRaisesRegex(ValueError, "host identity"):
            release.collect_evidence(self.root, self.jobs, REVISION, require_macos_signing=True,
                                     include_standalone=True, campaign=native, engine_campaign=engine)

    def test_stage_recomputes_both_campaign_digests(self):
        self.add_inputs()
        accepted = self.collect()
        self.inventory.write_bytes(release.encoded(accepted))
        for item in (accepted, accepted["standalone"]):
            evidence = item["semanticCampaign"]
            path = self.root / evidence["file"]
            self.assertEqual(release.digest(path), evidence["sha256"])
            data = path.read_bytes()
            # Equivalent JSON is still a different report.
            path.write_bytes(data + b"\n")
            with self.assertRaisesRegex(ValueError, "inventory differs"):
                self.stage(include_standalone=True)
            self.assertFalse((self.root / "staged").exists())
            path.write_bytes(data)

    def test_exact_native_and_standalone_subjects(self):
        self.add_inputs()
        accepted = self.collect()
        self.inventory.write_bytes(release.encoded(accepted))
        subjects = release_provenance.qualified_subjects(self.inventory, REVISION)
        self.assertEqual(len(subjects), 11)  # Five native, four standalone, inventory and checksums.
        result = self.stage(include_standalone=True)
        self.assertEqual(result["version"], VERSION)
        dest = self.root / "staged" / "assets"
        for name, sha in subjects.items():
            self.assertEqual(release.digest(dest / name), sha)
        for target, row in accepted["standalone"]["targets"].items():
            tag = target.replace("/", "-")
            name = row["archive"]
            self.assertEqual(name, f"goplsd-engine_{VERSION}_{tag.replace('-', '_')}.zip")
            manifest = release.verify_archive(dest / name, subjects[name], engine=True)
            self.assertEqual(manifest["files"]["bin/goplsd"]["sha256"], row["brokerSHA256"])
            self.assertNotIn("backend", manifest)
            self.assertEqual(row["upgradeAndRollback"], "skip" if tag == "linux-arm64" else "pass")
            self.assertIn(f"{subjects[name]}  {name}\n", (dest / "SHA256SUMS").read_text())
            self.assertEqual((dest / name).with_suffix(".manifest.json").read_bytes(), release.encoded(manifest))
            if tag.startswith("darwin-"):
                proof = release.read_json(dest / f"engine-auth-{tag}.json")
                release.verify_macos_evidence(dest, manifest, name, subjects[name], proof, engine=True)
        self.assertNotIn(str(self.root), self.inventory.read_text())

    def test_both_dispatches_must_choose_the_same_set(self):
        self.add_inputs()
        with self.assertRaisesRegex(ValueError, "inventory differs"):
            self.stage(include_standalone=True)
        self.inventory.write_bytes(release.encoded(self.collect()))
        with self.assertRaisesRegex(ValueError, "inventory differs"):
            self.stage()
        self.assertFalse((self.root / "staged").exists())

    def test_standard_qualification_ignores_unselected_engine_files(self):
        self.add_inputs()
        self.stage()
        self.assertFalse(list((self.root / "staged" / "assets").glob("*engine*")))

    def test_signing_is_mandatory_and_every_target_is_required(self):
        with self.assertRaisesRegex(ValueError, "authenticated macOS"):
            release.collect_evidence(self.root, self.jobs, REVISION, include_standalone=True)
        self.add_inputs(packages=release.STANDALONE_TARGETS - {"linux/arm64"})
        with self.assertRaises(FileNotFoundError):
            self.collect()

    def test_broker_cannot_differ_even_with_consistent_engine_manifest_and_report(self):
        def replace(contents, manifest):
            data = b"different build"
            contents["bin/goplsd"] = data
            manifest["files"]["bin/goplsd"].update(size=len(data), sha256=hashlib.sha256(data).hexdigest())
        self.add_inputs(changed=replace)
        with self.assertRaisesRegex(ValueError, "broker differs"):
            self.collect()

    def test_distinct_engine_versions_cannot_mix(self):
        def replace(_, manifest):
            for name in manifest["engine"]["modules"]:
                manifest["engine"]["modules"][name] = manifest["engine"]["modules"][name][:-1] + "2"
        self.add_inputs(changed=replace)
        with self.assertRaisesRegex(ValueError, "different engines"):
            self.collect()

    def test_lifecycle_record_and_prior_package_are_bound(self):
        self.add_inputs()
        path = self.root / "engine-lifecycle-linux-amd64.json"
        original = release.read_json(path)
        for key in ("target", "cli", "install", "brokerSHA256", "revision", "version", "archiveSHA256",
                    "upgradeAndRollback"):
            with self.subTest(key=key):
                record = copy.deepcopy(original)
                if key == "upgradeAndRollback":
                    record[key]["test"] = "skip"
                else:
                    record[key] = "0" * 64
                path.write_bytes(release.encoded(record))
                with self.assertRaises(ValueError):
                    self.collect()

    def test_staging_rechecks_engine_and_notarization_inputs(self):
        self.add_inputs()
        self.inventory.write_bytes(release.encoded(self.collect()))
        name = release.standalone_name(VERSION, "darwin/amd64")
        for filename in (name, "unsigned-" + name, "notary-log-engine-darwin-amd64.json",
                         "engine-auth-darwin-amd64.json", "engine-lifecycle-darwin-amd64.json",
                         name[:-4] + ".sha256", name[:-4] + ".manifest.json"):
            with self.subTest(filename=filename):
                path = self.root / filename
                saved = path.read_bytes()
                path.write_bytes(saved + b"x")
                with self.assertRaises(ValueError):
                    self.stage(include_standalone=True)
                self.assertFalse((self.root / "staged").exists())
                path.write_bytes(saved)

    def test_provenance_neither_adds_nor_omits_engine_archives(self):
        self.add_inputs()
        original = self.collect()
        for key in ("targets", "artifacts", "standalone", "extra"):
            with self.subTest(key=key):
                edited = copy.deepcopy(original)
                if key == "targets":
                    del edited["standalone"]["targets"]["linux/arm64"]
                elif key == "standalone":
                    del edited["standalone"]
                elif key == "extra":
                    edited["artifacts"]["extra.zip"] = "1" * 64
                else:
                    del edited["artifacts"][release.standalone_name(VERSION, "linux/amd64")]
                self.inventory.write_bytes(release.encoded(edited))
                with self.assertRaises(ValueError):
                    release_provenance.qualified_subjects(self.inventory, REVISION)

    def test_retain_linux_exercises_every_cli_mode_on_the_lifecycle_input(self):
        target = "linux-amd64"
        archive, _, manifest = self.fixture.engine_bundle("linux/amd64")
        checksum = release.digest(archive)
        incoming = self.root / "incoming"
        engine_cli_smoke.stage_package(incoming, archive, checksum)
        output = self.root / "engine-lifecycle-linux-amd64.json"
        tested = []

        def run(args, *, cwd, env, stdout):
            self.assertEqual(cwd, release.ROOT)
            if args[-1] == "./internal/cli":
                binary = env["GOPLSD_TEST_BINARY"]
                tests = [engine_cli_smoke.TEST + suffix for suffix in ("", "/default", "/isolated", "/shared")]
            else:
                self.assertEqual(args[-1], "./internal/userdaemon")
                binary = env["GOPLSD_TEST_GOPLSD"]
                tests = [lifecycle.INSTALL, lifecycle.UPGRADE]
            self.assertEqual(release.digest(binary), manifest["files"]["bin/goplsd"]["sha256"])
            tested.append(binary)
            for test in tests:
                row = {"Action": "pass", "Package": "github.com/go-extras/goplsd" + args[-1][1:], "Test": test}
                stdout.write((json.dumps(row) + "\n").encode())
            return subprocess.CompletedProcess(args, 0)

        with (mock.patch.object(release, "read_download_quarantine", return_value=None),
              mock.patch.object(release, "run", side_effect=["linux\namd64", REVISION]),
              mock.patch.object(lifecycle.shutil, "which", return_value="/mock/go"),
              mock.patch.object(lifecycle.subprocess, "run", side_effect=run)):
            lifecycle.main(["--stage", str(incoming), "--retain-release", "--target", target, "--version", VERSION,
                            "--previous", str(self.root / "previous-release-linux-amd64.json"), "--output", str(output)])
        self.assertEqual(len(tested), 2)
        self.assertEqual(tested[0], tested[1])
        self.assertEqual(release.read_json(output)["cli"], "pass")
        self.assertEqual(release.digest(self.root / release.standalone_name(VERSION, "linux/amd64")), checksum)

    def test_release_input_requires_authenticated_macos_before_installation(self):
        with mock.patch.object(lifecycle, "lifecycle_env") as env, mock.patch("sys.stderr"):
            with self.assertRaises(SystemExit) as failure:
                lifecycle.main(["--retain-release", "--stage", "unsigned", "--target", "darwin-arm64",
                                "--previous", "baseline", "--output", "result", "--version", VERSION])
            self.assertEqual(failure.exception.code, 2)
            env.assert_not_called()
