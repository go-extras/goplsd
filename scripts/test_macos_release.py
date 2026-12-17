"""Signing-stage refusal and byte-flow tests; no Apple credentials are used."""

import json
from pathlib import Path
import subprocess
import unittest
from unittest import mock

import engine_cli_smoke
import engine_upgrade_smoke as lifecycle
import macos_release
import release
import test_release


class MacOSReleaseTests(unittest.TestCase):
    def setUp(self):
        self.fixture = test_release.ReleaseTests()
        self.fixture.setUp()
        self.addCleanup(self.fixture.doCleanups)
        self.root = self.fixture.root

    def metadata(self, signed=False):
        create = self.fixture.signed_bundle if signed else self.fixture.bundle
        archive, _, manifest = create("darwin/arm64")
        # Match production path resolution, including Windows 8.3 temp paths.
        archive = archive.resolve(strict=True)
        package = self.root / "package-darwin-arm64.json"
        package.write_bytes(release.encoded({"archive": str(archive), "sha256": release.digest(archive), "target": "darwin/arm64"}))
        return package, archive, manifest

    def test_signing_preserves_unsigned_input_and_regenerates_backend_and_archives(self):
        package, archive, original = self.metadata()
        checksum = release.digest(archive)
        calls = []

        def fake_codesign(*args):
            calls.append(args)
            binary = Path(args[-1])
            binary.write_bytes(binary.read_bytes() + b" synthetic signature fixture")
            return ""

        with mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release, "command", side_effect=fake_codesign), mock.patch.object(macos_release, "verify_publisher") as verify:
            macos_release.sign_bundle(package, "/temporary/keychain", "A" * 40)
        signed = release.verify_archive(archive, release.read_json(package)["sha256"])
        self.assertEqual(release.digest(self.root / ("unsigned-" + archive.name)), checksum)
        self.assertNotEqual(signed["files"]["bin/gopls"]["sha256"], original["files"]["bin/gopls"]["sha256"])
        self.assertEqual(signed["backend"]["binarySHA256"], signed["files"]["bin/gopls"]["sha256"])
        self.assertEqual(signed["signing"]["identity"], release.APPLE_IDENTITY)
        self.assertEqual(signed["reproducible"]["scope"], "unsigned-input")
        self.assertEqual(archive.with_suffix(".manifest.json").read_bytes(), release.encoded(signed))
        self.assertEqual(len(calls), 2)
        self.assertEqual(verify.call_count, 2)
        for args in calls:
            self.assertIn("--timestamp", args)
            self.assertIn("runtime", args)
            self.assertIn("--force", args)

    def signed_engine(self, name=None):
        archive, _, original = self.fixture.engine_bundle("darwin/arm64", name)
        archive = archive.resolve(strict=True)
        package = self.root / "engine-darwin-arm64.json"
        original_digest = release.digest(archive)
        info = {"archive": str(archive), "sha256": original_digest, "target": "darwin/arm64"}
        package.write_bytes(release.encoded(info))

        def sign(*args):
            binary = Path(args[-1])
            self.assertEqual(binary.name, "goplsd")
            self.assertIn("org.go-extras.goplsd", args)
            binary.write_bytes(binary.read_bytes() + b" synthetic signature fixture")
            return ""

        with (mock.patch.object(macos_release, "native_target"),
              mock.patch.object(macos_release, "command", side_effect=sign) as codesign,
              mock.patch.object(macos_release, "verify_publisher") as publisher):
            with self.assertRaises(ValueError):
                macos_release.sign_bundle(package, "mock", release.APPLE_IDENTITY)
            macos_release.sign_bundle(package, "mock", release.APPLE_IDENTITY, engine=True)
        codesign.assert_called_once()
        publisher.assert_called_once()
        checksum = release.read_json(package)["sha256"]
        self.assertNotEqual(original_digest, checksum)
        with self.assertRaises(ValueError):
            release.verify_archive(archive, checksum)
        extracted = self.root / "extracted"
        manifest = release.extract_archive(archive, checksum, extracted, engine=True)
        self.assertEqual(manifest["engine"], original["engine"])
        self.assertEqual(manifest["reproducible"], {"goplsd": True, "scope": "unsigned-input"})
        self.assertEqual([p.name for p in (extracted / "bin").iterdir()], ["goplsd"])
        self.assertNotIn("backend", manifest)
        self.assertEqual(release.digest(self.root / ("unsigned-" + archive.name)), original_digest)
        self.assertEqual(manifest["signing"]["unsigned"]["sha256"], original_digest)

        submission = "11111111-2222-3333-4444-555555555555"
        response = subprocess.CompletedProcess([], 0, json.dumps({"id": submission, "status": "Accepted"}), "")
        log = {"jobId": submission, "status": "Accepted", "sha256": checksum,
               "archiveFilename": archive.name, "ticketContents": [{"path": archive.name + "/bin/goplsd"}]}
        with (mock.patch.object(macos_release, "native_target"),
              mock.patch.object(macos_release.subprocess, "run", return_value=response) as submit,
              mock.patch.object(macos_release, "command", return_value=json.dumps(log))):
            macos_release.notarize(package, "mock", "profile", engine=True)
        submit.assert_called_once()
        self.assertIn(str(archive), submit.call_args.args[0])
        self.assertFalse((self.root / "notary-log-darwin-arm64.json").exists())
        return package, archive, checksum, extracted, manifest, log

    def test_signing_input_follows_its_metadata_across_runners(self):
        archive, _, manifest = self.fixture.engine_bundle("darwin/arm64")
        original = release.digest(archive)
        stage = self.root / "stage"
        engine_cli_smoke.stage_package(stage, archive, original, signing_target="darwin/arm64")
        metadata = stage / "package.json"
        self.assertEqual(release.read_json(metadata)["archive"], archive.name)
        self.assertEqual({p.name for p in stage.iterdir()}, {"package.json", archive.name})
        # The CLI runner's temporary copy has already disappeared when signing starts.
        archive.unlink()

        def sign(*args):
            binary = Path(args[-1])
            binary.write_bytes(binary.read_bytes() + b" synthetic signature fixture")

        with (mock.patch.object(macos_release, "native_target"),
              mock.patch.object(macos_release, "command", side_effect=sign) as codesign,
              mock.patch.object(macos_release, "verify_publisher")):
            macos_release.sign_bundle(metadata, "mock", release.APPLE_IDENTITY, engine=True)
            codesign.assert_called_once()
            transfer = stage.rename(self.root / "fresh runner ž")
            data, signed, final = macos_release.load_package(transfer / metadata.name, engine=True)
        self.assertEqual(signed, transfer.resolve() / archive.name)
        self.assertEqual(data["archive"], archive.name)
        self.assertEqual(data["sha256"], release.digest(signed))
        self.assertNotEqual(data["sha256"], original)
        self.assertEqual(release.digest(transfer / ("unsigned-" + archive.name)), original)
        release.verify_unsigned_origin(final, manifest)

    def test_mac_signing_stage_rejects_mismatched_target_and_relative_subpaths(self):
        stage = self.root / "stage"
        for target in ("linux/amd64", "darwin/amd64"):
            with self.subTest(target=target):
                archive, _, _ = self.fixture.engine_bundle(target)
                with self.assertRaisesRegex(ValueError, "unsigned macOS"):
                    engine_cli_smoke.stage_package(stage, archive, release.digest(archive),
                                                   signing_target="darwin/arm64")
                self.assertFalse(stage.exists())
        package = self.root / "package.json"
        package.write_bytes(release.encoded({"archive": "other/" + archive.name}))
        with self.assertRaisesRegex(ValueError, "sibling"):
            macos_release.load_package(package, engine=True)

    def test_signed_standalone_preserves_only_the_reproduced_broker(self):
        package, archive, checksum, extracted, manifest, log = self.signed_engine()
        evidence_path = self.root / "evidence.json"
        with (mock.patch.object(macos_release, "native_target"),
              mock.patch.object(release, "read_download_quarantine", return_value=b"fixture"),
              mock.patch.object(macos_release, "verify_publisher") as check,
              mock.patch.object(macos_release, "command", return_value="") as execute):
            macos_release.verify_download(package, extracted, evidence_path, engine=True)
        check.assert_called_once_with(extracted / "bin/goplsd")
        execute.assert_any_call(str(extracted / "bin/goplsd"), "version")
        evidence = release.read_json(evidence_path)
        self.assertEqual(list(evidence["binaries"]), ["bin/goplsd"])

        def verify(current, proof):
            release.verify_macos_evidence(self.root, current, archive.name, checksum, proof, engine=True)

        verify(manifest, evidence)
        for binaries in ({}, {**evidence["binaries"], "bin/gopls": {}}):
            with self.assertRaisesRegex(ValueError, "signed broker"):
                verify(manifest, dict(evidence, binaries=binaries))
        with self.assertRaisesRegex(ValueError, "build identity"):
            verify(dict(manifest, engine={"kind": "embedded", "modules": {}}), evidence)
        with self.assertRaisesRegex(ValueError, "unrelated payload"):
            verify(dict(manifest, files={**manifest["files"], "LICENSE": {}}), evidence)
        with self.assertRaisesRegex(ValueError, "build or protocol"):
            release.validate_manifest(dict(manifest, reproducible={"goplsd": True}), engine=True)
        with self.assertRaisesRegex(ValueError, "Only macOS"):
            release.validate_manifest(dict(manifest, goos="linux"), engine=True)
        log_path = self.root / evidence["notarization"]["log"]
        log_path.write_bytes(release.encoded(dict(log, ticketContents=[{"path": archive.name + "/bin/gopls"}])))
        evidence["notarization"]["logSHA256"] = release.digest(log_path)
        with self.assertRaisesRegex(ValueError, "lacks a shipped executable"):
            verify(manifest, evidence)

    def test_signed_upgrade_requires_the_authenticated_final_broker(self):
        package, archive, checksum, _, manifest, _ = self.signed_engine()
        identity = ("darwin-arm64", manifest["version"], manifest["revision"])
        stage = self.root / "smoke"
        engine_cli_smoke.stage_package(stage, archive, checksum)
        with self.assertRaisesRegex(ValueError, "publisher verification"):
            lifecycle.candidate(stage, self.root / "unchecked", *identity)
        proof = self.root / "auth.json"
        destination = self.root / "signed"
        with (mock.patch.object(macos_release, "native_target"),
              mock.patch.object(release, "read_download_quarantine", return_value=b"fixture"),
              mock.patch.object(release, "write_download_quarantine"),
              mock.patch.object(macos_release, "verify_publisher") as publisher,
              mock.patch.object(macos_release, "command", return_value="")):
            with self.assertRaisesRegex(ValueError, "clean candidate"):
                lifecycle.authenticated_candidate(package, destination, *identity[:2], "0" * 40, proof)
            publisher.assert_not_called()
            self.assertFalse(destination.exists())
            record = lifecycle.authenticated_candidate(package, destination, *identity, proof)
            with self.assertRaisesRegex(ValueError, "new authentication"):
                lifecycle.authenticated_candidate(package, self.root / "second", *identity, proof)
        publisher.assert_called_once_with(destination / "bin/goplsd")
        self.assertEqual(record["archiveSHA256"], checksum)
        self.assertEqual(record["brokerSHA256"], release.digest(destination / "bin/goplsd"))
        self.assertEqual(record["macosAuthentication"], {"file": proof.name, "sha256": release.digest(proof)})

    def test_signed_upgrade_exercises_the_same_final_archive_without_rebuilding(self):
        package, _, checksum, _, manifest, _ = self.signed_engine("goplsd-engine_v1.0.0-rc.1_darwin_arm64.zip")
        previous = self.fixture.previous_release("darwin-arm64")
        dist = self.root / "dist"
        dist.mkdir()
        proof, result = self.root / "engine-auth-darwin-arm64.json", dist / "engine-lifecycle-darwin-arm64.json"
        tested = []

        def run(args, *, cwd, env, stdout):
            self.assertEqual(args[1], "test")
            self.assertEqual(cwd, release.ROOT)
            if args[-1] == "./internal/cli":
                binary = env["GOPLSD_TEST_BINARY"]
                self.assertNotIn("GOPLSD_TEST_PRIVATE_GOPLS", env)
                tests = [engine_cli_smoke.TEST + suffix for suffix in ("", "/default", "/isolated", "/shared")]
            else:
                self.assertEqual(args[-1], "./internal/userdaemon")
                self.assertEqual(env["GOPLSD_TEST_MACOS_SIGNING"], "1")
                binary = env["GOPLSD_TEST_GOPLSD"]
                tests = [lifecycle.INSTALL, lifecycle.UPGRADE]
            self.assertEqual(release.digest(binary), manifest["files"]["bin/goplsd"]["sha256"])
            tested.append(binary)
            for test in tests:
                row = {"Action": "pass", "Package": "github.com/go-extras/goplsd/" + args[-1][2:], "Test": test}
                stdout.write((json.dumps(row) + "\n").encode())
            return subprocess.CompletedProcess(args, 0)

        with (mock.patch.object(macos_release, "native_target"),
              mock.patch.object(release, "read_download_quarantine", return_value=b"fixture"),
              mock.patch.object(release, "write_download_quarantine"),
              mock.patch.object(macos_release, "verify_publisher"),
              mock.patch.object(macos_release, "command", return_value=""),
              mock.patch.object(release, "run", side_effect=["darwin\narm64", manifest["revision"]]),
              mock.patch.object(lifecycle.shutil, "which", return_value="/mock/go"),
              mock.patch.object(lifecycle.subprocess, "run", side_effect=run)):
            lifecycle.main(["--macos-package", str(package), "--macos-evidence", str(proof),
                            "--target", "darwin-arm64", "--version", manifest["version"],
                            "--previous", str(previous), "--output", str(result), "--retain-release"])
        self.assertEqual(len(tested), 2)
        self.assertEqual(tested[0], tested[1])
        report = release.read_json(result)
        self.assertEqual(report["archiveSHA256"], checksum)
        self.assertEqual(report["macosAuthentication"]["sha256"], release.digest(proof))
        self.assertEqual(report["cli"], "pass")
        self.assertEqual(report["install"], "pass")
        self.assertEqual(report["upgradeAndRollback"]["test"], "pass")

        saved = dist / "goplsd-engine_v1.0.0-rc.1_darwin_arm64.zip"
        self.assertEqual(release.digest(saved), checksum)
        release.verify_macos_evidence(dist, manifest, saved.name, checksum,
                                      release.read_json(dist / proof.name), engine=True)

    def test_signed_upgrade_refuses_an_unsigned_archive_before_execution(self):
        archive, _, manifest = self.fixture.engine_bundle("darwin/arm64")
        package = self.root / "engine.json"
        package.write_bytes(release.encoded({"archive": str(archive), "sha256": release.digest(archive),
                                            "target": "darwin/arm64"}))
        with (mock.patch.object(macos_release, "native_target"),
              mock.patch.object(macos_release, "verify_download") as download):
            with self.assertRaisesRegex(ValueError, "signed standalone"):
                lifecycle.authenticated_candidate(package, self.root / "unsigned", "darwin-arm64",
                                                   manifest["version"], manifest["revision"], self.root / "evidence")
        download.assert_not_called()

    def test_standalone_macos_requires_a_signing_policy(self):
        _, _, manifest = self.fixture.engine_bundle("darwin/arm64")
        del manifest["signing"]
        with self.assertRaisesRegex(ValueError, "signing policy"):
            release.validate_manifest(manifest, engine=True)

    def test_engine_mode_rejects_a_native_archive_before_signing(self):
        package, _, _ = self.metadata()
        with (mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release, "command") as command):
            with self.assertRaises(ValueError):
                macos_release.sign_bundle(package, "mock", release.APPLE_IDENTITY, engine=True)
            data = release.read_json(package)
            package.write_bytes(release.encoded(dict(data, target="darwin/amd64")))
            with self.assertRaisesRegex(ValueError, "target"):
                macos_release.sign_bundle(package, "mock", release.APPLE_IDENTITY)
        command.assert_not_called()

    def test_signing_refuses_repeat_or_another_identity_without_invoking_codesign(self):
        package, _, _ = self.metadata(signed=True)
        with mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release, "command") as command:
            for identity in (release.APPLE_IDENTITY, "Developer ID Application: Another company"):
                with self.subTest(identity=identity), self.assertRaises(ValueError):
                    macos_release.sign_bundle(package, "/temporary/keychain", identity)
            command.assert_not_called()

    def test_notarization_submits_once_and_keeps_rejected_log(self):
        package, archive, _ = self.metadata(signed=True)
        submission = "11111111-2222-3333-4444-555555555555"
        response = subprocess.CompletedProcess([], 0, json.dumps({"id": submission, "status": "Invalid"}), "")
        with mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release.subprocess, "run", return_value=response) as submit, mock.patch.object(macos_release, "command", return_value='{"status":"Invalid"}'):
            with self.assertRaisesRegex(ValueError, "Invalid"):
                macos_release.notarize(package, "/temporary/keychain", "profile")
        self.assertEqual(submit.call_count, 1)
        args = submit.call_args.args[0]
        self.assertIn(str(archive), args)
        self.assertIn("--wait", args)
        self.assertIn("--keychain-profile", args)
        self.assertTrue((self.root / "notary-log-darwin-arm64.json").is_file())
        self.assertEqual(release.read_json(self.root / "notary-submission-darwin-arm64.json")["id"], submission)

    def test_notarization_refuses_unsigned_input_before_contacting_apple(self):
        package, _, _ = self.metadata()
        with mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release.subprocess, "run") as submit:
            with self.assertRaisesRegex(ValueError, "unsigned"):
                macos_release.notarize(package, "/temporary/keychain", "profile")
            submit.assert_not_called()

    def test_outer_notarization_timeout_retains_partial_submission_response(self):
        package, _, _ = self.metadata(signed=True)
        partial = b'{"id":"11111111-2222-3333-4444-555555555555"'
        with mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release.subprocess, "run", side_effect=subprocess.TimeoutExpired("notarytool", 1260, output=partial)) as submit:
            with self.assertRaisesRegex(ValueError, "partial response"):
                macos_release.notarize(package, "/temporary/keychain", "profile")
        self.assertEqual(submit.call_count, 1)
        self.assertEqual((self.root / "notary-submission-darwin-arm64.json").read_bytes(), partial)

    def test_native_download_check_refuses_removed_quarantine_before_execution(self):
        package, archive, _ = self.metadata(signed=True)
        response = {"id": "11111111-2222-3333-4444-555555555555", "status": "Accepted"}
        (self.root / "notary-submission-darwin-arm64.json").write_bytes(release.encoded(response))
        extracted = self.root / "extracted"
        release.extract_archive(archive, release.digest(archive), extracted)
        quarantine = b"0083;test;goplsd;"

        def read_attribute(path):
            return quarantine if Path(path) == archive else b""

        with mock.patch.object(macos_release, "native_target"), mock.patch.object(release, "read_download_quarantine", side_effect=read_attribute), mock.patch.object(macos_release, "command") as execute:
            with self.assertRaisesRegex(ValueError, "lost download quarantine"):
                macos_release.verify_download(package, extracted, self.root / "evidence.json")
            execute.assert_not_called()

    def test_native_download_checks_both_executables_and_retains_byte_bound_evidence(self):
        package, archive, _ = self.metadata(signed=True)
        response = {"id": "11111111-2222-3333-4444-555555555555", "status": "Accepted"}
        (self.root / "notary-submission-darwin-arm64.json").write_bytes(release.encoded(response))
        extracted = self.root / "extracted"
        release.extract_archive(archive, release.digest(archive), extracted)
        output = self.root / "evidence.json"
        with mock.patch.object(macos_release, "native_target"), mock.patch.object(release, "read_download_quarantine", return_value=b"0083;test;goplsd;"), mock.patch.object(macos_release, "verify_publisher") as publisher, mock.patch.object(macos_release, "command", return_value="") as execute:
            macos_release.verify_download(package, extracted, output)
        self.assertEqual(publisher.call_count, 2)
        self.assertEqual(execute.call_count, 4)
        for call in execute.call_args_list[::2]:
            self.assertIn("--check-notarization", call.args)
            self.assertTrue(any("and notarized" in arg and release.APPLE_TEAM_ID in arg for arg in call.args))
        self.assertEqual(release.read_json(output)["sha256"], release.digest(archive))

    def test_ticket_timeout_uses_one_overall_deadline_and_does_not_execute(self):
        package, archive, _ = self.metadata(signed=True)
        response = {"id": "11111111-2222-3333-4444-555555555555", "status": "Accepted"}
        (self.root / "notary-submission-darwin-arm64.json").write_bytes(release.encoded(response))
        extracted = self.root / "extracted"
        release.extract_archive(archive, release.digest(archive), extracted)
        with mock.patch.object(macos_release, "native_target"), mock.patch.object(release, "read_download_quarantine", return_value=b"0083;test;goplsd;"), mock.patch.object(macos_release, "verify_publisher"), mock.patch.object(macos_release.time, "monotonic", side_effect=(0, 0, 120, 120)), mock.patch.object(macos_release.time, "sleep") as sleep, mock.patch.object(macos_release, "command", side_effect=subprocess.TimeoutExpired("codesign", 20)) as execute:
            with self.assertRaisesRegex(ValueError, "120 seconds"):
                macos_release.verify_download(package, extracted, self.root / "evidence.json")
        self.assertEqual(execute.call_count, 1)
        self.assertEqual(execute.call_args.kwargs["timeout"], 20)
        self.assertEqual(execute.call_args.args[0], "codesign")
        sleep.assert_not_called()


if __name__ == "__main__":
    unittest.main()
