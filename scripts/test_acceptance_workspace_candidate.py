"""Standalone archive and process checks shared by the four workspace scenarios."""

import io
import os
import sys
import tempfile
import unittest
from contextlib import redirect_stderr
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import acceptance_etcd as etcd
import acceptance_kubernetes as kubernetes
import acceptance_navigation as navigation
import acceptance_ptah as ptah
import acceptance_restart as restart
import acceptance_runtime as runtime
import acceptance_x_tools as tools
import scale
import scale_request_path
import test_acceptance_profile_candidate as profiles

DRIVERS = (kubernetes, tools, ptah, etcd)


def arguments(driver, folder, options, *, calibration=False):
    args = ["--prepared", str(folder), "--output", str(folder / "result.json"), *options]
    if driver is tools:
        args += ["--scope", "tools=scope.json"]
        return args + (["--calibrate", "--budget", str(folder / "budget")] if calibration
                       else ["--log-dir", str(folder / "logs")])
    args += ["--scope", "scope.json", "--oracle", "oracle.json"]
    if driver is ptah:
        args += ["--provider-sdk-scope", "sdk.json", "--sqlsyntax-scope", "syntax.json"]
    if driver is etcd and calibration:
        args += ["--calibrate", "--budget-output", str(folder / "budget")]
    return args


class WorkspaceCandidateTests(profiles.ArchiveFixture):
    def test_workspace_flags_and_inputs(self):
        for driver in DRIVERS:
            with self.subTest(driver=driver.__name__), redirect_stderr(io.StringIO()):
                self.assertFalse(driver.parse_args(arguments(driver, self.root, self.native)).engine)
                self.assertTrue(driver.parse_args(arguments(driver, self.root, self.engine)).engine)
                for invalid in (self.native + self.engine, self.engine[:-2], self.engine[1:],
                                self.engine + ["--backend", sys.executable]):
                    with self.assertRaises(SystemExit):
                        driver.parse_args(arguments(driver, self.root, invalid))
                for path in (self.sdk, self.oracle, self.provenance, self.archive, Path("scope.json")):
                    with self.assertRaises(SystemExit):
                        driver.parse_args(arguments(driver, self.root, self.engine) + ["--output", str(path)])

    def test_report_cannot_overwrite_the_archive_through_another_name(self):
        alias = self.root / "archive-link.json"
        alias.hardlink_to(self.archive)
        for driver in DRIVERS:
            with self.subTest(driver=driver.__name__), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                driver.parse_args(arguments(driver, self.root, self.engine) + ["--output", str(alias)])

    def test_workspace_broker_and_oracle_are_bound_separately(self):
        for driver in DRIVERS:
            with self.subTest(driver=driver.__name__), tempfile.TemporaryDirectory() as work:
                args = driver.parse_args(arguments(driver, self.root, self.engine))
                result = {}
                with restart.workspace_candidate(args, Path(work), result):
                    self.assertEqual(list(args.broker.parent.iterdir()), [args.broker])
                    self.assertEqual(result["arm"], "shared-engine")
                    self.assertEqual(args.backend, self.oracle)
                    self.assertEqual(args.manifest, self.provenance.resolve())
                    self.assertEqual(result["archiveSHA256"], self.sha)
                    self.assertEqual(result["backendSHA256"], scale.digest(self.oracle))
                    self.assertEqual(result["sdkSHA256"], scale.digest(self.sdk))
                    self.assertEqual(args.candidate_sha256, self.manifest["files"]["bin/goplsd"]["sha256"])
                    self.assertEqual(result["candidateSHA256"], scale.digest(args.broker))
                    self.assertIs(args.engine_checks, result["engineChecks"])

    def test_modified_input_blocks_calibration(self):
        for driver in (tools, etcd):
            with self.subTest(driver=driver.__name__), tempfile.TemporaryDirectory() as work:
                args = driver.parse_args(arguments(driver, self.root, self.engine, calibration=True))
                with self.assertRaisesRegex(restart.Blocked, "candidateSHA256"):
                    with restart.workspace_candidate(args, Path(work), {}):
                        args.broker.write_bytes(b"replacement")

    def test_both_ends_of_each_lifetime_must_match(self):
        args = SimpleNamespace(engine=True, candidate_sha256="a" * 64, engine_checks=[])
        command = ["goplsd", "serve", "--engine", "--share-packages"]
        daemon = SimpleNamespace(args=command, pid=123)
        backend = "embedded:" + navigation.fork.FORK + "@v0.25.0-goplsd.12:go1.27.5:sha256:"
        good = {"backend": backend + "a" * 64, "backendProcesses": {"engine": "embedded"}}
        bad = dict(good, backend=backend + "b" * 64)
        for replies, children, extra in (
            ([bad, good], [[], []], []), ([good, bad], [[], []], []),
            ([good, good], [[], [(42, "gopls")]], []), ([good, good], [[], []], ["--backend=elsewhere"]),
        ):
            daemon.args = command + extra
            with self.subTest(children=children, extra=extra), patch.object(
                    scale_request_path, "control", side_effect=replies), patch.object(
                    navigation, "process_tree", side_effect=children), self.assertRaises(navigation.CandidateFailure):
                with navigation.engine_lifetime(args, daemon, self.root, {}, "live"):
                    pass

    def test_x_tools_requires_the_selected_fallback(self):
        expected = {"a": {"references": []}, "b": {"references": []}}
        singles = {key: dict(value, kind="ok", engine="shared-index") for key, value in expected.items()}
        singles["b"].update(engine=navigation.EMBEDDED_ENGINE, coverage="native-workspace")
        for embedded, want in ((True, "PASS"), (False, "FAIL")):
            self.assertEqual(tools.hybrid_verdict(singles, {"b"}, expected, embedded=embedded)[0], want)
        singles["b"]["coverage"] = "partial"
        self.assertEqual(tools.hybrid_verdict(singles, {"b"}, expected, embedded=True)[0], "FAIL")


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class PackagedWorkspaceTests(unittest.TestCase):
    @staticmethod
    def archive_options():
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"]).resolve(strict=True)
        oracle = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
        return ["--engine", "--archive", str(archive), "--sha256", scale.digest(archive),
                "--oracle-backend", str(oracle), "--oracle-backend-manifest", str(oracle) + ".manifest.json",
                "--go", os.environ.get("GO", "go")]

    def test_edit_session_rechecks_the_archive_and_the_saved_definition(self):
        import scale_indexed_mcp

        with tempfile.TemporaryDirectory() as work:
            folder, result = Path(work).resolve(), {}
            args = kubernetes.parse_args(arguments(kubernetes, folder, self.archive_options()))
            args.mode, args.frontend = "wall", "indexed"
            with restart.workspace_candidate(args, folder, result), runtime.Trace() as trace:
                env = scale.environment(folder, args.go, offline=True)
                goos, goarch = scale.run(args.go, "env", "GOOS", "GOARCH", env=env).splitlines()
                env.update(GOOS=goos, GOARCH=goarch, GOWORK="off", GOFLAGS="-mod=readonly")
                root = scale_request_path.create_module(folder / "workspace", "First")
                probe = root / "probe.go"
                original = probe.read_text(encoding="utf-8") + "var _ = FirstProbe()\n"
                probe.write_text(original, encoding="utf-8")
                scale.git(root, "init", "-q", env=env)
                scale.git(root, "add", "go.mod", probe.name, env=env)
                profile = {"indexTests": False, "tags": []}
                with navigation.product_session(args, profile, env, root, trace) as (peer, _):
                    versions = []
                    for line, source in enumerate((original, "\n" + original), 1):
                        if line == 2:
                            probe.write_text(source, encoding="utf-8")
                        client = scale_indexed_mcp.IndexedMCP(peer, root, scale_indexed_mcp.INDEXED)
                        response = client.call("goplsd_index_definition",
                                               {"uri": probe.as_uri(), "byteOffset": source.rindex("FirstProbe")})
                        versions.append(client.identity)
                        location, = response["locations"]
                        self.assertEqual(location["uri"], probe.as_uri())
                        self.assertEqual(location["range"]["start"]["line"], line)
                self.assertEqual(versions[0]["contextId"], versions[1]["contextId"])
                self.assertNotEqual(versions[0]["generation"], versions[1]["generation"])
            self.assertEqual([(row["service"], row["phase"]) for row in result["engineChecks"]],
                             [("navigation", "start"), ("navigation", "finish")])

    def test_each_driver_serves_the_isolated_engine_and_restarts(self):
        options = self.archive_options()
        for driver in DRIVERS:
            with self.subTest(driver=driver.__name__), tempfile.TemporaryDirectory() as work:
                root = Path(work).resolve()
                args = driver.parse_args(arguments(driver, root, options))
                result = {}
                args.mode, args.extended, args.log_dir = "wall", False, root / "logs"
                args.log_dir.mkdir()
                store = root / "store"
                store.mkdir(mode=0o700)
                with restart.workspace_candidate(args, root, result), restart.owned_runtime() as directory:
                    for label in ("first", "restart"):
                        with runtime.Trace() as trace:
                            env = dict(os.environ)
                            if driver is kubernetes:
                                service = driver.daemon(args, directory, env, trace, label, {})
                            elif driver is tools:
                                service = driver.service(args, directory, env, label, trace, store)
                            elif driver is ptah:
                                service = driver.running_service(args, directory, env, store, trace)
                            else:
                                service = driver.lifetime(args, directory, env, store, label)
                            with service:
                                pass
                self.assertEqual([row["phase"] for row in result["engineChecks"]], ["start", "finish"] * 2)
                for check in result["engineChecks"]:
                    self.assertEqual(check["candidateSHA256"], result["candidateSHA256"])
                    self.assertEqual(check["backendProcesses"], [])


if __name__ == "__main__":
    unittest.main()
