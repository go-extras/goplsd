"""Tests for the shared-engine arm of the acceptance campaign (#341)."""

from contextlib import redirect_stderr
from datetime import datetime, timedelta, timezone
import errno
import io
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

import acceptance_cell
import acceptance_control
import acceptance_navigation
import acceptance_suite
import acceptance_verdict
import release
import scale
import scale_indexed_mcp
import scale_request_path
import shared_index_oracle as oracle
import test_release


ADMITTED = {"indexedRefusals": {}, "hybridRefusals": {}}
NATIVE_ONLY = {"indexedAdmission": "unsupported_index_profile"}
EMBEDDED_BUILD = "embedded:github.com/go-extras/golang-tools/gopls@v0.24.0-goplsd.14:go1.27.5:sha256:" + "c" * 64


class ExpectedEngineTests(unittest.TestCase):
    def test_default_arm_keeps_the_backend_labels(self):
        for frontend, engine in (("indexed", "shared-index"), ("hybrid", "shared-index"),
                                 ("lsp", "native-gopls"), ("native", "native-gopls")):
            with self.subTest(frontend=frontend):
                probes = acceptance_suite.expected_probes(["q"], frontend, ADMITTED)
                self.assertEqual(probes["q"], {"outcome": "ACCEPT", "engine": engine})
        hybrid = acceptance_suite.expected_probes(["q"], "hybrid", NATIVE_ONLY)
        self.assertEqual(hybrid["q"], {"outcome": "NATIVE_ONLY", "engine": "native-gopls"})

    def test_engine_arm_expects_the_embedded_engine_outside_the_index(self):
        for frontend, engine in (("indexed", "shared-index"), ("hybrid", "shared-index"),
                                 ("lsp", "goplsd-engine"), ("native", "goplsd-engine")):
            with self.subTest(frontend=frontend):
                probes = acceptance_suite.expected_probes(["q"], frontend, ADMITTED, True)
                self.assertEqual(probes["q"], {"outcome": "ACCEPT", "engine": engine})
        for frontend in ("lsp", "hybrid"):
            probes = acceptance_suite.expected_probes(["q"], frontend, NATIVE_ONLY, True)
            self.assertEqual(probes["q"], {"outcome": "NATIVE_ONLY", "engine": "goplsd-engine"})
        refused = acceptance_suite.expected_probes(["q"], "indexed", NATIVE_ONLY, True)
        self.assertEqual(refused, {"profile-admission": {"outcome": "REFUSE", "errorCode": "unsupported_index_profile"}})

    def test_native_only_probe_counts_follow_the_expected_engine(self):
        def counts(want, engine):
            result = {"outcome": "ACCEPTED", "oracleMatch": True, "answerCount": 1, "engine": engine, "fallback": False}
            return acceptance_verdict.probe_counts({"q": want}, {"q": result})

        native = {"outcome": "NATIVE_ONLY", "engine": "native-gopls"}
        embedded = {"outcome": "NATIVE_ONLY", "engine": "goplsd-engine"}
        self.assertEqual(counts(native, "native-gopls")["accepted"], 1)
        self.assertEqual(counts(native, "goplsd-engine")["failed"], 1)
        self.assertEqual(counts(embedded, "goplsd-engine")["accepted"], 1)
        self.assertEqual(counts(embedded, "native-gopls")["failed"], 1)
        self.assertEqual(counts(dict(embedded, engine="shared-index"), "shared-index")["failed"], 1)
        self.assertEqual(counts(dict(embedded, engine=None), None)["failed"], 1)
        # A frozen cell without an engine field keeps the native requirement.
        self.assertEqual(counts({"outcome": "NATIVE_ONLY"}, "goplsd-engine")["failed"], 1)

    def test_native_catalog_probe_names_the_candidate_engine(self):
        result = {"check": "tool-catalog", "toolCatalog": [{"name": "go_search"}]}
        self.assertEqual(acceptance_cell.observed_probes(result, {})["tool-catalog"]["engine"], "native-gopls")
        self.assertEqual(acceptance_cell.observed_probes(result, {}, True)["tool-catalog"]["engine"], "goplsd-engine")


class EngineContextTests(unittest.TestCase):
    profile = {"target": "darwin/arm64", "cgo": True, "tags": [], "indexTests": True, "hybridIndexAvailable": False}
    evidence = {"engine": "goplsd-engine", "coverage": "native-workspace", "profileKey": "engine-profile",
                "identity": {"contextId": "engine-context", "backendEpoch": 1, "generation": 1},
                "scope": {"goos": "darwin", "goarch": "arm64", "cgoEnabled": True, "savedFiles": True,
                          "testScope": "native-workspace", "buildTags": None}}

    def test_native_workspace_hybrid_answers_name_the_engine_of_the_arm(self):
        acceptance_navigation.verify_navigation_context(self.profile, "hybrid", self.evidence, "goplsd-engine")
        native = dict(self.evidence, engine="native-gopls")
        acceptance_navigation.verify_navigation_context(self.profile, "hybrid", native)
        for observed, fallback in ((native, "goplsd-engine"), (self.evidence, "native-gopls"),
                                   (dict(self.evidence, coverage=None), "goplsd-engine")):
            with self.subTest(engine=observed["engine"], fallback=fallback):
                with self.assertRaisesRegex(ValueError, "different engine or coverage"):
                    acceptance_navigation.verify_navigation_context(self.profile, "hybrid", observed, fallback)

    def test_reducer_requires_matching_engine_for_catalog_and_hybrid(self):
        checkout = {"beforeSHA256": "a" * 64, "afterSHA256": "a" * 64}
        answers = {"q": {"definition": [["checkout", "a.go", 2, 4]]}}
        native = {"checkouts": {"source": checkout}, "answers": answers}
        identity = {"corpus": "fixture", "target": "darwin/arm64", "arm": "shared-engine", "candidateSHA256": "c" * 64}
        for frontend, check in (("native", "tool-catalog"), ("hybrid", "navigation")):
            with self.subTest(frontend=frontend), patch.object(acceptance_navigation, "verify_mcp_catalog"):
                cell = {"id": "test", "identity": identity, "frontend": frontend, "probes": {"q": {}}}
                replay = {"arm": "shared-engine", "check": check, "corpus": identity["corpus"],
                          "analysisTarget": identity["target"], "differences": {}, "checkout": checkout,
                          "runtime": {"engineCheck": {"engine": "embedded", "backendProcesses": [],
                                                     "admission": "accepted", "candidateSHA256": "c" * 64}},
                          "context": self.evidence, "answers": answers, "refusals": {}, "toolCatalog": [{"name": "go_search"}]}
                record = {"probes": acceptance_cell.observed_probes(replay, native, True)}
                acceptance_suite.verify_passing_replay(replay, native, cell, record, profile=self.profile)
                with self.assertRaisesRegex(ValueError, "embedded engine check"):
                    acceptance_suite.verify_passing_replay(dict(replay, runtime={}), native, cell, record, profile=self.profile)
                replay["runtime"]["engineCheck"]["candidateSHA256"] = "d" * 64
                with self.assertRaisesRegex(ValueError, "embedded engine check"):
                    acceptance_suite.verify_passing_replay(replay, native, cell, record, profile=self.profile)
                del replay["arm"]
                with self.assertRaisesRegex(ValueError, "different engine arm"):
                    acceptance_suite.verify_passing_replay(replay, native, cell, record, profile=self.profile)

    def test_refusal_counts_fallback_to_either_workspace_engine(self):
        import scale_indexed_mcp

        with tempfile.TemporaryDirectory(prefix="acceptance-engine-refusal-") as temporary:
            root = Path(temporary).resolve()
            (root / "app.go").write_text("package app\n\nvar Value = 1\n", encoding="utf-8")
            spec = {"id": "outside", "file": "app.go", "anchor": "var Value", "token": "Value",
                    "scope": "dependency", "operations": ["definition"]}
            # A permission_denied probe starts in a selected file and points outside the scope.
            scope = SimpleNamespace(identify=lambda path: ("checkout", "app.go"))
            profile = {"hybridRefusals": {"outside": "permission_denied"}}
            reply = {"isError": False, "structuredContent": {"engine": "goplsd-engine", "locations": [{}]},
                     "_meta": {scale_indexed_mcp.ERROR_META: {}}}
            peer = SimpleNamespace(call=lambda *args: reply)
            trace = SimpleNamespace(call=lambda kind, function, *args, probe=None: function(*args))
            with patch.object(acceptance_navigation.oracle, "query_point", return_value=(20, None)):
                for route, expected in (("goplsd-engine", True), ("native-gopls", True), ("shared-index", False)):
                    with self.subTest(route=route):
                        reply["structuredContent"]["engine"] = route
                        observed = acceptance_navigation.navigation_refusals(
                            peer, scope, {("checkout", "app.go")}, root, [spec], profile, "hybrid", trace)
                        self.assertIs(observed["outside"]["fallback"], expected)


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
        self.assertTrue(acceptance_navigation.checked_engine({"engineCheck": check}, "c" * 64))
        self.assertFalse(acceptance_navigation.checked_engine({"engineCheck": check}, "d" * 64))
        self.assertFalse(acceptance_navigation.checked_engine({"engineCheck": check}, None))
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

    @unittest.skipUnless(sys.platform in ("darwin", "linux"), "the live campaign runs on macOS and Linux")
    def test_process_tree_lists_live_descendants(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-engine-tree-") as temporary:
            ready = Path(temporary) / "ready"
            # Let the parent reap its own child even if enumeration fails.
            script = """
import pathlib, subprocess, sys
ready = pathlib.Path(sys.argv[1])
with subprocess.Popen(["sleep", "30"]) as child:
    try:
        temporary = ready.with_suffix(".tmp")
        temporary.write_text(str(child.pid))
        temporary.replace(ready)
        sys.stdin.read()
    finally:
        child.terminate()
"""
            with subprocess.Popen([sys.executable, "-c", script, str(ready)], stdin=subprocess.PIPE) as parent:
                deadline = time.monotonic() + 20
                while not ready.exists() and parent.poll() is None and time.monotonic() < deadline:
                    time.sleep(.05)
                self.assertTrue(ready.is_file(), "the test child did not report its PID")
                grandchild = int(ready.read_text())
                tree = acceptance_navigation.process_tree(parent.pid)
                self.assertIn((grandchild, "sleep"), tree)
                self.assertNotIn(parent.pid, [pid for pid, _ in tree])
            self.assertEqual(parent.returncode, 0)


class EnginePackageTests(unittest.TestCase):
    plan = {"candidateRevision": "b" * 40}
    identity = {"archiveSHA256": "a" * 64, "host": "darwin/arm64", "arm": "shared-engine"}
    tools = {"backendSHA256": "d" * 64, "sdkSHA256": "e" * 64}

    def args(self, engine):
        return SimpleNamespace(archive=Path("fixture.zip"), broker=Path("goplsd"), backend=Path("oracle-gopls"),
                               backend_manifest=Path("oracle-gopls.manifest.json"), engine=engine)

    def manifest(self, **fields):
        return dict({"goos": "darwin", "goarch": "arm64", "dirty": False, "revision": self.plan["candidateRevision"],
                     "files": {"bin/goplsd": {"sha256": "c" * 64}}}, **fields)

    def test_engine_package_binds_only_the_broker(self):
        with (patch.object(acceptance_cell.release, "verify_archive", return_value=self.manifest()) as verify,
              patch.object(acceptance_cell.scale, "digest", return_value="c" * 64),
              patch.object(acceptance_navigation, "native_tools", return_value=self.tools) as tools):
            self.assertEqual(acceptance_cell.package_identity(self.args(True), self.plan, self.identity, Path("go")),
                             dict(self.tools, candidateSHA256="c" * 64))
            verify.assert_called_once_with(Path("fixture.zip"), "a" * 64, engine=True)
            tools.assert_called_once_with(Path("go"), Path("oracle-gopls"), Path("oracle-gopls.manifest.json"))
            for field, value in (("revision", "0" * 40), ("files", {"bin/goplsd": {"sha256": "0" * 64}}), ("dirty", True)):
                with self.subTest(field=field):
                    verify.return_value = self.manifest(**{field: value})
                    with self.assertRaisesRegex(ValueError, "differ from the pinned native package"):
                        acceptance_cell.package_identity(self.args(True), self.plan, self.identity, Path("go"))
            verify.return_value = self.manifest()
            with self.assertRaisesRegex(ValueError, "candidate arm"):
                acceptance_cell.package_identity(self.args(False), self.plan, self.identity, Path("go"))

    def test_replay_invocation_adds_the_engine_flag_only_for_the_arm(self):
        args = SimpleNamespace(frontend="hybrid", prepared=Path("p"), scope=Path("s"), oracle=Path("o"), broker=Path("b"),
                               backend=Path("g"), backend_manifest=Path("m"), timeout=30, raw=Path("r"))
        native = acceptance_cell.replay_invocation(args, Path("go"))
        self.assertNotIn("--engine", native)
        self.assertEqual(native[:3], ["campaign-replay", "--frontend", "hybrid"])
        args.engine = True
        engine = acceptance_cell.replay_invocation(args, Path("go"), 2.0)
        self.assertEqual(engine, [*native, "--max-reference-load1", "2.0", "--engine"])

    def test_unpacked_engine_candidate_runs_alone_and_names_the_oracle_backend(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-engine-unpack-") as temporary:
            root = Path(temporary).resolve()
            work = root / "work"
            work.mkdir()
            oracle_backend = root / "oracle" / "gopls"
            oracle_backend.parent.mkdir()
            oracle_backend.write_bytes(b"oracle gopls")
            manifest_path = oracle_backend.with_name("gopls.manifest.json")
            manifest_path.write_text("{}", encoding="utf-8")
            broker = b"engine broker"

            extracted = []

            def extract(archive, sha256, destination, *, engine=False):
                extracted.append(engine)
                (destination / "bin").mkdir(parents=True)
                (destination / "bin" / "goplsd").write_bytes(broker)
                (destination / "bin" / "gopls").write_bytes(b"packaged gopls")

            import hashlib
            manifest = self.manifest(files={"bin/goplsd": {"sha256": hashlib.sha256(broker).hexdigest()}})
            args = SimpleNamespace(archive=root / "candidate.zip", sha256="a" * 64, go="go", engine=True,
                                   oracle_backend=oracle_backend, oracle_backend_manifest=manifest_path)
            go = root / "go"
            go.write_bytes(b"go")
            with (patch.object(acceptance_cell.release, "verify_archive", return_value=manifest),
                  patch.object(acceptance_suite.release, "extract_archive", extract),
                  patch.object(acceptance_suite.scale, "resolve_go", return_value=go),
                  patch.object(acceptance_suite.acceptance_runtime, "observed_system", return_value={"target": "darwin/arm64"})):
                revision, _, _, archive = acceptance_suite.unpack_candidate(args, work)
            self.assertEqual(revision, self.plan["candidateRevision"])
            self.assertEqual(extracted, [True])
            self.assertEqual(args.broker, work / "engine" / "goplsd")
            self.assertEqual(sorted(path.name for path in args.broker.parent.iterdir()), ["goplsd"])
            self.assertEqual((args.backend, args.backend_manifest), (oracle_backend, manifest_path))
            self.assertEqual(archive, {"host": "darwin/arm64", "archiveSHA256": "a" * 64,
                                       "candidateSHA256": hashlib.sha256(broker).hexdigest(),
                                       "backendSHA256": scale.digest(oracle_backend), "sdkSHA256": scale.digest(go),
                                       "arm": "shared-engine"})

            args.broker = None
            manifest["files"]["bin/goplsd"]["sha256"] = "0" * 64
            with (patch.object(acceptance_cell.release, "verify_archive", return_value=manifest),
                  patch.object(acceptance_suite.release, "extract_archive", extract),
                  patch.object(acceptance_suite.scale, "resolve_go", return_value=go),
                  patch.object(acceptance_suite.acceptance_runtime, "observed_system", return_value={"target": "darwin/arm64"}),
                  self.assertRaisesRegex(ValueError, "differs from its manifest")):
                acceptance_suite.unpack_candidate(args, root / "second")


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
        with patch.object(acceptance_navigation, "native_tools",
                          return_value={"backendSHA256": scale.digest(oracle_backend), "sdkSHA256": scale.digest(go)}):
            bound = acceptance_cell.package_identity(
                SimpleNamespace(archive=archive, broker=args.broker, backend=oracle_backend,
                                backend_manifest=oracle_manifest, engine=True),
                {"candidateRevision": revision}, {"archiveSHA256": args.sha256, "host": "darwin/arm64", "arm": "shared-engine"}, go)
        self.assertEqual(bound["candidateSHA256"], identity["candidateSHA256"])
        # Each arm refuses the other arm's package.
        with self.assertRaises(ValueError):
            acceptance_cell.package_identity(
                SimpleNamespace(archive=native, broker=args.broker, backend=oracle_backend,
                                backend_manifest=oracle_manifest, engine=True),
                {"candidateRevision": revision}, dict(identity, archiveSHA256=release.digest(native)), go)
        with self.assertRaises(ValueError):
            unpack(candidate(native, **engine), "native-as-engine")
        with self.assertRaises(ValueError):
            unpack(candidate(archive), "engine-as-native")

    def test_host_runs_each_corpus_with_the_isolated_engine_and_rejects_substitutions(self):
        fixture = test_release.ReleaseTests("test_engine_bundle_requires_explicit_selection")
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        archive, _, manifest = fixture.engine_bundle("darwin/arm64")
        digest = release.digest(archive)
        broker = manifest["files"]["bin/goplsd"]["sha256"]
        root = fixture.root
        backend, provenance = root / "oracle-gopls", root / "oracle-manifest.json"
        backend.write_bytes(b"private gopls")
        provenance.write_bytes(b"{}")
        options = ["--engine", "--oracle-backend", str(backend.absolute()),
                   "--oracle-backend-manifest", str(provenance.resolve())]
        catalog, output = root / "profiles.json", root / "out"
        go = root / "go"
        go.write_bytes(b"selected SDK")
        substitutions = {"valid": {}, "native": {"arm": None}, "broker": {"candidateSHA256": "a" * 64},
                         "oracle": {"backendSHA256": "b" * 64}, "sdk": {"sdkSHA256": "d" * 64}}
        scale.dump(catalog, {"corpora": {name: {} for name in substitutions}})

        def run(command):
            self.assertEqual(command[2], "campaign-suite")
            self.assertEqual(command[command.index("--go") + 1], str(go))
            index = command.index("--engine")
            self.assertEqual(command[index:index + len(options)], options)
            corpus = command[command.index("--corpus") + 1]
            directory = Path(command[command.index("--output") + 1])
            directory.mkdir()
            report = {"arm": "shared-engine", "selection": "corpus", "host": "darwin/arm64", "status": "PASS",
                      "corpus": corpus, "candidateRevision": manifest["revision"], "archiveSHA256": digest,
                      "candidateSHA256": broker, "backendSHA256": scale.digest(backend), "sdkSHA256": scale.digest(go)}
            report.update(substitutions[corpus])
            scale.dump(directory / "report.json", report)
            return SimpleNamespace(returncode=0)

        base = ["--archive", str(archive), "--sha256", digest, "--revision", manifest["revision"]]
        with (patch.object(acceptance_suite.acceptance_profiles, "PROFILES", catalog),
              patch.object(acceptance_suite.acceptance_runtime, "host_target", return_value="darwin/arm64"),
              patch.object(scale, "resolve_go", return_value=go) as resolve,
              patch.object(acceptance_suite.subprocess, "run", side_effect=run) as child):
            self.assertEqual(acceptance_suite.host_run([*base, "--output", str(root / "native")]), 1)
            child.assert_not_called()
            self.assertEqual(acceptance_suite.host_run([*base, "--output", str(output), *options]), 1)
            resolve.assert_called_once()
        result = acceptance_suite.acceptance_profiles.load(output / "host-run.json")
        self.assertEqual(result["arm"], "shared-engine")
        self.assertEqual(result["sdkSHA256"], scale.digest(go))
        self.assertEqual(result["status"], "BLOCKED")
        self.assertEqual(child.call_count, len(substitutions))
        for name, row in result["corpora"].items():
            self.assertEqual(row["status"], "PASS" if name == "valid" else "BLOCKED")


class EngineSuiteTests(unittest.TestCase):
    def test_host_report_requires_one_explicit_arm_across_hosts_and_corpora(self):
        revision = "a" * 40
        profiles = ["one/main", "two/main"]
        reports = [{"host": host, "corpus": name, "selection": "corpus", "candidateRevision": revision,
                    "archiveSHA256": "a" * 64, "candidateSHA256": "b" * 64, "backendSHA256": "c" * 64,
                    "sdkSHA256": "d" * 64, "arm": "shared-engine",
                    "cells": {f"{name}/main/{frontend}": {"status": "PASS"} for frontend in acceptance_suite.FRONTENDS}}
                   for host in acceptance_suite.CAMPAIGN_HOSTS for name in ("one", "two")]

        def combine(engine):
            return acceptance_suite.combine(revision, profiles, reports, {}, engine=engine)

        summary = combine(True)
        self.assertEqual(summary["status"], "PASS")
        self.assertEqual(summary["arm"], "shared-engine")
        self.assertNotEqual(summary["scope"], "native host semantic matrix")
        for host in summary["hosts"].values():
            for key in ("candidateSHA256", "backendSHA256", "sdkSHA256"):
                self.assertEqual(host[key], reports[0][key])
        self.assertEqual(combine(False)["status"], "BLOCKED")
        del reports[0]["arm"]
        self.assertEqual(combine(True)["status"], "BLOCKED")
        del reports[1]["arm"]
        for engine in (True, False):
            self.assertEqual(combine(engine)["status"], "BLOCKED")

    def test_control_uses_the_selected_arm_without_passing_the_oracle_to_the_engine(self):
        def run(args, work, result):
            candidate = acceptance_control.indexed_candidate(args, Path("go"), artifact_store=work)
            self.assertEqual(candidate.engine, engine)
            self.assertEqual(candidate.artifact_store, work)
            self.assertEqual(args.backend, root / "oracle")
            self.assertEqual(args.backend_manifest, root / "manifest")
            self.assertEqual(result.get("arm"), "shared-engine" if engine else None)
            if engine:
                self.assertFalse(hasattr(candidate, "backend") or hasattr(candidate, "manifest"))
            else:
                self.assertEqual((candidate.backend, candidate.manifest), (args.backend, args.backend_manifest))
            result.update(status="FAIL", reason="broken input was accepted")

        for engine in (False, True):
            with self.subTest(engine=engine), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary).resolve()
                args = SimpleNamespace(backend=root / "oracle", backend_manifest=root / "manifest", broker=root / "broker",
                                       output=root, timeout=30, warm_repeats=0, sources=None, calibrate=False, engine=engine)
                args.broker.write_bytes(b"fixture broker")
                with patch.object(acceptance_control, "run", side_effect=run) as replay:
                    summary = acceptance_suite.run_controls(args, root / "go", root, ["x-tools-current/tools"])
                replay.assert_called_once()
                self.assertEqual(summary["x-tools-analysis-type-error"]["status"], "FAIL")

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

    def test_refused_initialize_still_checks_the_engine_and_its_children(self):
        from contextlib import nullcontext

        root = Path("/fixture")
        home = tempfile.TemporaryDirectory()
        self.addCleanup(home.cleanup)
        env = {"GOOS": "darwin", "GOARCH": "arm64", "CGO_ENABLED": "0", "GOWORK": "off", "GOFLAGS": "-mod=readonly", "HOME": home.name}
        candidate = SimpleNamespace(broker=root / "broker", frontend="indexed", engine=True, timeout=1,
                                    candidate_sha256="c" * 64, engine_checks=[])
        daemon = SimpleNamespace(args=[candidate.broker, "serve", "--engine", "--share-packages"], pid=123)
        status = {"backend": EMBEDDED_BUILD, "backendProcesses": {"engine": "embedded"}}
        spec = {"indexTests": True, "tags": [], "indexedAdmission": "unsupported_index_profile"}
        for children in ([], [(124, "gopls")]):
            trace = acceptance_suite.acceptance_runtime.Trace()
            trace.memory_kind = None
            with (self.subTest(children=children), trace, tempfile.TemporaryFile() as pipe,
                  patch.object(scale_request_path, "serve", return_value=nullcontext(daemon)),
                  patch.object(scale_request_path, "control", return_value=status),
                  patch.object(scale, "process", return_value=nullcontext(SimpleNamespace(stdout=pipe, stdin=pipe))),
                  patch.object(scale, "Peer") as peer, patch.object(acceptance_navigation, "process_tree", return_value=children)):
                peer.return_value.initialize.side_effect = scale.RPCError("initialize", -1, {"code": spec["indexedAdmission"]})
                if children:
                    with self.assertRaisesRegex(ValueError, "backend process"):
                        acceptance_navigation.product_answers(candidate, spec, env, None, None, root, [], trace)
                else:
                    *_, refusals = acceptance_navigation.product_answers(candidate, spec, env, None, None, root, [], trace)
                    self.assertEqual(refusals["profile-admission"]["errorCode"], spec["indexedAdmission"])
                    self.assertTrue(acceptance_navigation.checked_engine(trace.record(), "c" * 64, "refused"))
                    self.assertFalse(acceptance_navigation.checked_engine(trace.record(), "d" * 64, "refused"))

    def test_engine_performance_plan_pins_the_oracle_even_for_recovery_alone(self):
        fixture = test_release.ReleaseTests("test_engine_bundle_requires_explicit_selection")
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        archive, _, _ = fixture.engine_bundle("darwin/arm64")
        root = fixture.root.resolve()
        profile = "x-tools-current/tools"
        name = "x-tools-analysis-type-error"
        oracle, manifest, go = (root / file for file in ("gopls", "gopls.manifest.json", "go"))
        for path in (oracle, manifest, go):
            path.write_bytes(path.name.encode())
        options = ["--archive", str(archive), "--sha256", scale.digest(archive), "--engine",
                   "--oracle-backend", str(oracle), "--oracle-backend-manifest", str(manifest)]
        retained, calibration = root / "retained", root / "calibration"
        load = acceptance_suite.acceptance_profiles.load

        def prepare(command):
            self.assertEqual(command[0], "prepare-source")
            path = Path(command[command.index("--prepared") + 1])
            (path / "repository").mkdir(parents=True)
            source = acceptance_suite.oracle.ACCEPTANCE_SOURCES
            fixture = next(row for row in load(source)["corpora"] if row["id"] == "x-tools-current")
            scale.dump(path / "source.json", {"corpus": fixture["id"], "revision": fixture["revision"],
                       "sourceManifestSHA256": scale.manifest_entry_digest(source, fixture["id"]),
                       "patches": acceptance_verdict.fixture_input_digests(fixture)})

        def capture(args, go, prepared, profile, work, evidence, *, native_preflight):
            self.assertFalse(native_preflight)
            self.assertEqual(args.backend, oracle)
            work.mkdir()
            for directory in (work, evidence):
                scale.dump(directory / "scope.json", {"target": "darwin/arm64"})
            scale.dump(evidence / "preparation.json", {})
            scale.dump(evidence / "oracle.json", {"analysisTarget": "darwin/arm64", "tools": {}, "metrics": {}})
            return work / "scope.json", evidence / "oracle.json", {"sourceRevision": load(prepared / "source.json")["revision"]}

        def control(args, work, result):
            self.assertEqual(args.backend, oracle)
            if args.calibrate:
                self.assertFalse(args.engine)
                self.assertIsNone(args.broker)
                result.update(status="PASS", repairedAttach={"firstCorrectAfterRestoreMs": 110}, restoreToTraceMs=10,
                              restoredAnswers={"q": {}}, runtime={"memoryKind": None, "operations": [
                                  {"operation": "definition", "probe": "q", "status": "returned",
                                   "round": 0, "startMs": 25, "elapsedMs": 75}]})
            else:
                self.assertTrue(args.engine)
                self.assertEqual(load(args.recovery_plan)["arm"], "shared-engine")
                self.assertEqual(load(args.baseline)["mode"], "calibration")
                result.update(status="FAIL", reason="candidate error")

        with (patch.object(scale, "resolve_go", return_value=go),
              patch.object(acceptance_suite.acceptance_runtime, "observed_system", return_value={"target": "darwin/arm64"}),
              patch.object(acceptance_suite.acceptance_runtime, "reference_start", return_value=[0, 0, 0]),
              patch.object(acceptance_suite.oracle, "main", side_effect=prepare),
              patch.object(acceptance_suite, "prepare_oracle", side_effect=capture),
              patch.object(acceptance_control.os, "getloadavg", return_value=(0, 0, 0), create=True),
              patch.object(acceptance_control, "datetime") as clock,
              patch.object(acceptance_control, "run", side_effect=control) as run):
            # The mocked control can start and finish in the same clock tick.
            # Put calibration, freeze and replay strictly in order.
            frozen_at = datetime.now(timezone.utc) - timedelta(minutes=1)
            clock.now.side_effect = [frozen_at + timedelta(seconds=i) for i in (-2, -1, 1, 2)]
            self.assertEqual(acceptance_suite.main(options + ["--calibrate", "--profile", profile, "--keep-prepared",
                                                             str(retained), "--output", str(calibration)]), 0)
            plan = load(calibration / "performance-plan.template.json")
            self.assertEqual(plan["arm"], "shared-engine")
            self.assertEqual(plan["backendSHA256"], scale.digest(oracle))
            self.assertEqual(plan["cells"][0]["identity"]["arm"], plan["arm"])
            plan["frozenAt"] = frozen_at.isoformat()
            plan["cells"][0]["budget"].update(max={"firstCorrectAnswerMs": 100}, maxReferenceLoad1Before=1)
            plan["recoveryControls"][name].update(maxFirstCorrectAfterRestoreMs=120, maxReferenceLoad1Before=1)
            frozen = root / "frozen.json"
            replay = options + ["--performance-plan", str(frozen), "--calibration", str(calibration / "report.json")]
            scale.dump(frozen, plan)
            key = profile + "/indexed"
            with (patch.object(acceptance_suite, "verify_frozen_scope", return_value=({}, {}, [])),
                  patch.object(acceptance_cell, "record", return_value={"cell": key, "status": "BLOCKED"}) as cell):
                self.assertEqual(acceptance_suite.main(replay + ["--output", str(root / "both")]), 1)
                self.assertTrue(cell.call_args.args[0].engine)
            result = load(root / "both/report.json")
            self.assertEqual(result["arm"], "shared-engine")
            self.assertEqual(result["recoveryControls"][name]["status"], "FAIL", result["recoveryControls"][name])
            self.assertEqual(result["recoveryControls"][name]["reason"], "candidate error")
            self.assertEqual(run.call_count, 2)
            plan["cells"] = []
            for field in ("arm", "sdkSHA256", "backendSHA256", "candidateSHA256", "archiveSHA256"):
                with self.subTest(field=field):
                    scale.dump(frozen, dict(plan, **{field: "changed"}))
                    self.assertEqual(acceptance_suite.main(replay + ["--output", str(root / field)]), 1)
                    report = load(root / field / "report.json")
                    self.assertEqual(report["status"], "BLOCKED")
                    self.assertIn("same arm", report["reason"])
                    self.assertEqual(run.call_count, 2)

    def test_engine_control_calibration_only_runs_the_oracle(self):
        args = ["--control", "x-tools-analysis-type-error", "--engine", "--backend", "gopls", "--backend-manifest", "m",
                "--output", "out"]
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as stopped:
            acceptance_control.main([*args, "--calibrate"])
        self.assertEqual(stopped.exception.code, 2)

    def test_a_finished_control_survives_a_failed_cleanup(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-control-cleanup-") as temporary:
            root, removed = Path(temporary), []

            def finish(args, directory, result):
                result.update(status="PASS", stage="complete")

            def refuse(path, **_):
                removed.append(path)
                raise OSError(errno.ENOTEMPTY, "Directory not empty", str(path))

            command = ["--control", "x-tools-analysis-type-error", "--calibrate", "--backend", sys.executable,
                       "--backend-manifest", str(root / "manifest"), "--output", str(root / "out.json")]
            with patch.object(acceptance_control, "run", finish), patch.object(tempfile, "tempdir", temporary), \
                    patch.object(acceptance_control.acceptance_runtime, "reference_start", return_value=[0, 0, 0]), \
                    patch("os.getloadavg", return_value=(0, 0, 0), create=True), patch("os.rmdir", refuse):
                self.assertEqual(acceptance_control.main(command), 0)
            self.assertTrue(removed)
            self.assertEqual(scale.read_manifest(root / "out.json")["status"], "PASS")

    def test_a_finished_capture_and_campaign_survive_a_failed_cleanup(self):
        removed = []

        def refuse(path, **_):
            removed.append(str(path))
            raise OSError(errno.ENOTEMPTY, "Directory not empty", str(path))

        with tempfile.TemporaryDirectory(prefix="acceptance-oracle-cleanup-") as temporary:
            root = Path(temporary)
            (root / "scope.json").write_text("{}", encoding="utf-8")
            command = ["--prepared", str(root), "--scope", str(root / "scope.json"), "--query", "q", "--backend", sys.executable,
                       "--backend-manifest", str(root / "manifest"), "--output", str(root / "out.json")]
            source = {"corpus": "mini", "revision": "r", "queryCatalogSHA256": "d"}
            with patch.object(tempfile, "tempdir", temporary), patch("os.rmdir", refuse), \
                    patch.object(oracle.scale, "resolve_go", return_value=Path(sys.executable)), \
                    patch.object(oracle.scale, "absolute_program", Path), \
                    patch.object(oracle, "read_campaign_queries", return_value=(source, [])), \
                    patch.object(oracle, "capture_campaign_oracle", return_value={"status": "PASS"}), \
                    patch.object(acceptance_suite, "run", return_value={"status": "PASS"}):
                self.assertEqual(oracle.campaign_oracle(command), 0)
                self.assertEqual(acceptance_suite.run_in_workspace(SimpleNamespace(keep_prepared=None), {}, [], {}), {"status": "PASS"})
            self.assertEqual(scale.read_manifest(root / "out.json")["status"], "PASS")
        self.assertEqual(sum("si-campaign-oracle-" in path for path in removed), 1)
        self.assertEqual(sum("si-campaign-" in path for path in removed), 2)

    def test_engine_options_are_checked_before_any_work(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-engine-cli-") as temporary:
            root = Path(temporary)
            manifest = root / "gopls.manifest.json"
            manifest.write_text("{}", encoding="utf-8")
            base = ["--archive", str(root / "a.zip"), "--sha256", "a" * 64, "--output", str(root / "out")]
            oracle = ["--oracle-backend", str(root / "gopls"), "--oracle-backend-manifest", str(manifest)]
            for extra in (["--engine"], oracle, ["--engine", "--oracle-backend", str(root / "gopls")],
                          ["--engine", *oracle, "--performance-plan", str(root / "plan")],
                          ["--engine", "--oracle-backend", str(root / "gopls"), "--oracle-backend-manifest", str(root / "missing")]):
                with self.subTest(extra=extra):
                    for entry, required in ((acceptance_suite.main, []), (acceptance_suite.host_run, ["--revision", "b" * 40])):
                        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as stopped:
                            entry(base + required + extra)
                        self.assertEqual(stopped.exception.code, 2)
                        self.assertFalse((root / "out").exists())


class ServiceStartTests(unittest.TestCase):
    PROFILE = {"indexTests": False, "tags": []}

    def start(self, directory, body):
        broker = directory / "goplsd"
        broker.write_text("#!/bin/sh\n" + body, encoding="utf-8")
        broker.chmod(0o700)
        args = SimpleNamespace(broker=broker, go="/go", backend="/gopls", manifest="/m", timeout=30, mode="wall",
                                  frontend="indexed", engine=False)
        env = {"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0", "GOWORK": "off", "GOFLAGS": "-mod=readonly",
               "PATH": os.environ["PATH"]}
        with acceptance_navigation.product_session(args, self.PROFILE, env, directory, MagicMock()):
            self.fail("the service did not start")

    @unittest.skipIf(os.name == "nt", "the stand-in service is a shell script")
    def test_reports_why_the_service_did_not_start(self):
        with tempfile.TemporaryDirectory() as work:
            # $3 is the runtime directory. The service has to create it itself.
            with self.assertRaisesRegex(scale.StartupError, "before binding its socket: goplsd: refused <directory>/run, absent$"):
                self.start(Path(work).resolve(), 'test -e "$3" && state=present || state=absent\n'
                           'echo first >&2; echo "goplsd: refused $3, $state" >&2; exit 1\n')
            for path in ("/opt/some sdk/bin/go", "C:\\Program Files\\Go\\go"):
                with self.assertRaisesRegex(scale.StartupError, "goplsd: <path>/go: not found, see a/b/c$"):
                    self.start(Path(work).resolve(), f"echo 'goplsd: {path}: not found, see a/b/c' >&2; exit 1\n")
            with self.assertRaisesRegex(scale.StartupError, "before binding its socket$"):
                self.start(Path(work).resolve(), "exit 1\n")


if __name__ == "__main__":
    unittest.main()
