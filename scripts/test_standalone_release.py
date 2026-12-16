"""Verify the standalone distribution set with synthetic, offline publisher records."""

import copy
import hashlib
import json
import subprocess
import unittest
from unittest import mock

import engine_cli_smoke
import engine_upgrade_smoke as lifecycle
import release
import release_provenance
import test_release


VERSION = "v1.0.0-rc.1"
REVISION = "a" * 40


class StandaloneAssets(unittest.TestCase):
    def setUp(self):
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

    def collect(self):
        return release.collect_evidence(self.root, self.jobs, REVISION, require_macos_signing=True,
                                        include_standalone=True)

    def stage(self, **kwargs):
        return release.stage_release(self.root, self.inventory, VERSION, REVISION, self.notes, self.root / "staged",
                                     require_macos_signing=True, **kwargs)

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
