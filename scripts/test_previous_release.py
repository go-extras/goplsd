"""Previous-release selection tests with synthetic archives; not native evidence."""

import copy
import hashlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import previous_release
import release


VERSION = "v0.1.0"
REVISION = "6fc7079e433cc9ea0aca77928216caf91fe516ef"


class PreviousReleaseTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="goplsd-previous-release-test-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)

    def bundle(self, target="linux-amd64", revision=REVISION):
        goos, goarch = target.split("-")
        suffix = ".exe" if goos == "windows" else ""
        backend_bytes = b"synthetic previous backend, never executed"
        backend = {"format": 1, "variant": "v0.24.0-goplsd.test", "binarySHA256": hashlib.sha256(backend_bytes).hexdigest(), "patchSHA256": "a" * 64}
        contents = {f"bin/goplsd{suffix}": b"synthetic previous daemon, never executed", f"bin/gopls{suffix}": backend_bytes,
                    f"bin/gopls{suffix}.manifest.json": release.encoded(backend), "LICENSE": b"MIT\n", "THIRD_PARTY_NOTICES.md": b"notices\n",
                    "licenses/LICENSE.upstream": b"BSD\n", "licenses/DEPENDENCIES.txt": b"dependency licenses\n", "README-install.md": b"fixture installation\n"}
        manifest = {"format": 1, "version": VERSION, "revision": revision, "sourceDate": "2026-12-05T00:00:00Z", "dirty": False, "goVersion": "go1.27.4",
                    "goos": goos, "goarch": goarch, "backend": backend, "protocols": {"lsp": "3.17", "mcp": ["2025-11-25"], "privateBackend": "bearer-file-v1"},
                    "signing": {"status": "unsigned", "attestation": "none"}, "reproducible": {"goplsd": True, "backend": True},
                    "files": {name: {"sha256": hashlib.sha256(data).hexdigest(), "size": len(data),
                                     "mode": 0o755 if name in (f"bin/goplsd{suffix}", f"bin/gopls{suffix}") else 0o644} for name, data in contents.items()}}
        archive = self.root / f"goplsd_{VERSION}_{goos}_{goarch}.zip"
        release.write_archive(archive, contents, manifest, 1795910400)
        return archive

    def record(self, **digests):
        record = previous_release.load()
        record = copy.deepcopy(record)
        record["version"], record["revision"] = VERSION, REVISION
        for target, digest in digests.items():
            record["targets"][target] = {"archive": f"goplsd_{VERSION}_{target.replace('-', '_')}.zip", "sha256": digest, "reason": None}
        return record

    def write(self, record):
        path = self.root / "record.json"
        path.write_bytes(release.encoded(record))
        return path

    def test_committed_record_gives_every_target_an_explicit_verdict(self):
        record = previous_release.load()
        verdicts = {target: previous_release.verdict(record, target) for target in previous_release.target_names()}
        self.assertEqual(sorted(verdicts), sorted(target.replace("/", "-") for target in release.TARGETS))
        self.assertEqual(verdicts["linux-arm64"]["verdict"], previous_release.NOT_APPLICABLE)
        for target, selected in verdicts.items():
            pinned = record["targets"][target]["sha256"] is not None
            self.assertEqual(selected["verdict"] == previous_release.READY, pinned, target)
            if not pinned:
                self.assertTrue(selected["reason"].strip(), target)

    def test_unpinned_digest_is_blocked_and_never_fetched(self):
        record = self.record()
        record["targets"]["linux-amd64"] = {"archive": f"goplsd_{VERSION}_linux_amd64.zip", "sha256": None, "reason": "the archive digest is not pinned"}
        download = mock.Mock()
        destination = self.root / "previous"
        selected = previous_release.prepare(record, "linux-amd64", destination, download=download)
        self.assertEqual(selected["verdict"], previous_release.BLOCKED)
        download.assert_not_called()
        self.assertFalse(destination.exists())
        self.assertEqual(previous_release.native_test_environment(selected),
                         {"GOPLSD_TEST_PREVIOUS_UNAVAILABLE": "blocked: the archive digest is not pinned"})

    def test_malformed_records_are_refused(self):
        valid = self.record()
        mutations = {
            "missing target": lambda record: record["targets"].pop("linux-arm64"),
            "extra target": lambda record: record["targets"].__setitem__("plan9-amd64", record["targets"]["linux-arm64"]),
            "unexplained missing digest": lambda record: record["targets"]["linux-amd64"].__setitem__("reason", " "),
            "digest without archive": lambda record: record["targets"]["linux-arm64"].__setitem__("sha256", "b" * 64),
            "uppercase digest": lambda record: record["targets"].__setitem__("linux-amd64", {"archive": f"goplsd_{VERSION}_linux_amd64.zip", "sha256": "B" * 64, "reason": None}),
            "reason beside a pinned digest": lambda record: record["targets"].__setitem__("linux-amd64", {"archive": f"goplsd_{VERSION}_linux_amd64.zip", "sha256": "b" * 64, "reason": "stale"}),
            "wrong archive name": lambda record: record["targets"]["darwin-arm64"].__setitem__("archive", f"goplsd_{VERSION}_darwin_amd64.zip"),
            "unknown target field": lambda record: record["targets"]["linux-amd64"].__setitem__("url", "https://example.invalid/archive.zip"),
            "short revision": lambda record: record.__setitem__("revision", "6fc7079"),
            "unknown format": lambda record: record.__setitem__("format", 2),
        }
        for name, mutate in mutations.items():
            with self.subTest(name):
                record = copy.deepcopy(valid)
                mutate(record)
                with self.assertRaises(ValueError):
                    previous_release.load(self.write(record))

    def test_pinned_archive_is_fetched_verified_and_extracted(self):
        archive = self.bundle()
        digest = release.digest(archive)
        record = self.record(**{"linux-amd64": digest})
        requested = []

        def download(url, destination):
            requested.append(url)
            previous_release.fetch(archive.as_uri(), destination)

        destination = self.root / "previous package žluťoučký"
        selected = previous_release.prepare(record, "linux-amd64", destination, download=download)
        self.assertEqual(requested, [f"https://github.com/go-extras/goplsd/releases/download/{VERSION}/{archive.name}"])
        self.assertEqual(selected["verdict"], previous_release.READY)
        self.assertEqual(Path(selected["goplsd"]).read_bytes(), b"synthetic previous daemon, never executed")
        self.assertEqual(Path(selected["backend"]).read_bytes(), b"synthetic previous backend, never executed")
        self.assertEqual(previous_release.native_test_environment(selected), {
            "GOPLSD_TEST_PREVIOUS_GOPLSD": str(destination / "bin" / "goplsd"),
            "GOPLSD_TEST_PREVIOUS_PRIVATE_GOPLS": str(destination / "bin" / "gopls"),
            "GOPLSD_TEST_PREVIOUS_VERSION": VERSION,
        })

    def test_digest_mismatch_extracts_nothing(self):
        archive = self.bundle()
        record = self.record(**{"linux-amd64": "c" * 64})
        destination = self.root / "previous"
        with self.assertRaisesRegex(ValueError, "does not match"):
            previous_release.prepare(record, "linux-amd64", destination, archive=archive)
        self.assertFalse(destination.exists())

    def test_archive_of_another_release_is_refused(self):
        archive = self.bundle(revision="d" * 40)
        record = self.record(**{"linux-amd64": release.digest(archive)})
        destination = self.root / "previous"
        with self.assertRaisesRegex(ValueError, "recorded release"):
            previous_release.prepare(record, "linux-amd64", destination, archive=archive)
        self.assertFalse(destination.exists())

    def test_cli_records_each_verdict_for_the_native_test(self):
        archive = self.bundle()
        record = self.record(**{"linux-amd64": release.digest(archive)})
        path = self.write(record)
        for target, extra, expected, code in (
            ("linux-amd64", ["--archive", str(archive)], "GOPLSD_TEST_PREVIOUS_VERSION=v0.1.0\n", 0),
            ("linux-arm64", [], "GOPLSD_TEST_PREVIOUS_UNAVAILABLE=not_applicable: ", 0),
            ("linux-arm64", ["--require-ready"], "GOPLSD_TEST_PREVIOUS_UNAVAILABLE=not_applicable: ", 1),
        ):
            with self.subTest(target=target, extra=extra):
                evidence = self.root / f"evidence-{target}-{code}.json"
                environment = self.root / f"environment-{target}-{code}"
                arguments = ["--record", str(path), "prepare", "--target", target, "--destination", str(self.root / f"package-{target}-{code}"),
                             "--evidence", str(evidence), "--github-env", str(environment), *extra]
                with mock.patch("sys.stdout", new_callable=io.StringIO), mock.patch("sys.stderr", new_callable=io.StringIO):
                    self.assertEqual(previous_release.main(arguments), code)
                self.assertIn(expected, environment.read_text(encoding="utf-8"))
                self.assertEqual(json.loads(evidence.read_text(encoding="utf-8"))["target"], target)


if __name__ == "__main__":
    unittest.main()
