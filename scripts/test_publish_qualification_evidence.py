"""Tests for the public qualification-evidence boundary."""

import gzip
import hashlib
import json
from pathlib import Path
import tempfile
import unittest

import publish_qualification_evidence as publication


class PublicationTests(unittest.TestCase):
    def test_removes_kernel_release_and_records_source(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "raw.json"
            source.write_text(json.dumps({
                "platform": {"os": "Linux", "arch": "arm64", "release": "vendor kernel"},
                "system": {"osRelease": "vendor Darwin kernel", "logicalCPU": 11},
                "samples": [{"latencyMs": 12.5}],
            }), encoding="utf-8")
            source_digest = hashlib.sha256(source.read_bytes()).hexdigest()
            result = publication.publish(source)

        self.assertEqual(result["platform"], {"os": "Linux", "arch": "arm64"})
        self.assertEqual(result["system"], {"logicalCPU": 11})
        self.assertEqual(result["samples"], [{"latencyMs": 12.5}])
        self.assertEqual(
            result["publication"]["redactedFields"],
            ["platform.release", "system.osRelease"],
        )
        self.assertEqual(
            result["publication"]["sourceSHA256"],
            source_digest,
        )

    def test_rejects_local_path_and_machine_fields(self):
        for raw in (
            {"build": "/Users/example/bin/goplsd"},
            {"root": "/data/worktree/repository"},
            {"build": r"C:\Users\example\bin\goplsd.exe"},
            {"build": "file:///tmp/goplsd"},
            {"endpoint": "ssh://example.invalid"},
            {"dockerContext": "private-context"},
            {"error": "open(/Users/example/private-project/main.go): failed"},
            {"files": {"/Users/example/private-project/main.go": 1}},
        ):
            with self.subTest(raw=raw), tempfile.TemporaryDirectory() as directory:
                source = Path(directory) / "raw.json"
                source.write_text(json.dumps(raw), encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "private machine"):
                    publication.publish(source)

    def test_accepts_public_urls_and_logical_relative_paths(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "raw.json"
            source.write_text(json.dumps({
                "source": "https://example.invalid/public/result.json",
                "files": {"internal/package/file.go": 1},
            }), encoding="utf-8")
            result = publication.publish(source)

        self.assertEqual(result["source"], "https://example.invalid/public/result.json")
        self.assertEqual(result["files"], {"internal/package/file.go": 1})

    def test_removes_redundant_broker_build_path(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "raw.json"
            source.write_text(json.dumps({
                "broker": {"build": "/workspace/goplsd", "sha256": "abc"},
            }), encoding="utf-8")
            result = publication.publish(source)

        self.assertEqual(result["broker"], {"sha256": "abc"})
        self.assertEqual(result["publication"]["redactedFields"], ["broker.build"])

    def test_removes_the_project_status_checkout_paths(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "raw.json"
            source.write_text(json.dumps({
                "project": {"root": "/workspace/a", "resolvedRoot": "/workspace/a", "available": True},
                "nested": {"project": {"root": "/workspace/b"}},
            }), encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "nested.project.root"):
                publication.publish(source)
            source.write_text(json.dumps({
                "project": {"root": "/workspace/a", "resolvedRoot": "/workspace/a", "available": True},
            }), encoding="utf-8")
            result = publication.publish(source)

        self.assertEqual(result["project"], {"available": True})
        self.assertEqual(result["publication"]["redactedFields"], ["project.resolvedRoot", "project.root"])

    def test_compresses_the_same_record_to_the_same_file(self):
        record = {"status": "PASS", "samples": [1, 2]}
        with tempfile.TemporaryDirectory() as directory:
            plain, first, second = (Path(directory) / name for name in ("a.json", "a.json.gz", "new/b.json.gz"))
            for output in (plain, first, second):
                publication.write(record, output)
            self.assertEqual(json.loads(plain.read_text(encoding="utf-8")), record)
            self.assertEqual(gzip.decompress(first.read_bytes()), plain.read_bytes())
            self.assertEqual(first.read_bytes(), second.read_bytes())


if __name__ == "__main__":
    unittest.main()
