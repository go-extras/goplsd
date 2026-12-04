"""Failure-path regressions for the isolated storage-study driver."""

import importlib.util
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch


STUDY_PATH = Path(__file__).parents[1] / "research" / "storagecache" / "study.py"
SPEC = importlib.util.spec_from_file_location("storagecache_study", STUDY_PATH)
study = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(study)


class StorageStudyTests(unittest.TestCase):
    def test_run_rejects_crash_staging_failure_exit(self):
        completed = SimpleNamespace(returncode=92, stdout="", stderr="staging failed")
        with patch.object(study.subprocess, "run", return_value=completed):
            with self.assertRaisesRegex(RuntimeError, "returned 92, expected 91"):
                study.run(
                    "/storagebench", "--command", "crash", capture=True, expected=91
                )

    def test_benchmark_stops_collection_after_crash_staging_failure(self):
        commands = []

        def call_bench(_benchmark, command, _engine, _store, _plan, **_kwargs):
            commands.append(command)
            if command == "crash":
                raise RuntimeError("crash staging returned 92, expected 91")
            return {"command": command}

        with TemporaryDirectory() as directory, patch.object(
            study, "ENGINES", ("filesystem",)
        ), patch.object(study, "call_bench", side_effect=call_bench):
            with self.assertRaisesRegex(RuntimeError, "returned 92"):
                study.benchmark(
                    Path(directory), Path(directory) / "corpus.jsonl", 1, Path("/storagebench")
                )

        self.assertEqual(commands, ["load", "bench", "bench", "crash"])


if __name__ == "__main__":
    unittest.main()
