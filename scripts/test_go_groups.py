"""Exercise the service test split with the Go tool's real filter semantics."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("check-go.sh")


@unittest.skipIf(os.name == "nt", "the fixture exercises the Unix cgo lane")
class ServiceGroups(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        (self.root / "scripts").mkdir()
        shutil.copyfile(SCRIPT, self.root / "scripts/check-go.sh")
        (self.root / "go.mod").write_text("module example.test/groups\n\ngo 1.26\n", encoding="utf-8")
        package = self.root / "internal/service"
        package.mkdir(parents=True)
        (package / "groups_test.go").write_text("""package service

import (
    "os"
    "testing"
)

func check(t *testing.T) {
    if os.Getenv("FAIL_AT") == t.Name() { t.Fatal("fixture failure") }
}
func TestNativeSoak(t *testing.T) { t.Fatal("scheduled separately") }
func TestEngineGo(t *testing.T) { check(t) }
func TestEngineCgoInput(t *testing.T) { check(t) }
func TestEngineInlineCgoCompiler(t *testing.T) { check(t) }
""", encoding="utf-8")

    def exercise(self, fail_at=""):
        env = dict(os.environ, GOENV="off", GOWORK="off", GOPROXY="off", GOTOOLCHAIN="local",
                   GOFLAGS="-mod=readonly", FAIL_AT=fail_at)
        result = subprocess.run(
            ["bash", "scripts/check-go.sh", "packaged-service", "./internal/service"],
            cwd=self.root, env=env, timeout=120, capture_output=True, text=True, check=False,
        )
        events = [json.loads(line) for line in result.stdout.splitlines()]
        self.assertEqual(result.returncode == 0, not fail_at, result.stderr + result.stdout)
        self.assertEqual([row["Test"] for row in events if row.get("Test") and row["Action"] == "fail"],
                         [fail_at] if fail_at else [])
        return [row["Test"] for row in events if row["Action"] == "run"]

    def test_runs_each_group_once_and_leaves_the_soak_separate(self):
        self.assertEqual(self.exercise(), ["TestEngineGo", "TestEngineCgoInput", "TestEngineInlineCgoCompiler"])

    def test_failure_in_either_group_is_fatal(self):
        for name in ("TestEngineGo", "TestEngineCgoInput"):
            with self.subTest(name=name):
                self.exercise(name)
