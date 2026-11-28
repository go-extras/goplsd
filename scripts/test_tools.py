"""Native process regressions for the pinned-tool command entry point."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parent.parent
FIXTURE_SOURCE = r'''
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func main() {
	if strings.HasPrefix(filepath.Base(os.Args[0]), "qtlint") {
		mark("analyzer")
		command := exec.Command("go", append([]string{"probe"}, os.Args[1:]...)...)
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := command.Run(); err != nil {
			if failure, ok := err.(*exec.ExitError); ok {
				os.Exit(failure.ExitCode())
			}
			fmt.Fprintln(os.Stderr, err)
			os.Exit(98)
		}
		return
	}
	executable, err := os.Executable()
	if err != nil {
		panic(err)
	}
	if len(os.Args) > 1 && os.Args[1] == "env" {
		version := "go1.27.4-fixture"
		if os.Getenv("GOPLSD_TEST_BAD_SDK") == "1" &&
			filepath.Base(filepath.Dir(executable)) == "bin" &&
			os.Getenv("GOTOOLCHAIN") == "local" {
			version = "go1.26.11-fixture"
		}
		json.NewEncoder(os.Stdout).Encode(map[string]string{
			"GOHOSTOS": runtime.GOOS, "GOHOSTARCH": runtime.GOARCH,
			"GOVERSION": version, "GOROOT": os.Getenv("GOPLSD_TEST_SDK"),
		})
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "install" {
		mark("install")
		os.Exit(97)
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		panic(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	json.NewEncoder(os.Stdout).Encode(map[string]any{
		"executable": executable, "args": os.Args[1:], "stdin": string(input), "cwd": cwd,
	})
	fmt.Fprintln(os.Stderr, "fixture compiler stderr")
	os.Exit(23)
}

func mark(name string) {
	if err := os.WriteFile(filepath.Join(os.Getenv("GOPLSD_TEST_MARKERS"), name), []byte("ran"), 0600); err != nil {
		panic(err)
	}
}
'''


class ToolProcessChecks(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        # Compile one stdlib-only fixture, then use native binaries on every OS.
        # Python/shebang or .cmd substitutes would not exercise Go's os/exec.
        compiler = shutil.which(os.environ.get("GO", "go"))
        if compiler is None:
            raise RuntimeError("these process fixtures require an installed Go compiler (set GO)")
        cls.build = tempfile.TemporaryDirectory(prefix="goplsd-tool-fixture-")
        cls.addClassCleanup(cls.build.cleanup)
        build_root = Path(cls.build.name)
        source = build_root / "fixture.go"
        source.write_text(FIXTURE_SOURCE, encoding="utf-8")
        cls.suffix = ".exe" if os.name == "nt" else ""
        cls.fixture = build_root / ("compiler-fixture" + cls.suffix)
        environment = os.environ.copy()
        for key in ("GOOS", "GOARCH", "GOEXPERIMENT"):
            environment.pop(key, None)
        environment.update(
            GOENV="off", GOWORK="off", GOPROXY="off", GOSUMDB="off",
            GOTOOLCHAIN="local", GOFLAGS="", CGO_ENABLED="0",
            GOPATH=str(build_root / "gopath"), GOCACHE=str(build_root / "cache"),
        )
        built = subprocess.run(
            [compiler, "build", "-o", str(cls.fixture), str(source)],
            cwd=build_root, env=environment, capture_output=True, text=True,
            encoding="utf-8", timeout=120, check=False,
        )
        if built.returncode != 0:
            raise RuntimeError(f"cannot build native process fixture:\n{built.stdout}{built.stderr}")
        metadata = subprocess.run(
            [str(cls.fixture), "env", "-json"], capture_output=True, text=True,
            encoding="utf-8", timeout=10, check=True,
        )
        cls.metadata = json.loads(metadata.stdout)
        cls.qtlint_version = next(
            line.split("=", 1)[1]
            for line in (ROOT / "tools/versions.env").read_text(encoding="utf-8").splitlines()
            if line.startswith("QTLINT_VERSION=")
        )

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="goplsd tool processes ")
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name) / "repository with spaces"
        (self.root / "scripts").mkdir(parents=True)
        (self.root / "tools").mkdir()
        shutil.copy2(ROOT / "scripts/tools.py", self.root / "scripts/tools.py")
        shutil.copy2(ROOT / "tools/versions.env", self.root / "tools/versions.env")
        self.sdk = self.root / "effective SDK with spaces ü"
        self.canonical = self.copy_fixture(self.sdk / "bin" / ("go" + self.suffix))
        self.renamed = self.copy_fixture(
            self.root / "versioned entry with spaces" / ("go1.27.4" + self.suffix)
        )
        fallback = self.copy_fixture(self.root / "fallback" / ("go" + self.suffix))
        host = f"{self.metadata['GOHOSTOS']}-{self.metadata['GOHOSTARCH']}"
        self.copy_fixture(
            self.root / ".tools/qtlint" / self.qtlint_version / host /
            self.metadata["GOVERSION"] / ("qtlint" + self.suffix)
        )
        self.markers = self.root / "markers"
        self.markers.mkdir()
        self.environment = os.environ.copy()
        self.environment.update(
            GO=str(self.canonical), PATH=str(fallback.parent),
            GOENV="off", GOWORK="off", GOPROXY="off", GOSUMDB="off", GOTOOLCHAIN="local",
            # Exercise non-UTF-8 Python diagnostics even on UTF-8 hosts.
            PYTHONIOENCODING="cp1252",
            GOPLSD_TEST_SDK=str(self.sdk), GOPLSD_TEST_MARKERS=str(self.markers),
        )
        self.environment.pop("GOPLSD_TEST_BAD_SDK", None)
        self.arguments = ["--literal-flag", "argument with spaces", "", 'quote"value', "backslash\\value", "тест"]

    def copy_fixture(self, target):
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(self.fixture, target)
        return target

    def invoke(self):
        # Preserve bytes across the launcher: text mode rewrites LF on Windows
        # and assumes that Python diagnostics and Go JSON use one encoding.
        return subprocess.run(
            [sys.executable, str(self.root / "scripts/tools.py"), "run", "qtlint", *self.arguments],
            cwd=self.root, env=self.environment, input=b"forwarded input\n",
            capture_output=True, timeout=20, check=False,
        )

    def assert_compiler_forwarded(self, result):
        self.assertEqual(result.returncode, 23, result.stderr)
        self.assertEqual(result.stderr, b"fixture compiler stderr\n")
        reported = json.loads(result.stdout)
        self.assertTrue(os.path.samefile(reported["executable"], self.canonical))
        self.assertEqual(reported["args"], ["probe", *self.arguments])
        self.assertEqual(reported["stdin"], "forwarded input\n")
        self.assertTrue(os.path.samefile(reported["cwd"], self.root))
        self.assertTrue((self.markers / "analyzer").is_file())
        self.assertFalse((self.markers / "install").exists())

    def test_standard_sdk_compiler_preserves_arguments_streams_and_status(self):
        self.assert_compiler_forwarded(self.invoke())

    def test_renamed_compiler_selects_effective_sdk_before_conflicting_path(self):
        self.environment["GO"] = str(self.renamed)
        self.assert_compiler_forwarded(self.invoke())

    def test_mismatched_sdk_is_rejected_before_install_or_analyzer(self):
        self.environment.update(GO=str(self.renamed), GOTOOLCHAIN="auto", GOPLSD_TEST_BAD_SDK="1")
        result = self.invoke()
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn(b"selected Go SDK", result.stderr)
        self.assertIn(b"GOVERSION", result.stderr)
        self.assertEqual(result.stdout, b"")
        self.assertEqual(list(self.markers.iterdir()), [])

    def test_missing_sdk_compiler_is_rejected_before_install_or_analyzer(self):
        self.environment["GO"] = str(self.renamed)
        self.canonical.unlink()
        result = self.invoke()
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn(b"selected Go SDK", result.stderr)
        self.assertEqual(result.stdout, b"")
        self.assertEqual(list(self.markers.iterdir()), [])

    def test_pin_reads_changed_configuration_without_running_go(self):
        pins = self.root / "tools/versions.env"
        lines = pins.read_text(encoding="utf-8").splitlines()
        pins.write_text("\n".join(
            "GOPLS_VERSION=v9.8.7" if line.startswith("GOPLS_VERSION=") else line
            for line in lines
        ) + "\n", encoding="utf-8")
        self.environment["GO"] = str(self.root / "no compiler")
        result = subprocess.run(
            [sys.executable, str(self.root / "scripts/tools.py"), "pin", "gopls"],
            cwd=self.root, env=self.environment, capture_output=True,
            timeout=20, check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.decode("utf-8").splitlines(), ["v9.8.7"])
        self.assertEqual(result.stderr, b"")
        self.assertEqual(list(self.markers.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
