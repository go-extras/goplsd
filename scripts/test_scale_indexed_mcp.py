import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import scale_indexed_mcp as benchmark


class ResumeWorktreeTests(unittest.TestCase):
    def test_resume_rejects_a_different_worktree_state(self):
        observations = [{"complete": True}]
        clean = {"worktreeState": "identical"}
        diverged = {"worktreeState": "diverged", "divergedChanges": {"modifiedFiles": ["entry.go"]}}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "result.json"
            for previous, other in ((clean, diverged), (diverged, clean)):
                path.write_text(json.dumps(dict(previous, observations=observations)), encoding="utf-8")
                self.assertEqual(benchmark.resume_observations(path, previous)["observations"], observations)
                with self.assertRaisesRegex(ValueError, "same tools and workload"):
                    benchmark.resume_observations(path, other)

    def test_resume_normalizes_older_clean_results(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "result.json"
            path.write_text('{"observations": []}', encoding="utf-8")
            result = benchmark.resume_observations(path, {"worktreeState": "identical"})
            self.assertEqual(result["worktreeState"], "identical")

    @unittest.skipIf(os.name == "nt", "the scale harness uses POSIX fixture links")
    def test_seeded_cell_writes_do_not_reach_a_linked_seed(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            prepared = root / "fixture"
            prepared.mkdir()
            caches = root / "caches"
            caches.mkdir()
            for name in ("gocache", "modcache"):
                seed = caches / name
                seed.mkdir()
                (seed / "entry").write_text("seed", encoding="utf-8")
                (prepared / name).symlink_to(seed, target_is_directory=True)
            for cell in ("first", "second"):
                runtime = root / cell
                runtime.mkdir()
                benchmark.shared.seed_caches(prepared, runtime)
                for name in ("gocache", "modcache"):
                    copy = runtime / name / "entry"
                    self.assertFalse((runtime / name).is_symlink())
                    self.assertEqual(copy.read_text(encoding="utf-8"), "seed")
                    copy.write_text(cell, encoding="utf-8")
                    self.assertEqual((caches / name / "entry").read_text(encoding="utf-8"), "seed")


class ServiceStateTests(unittest.TestCase):
    def test_state_keeps_the_stored_graph_counters(self):
        status = {"manager": {"contexts": []}, "index": {"storedGraphs": 2, "storedGraphMisses": 1, "storeHits": 7}}
        original = benchmark.scale_request_path.control
        benchmark.scale_request_path.control = lambda args, runtime, env, command: status
        try:
            state = benchmark.service_state(None, None, None)
        finally:
            benchmark.scale_request_path.control = original
        self.assertEqual((state["storedGraphs"], state["storedGraphMisses"], state["storeHits"]), (2, 1, 7))


if __name__ == "__main__":
    unittest.main()


class EngineArmTests(unittest.TestCase):
    def args(self, **values):
        defaults = dict(broker=Path("/bin/goplsd"), backend=Path("/bin/gopls"), manifest=Path("/m.json"), go=Path("/sdk/bin/go"),
                        timeout=5, extended=False, mode="wall", trace_log=None, index_tests=False, workspace=False,
                        analysis_target=None, experimental_artifact_store=False)
        defaults.update(values)
        return argparse.Namespace(**defaults)

    def test_serve_starts_the_engine_without_a_backend(self):
        started = []

        class Service:
            def poll(self):
                return 0

            def wait(self, timeout=None):
                return 0

        def popen(command, **_):
            started.append([str(part) for part in command])
            return Service()

        args = self.args(engine=True)
        with mock.patch.object(benchmark.scale_request_path.subprocess, "Popen", popen), \
                mock.patch.object(benchmark.scale, "wait_for_socket"):
            with benchmark.scale_request_path.serve(args, Path("/run"), {}, None):
                pass
        command, = started
        self.assertIn("--engine", command)
        self.assertIn("--share-packages", command)
        self.assertNotIn("--backend", command)
        self.assertEqual(command[command.index("--go") + 1], str(args.go))

    def test_engine_state_requires_the_running_broker_digest(self):
        digest = "a" * 64
        prefix = "embedded:github.com/go-extras/golang-tools/gopls@v0.25.0-goplsd.2:go1.27.5"
        engine = {"engine": "embedded", "sessions": {"editors": 11, "opened": 0}}
        with mock.patch.object(benchmark.scale_request_path, "control") as control:
            control.return_value = {"backend": f"{prefix}:sha256:{digest}", "backendProcesses": engine}
            result = benchmark.engine_state(None, None, None, 11, broker_sha256=digest)
            self.assertEqual(result, dict(engine, brokerSHA256=digest))
            for identity in (None, f"{prefix}:process:unreadable", f"{prefix}:sha256:{'b' * 64}"):
                with self.subTest(identity=identity):
                    control.return_value["backend"] = identity
                    with self.assertRaisesRegex(ValueError, "running engine differs"):
                        benchmark.engine_state(None, None, None, 11, broker_sha256=digest)

    def test_product_registers_the_shared_gopls_profile(self):
        registered = {}

        @contextmanager
        def serve(args, runtime, env, log):
            registered["engine"] = getattr(args, "engine", False)
            yield mock.Mock(pid=1)

        with tempfile.TemporaryDirectory() as directory, \
                mock.patch.object(benchmark.scale_request_path, "serve", serve), \
                mock.patch.object(benchmark.scale_request_path, "control"), \
                mock.patch.object(benchmark.scale, "dump", lambda path, value: registered.update(config=value)):
            env = {"GOOS": "linux", "GOARCH": "arm64"}
            with benchmark.product(self.args(), env, Path(directory), benchmark.ENGINE, mock.Mock(), Path("/repo")):
                pass
        self.assertTrue(registered["engine"])
        self.assertEqual(registered["config"]["profiles"]["default"],
                         {"goos": "linux", "goarch": "arm64", "cgo": "0", "gowork": "off"})

    def test_agent_queries_the_engine_over_the_broker_lsp(self):
        modes = []
        peer = mock.Mock()
        root = Path("/repo")

        @contextmanager
        def lsp(args, env, root, mode, runtime, tree, **_):
            modes.append(mode)
            yield peer

        with mock.patch.object(benchmark.scale, "lsp", lsp):
            with benchmark.agent(self.args(), {}, Path("/run"), benchmark.ENGINE, root, mock.Mock()) as client:
                client.initialize()
        self.assertEqual(modes, ["broker"])
        peer.initialize.assert_called_once_with(root)
