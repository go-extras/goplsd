"""Offline fixtures for atomic repository-policy dependency setup."""

from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import subprocess
import tempfile
import threading
import unittest
from unittest import mock

import policy


class PolicySetupTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        requirements = self.root / "requirements.txt"
        requirements.write_text("example==1.0.0\n", encoding="utf-8")
        root_patch = mock.patch.object(policy, "ROOT", self.root)
        requirements_patch = mock.patch.object(policy, "REQUIREMENTS", requirements)
        root_patch.start()
        requirements_patch.start()
        self.addCleanup(root_patch.stop)
        self.addCleanup(requirements_patch.stop)

    @staticmethod
    def staged_packages(command):
        directory = Path(command[command.index("--target") + 1])
        directory.mkdir(parents=True)
        return directory

    def test_concurrent_setup_publishes_one_complete_cache(self):
        installers = threading.Barrier(2)

        def install(command, **_):
            directory = self.staged_packages(command)
            (directory / "example.py").write_text("VALUE = 42\n", encoding="utf-8")
            installers.wait(timeout=5)

        with mock.patch.object(policy.subprocess, "run", side_effect=install) as run:
            with ThreadPoolExecutor(max_workers=2) as executor:
                futures = [executor.submit(policy.policy_packages) for _ in range(2)]
                first, second = [future.result(timeout=15) for future in futures]
            self.assertEqual(run.call_count, 2)
        self.assertEqual(first, second)
        self.assertTrue((first / ".ready").is_file())
        self.assertEqual((first / "example.py").read_text(encoding="utf-8"), "VALUE = 42\n")
        self.assertEqual(list(first.parent.glob("install-*")), [])
        with mock.patch.object(policy.subprocess, "run", side_effect=AssertionError("cache must be reused")):
            self.assertEqual(policy.policy_packages(), first)

    def test_failed_setup_cleans_staging_and_does_not_publish(self):
        def fail(command, **_):
            directory = self.staged_packages(command)
            (directory / "partial.py").write_text("unfinished\n", encoding="utf-8")
            raise subprocess.CalledProcessError(1, command)

        with mock.patch.object(policy.subprocess, "run", side_effect=fail):
            with self.assertRaises(subprocess.CalledProcessError):
                policy.policy_packages()
        self.assertEqual(list(self.root.rglob(".ready")), [])
        self.assertEqual(list(self.root.rglob("install-*")), [])


if __name__ == "__main__":
    unittest.main()
