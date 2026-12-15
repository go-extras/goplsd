"""Bind standalone restart packages and daemon lifetimes to the measured broker."""

from pathlib import Path
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_navigation
import acceptance_suite
import release
import scale
import scale_indexed_mcp
import scale_request_path
import test_release


EMBEDDED_BUILD = "embedded:github.com/go-extras/golang-tools/gopls@v0.24.0-goplsd.14:go1.27.5:sha256:" + "c" * 64


class EngineSessionTests(unittest.TestCase):
    def test_service_command_must_be_engine_only(self):
        acceptance_navigation.require_engine_command(
            [Path("/bin/goplsd"), "serve", "--runtime-dir", Path("/r"), "--engine", "--share-packages", "--go", "/go"])
        for command in ([Path("/bin/goplsd"), "serve", "--backend", "/gopls", "--backend-manifest", "/m", "--go", "/go"],
                        [Path("/bin/goplsd"), "serve", "--engine", "--backend", "/gopls"],
                        [Path("/bin/goplsd"), "serve", "--engine", "--backend-manifest", "/m"],
                        [Path("/bin/goplsd"), "serve", "--engine"],
                        [Path("/bin/goplsd"), "serve", "--engine", "--share-packages", "--backend=/gopls"],
                        [Path("/bin/goplsd"), "serve", "--engine", "--share-packages", "-share-packages=false"],
                        [Path("/bin/goplsd"), "mcp", "--engine"]):
            with self.subTest(command=command):
                with self.assertRaisesRegex(ValueError, "without --backend"):
                    acceptance_navigation.require_engine_command(command)

    def test_status_must_report_the_embedded_engine_and_no_backend_process(self):
        status = {"backend": EMBEDDED_BUILD,
                  "backendProcesses": {"engine": "embedded", "epoch": 3, "sessions": {"opened": 2, "editors": 0}}}
        check = acceptance_navigation.verify_engine_session(status, [(11, "go"), (12, "compile")])
        self.assertEqual(check, {"engine": "embedded", "backendProcesses": [], "candidateSHA256": "c" * 64})
        port = EMBEDDED_BUILD.replace("v0.24.0-goplsd.14", "v0.25.0-goplsd.1")
        self.assertEqual(acceptance_navigation.embedded_binary(port), "c" * 64)
        for value in (None, "embedded", "embedded-other", EMBEDDED_BUILD[:-1], EMBEDDED_BUILD + "0",
                      EMBEDDED_BUILD.replace(":sha256:", ":process:"), EMBEDDED_BUILD.replace("go-extras", "elsewhere")):
            with self.subTest(identity=value):
                self.assertIsNone(acceptance_navigation.embedded_binary(value))
        for altered in (dict(status, backend="private-gopls"), dict(status, backendProcesses=[{"pid": 9}]),
                        dict(status, backendProcesses={"engine": "native"})):
            with self.subTest(status=altered):
                with self.assertRaisesRegex(ValueError, "did not report its embedded engine"):
                    acceptance_navigation.verify_engine_session(altered, [])
        for name in ("gopls", "gopls.exe"):
            with self.subTest(name=name):
                with self.assertRaisesRegex(ValueError, "started a backend process: " + name.replace(".", r"\.")):
                    acceptance_navigation.verify_engine_session(status, [(11, "go"), (13, name)])

    @unittest.skipUnless(sys.platform in ("linux", "darwin"), "requires Linux or macOS process inventory")
    def test_process_tree_lists_live_descendants(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-engine-tree-") as temporary:
            ready = Path(temporary) / "ready"
            # The child starts a grandchild and reports when it runs.
            script = (f"import pathlib, subprocess, time\n"
                      f"child = subprocess.Popen(['sleep', '30'])\n"
                      f"ready = pathlib.Path({str(ready)!r})\n"
                      f"pending = ready.with_name(ready.name + '.pending')\n"
                      f"pending.write_text(str(child.pid))\n"
                      f"pending.replace(ready)\n"
                      f"child.wait()\n")
            parent = subprocess.Popen([sys.executable, "-c", script])
            try:
                deadline = time.monotonic() + 20
                while not ready.exists() and time.monotonic() < deadline:
                    time.sleep(.05)
                grandchild = int(ready.read_text())
                tree = acceptance_navigation.process_tree(parent.pid)
                self.assertIn((grandchild, "sleep"), tree)
                self.assertNotIn(parent.pid, [pid for pid, _ in tree])
            finally:
                for pid, _ in acceptance_navigation.process_tree(parent.pid):
                    subprocess.run(["kill", str(pid)], check=False)
                parent.wait(timeout=20)

    def test_store_measurements_handle_embedded_status_and_reject_a_native_service(self):
        args = SimpleNamespace(engine=True, timeout=1)
        store = {"pending": 0, "saved": 1}
        status = {"manager": {}, "backendProcesses": {"engine": "embedded", "sessions": {"opened": 0, "editors": 0}},
                  "index": {"storeHits": 1, "artifactStore": store}}
        with patch.object(scale_request_path, "control", return_value=status):
            state = scale_indexed_mcp.service_state(args, None, {})
            self.assertEqual((state["nativeBackends"], state["nativeSessions"], state["storeHits"]), (0, 0, 1))
            self.assertEqual(scale_indexed_mcp.wait_for_saves(args, None, {}), store)
            status["backendProcesses"] = [{"sessions": 1}]
            with self.assertRaisesRegex(ValueError, "embedded engine"):
                scale_indexed_mcp.wait_for_saves(args, None, {})
            args.engine = False
            self.assertEqual(scale_indexed_mcp.service_state(args, None, {})["nativeSessions"], 1)


class EngineArchiveTests(unittest.TestCase):
    """Unpack real format 2 archives from the release fixtures."""

    def test_engine_archive_unpacks_to_the_broker_alone(self):
        fixture = test_release.ReleaseTests("test_engine_bundle_requires_explicit_selection")
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        archive, contents, _ = fixture.engine_bundle("darwin/arm64")
        native, _, _ = fixture.bundle("darwin/arm64", "native.zip")
        root = fixture.root
        oracle_backend = root / "oracle" / "gopls"
        oracle_backend.parent.mkdir()
        oracle_backend.write_bytes(b"oracle gopls")
        oracle_manifest = oracle_backend.with_name("gopls.manifest.json")
        oracle_manifest.write_text("{}", encoding="utf-8")
        go = root / "go"
        go.write_bytes(b"go")

        def candidate(path, **fields):
            return SimpleNamespace(archive=path, sha256=release.digest(path), go="go", **fields)

        def unpack(args, name):
            work = root / name
            work.mkdir()
            with (patch.object(acceptance_suite.scale, "resolve_go", return_value=go),
                  patch.object(acceptance_suite.acceptance_runtime, "observed_system",
                               return_value={"target": "darwin/arm64"})):
                return acceptance_suite.unpack_candidate(args, work)

        engine = dict(engine=True, oracle_backend=oracle_backend, oracle_backend_manifest=oracle_manifest)
        args = candidate(archive, **engine)
        revision, _, _, identity = unpack(args, "engine")
        self.assertEqual(revision, "a" * 40)
        self.assertEqual(args.broker.read_bytes(), contents["bin/goplsd"])
        self.assertEqual(sorted(path.name for path in args.broker.parent.iterdir()), ["goplsd"])
        self.assertEqual((identity["arm"], identity["backendSHA256"]), ("shared-engine", scale.digest(oracle_backend)))
        # Each arm refuses the other arm's package.
        with self.assertRaises(ValueError):
            unpack(candidate(native, **engine), "native-as-engine")
        with self.assertRaises(ValueError):
            unpack(candidate(archive), "engine-as-native")
