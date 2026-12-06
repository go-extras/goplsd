"""Signing-stage refusal and byte-flow tests; no Apple credentials are used."""

import json
from pathlib import Path
import subprocess
import unittest
from unittest import mock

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

        def read_attribute(path, _):
            return quarantine if Path(path) == archive else b""

        with mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release.os, "getxattr", side_effect=read_attribute, create=True), mock.patch.object(macos_release, "command") as execute:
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
        with mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release.os, "getxattr", return_value=b"0083;test;goplsd;", create=True), mock.patch.object(macos_release, "verify_publisher") as publisher, mock.patch.object(macos_release, "command", return_value="") as execute:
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
        with mock.patch.object(macos_release, "native_target"), mock.patch.object(macos_release.os, "getxattr", return_value=b"0083;test;goplsd;", create=True), mock.patch.object(macos_release, "verify_publisher"), mock.patch.object(macos_release.time, "monotonic", side_effect=(0, 0, 120, 120)), mock.patch.object(macos_release.time, "sleep") as sleep, mock.patch.object(macos_release, "command", side_effect=subprocess.TimeoutExpired("codesign", 20)) as execute:
            with self.assertRaisesRegex(ValueError, "120 seconds"):
                macos_release.verify_download(package, extracted, self.root / "evidence.json")
        self.assertEqual(execute.call_count, 1)
        self.assertEqual(execute.call_args.kwargs["timeout"], 20)
        self.assertEqual(execute.call_args.args[0], "codesign")
        sleep.assert_not_called()


if __name__ == "__main__":
    unittest.main()
