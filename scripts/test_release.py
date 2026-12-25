"""Adversarial archive and qualification tests; these are not native evidence."""

import argparse
import copy
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import struct
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
import warnings
import zipfile

import acceptance_smoke
import engine_cli_smoke
import engine_upgrade_smoke as lifecycle
import previous_release
import release
import release_provenance
import scale
import shared_index_oracle
import windows_release
from pe_signature import signature_fields, verify_signing_delta


class ReleaseProvenanceTests(unittest.TestCase):
    revision = "a" * 40
    version = "v0.1.1"
    repo = "go-extras/goplsd"

    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="goplsd-release-provenance-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.assets = self.root / "assets"
        self.assets.mkdir()
        self.inventory = self.assets / "acceptance.json"
        archives = {}
        for target in release.TARGETS:
            name = f"goplsd_{self.version}_{target.replace('/', '_')}.zip"
            path = self.assets / name
            path.write_bytes(target.encode())
            archives[name] = release.digest(path)
        self.accepted = {"qualified": True, "revision": self.revision,
                         "version": self.version, "artifacts": archives,
                         "supportingArtifacts": {"unsigned-reference.zip": "1" * 64}}
        self.checksums = self.assets / "SHA256SUMS"
        records = {**archives, **self.accepted["supportingArtifacts"]}
        self.checksums.write_bytes("".join(f"{checksum}  {name}\n" for name, checksum in sorted(records.items())).encode())
        self.inventory.write_bytes(release.encoded(self.accepted))
        self.staged = self.root / "staged.json"
        self.staged.write_bytes(release.encoded({"notes": str(self.root / "notes.md"),
                                                "assets": sorted(str(path) for path in self.assets.iterdir())}))
        self.bundle = self.root / release_provenance.BUNDLE
        self.bundle.write_bytes(b"mock Sigstore bundle\n")

    def verify(self):
        release_provenance.verify_staged(self.staged, self.bundle, self.repo, "master", self.revision)

    def test_selects_exact_archive_inventory_and_checksum_bytes(self):
        output = self.root / "subjects.txt"
        release_provenance.write_subjects(self.inventory, self.revision, output)
        expected = {**self.accepted["artifacts"], self.inventory.name: release.digest(self.inventory),
                    self.checksums.name: release.digest(self.checksums)}
        self.assertEqual(output.read_bytes(), "".join(f"{checksum}  {name}\n" for name, checksum in sorted(expected.items())).encode())

    def test_rejects_unqualified_wrong_revision_and_incomplete_inventories(self):
        archives = self.accepted["artifacts"]
        archive = next(iter(archives))
        cases = ({"qualified": False}, {"revision": "b" * 40},
                 {"artifacts": {key: value for key, value in archives.items() if key != archive}},
                 {"artifacts": dict(archives, **{"../alternate.zip": "b" * 64})},
                 {"artifacts": dict(archives, **{archive: "invalid-digest"})})
        for change in cases:
            with self.subTest(change=change):
                self.inventory.write_bytes(release.encoded(dict(self.accepted, **change)))
                with self.assertRaises(ValueError):
                    release_provenance.qualified_subjects(self.inventory, self.revision)

    def test_publication_requires_pinned_workflow_and_both_revision_claims(self):
        with mock.patch.object(release_provenance.subprocess, "run") as verify:
            self.verify()
        snapshot = self.assets / release_provenance.BUNDLE
        identity = f"https://github.com/{self.repo}/.github/workflows/release-qualification.yml@refs/heads/master"
        policy = ["--bundle", str(snapshot), "--repo", self.repo, "--cert-identity", identity,
                  "--source-ref", "refs/heads/master", "--source-digest", self.revision,
                  "--signer-digest", self.revision, "--deny-self-hosted-runners"]
        subjects = sorted(set(self.accepted["artifacts"]) | {self.inventory.name, self.checksums.name})
        self.assertEqual(verify.call_args_list, [
            mock.call(["gh", "attestation", "verify", str(self.assets / name), *policy], check=True)
            for name in subjects
        ])
        self.assertEqual(snapshot.read_bytes(), self.bundle.read_bytes())
        self.assertIn(str(snapshot), release.read_json(self.staged)["assets"])

    def test_failed_attestation_preserves_original_publication_list(self):
        original = self.staged.read_bytes()
        refused = subprocess.CalledProcessError(1, "gh attestation verify")
        with mock.patch.object(release_provenance.subprocess, "run", side_effect=[None, refused]):
            with self.assertRaises(subprocess.CalledProcessError):
                self.verify()
        self.assertEqual(self.staged.read_bytes(), original)
        self.assertFalse((self.assets / release_provenance.BUNDLE).exists())

    def test_changed_staged_archive_fails_before_invoking_verifier(self):
        (self.assets / next(iter(self.accepted["artifacts"]))).write_bytes(b"replacement")
        with mock.patch.object(release_provenance.subprocess, "run") as verify:
            with self.assertRaisesRegex(ValueError, "subject changed"):
                self.verify()
        verify.assert_not_called()


class ReleaseTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="goplsd-release-test-")
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        # Synthetic candidates claim revision "a" * 40, which is no commit, so
        # collection reads the previous-release pin from the working tree.
        self.read_pin = release.pinned_previous_releases
        pin = mock.patch.object(release, "pinned_previous_releases", side_effect=lambda revision: {
            tag: previous_release.verdict(previous_release.load(), tag) for tag in previous_release.target_names()})
        pin.start()
        self.addCleanup(pin.stop)

    def bundle(self, target="linux/amd64", name=None):
        goos, goarch = target.split("/")
        suffix = ".exe" if goos == "windows" else ""
        backend_bytes = b"synthetic backend fixture, never executed"
        backend = {"format": 1, "variant": "v0.24.0-goplsd.test", "binarySHA256": hashlib.sha256(backend_bytes).hexdigest(), "patchSHA256": "a" * 64}
        contents = {f"bin/goplsd{suffix}": b"synthetic daemon fixture, never executed", f"bin/gopls{suffix}": backend_bytes, f"bin/gopls{suffix}.manifest.json": release.encoded(backend), "LICENSE": b"MIT\n", "THIRD_PARTY_NOTICES.md": b"notices\n", "licenses/LICENSE.upstream": b"BSD\n", "licenses/DEPENDENCIES.txt": b"dependency licenses\n", "README-install.md": b"fixture installation\n"}
        manifest = {"format": 1, "version": "v1.0.0-rc.1", "revision": "a" * 40, "sourceDate": "2026-11-29T00:00:00Z", "dirty": False, "goVersion": "go1.27.4", "goos": goos, "goarch": goarch, "backend": backend, "protocols": {"lsp": "3.17", "mcp": ["2025-11-25"], "privateBackend": "bearer-file-v1"}, "signing": {"status": "unsigned", "attestation": "none"}, "reproducible": {"goplsd": True, "backend": True}, "files": {name: {"sha256": hashlib.sha256(data).hexdigest(), "size": len(data), "mode": 0o755 if name in (f"bin/goplsd{suffix}", f"bin/gopls{suffix}") else 0o644} for name, data in contents.items()}}
        archive = self.root / (name or "goplsd-" + target.replace("/", "-") + ".zip")
        release.write_archive(archive, contents, manifest, 1795910400)
        return archive, contents, manifest

    def engine_bundle(self, target="linux/amd64", name=None):
        archive, contents, manifest = self.bundle(target, name)
        suffix = ".exe" if target.startswith("windows/") else ""
        for name in (f"bin/gopls{suffix}", f"bin/gopls{suffix}.manifest.json", "licenses/LICENSE.upstream"):
            del contents[name], manifest["files"][name]
        del manifest["backend"], manifest["protocols"]["privateBackend"], manifest["reproducible"]["backend"]
        manifest["format"] = 2
        manifest["engine"] = {"kind": "embedded", "modules": {
            "github.com/go-extras/golang-tools": "v0.53.1-goplsd.1",
            "github.com/go-extras/golang-tools/gopls": "v0.25.0-goplsd.1",
        }}
        release.write_archive(archive, contents, manifest, 1795910400)
        return archive, contents, manifest

    def test_standalone_cli_needs_one_passing_test_from_the_cli_package(self):
        log = self.root / "engine-cli.json"
        event = {"Package": "github.com/go-extras/goplsd/internal/cli", "Test": "TestEngineCLIStdio", "Action": "pass"}
        isolated = dict(event, Test="TestEngineCLIStdio/isolated")
        shared = dict(event, Test="TestEngineCLIStdio/shared")
        default = dict(event, Test="TestEngineCLIStdio/default")
        complete = [default, isolated, shared, event]
        for rows, passed in [
            (complete, True),
            ([], False),
            ([isolated, shared, event], False),
            ([default, isolated, event], False),
            ([default, shared, event], False),
            ([default, isolated, dict(shared, Action="skip"), event], False),
            ([default, isolated, shared, dict(event, Package="other")], False),
            ([default, isolated, shared, dict(event, Test="TestNativeCLIStdio")], False),
            ([*complete, shared], False),
            ([*complete, dict(event, Test="TestOther", Action="fail")], False),
        ]:
            with self.subTest(rows=rows):
                log.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")
                self.assertIs(engine_cli_smoke.passed(log), passed)

    def test_standalone_lifecycle_uses_the_cli_archive_on_the_same_revision(self):
        archive, _, manifest = self.engine_bundle()
        checksum = release.digest(archive)
        stage = self.root / "standalone"
        engine_cli_smoke.stage_package(stage, archive, checksum)
        identity = ("linux-amd64", manifest["version"], manifest["revision"])
        report = lifecycle.candidate(stage, self.root / "extracted", *identity)
        self.assertEqual(report["archiveSHA256"], checksum)
        self.assertEqual(report["brokerSHA256"], manifest["files"]["bin/goplsd"]["sha256"])
        for i, change in enumerate(("darwin-arm64", "v99.0.0", "b" * 40)):
            different = list(identity)
            different[i] = change
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, "clean candidate"):
                lifecycle.candidate(stage, self.root / f"changed-{i}", *different)
        with self.assertRaises(FileExistsError):
            engine_cli_smoke.stage_package(stage, archive, checksum)
        with self.assertRaisesRegex(ValueError, "changed"):
            engine_cli_smoke.stage_package(self.root / "replaced", archive, "0" * 64)
        (stage / "engine.zip").write_bytes(b"other package")
        with self.assertRaises(ValueError):
            lifecycle.candidate(stage, self.root / "corrupt", *identity)

    def test_standalone_lifecycle_selects_only_the_pinned_predecessor_and_the_staged_broker(self):
        previous = release.read_json(self.previous_release("linux-amd64"))
        pinned = previous_release.verdict(previous_release.load(), "linux-amd64")
        native = {"GOPLSD_TEST_BINARY": "other", "GOPLSD_TEST_GOPLSD": "other", "GOPLSD_TEST_MACOS_SIGNING": "1",
                  "GOPLSD_TEST_PRIVATE_GOPLS": "other", "GOPLSD_TEST_PREVIOUS_UNAVAILABLE": "skip"}
        with mock.patch.dict(os.environ, native):
            env = lifecycle.lifecycle_env("go", self.root, previous, pinned)
        self.assertEqual(env["GOPLSD_TEST_GOPLSD"], str(self.root / "standalone/bin/goplsd"))
        self.assertEqual(env["GOPLSD_TEST_ENGINE_UPGRADE"], "1")
        self.assertEqual(env["GOPLSD_TEST_PREVIOUS_PRIVATE_GOPLS"], previous["backend"])
        self.assertFalse((set(native) - {"GOPLSD_TEST_GOPLSD"}) & env.keys())
        with self.assertRaises(ValueError):
            lifecycle.lifecycle_env("go", self.root, dict(previous, sha256="0" * 64), pinned)
        missing = dict(pinned, verdict=previous_release.BLOCKED, sha256=None)
        with self.assertRaises(ValueError):
            lifecycle.lifecycle_env("go", self.root, missing, missing)

    def test_standalone_upgrade_needs_the_engine_test_and_cannot_count_a_skip_as_a_pass(self):
        log = self.root / "engine.jsonl"
        previous = self.previous_release("linux-amd64")
        pinned = previous_release.verdict(previous_release.load(), "linux-amd64")
        installed = {"Package": lifecycle.PACKAGE, "Test": lifecycle.INSTALL, "Action": "pass"}
        upgraded = dict(installed, Test=lifecycle.UPGRADE)

        def verify(rows):
            log.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")
            return lifecycle.evidence(log, previous, pinned)["upgradeAndRollback"]

        self.assertEqual(verify([installed, upgraded])["test"], "pass")
        for rows in ([installed], [upgraded], [installed, installed, upgraded], [installed, upgraded, upgraded],
                     [installed, dict(upgraded, Action="skip")], [dict(installed, Action="skip"), upgraded],
                     [installed, dict(upgraded, Test="TestNativePreviousReleaseUpgrade")],
                     [installed, dict(upgraded, Package="other")],
                     [installed, upgraded, dict(upgraded, Test="unrelated", Action="fail")]):
            with self.subTest(rows=rows), self.assertRaises(ValueError):
                verify(rows)
        previous = self.previous_release("linux-arm64")
        pinned = previous_release.verdict(previous_release.load(), "linux-arm64")
        no_predecessor = verify([installed, dict(upgraded, Action="skip")])
        self.assertEqual(no_predecessor["verdict"], "not_applicable")
        self.assertEqual(no_predecessor["test"], "skip")
        with self.assertRaises(ValueError):
            verify([installed, upgraded])

    def test_engine_bundle_requires_explicit_selection(self):
        for target in sorted(release.TARGETS):
            with self.subTest(target=target):
                native, _, _ = self.bundle(target, "native.zip")
                with self.assertRaises(ValueError):
                    release.verify_archive(native, release.digest(native), engine=True)
                archive, _, manifest = self.engine_bundle(target)
                checksum = release.digest(archive)
                with self.assertRaises(ValueError):
                    release.verify_archive(archive, checksum)
                with self.assertRaises(ValueError):
                    release.extract_archive(archive, checksum, self.root / "wrong")
                self.assertFalse((self.root / "wrong").exists())
                self.assertEqual(release.verify_archive(archive, checksum, engine=True), manifest)
                output = self.root / target
                release.extract_archive(archive, checksum, output, engine=True)
                self.assertEqual([p.name for p in (output / "bin").iterdir()],
                                 ["goplsd.exe" if target.startswith("windows/") else "goplsd"])

    def test_engine_rejects_mixed_provenance_and_extra_files(self):
        archive, contents, original = self.engine_bundle()
        for change in ({"backend": {}}, {"signing": {"status": "signed"}}, {"engine": {}},
                       {"protocols": dict(original["protocols"], privateBackend="bearer-file-v1")},
                       {"reproducible": {"goplsd": True, "backend": True}}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                release.validate_manifest(dict(original, **change), engine=True)
        for name in ("bin/gopls", "bin/gopls.manifest.json", "bin/extra"):
            modified = copy.deepcopy(original)
            modified["files"][name] = original["files"]["bin/goplsd"]
            release.write_archive(archive, {**contents, name: contents["bin/goplsd"]}, modified, 1795910400)
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, "inventory"):
                release.verify_archive(archive, release.digest(archive), engine=True)

    def test_engine_rechecks_members_and_fork_versions(self):
        archive, contents, manifest = self.engine_bundle()
        release.write_archive(archive, {**contents, "bin/goplsd": b"x" * len(contents["bin/goplsd"])},
                              manifest, 1795910400)
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            release.verify_archive(archive, release.digest(archive), engine=True)
        for invalid in ("../local", "v0.25.0", "v0.25.0-goplsd.2"):
            manifest["engine"]["modules"]["github.com/go-extras/golang-tools/gopls"] = invalid
            with self.subTest(version=invalid), self.assertRaisesRegex(ValueError, "engine"):
                release.validate_manifest(manifest, engine=True)

    def signed_bundle(self, target, name=None, *, engine=False):
        """Synthetic byte bindings, not an actual Apple signature or ticket."""
        name = name or "goplsd-" + target.replace("/", "-") + ".zip"
        factory = self.engine_bundle if engine else self.bundle
        unsigned, contents, original = factory(target, "unsigned-" + name)
        binaries = ("bin/goplsd",) if engine else ("bin/goplsd", "bin/gopls")
        manifest = copy.deepcopy(original)
        for binary in binaries:
            contents[binary] += b" synthetic signature fixture"
        if not engine:
            manifest["backend"]["binarySHA256"] = hashlib.sha256(contents["bin/gopls"]).hexdigest()
            contents["bin/gopls.manifest.json"] = release.encoded(manifest["backend"])
        manifest["files"] = {key: dict(original["files"][key], sha256=hashlib.sha256(data).hexdigest(), size=len(data)) for key, data in contents.items()}
        manifest["signing"] = {"status": "developer-id", "attestation": "none", "teamID": release.APPLE_TEAM_ID,
                               "identity": release.APPLE_IDENTITY, "notarization": "external-evidence-required",
                               "unsigned": {"archive": unsigned.name, "sha256": release.digest(unsigned),
                                            "manifestSHA256": hashlib.sha256(release.encoded(original)).hexdigest()}}
        manifest["reproducible"] = dict(original["reproducible"], scope="unsigned-input")
        archive = self.root / name
        release.write_archive(archive, contents, manifest, 1795910400)
        checksum = release.digest(archive)
        tag = target.replace("/", "-")
        submission = "11111111-2222-3333-4444-555555555555"
        prefix = "engine" if engine else "macos"
        log_path = self.root / (f"notary-log-engine-{tag}.json" if engine else f"notary-log-{tag}.json")
        log_path.write_bytes(release.encoded({"jobId": submission, "status": "Accepted", "sha256": checksum,
                                             "archiveFilename": name, "ticketContents": [{"path": name + "/" + binary} for binary in binaries]}))
        evidence = {"format": 1, "archive": name, "sha256": checksum, "target": target,
                    "teamID": release.APPLE_TEAM_ID, "identity": release.APPLE_IDENTITY,
                    "notarization": {"id": submission, "status": "Accepted", "log": log_path.name, "logSHA256": release.digest(log_path)},
                    "binaries": {binary: {"sha256": manifest["files"][binary]["sha256"], "publisherVerified": True,
                                          "notarizationVerified": True, "quarantineRetained": True, "executed": True} for binary in binaries}}
        (self.root / f"{prefix}-auth-{tag}.json").write_bytes(release.encoded(evidence))
        return archive, contents, manifest

    def test_extract_cli_reports_unicode_under_legacy_code_page(self):
        archive, _, _ = self.bundle()
        destination = self.root / "installation žluťoučký"
        completed = subprocess.run(
            [sys.executable, str(Path(release.__file__)), "extract", "--archive", str(archive),
             "--sha256", release.digest(archive), "--destination", str(destination)],
            env=dict(os.environ, PYTHONIOENCODING="cp1252"), capture_output=True, check=True,
        )
        self.assertEqual(completed.stdout.decode("utf-8").strip(), str(destination))

    def test_deterministic_roundtrip_and_unicode_destination(self):
        archive, contents, manifest = self.bundle()
        repeated = self.root / "repeated.zip"
        release.write_archive(repeated, contents, manifest, 1795910400)
        self.assertEqual(release.digest(archive), release.digest(repeated))
        target = self.root / "path with spaces žluťoučký"
        self.assertEqual(release.extract_archive(archive, release.digest(archive), target), manifest)
        self.assertEqual((target / "bin/goplsd").read_bytes(), contents["bin/goplsd"])
        with self.assertRaisesRegex(ValueError, "already exists"):
            release.extract_archive(archive, release.digest(archive), target)
        self.assertEqual((target / "bin/goplsd").read_bytes(), contents["bin/goplsd"])

    def test_macos_extractor_preserves_download_quarantine(self):
        archive, contents, _ = self.bundle("darwin/arm64")
        destination = self.root / "quarantined"
        quarantine = b"0083;test;goplsd;"
        with mock.patch.object(release.sys, "platform", "darwin"), mock.patch.object(release, "read_download_quarantine", return_value=quarantine), mock.patch.object(release, "write_download_quarantine") as attributes:
            release.extract_archive(archive, release.digest(archive), destination)
        self.assertEqual(attributes.call_count, len(contents) + 1)
        self.assertTrue(all(call.args[1:] == (quarantine,) for call in attributes.call_args_list))

    def test_macos_extractor_fails_if_quarantine_cannot_be_preserved(self):
        archive, _, _ = self.bundle("darwin/arm64")
        destination = self.root / "failed-extraction"
        with mock.patch.object(release.sys, "platform", "darwin"), mock.patch.object(release, "read_download_quarantine", return_value=b"0083;test;goplsd;"), mock.patch.object(release, "write_download_quarantine", side_effect=OSError("xattrs unsupported")):
            with self.assertRaisesRegex(OSError, "xattrs unsupported"):
                release.extract_archive(archive, release.digest(archive), destination)
        self.assertFalse(destination.exists())

    def test_native_quarantine_read_distinguishes_confirmed_absence(self):
        response = subprocess.CompletedProcess([], 0, "com.apple.FinderInfo\n", "")
        with mock.patch.object(release.subprocess, "run", return_value=response) as run:
            self.assertIsNone(release.read_download_quarantine(self.root / "archive.zip"))
        self.assertEqual(run.call_count, 1)
        self.assertEqual(run.call_args.kwargs["timeout"], 10)
        self.assertTrue(run.call_args.kwargs["check"])

    def test_native_quarantine_read_preserves_listing_and_value_errors(self):
        listed = subprocess.CompletedProcess([], 0, "com.apple.quarantine\n", "")
        for error in (subprocess.CalledProcessError(1, "xattr", stderr="permission denied"), subprocess.TimeoutExpired("xattr", 10)):
            for stage in ("listing", "value"):
                responses = [error] if stage == "listing" else [listed, error]
                with self.subTest(stage=stage, error=type(error).__name__), mock.patch.object(release.subprocess, "run", side_effect=responses) as run:
                    with self.assertRaises(type(error)):
                        release.read_download_quarantine(self.root / "archive.zip")
                    self.assertTrue(all(call.kwargs["timeout"] == 10 and call.kwargs["check"] for call in run.call_args_list))

    def test_native_quarantine_tools_preserve_raw_attribute_bytes(self):
        quarantine = b"0083;test;goplsd;\x00\xff"
        responses = [subprocess.CompletedProcess([], 0, "com.apple.quarantine\n", ""),
                     subprocess.CompletedProcess([], 0, " ".join(f"{byte:02X}" for byte in quarantine) + "\n", "")]
        path = self.root / "archive space.zip"
        with mock.patch.object(release.subprocess, "run", side_effect=responses):
            self.assertEqual(release.read_download_quarantine(path), quarantine)
        with mock.patch.object(release.subprocess, "run") as run:
            release.write_download_quarantine(path, quarantine)
        self.assertEqual(run.call_args.args[0], ["/usr/bin/xattr", "-wx", "com.apple.quarantine", quarantine.hex(), str(path.absolute())])
        self.assertEqual(run.call_args.kwargs["timeout"], 10)
        self.assertTrue(run.call_args.kwargs["check"])

    def test_native_quarantine_write_errors_fail_closed(self):
        for error in (subprocess.CalledProcessError(1, "xattr", stderr="permission denied"), subprocess.TimeoutExpired("xattr", 10)):
            with self.subTest(error=type(error).__name__), mock.patch.object(release.subprocess, "run", side_effect=error):
                with self.assertRaises(type(error)):
                    release.write_download_quarantine(self.root / "archive.zip", b"0083;test;goplsd;")

    @unittest.skipUnless(sys.platform == "darwin", "native macOS quarantine propagation")
    def test_native_macos_extraction_retains_real_quarantine_on_every_file(self):
        archive, contents, _ = self.bundle("darwin/arm64")
        quarantine = "0083;67500000;goplsd-release-test;"
        subprocess.run(["/usr/bin/xattr", "-w", "com.apple.quarantine", quarantine, str(archive)],
                       check=True, capture_output=True, timeout=10)
        destination = self.root / "quarantined extraction"
        release.extract_archive(archive, release.digest(archive), destination)
        for name in (*contents, "manifest.json"):
            observed = subprocess.run(["/usr/bin/xattr", "-px", "com.apple.quarantine", str(destination / name)],
                                      check=True, capture_output=True, text=True, timeout=10).stdout
            with self.subTest(file=name):
                self.assertEqual(bytes.fromhex(observed), quarantine.encode())

    def test_tampered_archive_and_internal_member_refused(self):
        archive, contents, manifest = self.bundle()
        expected = release.digest(archive)
        contents["bin/goplsd"] = b"altered bytes"
        release.write_archive(archive, contents, manifest, 1795910400)
        with self.assertRaisesRegex(ValueError, "SHA-256"):
            release.verify_archive(archive, expected)
        with self.assertRaisesRegex(ValueError, "mismatch"):
            release.verify_archive(archive, release.digest(archive))

    def test_bad_members_never_escape_destination(self):
        attacks = ["../escaped", "/absolute", "C:/absolute", "bin\\escaped", "bin/../escaped", "CON", "bin/file.", "bin/File", "bin/file"]
        for attack in attacks:
            with self.subTest(attack=attack):
                archive, _, _ = self.bundle()
                with zipfile.ZipFile(archive, "a") as output:
                    info = zipfile.ZipInfo(attack)
                    info.external_attr = (stat.S_IFREG | 0o644) << 16
                    output.writestr(info, b"payload")
                target = self.root / "unpublished"
                with self.assertRaises(ValueError):
                    release.extract_archive(archive, release.digest(archive), target)
                self.assertFalse(target.exists())
                self.assertFalse((self.root / "escaped").exists())

    def test_links_and_duplicate_members_refused(self):
        for kind in (stat.S_IFLNK, stat.S_IFDIR, stat.S_IFIFO, stat.S_IFREG):
            with self.subTest(kind=kind):
                archive, _, _ = self.bundle()
                with warnings.catch_warnings(), zipfile.ZipFile(archive, "a") as output:
                    warnings.simplefilter("ignore", UserWarning)
                    info = zipfile.ZipInfo("bin/goplsd")
                    info.external_attr = (kind | 0o644) << 16
                    output.writestr(info, b"../../elsewhere")
                with self.assertRaises(ValueError):
                    release.verify_archive(archive, release.digest(archive))

    def test_archive_replacement_after_verification_cannot_change_extraction(self):
        archive, contents, _ = self.bundle()
        original = release.verify_snapshot

        def replace_untrusted_path(snapshot, *, engine=False):
            manifest = original(snapshot, engine=engine)
            archive.write_bytes(b"replaced after validation")
            return manifest

        destination = self.root / "snapshot"
        with mock.patch.object(release, "verify_snapshot", side_effect=replace_untrusted_path):
            release.extract_archive(archive, release.digest(archive), destination)
        self.assertEqual((destination / "bin/goplsd").read_bytes(), contents["bin/goplsd"])

    def smoke_reports(self, archive, manifest):
        host = manifest["goos"] + "/" + manifest["goarch"]
        suffix = ".exe" if manifest["goos"] == "windows" else ""
        sources = {fixture["id"]: fixture["revision"] for fixture in release.read_json(shared_index_oracle.ACCEPTANCE_SOURCES)["corpora"]}
        catalog = release.read_json(shared_index_oracle.ACCEPTANCE_QUERIES)["corpora"]
        tools = {"backendSHA256": manifest["backend"]["binarySHA256"],
                 "backendManifestSHA256": manifest["files"][f"bin/gopls{suffix}.manifest.json"]["sha256"],
                 "sdkSHA256": "1" * 64, "goVersion": f"go version {manifest['goVersion']} {host}"}
        for name, (target, corpora) in release.native_smoke_specs(host).items():
            goos, goarch = target.split("/")
            paths = {"ptah-current": ("modcache", "ptah.run/sqlsyntax@v0.2.0/pgsyntax/token.go"),
                     "tailscale": ("checkout", "atomicfile/atomicfile_" + ("windows" if goos == "windows" else "notwindows") + ".go"),
                     "x-tools-current": ("sdk", "src/go/ast/ast.go")}
            cells = {}
            for corpus in corpora:
                _, query = acceptance_smoke.SMOKE[corpus]
                spec = next(item for item in catalog[corpus]["queries"] if item["id"] == query)
                checkout = {"beforeSHA256": "2" * 64, "afterSHA256": "2" * 64}
                answers = {query: {operation: [[*paths[corpus], 0, 0, 0, 3]] for operation in spec["operations"]}}
                oracle = {"status": "PASS", "corpus": corpus, "sourceRevision": sources[corpus], "queries": [query],
                          "analysisTarget": target, "indexTests": True, "checkouts": {"source": checkout}, "tools": tools,
                          "queryCatalogSHA256": scale.manifest_entry_digest(shared_index_oracle.ACCEPTANCE_QUERIES, corpus),
                          "scopeSHA256": "3" * 64, "answers": answers}
                oracle_bytes = release.encoded(oracle)
                if suffix:
                    oracle_bytes = oracle_bytes.replace(b"\n", b"\r\n")
                candidate = {"status": "PASS", "corpus": corpus, "analysisTarget": target, "frontend": "indexed",
                             "candidateSHA256": manifest["files"][f"bin/goplsd{suffix}"]["sha256"], "scopeSHA256": oracle["scopeSHA256"],
                             "check": "navigation", "checkout": checkout, "answers": answers, "differences": {}, "refusals": {},
                             "nativeOracleSHA256": hashlib.sha256(oracle_bytes).hexdigest(),
                             "toolCatalog": [{"name": "goplsd_index_" + name,
                                              "inputSchema": {"properties": dict.fromkeys(fields, {})}}
                                             for name, fields in (("definition", ("uri", "byteOffset")),
                                                                  ("references", ("uri", "byteOffset", "includeDeclaration")),
                                                                  ("batch", ("queries",)))],
                             "context": {"engine": "shared-index", "scope": {"goos": goos, "goarch": goarch, "tests": True,
                                                                            "cgoEnabled": False, "mainModules": 1, "savedFiles": True}}}
                cells[corpus] = {"status": "PASS", "oracle": oracle, "candidate": candidate}
            (self.root / name).write_bytes(release.encoded({"status": "PASS", "analysisTarget": target,
                                                            "archiveSHA256": release.digest(archive), "cells": cells}))

    pkg_config_tests = (
        "TestEngineCgoRevalidatesPkgConfigLauncher",
        "TestEngineCgoPkgConfigSearchByProfile",
        "TestEngineCgoPkgConfigRevalidatesSelectedFiles",
    )

    def evidence(self, target, name=None, signed=False):
        archive, _, manifest = self.signed_bundle(target, name) if signed else self.bundle(target, name)
        tag = target.replace("/", "-")
        log = self.root / f"native-{tag}.jsonl"
        events = [{"Action": "pass", "Package": package, "Test": name} for package, names in release.REQUIRED_TESTS.items() for name in names]
        service = "github.com/go-extras/goplsd/internal/service"
        if target.startswith(("linux/", "darwin/")):
            events.extend({"Action": "pass", "Package": service, "Test": test} for test in self.pkg_config_tests)
        events.append({"Action": "pass", "Package": service, "Test": "TestNativeSoak"})
        log.write_text("".join(json.dumps(event) + "\n" for event in events), encoding="utf-8")
        soak = self.root / f"soak-{tag}.json"
        soak.write_bytes(release.encoded({"format": 1, "durationSeconds": 901.5, "seed": 8675309, "backendVersion": manifest["backend"]["variant"], "platform": target, "failures": [], "cleanup": True, "samples": [{"active": 2}, {"active": 0}], "workload": {"iterations": 12}}))
        report = self.root / f"qualification-{tag}.json"
        args = argparse.Namespace(archive=archive, sha256=release.digest(archive), tests=[log], soak=soak, output=report)
        self.smoke_reports(archive, manifest)
        args.previous_release = self.previous_release(tag, log=log)
        with log.open("a", encoding="utf-8") as output:
            output.write(json.dumps({"Action": "pass", "Package": release.USERDAEMON}) + "\n")
        if signed:
            args.macos_evidence = self.root / f"macos-auth-{tag}.json"
        release.record_evidence(args)
        return report, log, soak

    def previous_release(self, tag, record=None, log=None):
        """Write the verdict previous_release.py prepare gives this target.

        With a log, also append the upgrade test outcome that verdict expects.
        """
        selected = previous_release.verdict(record or previous_release.load(), tag)
        if selected["verdict"] == previous_release.READY:
            selected = dict(selected, goplsd=f"/previous {tag}/bin/goplsd", backend=f"/previous {tag}/bin/gopls")
        path = self.root / f"previous-release-{tag}.json"
        path.write_bytes(release.encoded(selected))
        if log:
            package, test = release.PREVIOUS_RELEASE_TEST
            with log.open("a", encoding="utf-8") as output:
                output.write(json.dumps({"Action": "pass" if selected["verdict"] == previous_release.READY else "skip", "Package": package, "Test": test}) + "\n")
        return path

    def test_require_pkg_config_in_native_logs_and_in_collected_reports(self):
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        service = "github.com/go-extras/goplsd/internal/service"
        paths = {target: self.evidence(target) for target in sorted(release.TARGETS)}
        release.collect_evidence(self.root, jobs, "a" * 40)
        for target, (report, log, _) in paths.items():
            data = release.read_json(report)
            keys = {service + "/" + test for test in self.pkg_config_tests}
            if target == "windows/amd64":
                self.assertTrue(keys.isdisjoint(data["tests"]))
                continue
            self.assertTrue(keys <= data["tests"].keys(), target)
            tag = target.replace("/", "-")
            args = argparse.Namespace(archive=self.root / data["archive"], sha256=data["sha256"],
                                      tests=[log], soak=None, output=self.root / "smoke.json",
                                      previous_release=self.root / f"previous-release-{tag}.json")
            original = log.read_bytes()
            rows = [json.loads(line) for line in original.splitlines()]
            # A skip in an unrelated test must not disqualify the target.
            optional = {"Action": "skip", "Package": service, "Test": "TestUnrelated"}
            log.write_bytes(original + json.dumps(optional).encode() + b"\n")
            release.record_evidence(args)
            self.assertTrue(keys <= release.read_json(args.output)["tests"].keys())
            for test in self.pkg_config_tests:
                event = {"Action": "pass", "Package": service, "Test": test}
                others = [row for row in rows if row != event]
                for label, replacements in (
                    ("missing", []),
                    ("skip", [dict(event, Action="skip")]),
                    ("mixed outcomes", [event, dict(event, Action="skip")]),
                    ("wrong package", [dict(event, Package=service + "/other")]),
                ):
                    with self.subTest(target=target, test=test, label=label):
                        log.write_text("".join(json.dumps(row) + "\n" for row in others + replacements), encoding="utf-8")
                        with self.assertRaisesRegex(ValueError, test):
                            release.record_evidence(args)
                        # Even a matching log digest and the original passing
                        # summary cannot stand in for the actual test outcome.
                        changed = dict(data, testLogs={log.name: release.digest(log)})
                        report.write_bytes(release.encoded(changed))
                        with self.assertRaisesRegex(ValueError, test):
                            release.collect_evidence(self.root, jobs, "a" * 40)
            log.write_bytes(original)
            summary = data["tests"].copy()
            del summary[service + "/" + self.pkg_config_tests[0]]
            report.write_bytes(release.encoded(dict(data, tests=summary)))
            with self.assertRaisesRegex(ValueError, "mandatory tests"):
                release.collect_evidence(self.root, jobs, "a" * 40)
            report.write_bytes(release.encoded(data))

    def test_require_complete_userdaemon_package(self):
        _, log, _ = self.evidence("darwin/amd64")
        package = "github.com/go-extras/goplsd/internal/userdaemon"
        rows = [json.loads(line) for line in log.read_text(encoding="utf-8").splitlines()]
        tests = [event for event in rows if event.get("Test") or event["Package"] != package]
        passed = {"Action": "pass", "Package": package}
        for label, ending in (("absent", []), ("skipped", [dict(passed, Action="skip")]),
                              ("duplicate", [passed, passed]), ("unfinished retry", [passed, dict(passed, Action="start")])):
            with self.subTest(label=label):
                log.write_text("".join(json.dumps(event) + "\n" for event in tests + ending), encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "userdaemon"):
                    release.test_evidence([log], target="darwin/amd64")

    def test_complete_candidate_and_missing_platform_failed_job_digest_drift(self):
        paths = [self.evidence(target) for target in sorted(release.TARGETS)]
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        accepted = release.collect_evidence(self.root, jobs, "a" * 40)
        self.assertTrue(accepted["qualified"])
        for altered_jobs, revision in (({"native": {"result": "skipped"}}, "a" * 40), ({}, "a" * 40), (jobs, "b" * 40)):
            with self.subTest(jobs=altered_jobs, revision=revision), self.assertRaises(ValueError):
                release.collect_evidence(self.root, altered_jobs, revision)
        report, _, _ = paths[0]
        data = release.read_json(report)
        changed = copy.deepcopy(data)
        changed["sha256"] = "0" * 64
        report.write_bytes(release.encoded(changed))
        with self.assertRaisesRegex(ValueError, "SHA-256"):
            release.collect_evidence(self.root, jobs, "a" * 40)
        report.unlink()
        with self.assertRaisesRegex(ValueError, "Missing"):
            release.collect_evidence(self.root, jobs, "a" * 40)

    def test_smoke_evidence_follows_only_its_corpus_query_catalog(self):
        archive, _, manifest = self.bundle("linux/amd64")
        self.smoke_reports(archive, manifest)
        catalog = release.read_json(shared_index_oracle.ACCEPTANCE_QUERIES)
        edited = self.root / "acceptance-queries.json"

        def verify(corpus=None):
            document = copy.deepcopy(catalog)
            if corpus:
                queries = document["corpora"][corpus]["queries"]
                queries.append(dict(queries[0], id="added-query"))
            edited.write_bytes(release.encoded(document))
            with mock.patch.object(shared_index_oracle, "ACCEPTANCE_QUERIES", edited):
                return release.native_smoke_evidence(self.root, manifest, release.digest(archive))

        recorded = verify()
        self.assertEqual(verify("kubernetes"), recorded)
        with self.assertRaisesRegex(ValueError, "tailscale lacks matching pinned oracle"):
            verify("tailscale")

    def test_collection_rejects_missing_native_smoke_evidence(self):
        for target in sorted(release.TARGETS):
            self.evidence(target)
        smoke = self.root / "semantic-smoke-windows-amd64-windows-analysis.json"
        smoke.unlink(missing_ok=True)
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        with self.assertRaisesRegex(ValueError, "smoke evidence"):
            release.collect_evidence(self.root, jobs, "a" * 40)

    def test_collection_rechecks_smoke_archive_binaries_and_answers(self):
        for target in sorted(release.TARGETS):
            self.evidence(target)
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        smoke = self.root / "semantic-smoke-linux-amd64.json"
        native = self.root / "qualification-linux-amd64.json"
        original, recorded = release.read_json(smoke), release.read_json(native)
        changed_binary, changed_answer, changed_catalog, missing_corpus = (copy.deepcopy(original) for _ in range(4))
        changed_binary["cells"]["tailscale"]["candidate"]["candidateSHA256"] = "0" * 64
        changed_answer["cells"]["tailscale"]["candidate"]["answers"]["atomic-platform-rename"]["definition"] = []
        changed_catalog["cells"]["tailscale"]["candidate"]["toolCatalog"].pop()
        del missing_corpus["cells"]["ptah-current"]
        for report in (dict(original, archiveSHA256="0" * 64), changed_binary, changed_answer, changed_catalog, missing_corpus):
            smoke.write_bytes(release.encoded(report))
            recorded["semanticSmoke"][smoke.name] = release.digest(smoke)
            native.write_bytes(release.encoded(recorded))
            with self.assertRaisesRegex(ValueError, "smoke evidence"):
                release.collect_evidence(self.root, jobs, "a" * 40)

    def test_collection_binds_the_semantic_matrix_to_the_qualified_archives(self):
        natives = {target: release.read_json(self.evidence(target)[0]) for target in sorted(release.TARGETS)}
        campaign = self.root / "campaign-report.json"
        revision = "a" * 40
        summary = {"scope": "native host semantic matrix", "status": "PASS", "candidateRevision": revision,
                   "matrixJobResult": "success", "hosts": {host: {"status": "PASS", "archiveSHA256": natives[host]["sha256"], "cells": {"probe": {"status": "PASS"}}}
                             for host in ("linux/amd64", "darwin/arm64")}}
        campaign.write_bytes(release.encoded(summary))
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        inventory = release.collect_evidence(self.root, jobs, revision, campaign=campaign)
        self.assertEqual(inventory["semanticCampaign"], {"file": campaign.name, "sha256": release.digest(campaign)})
        self.assertEqual(set(inventory["previousRelease"]), release.TARGETS)
        self.assertEqual(set(inventory["semanticSmoke"]), release.TARGETS)
        for job_result in (None, "failure", "cancelled"):
            with self.subTest(job_result=job_result), self.assertRaisesRegex(ValueError, "campaign evidence differs"):
                incomplete = dict(summary)
                if job_result is None:
                    del incomplete["matrixJobResult"]
                else:
                    incomplete["matrixJobResult"] = job_result
                campaign.write_bytes(release.encoded(incomplete))
                release.collect_evidence(self.root, jobs, revision, campaign=campaign)
        summary["hosts"]["darwin/arm64"]["archiveSHA256"] = natives["linux/amd64"]["sha256"]
        campaign.write_bytes(release.encoded(summary))
        with self.assertRaisesRegex(ValueError, "campaign evidence differs"):
            release.collect_evidence(self.root, jobs, revision, campaign=campaign)

    def rerecord(self, target):
        """Record a target again from the files evidence() left behind."""
        tag = target.replace("/", "-")
        archive = self.root / f"goplsd-{tag}.zip"
        args = argparse.Namespace(archive=archive, sha256=release.digest(archive), tests=[self.root / f"native-{tag}.jsonl"],
                                  soak=self.root / f"soak-{tag}.json", output=self.root / f"qualification-{tag}.json",
                                  previous_release=self.root / f"previous-release-{tag}.json")
        release.record_evidence(args)
        return release.read_json(args.output)

    def set_upgrade_outcome(self, log, action):
        package, test = release.PREVIOUS_RELEASE_TEST
        events = [event for event in map(json.loads, log.read_text(encoding="utf-8").splitlines()) if event.get("Test") != test]
        if action:
            events.insert(-1, {"Action": action, "Package": package, "Test": test})
        log.write_text("".join(json.dumps(event) + "\n" for event in events), encoding="utf-8")

    def test_ready_previous_release_requires_a_passing_upgrade_test(self):
        record = previous_release.load()
        record["targets"]["linux-amd64"] = {"archive": f"goplsd_{record['version']}_linux_amd64.zip", "sha256": "c" * 64, "reason": None}
        with mock.patch.object(previous_release, "load", return_value=record):
            _, log, _ = self.evidence("linux/amd64")
            self.previous_release("linux-amd64", record)
            report = self.rerecord("linux/amd64")
            self.assertEqual(report["previousRelease"]["verdict"], previous_release.READY)
            self.assertEqual(report["previousRelease"]["test"], "pass")
            # A skip is what the test reports when the selected package never
            # reached it, for example after losing the job environment.
            for action in ("skip", None):
                with self.subTest(action=action), self.assertRaisesRegex(ValueError, "requires the upgrade test to pass"):
                    self.set_upgrade_outcome(log, action)
                    self.rerecord("linux/amd64")
            self.set_upgrade_outcome(log, "skip")
            blocked = dict(record, targets=dict(record["targets"], **{"linux-amd64": {"archive": f"goplsd_{record['version']}_linux_amd64.zip", "sha256": None, "reason": "stale"}}))
            self.previous_release("linux-amd64", blocked)
            with self.assertRaisesRegex(ValueError, "differs from the pinned previous release"):
                self.rerecord("linux/amd64")

    def test_previous_release_that_did_not_run_is_recorded_with_its_reason(self):
        record = previous_release.load()
        reason = "the archive digest is not pinned"
        record["targets"]["linux-amd64"] = {"archive": f"goplsd_{record['version']}_linux_amd64.zip", "sha256": None, "reason": reason}
        with mock.patch.object(previous_release, "load", return_value=record):
            for target, verdict, expected in (("linux/amd64", previous_release.BLOCKED, reason),
                                              ("linux/arm64", previous_release.NOT_APPLICABLE, record["targets"]["linux-arm64"]["reason"])):
                with self.subTest(target=target):
                    _, log, _ = self.evidence(target)
                    report = self.rerecord(target)
                    self.assertEqual({key: report["previousRelease"][key] for key in ("version", "verdict", "reason", "test")},
                                     {"version": record["version"], "verdict": verdict, "reason": expected, "test": "skip"})
                    self.set_upgrade_outcome(log, "pass")
                    with self.assertRaisesRegex(ValueError, "requires the upgrade test to skip"):
                        self.rerecord(target)

    def test_collection_rebinds_each_previous_release_verdict(self):
        paths = {target: self.evidence(target) for target in sorted(release.TARGETS)}
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        accepted = release.collect_evidence(self.root, jobs, "a" * 40)
        record = previous_release.load()
        self.assertEqual(accepted["previousRelease"], {
            target: {key: value for key, value in previous_release.verdict(record, target.replace("/", "-")).items() if key in ("version", "verdict", "reason")}
            for target in release.TARGETS})
        report, log, _ = paths["linux/arm64"]
        verdict_path = self.root / "previous-release-linux-arm64.json"
        original = verdict_path.read_bytes()
        verdict_path.write_bytes(release.encoded(dict(release.read_json(verdict_path), reason="rewritten after the run")))
        with self.assertRaisesRegex(ValueError, "Previous-release verdict differs"):
            release.collect_evidence(self.root, jobs, "a" * 40)
        data = release.read_json(report)
        data["previousRelease"]["sha256"] = release.digest(verdict_path)
        report.write_bytes(release.encoded(data))
        with self.assertRaisesRegex(ValueError, "Previous-release verdict differs"):
            release.collect_evidence(self.root, jobs, "a" * 40)
        verdict_path.write_bytes(original)
        del data["previousRelease"]
        report.write_bytes(release.encoded(data))
        with self.assertRaisesRegex(ValueError, "lacks the previous-release upgrade verdict"):
            release.collect_evidence(self.root, jobs, "a" * 40)

    def test_collection_rejects_a_ready_pin_recorded_as_blocked(self):
        for target in sorted(release.TARGETS):
            self.evidence(target)
        record = previous_release.load()
        self.assertEqual(previous_release.verdict(record, "darwin-amd64")["verdict"], previous_release.READY)
        # Coherent job evidence: a blocked verdict, a skipped upgrade test and a
        # report that records both, as a job with a stale record would write.
        blocked = dict(record, targets=dict(record["targets"], **{"darwin-amd64": {
            "archive": record["targets"]["darwin-amd64"]["archive"], "sha256": None, "reason": "the archive digest is not pinned"}}))
        self.previous_release("darwin-amd64", blocked)
        self.set_upgrade_outcome(self.root / "native-darwin-amd64.jsonl", "skip")
        with mock.patch.object(previous_release, "load", return_value=blocked):
            self.assertEqual(self.rerecord("darwin/amd64")["previousRelease"]["verdict"], previous_release.BLOCKED)
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        with self.assertRaisesRegex(ValueError, "differs from the pinned previous release"):
            release.collect_evidence(self.root, jobs, "a" * 40)

    def test_collection_reads_the_pin_at_the_qualified_revision(self):
        with self.assertRaisesRegex(ValueError, "complete source revision"):
            self.read_pin("HEAD")
        with self.assertRaisesRegex(ValueError, "not readable"):
            self.read_pin("0" * 40)
        head = subprocess.run(["git", "-C", str(release.ROOT), "rev-parse", "HEAD"], capture_output=True, text=True, check=False)
        if head.returncode != 0:
            self.skipTest("the source tree is not a Git checkout")
        verdicts = self.read_pin(head.stdout.strip())
        self.assertEqual(sorted(verdicts), previous_release.target_names())
        self.assertTrue(all(selected["verdict"] in (previous_release.READY, previous_release.BLOCKED, previous_release.NOT_APPLICABLE) for selected in verdicts.values()))

    def test_soak_platform_cannot_be_substituted_in_record_or_collection(self):
        paths = [self.evidence(target) for target in sorted(release.TARGETS)]
        report, log, soak = paths[0]
        data = release.read_json(report)
        original = release.read_json(soak)
        self.assertEqual(original["platform"], "darwin/amd64")
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        args = argparse.Namespace(archive=self.root / data["archive"], sha256=data["sha256"], tests=[log], soak=soak, output=report,
                                  previous_release=self.root / "previous-release-darwin-amd64.json")
        for platform in ("linux/amd64", None):
            with self.subTest(platform=platform):
                altered = dict(original)
                if platform is None:
                    del altered["platform"]
                else:
                    altered["platform"] = platform
                soak.write_bytes(release.encoded(altered))
                with self.assertRaisesRegex(ValueError, "platform"):
                    release.record_evidence(args)
                # Even an updated outer checksum cannot turn a different
                # platform's workload into evidence for this native package.
                data["soak"]["sha256"] = release.digest(soak)
                report.write_bytes(release.encoded(data))
                with self.assertRaisesRegex(ValueError, "platform"):
                    release.collect_evidence(self.root, jobs, "a" * 40)

    def test_skipped_missing_or_failed_native_test_is_not_a_pass(self):
        _, log, _ = self.evidence("linux/amd64")
        original = log.read_text(encoding="utf-8").splitlines()
        first = json.loads(original[0])
        for action in ("skip", "fail", "remove"):
            with self.subTest(action=action):
                lines = list(original)
                if action == "remove":
                    lines.pop(0)
                else:
                    lines[0] = json.dumps(dict(first, Action=action))
                log.write_text("\n".join(lines) + "\n", encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "mandatory tests"):
                    release.test_evidence([log], target="linux/amd64")

    def test_short_soak_unconfirmed_cleanup_or_missing_metrics_refused(self):
        _, _, path = self.evidence("linux/amd64")
        original = release.read_json(path)
        for key, value in (("durationSeconds", 899), ("cleanup", False), ("failures", ["stale answer"]), ("samples", []), ("seed", "random"), ("workload", {})):
            with self.subTest(key=key), self.assertRaises(ValueError):
                release.validate_soak(dict(original, **{key: value}))

    def candidate(self, signed_macos=False):
        """Create a complete qualified candidate with its published sidecars."""
        for target in sorted(release.TARGETS):
            goos, goarch = target.split("/")
            name = f"goplsd_v1.0.0-rc.1_{goos}_{goarch}.zip"
            self.evidence(target, name, signed=signed_macos and goos == "darwin")
            archive = self.root / name
            checksum = release.digest(archive)
            archive.with_suffix(".manifest.json").write_bytes(release.encoded(release.verify_archive(archive, checksum)))
            ending = "\r\n" if goos == "windows" else "\n"
            archive.with_suffix(".sha256").write_bytes(f"{checksum}  {name}{ending}".encode())
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        acceptance = self.root / "acceptance.json"
        acceptance.write_bytes(release.encoded(release.collect_evidence(self.root, jobs, "a" * 40)))
        changelog = self.root / "CHANGELOG.md"
        changelog.write_text("# Changelog\n\n## v1.0.0-rc.1 - 2026-12-04\n\nFirst candidate.\n\n## v0.0.1\n\nOlder notes.\n", encoding="utf-8")
        return acceptance, changelog

    def test_publication_requires_both_macos_targets_to_be_authenticated(self):
        acceptance, changelog = self.candidate()
        with self.assertRaisesRegex(ValueError, "Publication requires"):
            release.stage_release(self.root, acceptance, "v1.0.0-rc.1", "a" * 40, changelog,
                                  self.root / "staged", require_macos_signing=True)

    def test_signed_publication_preserves_final_and_unsigned_bytes_and_apple_evidence(self):
        acceptance, changelog = self.candidate(signed_macos=True)
        accepted = release.read_json(acceptance)
        self.assertEqual(accepted["signing"]["darwin/amd64"], "developer-id-notarized")
        self.assertEqual(accepted["signing"]["darwin/arm64"], "developer-id-notarized")
        self.assertEqual(accepted["signing"]["windows/amd64"], "unsigned")
        output = self.root / "staged"
        release.stage_release(self.root, acceptance, "v1.0.0-rc.1", "a" * 40, changelog,
                              output, require_macos_signing=True)
        self.assertEqual(len(accepted["supportingArtifacts"]), 6)
        for name, checksum in {**accepted["artifacts"], **accepted["supportingArtifacts"]}.items():
            self.assertEqual(release.digest(output / "assets" / name), checksum)
            self.assertIn(f"{checksum}  {name}\n", (output / "assets/SHA256SUMS").read_text())

    def test_windows_qualification_binds_signed_and_reproduced_bytes(self):
        acceptance, changelog = self.candidate(signed_macos=True)
        publisher = "CN=Test Publisher"
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        with self.assertRaisesRegex(ValueError, "requires Authenticode"):
            release.collect_evidence(self.root, jobs, "a" * 40, windows_publisher_subject=publisher)
        name = "goplsd_v1.0.0-rc.1_windows_amd64.zip"
        archive, contents, manifest = self.bundle("windows/amd64", name)
        signed_bin = self.root / "signed-bin"
        signed_bin.mkdir()
        for index, executable in enumerate(release.WINDOWS_BINARIES):
            # A structural fixture only. Native trust is tested against the
            # signed PowerShell executable by the Windows integration check.
            unsigned = bytearray(513)
            unsigned[:2] = b"MZ"
            struct.pack_into("<I", unsigned, 60, 128)
            struct.pack_into("<4sHHIIIHH", unsigned, 128, b"PE\0\0", 0x8664, 1, 0, 0, 0, 240, 0)
            struct.pack_into("<H", unsigned, 152, 0x20B)
            struct.pack_into("<I", unsigned, 260, 16)
            unsigned[-1] = index
            signed = unsigned + b"\x00" * 7 + struct.pack("<IHH8s", 16, 0x0200, 2, b"fixture!")
            struct.pack_into("<I", signed, 216, 1)
            struct.pack_into("<II", signed, 296, 520, 16)
            contents[executable] = bytes(unsigned)
            (signed_bin / Path(executable).name).write_bytes(signed)
            changed = signed[:]
            changed[512] ^= 1
            with self.assertRaisesRegex(ValueError, "changed bytes"):
                verify_signing_delta(unsigned, changed)
            changed = signed[:]
            changed[514] = 1
            with self.assertRaisesRegex(ValueError, "certificate table"):
                verify_signing_delta(unsigned, changed)
        backend = "bin/gopls.exe"
        manifest["backend"]["binarySHA256"] = hashlib.sha256(contents[backend]).hexdigest()
        contents[backend + ".manifest.json"] = release.encoded(manifest["backend"])
        for key, data in contents.items():
            manifest["files"][key].update(sha256=hashlib.sha256(data).hexdigest(), size=len(data))
        release.write_archive(archive, contents, manifest, 1795910400)
        unsigned_digest = release.digest(archive)
        package = self.root / "unsigned-package.json"
        package.write_bytes(release.encoded({"archive": str(archive), "sha256": unsigned_digest, "target": "windows/amd64"}))

        def verify_fixture(directory, subject):
            self.assertEqual(subject, publisher)
            return {"publisherSubject": subject, "binaries": {
                Path(path).name: {"sha256": release.digest(directory / Path(path).name),
                                  "signerSHA256": "1" * 64, "timestampSignerSHA256": "2" * 64}
                for path in release.WINDOWS_BINARIES
            }}

        sealed = self.root / "sealed"
        with mock.patch.object(windows_release, "native_verification", side_effect=verify_fixture):
            windows_release.seal_bundle(package, signed_bin, publisher, sealed)
            for path in sealed.iterdir():
                shutil.copyfile(path, self.root / path.name)
            signed_digest = release.digest(archive)
            package = self.root / "package-windows-amd64.json"
            package.write_bytes(release.encoded(dict(release.read_json(package), archive=str(archive))))
            extracted = self.root / "extracted"
            release.extract_archive(archive, signed_digest, extracted)
            auth = self.root / "windows-auth-windows-amd64.json"
            windows_release.verify_download(package, extracted, publisher, auth)

        self.smoke_reports(archive, release.verify_archive(archive, signed_digest))
        release.record_evidence(argparse.Namespace(archive=archive, sha256=signed_digest,
            tests=[self.root / "native-windows-amd64.jsonl"], soak=self.root / "soak-windows-amd64.json",
            previous_release=self.root / "previous-release-windows-amd64.json", windows_evidence=auth, windows_publisher_subject=publisher, output=self.root / "qualification-windows-amd64.json"))
        with self.assertRaisesRegex(ValueError, "configured Authenticode publisher"):
            release.collect_evidence(self.root, jobs, "a" * 40, windows_publisher_subject="CN=Wrong Publisher")
        accepted = release.collect_evidence(self.root, jobs, "a" * 40, require_macos_signing=True,
                                            windows_publisher_subject=publisher)
        self.assertEqual(accepted["signing"]["windows/amd64"], "authenticode")
        self.assertEqual(accepted["supportingArtifacts"]["unsigned-" + name], unsigned_digest)
        self.assertEqual(accepted["supportingArtifacts"][auth.name], release.digest(auth))
        acceptance.write_bytes(release.encoded(accepted))
        release.stage_release(self.root, acceptance, manifest["version"], manifest["revision"], changelog,
                              self.root / "staged", require_macos_signing=True, windows_publisher_subject=publisher)
        staged = self.root / "staged/assets"
        self.assertEqual(release.digest(staged / name), signed_digest)
        self.assertEqual(release.digest(staged / ("unsigned-" + name)), unsigned_digest)

    @unittest.skipUnless(os.environ.get("GOPLSD_TEST_SIGNED_PE"), "native signed PE fixture")
    def test_windows_signing_delta_with_native_signed_fixture(self):
        candidate = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).read_bytes()
        _, candidate_directory = signature_fields(candidate)
        self.assertEqual(candidate[candidate_directory:candidate_directory + 8], b"\x00" * 8)
        signed = Path(os.environ["GOPLSD_TEST_SIGNED_PE"]).read_bytes()
        checksum, directory = signature_fields(signed)
        certificate = struct.unpack_from("<I", signed, directory)[0]
        unsigned = bytearray(signed[:certificate])
        struct.pack_into("<I", unsigned, checksum, 0)
        struct.pack_into("<II", unsigned, directory, 0, 0)
        verify_signing_delta(unsigned, signed)

    def test_signed_provenance_and_native_evidence_reject_altered_or_incomplete_inputs(self):
        archive, _, manifest = self.signed_bundle("darwin/arm64")
        evidence_path = self.root / "macos-auth-darwin-arm64.json"
        original = release.read_json(evidence_path)
        checksum = release.digest(archive)
        release.verify_macos_evidence(self.root, manifest, archive.name, checksum, original)
        for field in ("publisherVerified", "notarizationVerified", "quarantineRetained", "executed", "sha256"):
            changed = copy.deepcopy(original)
            changed["binaries"]["bin/gopls"][field] = False
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, "Both signed executables"):
                release.verify_macos_evidence(self.root, manifest, archive.name, checksum, changed)
        for field, value in (("status", "In Progress"), ("id", "missing"), ("logSHA256", "0" * 64)):
            changed = copy.deepcopy(original)
            changed["notarization"][field] = value
            with self.subTest(field=field), self.assertRaises(ValueError):
                release.verify_macos_evidence(self.root, manifest, archive.name, checksum, changed)
        changed = copy.deepcopy(manifest)
        changed["backend"]["patchSHA256"] = "b" * 64
        with self.assertRaisesRegex(ValueError, "backend provenance"):
            release.verify_macos_evidence(self.root, changed, archive.name, checksum, original)
        changed = copy.deepcopy(manifest)
        changed["signing"]["unsigned"]["sha256"] = "0" * 64
        with self.assertRaisesRegex(ValueError, "SHA-256"):
            release.verify_macos_evidence(self.root, changed, archive.name, checksum, original)

    def test_notary_acceptance_of_another_archive_or_one_binary_is_rejected(self):
        archive, _, manifest = self.signed_bundle("darwin/arm64")
        evidence = release.read_json(self.root / "macos-auth-darwin-arm64.json")
        log_path = self.root / evidence["notarization"]["log"]
        original = release.read_json(log_path)
        for field, value in (("sha256", "0" * 64), ("archiveFilename", "another.zip"),
                             ("status", "Invalid"), ("ticketContents", original["ticketContents"][:1])):
            log_path.write_bytes(release.encoded(dict(original, **{field: value})))
            changed = copy.deepcopy(evidence)
            changed["notarization"]["logSHA256"] = release.digest(log_path)
            with self.subTest(field=field), self.assertRaises(ValueError):
                release.verify_macos_evidence(self.root, manifest, archive.name, release.digest(archive), changed)

    def test_notary_submission_uuid_ignores_case_without_changing_raw_evidence(self):
        archive, _, manifest = self.signed_bundle("darwin/arm64")
        evidence = release.read_json(self.root / "macos-auth-darwin-arm64.json")
        log_path = self.root / evidence["notarization"]["log"]
        log = release.read_json(log_path)
        submission = "2efe2940-efaf-4f2a-8f5a-8f77715f7a95"
        evidence["notarization"]["id"] = submission
        log["jobId"] = submission.upper()
        raw_log = release.encoded(log)
        log_path.write_bytes(raw_log)
        evidence["notarization"]["logSHA256"] = release.digest(log_path)
        original_evidence = copy.deepcopy(evidence)
        release.verify_macos_evidence(self.root, manifest, archive.name, release.digest(archive), evidence)
        self.assertEqual(log_path.read_bytes(), raw_log)
        self.assertEqual(evidence, original_evidence)

    def test_notary_submission_uuid_rejects_malformed_and_different_ids(self):
        archive, _, manifest = self.signed_bundle("darwin/arm64")
        original = release.read_json(self.root / "macos-auth-darwin-arm64.json")
        log_path = self.root / original["notarization"]["log"]
        original_log = release.read_json(log_path)
        malformed = ("-" * 36, "1" * 36, "11111111222233334444555555555555", "{11111111-2222-3333-4444-555555555555}", None)
        for field in ("submission", "log", "both"):
            for value in malformed:
                evidence = copy.deepcopy(original)
                log = copy.deepcopy(original_log)
                if field in ("submission", "both"):
                    evidence["notarization"]["id"] = value
                if field in ("log", "both"):
                    log["jobId"] = value
                log_path.write_bytes(release.encoded(log))
                evidence["notarization"]["logSHA256"] = release.digest(log_path)
                with self.subTest(field=field, value=value), self.assertRaises(ValueError):
                    release.verify_macos_evidence(self.root, manifest, archive.name, release.digest(archive), evidence)
        evidence = copy.deepcopy(original)
        log = dict(original_log, jobId="AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE")
        log_path.write_bytes(release.encoded(log))
        evidence["notarization"]["logSHA256"] = release.digest(log_path)
        with self.assertRaisesRegex(ValueError, "does not describe"):
            release.verify_macos_evidence(self.root, manifest, archive.name, release.digest(archive), evidence)

    def test_signed_manifest_rejects_another_publisher_and_reproducibility_claim(self):
        _, _, original = self.signed_bundle("darwin/arm64")
        for field, value in (("teamID", "AAAAAAAAAA"), ("identity", "Developer ID Application: Another company")):
            changed = copy.deepcopy(original)
            changed["signing"][field] = value
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, "publisher"):
                release.validate_manifest(changed)
        changed = copy.deepcopy(original)
        del changed["reproducible"]["scope"]
        with self.assertRaisesRegex(ValueError, "reproducible"):
            release.validate_manifest(changed)

    def test_stage_publishes_exactly_the_qualified_bytes(self):
        acceptance, changelog = self.candidate()
        output = self.root / "staged"
        staged = release.stage_release(self.root, acceptance, "v1.0.0-rc.1", "a" * 40, changelog, output)
        accepted = release.read_json(acceptance)
        names = sorted(Path(path).name for path in staged["assets"])
        expected = sorted([*accepted["artifacts"], "SHA256SUMS", "acceptance.json",
                           *(Path(name).with_suffix(suffix).name for name in accepted["artifacts"] for suffix in (".manifest.json", ".sha256"))])
        self.assertEqual(names, expected)
        self.assertTrue(staged["prerelease"])
        for name, checksum in accepted["artifacts"].items():
            self.assertEqual(release.digest(output / "assets" / name), checksum)
            self.assertIn(f"{checksum}  {name}\n".encode(), (output / "assets" / "SHA256SUMS").read_bytes())
            # Every published checksum file uses LF, including the Windows one.
            self.assertEqual((output / "assets" / name).with_suffix(".sha256").read_bytes(), f"{checksum}  {name}\n".encode())
        notes = Path(staged["notes"]).read_text(encoding="utf-8")
        self.assertIn("First candidate.", notes)
        self.assertNotIn("Older notes.", notes)
        for checksum in accepted["artifacts"].values():
            self.assertIn(checksum, notes)
        with self.assertRaisesRegex(ValueError, "already exists"):
            release.stage_release(self.root, acceptance, "v1.0.0-rc.1", "a" * 40, changelog, output)

    def test_sidecar_replacement_after_validation_cannot_be_staged(self):
        acceptance, changelog = self.candidate()
        accepted = release.read_json(acceptance)
        expected = {}
        for name, checksum in accepted["artifacts"].items():
            archive = self.root / name
            expected[archive.with_suffix(".manifest.json").name] = archive.with_suffix(".manifest.json").read_bytes()
            expected[archive.with_suffix(".sha256").name] = f"{checksum}  {name}\n".encode()
        original = shutil.copyfile

        def replace_sidecars_then_copy(source, destination):
            for name in expected:
                (self.root / name).write_bytes(b"replaced after validation\n")
            return original(source, destination)

        output = self.root / "staged"
        with mock.patch.object(release.shutil, "copyfile", side_effect=replace_sidecars_then_copy):
            release.stage_release(self.root, acceptance, "v1.0.0-rc.1", "a" * 40, changelog, output)
        for name, data in expected.items():
            self.assertEqual((output / "assets" / name).read_bytes(), data)

    def test_stage_refuses_anything_but_the_qualified_candidate(self):
        def other_version(acceptance, changelog):
            return {"version": "v1.0.0"}

        def other_revision(acceptance, changelog):
            return {"revision": "b" * 40}

        def edited_inventory(acceptance, changelog):
            acceptance.write_bytes(release.encoded(dict(release.read_json(acceptance), publication="performed")))

        def notes_for_another_version(acceptance, changelog):
            changelog.write_text("# Changelog\n\n## v1.0.0-rc.10\n\nAnother candidate.\n", encoding="utf-8")

        def replaced_checksum_sidecar(acceptance, changelog):
            (self.root / "goplsd_v1.0.0-rc.1_linux_amd64.sha256").write_text("0" * 64 + "  goplsd_v1.0.0-rc.1_linux_amd64.zip\n", encoding="utf-8")

        def replaced_manifest_sidecar(acceptance, changelog):
            (self.root / "goplsd_v1.0.0-rc.1_linux_amd64.manifest.json").write_bytes(b"{}\n")

        def replaced_archive(acceptance, changelog):
            (self.root / "goplsd_v1.0.0-rc.1_windows_amd64.zip").write_bytes(b"different bytes")

        def missing_platform(acceptance, changelog):
            (self.root / "qualification-darwin-arm64.json").unlink()

        def failed_native_test(acceptance, changelog):
            log = self.root / "native-linux-amd64.jsonl"
            log.write_text(log.read_text(encoding="utf-8").replace('"pass"', '"fail"', 1), encoding="utf-8")

        base = self.root
        cases = (other_version, other_revision, edited_inventory, notes_for_another_version, replaced_checksum_sidecar,
                 replaced_manifest_sidecar, replaced_archive, missing_platform, failed_native_test)
        for case in cases:
            with self.subTest(case=case.__name__):
                self.root = base / case.__name__
                self.root.mkdir()
                acceptance, changelog = self.candidate()
                arguments = {"version": "v1.0.0-rc.1", "revision": "a" * 40, **(case(acceptance, changelog) or {})}
                output = self.root / "staged"
                with self.assertRaises(ValueError):
                    release.stage_release(self.root, acceptance, arguments["version"], arguments["revision"], changelog, output)
                self.assertFalse(output.exists())

    def test_changelog_section_selects_one_exact_version(self):
        text = "# Changelog\n\n## v0.2.0 - 2027-01-10\n\nSecond.\n\n### Fixed\n\n- A defect.\n\n## v0.1.0\n\nFirst.\n"
        self.assertEqual(release.changelog_section(text, "v0.2.0"), "Second.\n\n### Fixed\n\n- A defect.\n")
        self.assertEqual(release.changelog_section(text, "v0.1.0"), "First.\n")
        for version, altered in (("v0.3.0", text), ("v0.1", text), ("v0.1.0", text + "\n## v0.1.0\n\nAgain.\n"), ("v0.4.0", text + "\n## v0.4.0\n\n")):
            with self.subTest(version=version), self.assertRaises(ValueError):
                release.changelog_section(altered, version)

    def test_qualification_converts_dispatch_inputs_for_the_native_workflow(self):
        # A manual dispatch delivers number inputs as strings. The called
        # workflow then fails with "Unexpected value" before any job starts,
        # so a version can never be qualified by hand.
        workflows = Path(__file__).resolve().parents[1] / ".github/workflows"
        native = (workflows / "release-native.yml").read_text(encoding="utf-8")
        numbers = re.findall(r"^      ([a-z-]+):\n        type: number$", native, re.MULTILINE)
        self.assertEqual(numbers, ["soak-seconds", "seed"])
        caller = (workflows / "release-qualification.yml").read_text(encoding="utf-8")
        for name in numbers:
            with self.subTest(input=name):
                passed = re.findall(rf"^      {name}: (.+)$", caller, re.MULTILINE)
                self.assertEqual(len(passed), 1)
                self.assertRegex(passed[0], r"^\$\{\{ fromJSON\(.+\) \}\}$")

    def test_qualification_attests_without_the_optional_standalone_part(self):
        # GitHub adds success() to a condition without a status function. That
        # is false if any job further up was skipped.
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/release-qualification.yml").read_text(encoding="utf-8")
        condition = re.findall(r"^  provenance:\n(?:    .*\n)*?    if: (.+)\n    needs: acceptance$", workflow, re.MULTILINE)
        self.assertEqual(len(condition), 1)
        self.assertIn("!cancelled() && needs.acceptance.result == 'success' && ", condition[0])


class LinkedModuleTests(unittest.TestCase):
    FORK = ("github.com/go-extras/golang-tools/gopls", "v0.24.0-goplsd.5")
    TOOLS = ("golang.org/x/tools", "v0.51.1-0.20261014163302-24a65270771e")
    ALLOWED = {"golang.org/x/tools/gopls": FORK, "golang.org/x/tools": TOOLS}

    def test_resolves_declared_replacements(self):
        output = ("path\tgithub.com/go-extras/goplsd/cmd/goplsd\n"
                  "dep\tgolang.org/x/mod\tv0.44.0\th1:a\n"
                  "dep\tgolang.org/x/tools\tv0.54.0\n"
                  "=>\tgolang.org/x/tools\tv0.51.1-0.20261014163302-24a65270771e\th1:b\n"
                  "dep\tgolang.org/x/tools/gopls\tv0.24.0\n"
                  "=>\tgithub.com/go-extras/golang-tools/gopls\tv0.24.0-goplsd.5\th1:c\n")
        self.assertEqual(release.linked_modules(output, self.ALLOWED), [("golang.org/x/mod", "v0.44.0"), self.TOOLS, self.FORK])

    def test_refuses_undeclared_or_different_replacements(self):
        cases = {
            "undeclared": "dep\texample.com/m\tv1.0.0\n=>\texample.com/n\tv1.0.0\n",
            "other tools version": "dep\tgolang.org/x/tools\tv0.54.0\n=>\tgolang.org/x/tools\tv0.50.0\th1:c\n",
            "local fork": "dep\tgolang.org/x/tools/gopls\tv0.24.0\n=>\t../gopls\t(devel)\n",
            "replacement first": "=>\tgolang.org/x/tools\tv0.51.1-0.20261014163302-24a65270771e\n",
        }
        for name, output in cases.items():
            with self.subTest(name), self.assertRaises(ValueError):
                release.linked_modules(output, self.ALLOWED)

    def test_replacements_must_be_module_versions(self):
        module = {"Replace": [
            {"Old": {"Path": "golang.org/x/tools/gopls"}, "New": {"Path": self.FORK[0], "Version": self.FORK[1]}},
            {"Old": {"Path": "golang.org/x/tools"}, "New": {"Path": self.TOOLS[0], "Version": self.TOOLS[1]}},
        ]}
        self.assertEqual(release.replacements_from_module(module), self.ALLOWED)
        pinned = module["Replace"][0]
        scoped = dict(pinned, Old=dict(pinned["Old"], Version="v0.1.0"))
        for rules in ([scoped], [scoped, pinned], [pinned, pinned]):
            with self.subTest(rules=rules), self.assertRaises(ValueError):
                release.replacements_from_module({"Replace": rules})
        module["Replace"].append({"Old": {"Path": "example.com/m"}, "New": {"Path": "../m"}})
        with self.assertRaises(ValueError):
            release.replacements_from_module(module)


if __name__ == "__main__":
    unittest.main()
