"""Adversarial archive and qualification tests; these are not native evidence."""

import argparse
import copy
import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
import warnings
import zipfile

import release


class ReleaseTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="goplsd-release-test-")
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)

    def bundle(self, target="linux/amd64"):
        goos, goarch = target.split("/")
        suffix = ".exe" if goos == "windows" else ""
        backend_bytes = b"synthetic backend fixture, never executed"
        backend = {"format": 1, "variant": "v0.24.0-goplsd.test", "binarySHA256": hashlib.sha256(backend_bytes).hexdigest(), "patchSHA256": "a" * 64}
        contents = {f"bin/goplsd{suffix}": b"synthetic daemon fixture, never executed", f"bin/gopls{suffix}": backend_bytes, f"bin/gopls{suffix}.manifest.json": release.encoded(backend), "LICENSE": b"MIT\n", "THIRD_PARTY_NOTICES.md": b"notices\n", "licenses/LICENSE.upstream": b"BSD\n", "licenses/DEPENDENCIES.txt": b"dependency licenses\n", "README-install.md": b"fixture installation\n"}
        manifest = {"format": 1, "version": "v1.0.0-rc.1", "revision": "a" * 40, "sourceDate": "2026-11-29T00:00:00Z", "dirty": False, "goVersion": "go1.27.4", "goos": goos, "goarch": goarch, "backend": backend, "protocols": {"lsp": "3.17", "mcp": ["2025-11-25"], "privateBackend": "bearer-file-v1"}, "signing": {"status": "unsigned", "attestation": "none"}, "reproducible": {"goplsd": True, "backend": True}, "files": {name: {"sha256": hashlib.sha256(data).hexdigest(), "size": len(data), "mode": 0o755 if name in (f"bin/goplsd{suffix}", f"bin/gopls{suffix}") else 0o644} for name, data in contents.items()}}
        archive = self.root / ("goplsd-" + target.replace("/", "-") + ".zip")
        release.write_archive(archive, contents, manifest, 1795910400)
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

        def replace_untrusted_path(snapshot):
            manifest = original(snapshot)
            archive.write_bytes(b"replaced after validation")
            return manifest

        destination = self.root / "snapshot"
        with mock.patch.object(release, "verify_snapshot", side_effect=replace_untrusted_path):
            release.extract_archive(archive, release.digest(archive), destination)
        self.assertEqual((destination / "bin/goplsd").read_bytes(), contents["bin/goplsd"])

    def evidence(self, target):
        archive, _, manifest = self.bundle(target)
        tag = target.replace("/", "-")
        log = self.root / f"native-{tag}.jsonl"
        events = [{"Action": "pass", "Package": package, "Test": name} for package, names in release.REQUIRED_TESTS.items() for name in names]
        events.append({"Action": "pass", "Package": "github.com/go-extras/goplsd/internal/service", "Test": "TestNativeSoak"})
        log.write_text("".join(json.dumps(event) + "\n" for event in events), encoding="utf-8")
        soak = self.root / f"soak-{tag}.json"
        soak.write_bytes(release.encoded({"format": 1, "durationSeconds": 901.5, "seed": 8675309, "backendVersion": manifest["backend"]["variant"], "platform": target, "failures": [], "cleanup": True, "samples": [{"active": 2}, {"active": 0}], "workload": {"iterations": 12}}))
        report = self.root / f"qualification-{tag}.json"
        args = argparse.Namespace(archive=archive, sha256=release.digest(archive), tests=[log], soak=soak, output=report)
        release.record_evidence(args)
        return report, log, soak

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

    def test_soak_platform_cannot_be_substituted_in_record_or_collection(self):
        paths = [self.evidence(target) for target in sorted(release.TARGETS)]
        report, log, soak = paths[0]
        data = release.read_json(report)
        original = release.read_json(soak)
        self.assertEqual(original["platform"], "darwin/amd64")
        jobs = {"native": {"result": "success"}, "quality": {"result": "success"}}
        args = argparse.Namespace(archive=self.root / data["archive"], sha256=data["sha256"], tests=[log], soak=soak, output=report)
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
                    release.test_evidence([log])

    def test_short_soak_unconfirmed_cleanup_or_missing_metrics_refused(self):
        _, _, path = self.evidence("linux/amd64")
        original = release.read_json(path)
        for key, value in (("durationSeconds", 899), ("cleanup", False), ("failures", ["stale answer"]), ("samples", []), ("seed", "random"), ("workload", {})):
            with self.subTest(key=key), self.assertRaises(ValueError):
                release.validate_soak(dict(original, **{key: value}))


if __name__ == "__main__":
    unittest.main()
