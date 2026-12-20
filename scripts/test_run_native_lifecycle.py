"""Check the wait and exit conditions of the packaged user-service test step."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

import release
import run_native_lifecycle as runner


class NativeLifecycleTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.log = self.root / "native result.jsonl"
        self.package = json.dumps({"Action": "pass", "Package": release.USERDAEMON})

    def test_writer_outlives_launcher(self):
        # The launcher returns success before a second process closes stdout.
        child = f"import time; time.sleep(.1); print({self.package!r})"
        launcher = ("import os, subprocess, sys\n"
                    "subprocess.Popen([sys.executable, '-c', sys.argv[1]])\n"
                    "os._exit(0)\n")
        result = runner.capture([sys.executable, "-c", launcher, child], self.log)
        self.assertEqual(result, 0)
        self.assertEqual(self.log.read_text(encoding="utf-8"), self.package + "\n")

    def test_exit_zero_without_package_result_is_incomplete(self):
        started = json.dumps({"Action": "run", "Package": release.USERDAEMON, "Test": "TestNativeUserDaemonLifecycle"})
        with self.assertRaisesRegex(ValueError, "userdaemon"):
            runner.capture([sys.executable, "-c", f"print({started!r})"], self.log)
        self.assertEqual(self.log.read_text(encoding="utf-8"), started + "\n")

    def test_exit_failure_survives_a_passing_package(self):
        command = [sys.executable, "-c", f"print({self.package!r}); raise SystemExit(7)"]
        self.assertEqual(runner.capture(command, self.log), 7)

    @unittest.skipUnless(shutil.which("go"), "needs the Go test driver")
    def test_real_go_test_preserves_previous_requirement_and_prior_status(self):
        (self.root / "go.mod").write_text("module github.com/go-extras/goplsd\n\ngo 1.24\n", encoding="utf-8")
        package = self.root / "internal" / "userdaemon"
        package.mkdir(parents=True)
        (package / "example_test.go").write_text('''package userdaemon

import (
    "os"
    "testing"
)

func TestUpgrade(t *testing.T) {
    if os.Getenv("GOPLSD_TEST_PREVIOUS_REQUIRED") != "1" {
        t.Fatal("previous release selection lost")
    }
}
''', encoding="utf-8")
        env = dict(os.environ, GO=shutil.which("go"), GOPROXY="off", GOENV="off",
                   GOWORK="off", GOTOOLCHAIN="local", GOFLAGS="-p=1")
        result = subprocess.run([sys.executable, runner.__file__, self.log, "--prior-status", "9"],
                                cwd=self.root, env=env, timeout=120, capture_output=True, check=False)
        self.assertEqual(result.returncode, 9, result.stderr)
        results, failures = release.test_outcomes([self.log], require_userdaemon=True)
        self.assertEqual(results[(release.USERDAEMON, "TestUpgrade")], ["pass"])
        self.assertFalse(failures)
