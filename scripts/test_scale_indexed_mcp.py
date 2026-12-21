import argparse
from contextlib import ExitStack, contextmanager
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import check_gopls_fork as fork
import scale_indexed_mcp as benchmark


class ResumeWorktreeTests(unittest.TestCase):
    def test_validate_cache_state_before_waiting_for_idle(self):
        for corpus in ("ptah", "x-tools"):
            with self.subTest(corpus=corpus):
                self.check_cache_state(corpus)

    def check_cache_state(self, corpus):
        args = argparse.Namespace(corpus=corpus, timeout=5, cold_build_cache=True, max_reference_load1=1.5)
        with tempfile.TemporaryDirectory() as work, mock.patch.object(benchmark.acceptance_runtime, "reference_start") as load:
            env = {key: str(Path(work) / key) for key in ("GOCACHE", "GOMODCACHE", "GOPLSCACHE")}

            def seed(key):
                path = Path(env[key])
                path.mkdir()
                (path / "entry").touch()

            with self.assertRaises(benchmark.ReferenceBlocked):
                benchmark.reference_start(args, env, benchmark.ENGINE)
            load.assert_not_called()
            load.return_value = (1, 2, 3)
            seed("GOMODCACHE")
            self.assertEqual(benchmark.reference_start(args, env, benchmark.ENGINE), [1, 2, 3])
            load.assert_called_once_with(1.5, 5, benchmark.ENGINE)
            seed("GOCACHE")
            with self.assertRaises(benchmark.ReferenceBlocked):
                benchmark.reference_start(args, env, benchmark.SHARED)
            args.cold_build_cache = False
            self.assertEqual(benchmark.reference_start(args, env, benchmark.SHARED), [1, 2, 3])
            load.side_effect = ValueError("load too high")
            with self.assertRaisesRegex(benchmark.ReferenceBlocked, "load too high"):
                benchmark.reference_start(args, env, benchmark.SHARED)
            seed("GOPLSCACHE")
            with self.assertRaisesRegex(benchmark.ReferenceBlocked, "caches"):
                benchmark.reference_start(args, env, benchmark.SHARED)

    def test_first_result_does_not_include_later_probes(self):
        observed = []
        with (
            mock.patch.object(benchmark, "observe_query", side_effect=lambda _, probe: observed.append(probe) or probe),
            mock.patch.object(benchmark.scale_worktrees, "ms", side_effect=lambda start: start + len(observed)),
        ):
            answers, first = benchmark.initial_queries(None, ["first", "second"], 10)
        self.assertEqual((answers, first), (["first", "second"], 11))

    def test_resume_cannot_mix_standalone_and_native_batch_runs(self):
        ordinary = dict(worktreeState="identical", arms=[benchmark.INDEXED_BATCH, benchmark.SHARED])
        engine = dict(ordinary, engineBatch=True, maxReferenceLoad1Before=1.5)
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "run.json"
            for previous, other in ((engine, ordinary), (ordinary, engine)):
                benchmark.scale.dump(path, dict(previous, observations=[]))
                self.assertEqual(benchmark.resume_observations(path, previous)["observations"], [])
                with self.assertRaisesRegex(ValueError, "same tools and workload"):
                    benchmark.resume_observations(path, other)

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
            cold = root / "cold"
            cold.mkdir()
            benchmark.shared.seed_caches(prepared, cold, build=False)
            self.assertFalse((cold / "gocache").exists())
            self.assertEqual((cold / "modcache" / "entry").read_text(), "seed")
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


class MemoryPressureTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.args = argparse.Namespace(output=Path(work.name) / "run.json", contexts=[1], repeats=2,
                                       scenarios=["saved"], arms=[benchmark.shared.INDEPENDENT],
                                       max_reference_load1=1.5, clients_per_worktree=1)
        self.result = {"observations": []}
        stack = ExitStack()
        self.addCleanup(stack.close)
        stack.enter_context(mock.patch.object(benchmark, "target_probes", return_value=[]))
        stack.enter_context(mock.patch.object(os, "getloadavg", return_value=(0, 0, 0), create=True))
        self.output = stack.enter_context(mock.patch("builtins.print"))
        self.oom = stack.enter_context(mock.patch.object(benchmark.shared, "oom"))
        self.execute = stack.enter_context(mock.patch.object(benchmark, "execute_cell", side_effect=self.attach))

    @staticmethod
    def attach(args, scratch, targets, row, fixture, variants):
        row["initial"].append({})

    def measure(self):
        return benchmark.run_cells(self.args, self.result, {}, {}, None)

    def test_stop_after_saving_the_failed_reference_and_reject_resume(self):
        self.oom.side_effect = [2, 7, 7, 7]
        self.execute.side_effect = BrokenPipeError()
        self.assertFalse(self.measure())
        self.execute.assert_called_once()
        saved = self.args.output.read_bytes()
        self.result = json.loads(saved)
        row, = self.result["observations"]
        self.assertEqual(row["oomKills"], 5)
        self.assertEqual(row["failure"], "BrokenPipeError")
        self.assertFalse(row["complete"])
        self.assertIn("OOM", str(self.output.call_args))
        self.assertFalse(self.measure())
        self.execute.assert_called_once()
        self.assertEqual(self.args.output.read_bytes(), saved)

    def test_stop_before_the_paired_arm_even_if_the_tool_answered(self):
        self.args.arms = [benchmark.ENGINE, benchmark.SHARED]
        self.oom.side_effect = [0, 1] + [1] * 6
        self.assertFalse(self.measure())
        self.execute.assert_called_once()
        row, = json.loads(self.args.output.read_bytes())["observations"]
        self.assertFalse(row["complete"])
        self.assertEqual(row["arm"], benchmark.ENGINE)
        self.assertEqual(row["oomKills"], 1)

    def test_absent_or_unchanged_counter_allows_remaining_repeats(self):
        self.oom.side_effect = [None, None, 7, 7]
        self.assertTrue(self.measure())
        self.assertEqual(self.execute.call_count, 2)
        self.assertEqual([row["oomKills"] for row in self.result["observations"]], [None, 0])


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

    def test_standalone_batch_disables_persistence_explicitly(self):
        runtime = Path("/run")
        command = benchmark.scale_request_path.serve_command
        self.assertNotIn("--no-artifact-store", command(self.args(engine=True), runtime))
        batch = command(self.args(engine=True, engine_batch=True), runtime)
        for option in ("--engine", "--share-packages", "--no-artifact-store"):
            self.assertIn(option, batch)
        for option in ("--backend", "--backend-manifest", "--experimental-artifact-store"):
            self.assertNotIn(option, batch)

    def test_batch_rechecks_the_running_binary_and_requires_zero_sessions(self):
        args = self.args(engine=True, engine_batch=True, broker_sha256="b" * 64)
        identity = f"embedded:{fork.FORK}@v0.24.0-goplsd.14:go1.27.5:sha256:"
        backend = dict(engine="embedded", sessions={"editors": 0, "opened": 0})
        status = dict(backend=identity + args.broker_sha256, backendProcesses=backend)
        with mock.patch.object(benchmark.scale_request_path, "control", return_value=status):
            def observed(**state):
                return benchmark.indexed_engine_state(args, Path("/run"), {}, dict(mcpClients=10, **state), 10)

            self.assertEqual(observed()["brokerSHA256"], args.broker_sha256)
            with self.assertRaisesRegex(ValueError, "storage off"):
                observed(artifactStoreUnavailable=True)
            with self.assertRaisesRegex(ValueError, "storage off"):
                observed(artifactStore={})
            status["backend"] = identity + "a" * 64
            with self.assertRaisesRegex(ValueError, "running engine"):
                observed()
            status["backend"] = identity + args.broker_sha256
            backend["sessions"]["editors"] = 1
            with self.assertRaisesRegex(ValueError, "session count"):
                observed()

    def test_independent_reference_can_select_a_load_limit_without_the_engine(self):
        with tempfile.TemporaryDirectory() as work:
            args = ["measure", "ptah", "--prepared", work, "--oracle", "oracle.json", "--output", str(Path(work) / "out"),
                    "--broker", "broker", "--backend", "gopls", "--manifest", "manifest.json", "--extended",
                    "--scenarios", "saved", "--contexts", "10", "--arms", "independent-gopls"]
            with (mock.patch.object(benchmark.scale, "absolute_program", side_effect=Path),
                  mock.patch.object(benchmark.scale, "resolve_go", side_effect=Path),
                  mock.patch.object(benchmark, "evaluate", return_value=True) as evaluate,
                  mock.patch("sys.argv", args)):
                benchmark.main()
                legacy, = evaluate.call_args.args
                args.extend(["--max-reference-load1", "1.5"])
                benchmark.main()
                control, = evaluate.call_args.args
                self.assertFalse(benchmark.reference_checks(legacy))
                self.assertTrue(benchmark.reference_checks(control))
                self.assertFalse(getattr(control, "engine", False))
                for flags in (["--arms", "independent-gopls", "shared-gopls"], ["--shared-prepared-go-caches"],
                              ["--arms", "shared-gopls"], ["--max-reference-load1", "nan"],
                              ["--max-reference-load1", "-1"]):
                    with self.subTest(flags=flags), mock.patch("sys.argv", args + flags), mock.patch("sys.stderr"):
                        with self.assertRaises(SystemExit) as exc:
                            benchmark.main()
                        self.assertEqual(exc.exception.code, 2)
                self.assertEqual(evaluate.call_count, 2)

    def test_independent_cell_checks_the_cache_and_load_before_starting_any_server(self):
        with tempfile.TemporaryDirectory() as work:
            arm = benchmark.shared.INDEPENDENT
            args = argparse.Namespace(corpus="ptah", timeout=1, max_reference_load1=1.5, prepared=Path(work),
                                      go="go", workspace=False, trace_log=False, profiles=False, arms=[arm],
                                      analysis_target=None, shared_prepared_go_caches=False, cold_build_cache=False,
                                      save_body=False, save_variant=None, reconnect_module=False)
            env = {key: str(Path(work) / key) for key in ("GOCACHE", "GOMODCACHE", "GOPLSCACHE")}
            with (mock.patch.object(benchmark.oracle, "environment", return_value=env),
                  mock.patch.object(benchmark.shared, "seed_caches") as seed,
                  mock.patch.object(benchmark.shared, "ProductTree") as tree,
                  mock.patch.object(benchmark.acceptance_runtime, "reference_start",
                                    side_effect=ValueError("test host busy")) as load):
                with self.assertRaisesRegex(benchmark.ReferenceBlocked, "prepared Go caches"):
                    benchmark.execute_cell(args, Path(work), [], {"arm": arm}, {}, {})
                load.assert_not_called()
                for key in ("GOCACHE", "GOMODCACHE"):
                    path = Path(env[key])
                    path.mkdir()
                    (path / "entry").touch()
                with self.assertRaisesRegex(benchmark.ReferenceBlocked, "test host busy"):
                    benchmark.execute_cell(args, Path(work), [], {"arm": arm}, {}, {})
                seed.assert_called_with(args.prepared, Path(work), build=True)
                load.assert_called_once_with(1.5, 1, arm)
                tree.assert_not_called()

    def test_independent_resume_cannot_drop_the_recorded_load_limit(self):
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "record.json"
            header = {"arms": ["independent-gopls"], "maxReferenceLoad1Before": 1.5}
            path.write_text(json.dumps(header))
            benchmark.resume_observations(path, header)
            for request in ({"arms": header["arms"]}, dict(header, maxReferenceLoad1Before=2.5)):
                with self.assertRaisesRegex(ValueError, "resume"):
                    benchmark.resume_observations(path, request)

    def test_frozen_x_tools_indexed_schedules(self):
        with tempfile.TemporaryDirectory() as work:
            oracle = benchmark.oracle
            manifest = Path(work) / "x-tools.json"
            manifest.write_bytes(oracle.engine_manifest_bytes(oracle.engine_manifest("x-tools")))
            args = ["measure", "x-tools", "--prepared", work, "--oracle", "oracle.json", "--go", "go",
                    "--output", str(Path(work) / "out"), "--broker", "broker", "--backend", "gopls",
                    "--manifest", "manifest.json", "--contexts", "10", "--worktree-state", "diverged",
                    "--max-reference-load1", "1.5", "--scenarios", "saved", "--extended"]
            for flags in (["--engine-batch", "--arms", "indexed-batch", "shared-gopls"],
                          ["--engine-single", "off", "--operation", "definition", "--rounds", "1",
                           "--arms", "indexed-mcp", "shared-gopls"]):
                with (self.subTest(mode=flags[0]), mock.patch.object(oracle, "MANIFEST", manifest),
                      mock.patch.object(benchmark.scale, "absolute_program", side_effect=Path),
                      mock.patch.object(benchmark.scale, "resolve_go", side_effect=Path),
                      mock.patch.object(benchmark, "evaluate", return_value=True) as evaluate,
                      mock.patch("sys.argv", args + flags)):
                    benchmark.main()
                    run, = evaluate.call_args.args
                    self.assertTrue(run.engine)
                    self.assertEqual(run.corpus, "x-tools")
                    self.assertEqual(run.arms, flags[-2:])
                    with mock.patch("sys.argv", args + flags + ["--cold-build-cache"]), mock.patch("sys.stderr"):
                        with self.assertRaises(SystemExit) as exc:
                            benchmark.main()
                        self.assertEqual(exc.exception.code, 2)
                    evaluate.assert_called_once()

    def test_batch_uses_the_standalone_engine_only_for_the_frozen_schedule(self):
        with tempfile.TemporaryDirectory() as work:
            args = ["measure", "ptah", "--prepared", work, "--oracle", "oracle.json", "--output", str(Path(work) / "out"),
                    "--broker", "broker", "--backend", "gopls", "--manifest", "manifest.json", "--engine-batch",
                    "--arms", "indexed-batch", "shared-gopls", "--scenarios", "saved", "--contexts", "10",
                    "--max-reference-load1", "1.5", "--extended"]
            with (mock.patch.object(benchmark.scale, "absolute_program", side_effect=Path),
                  mock.patch.object(benchmark.scale, "resolve_go", side_effect=Path),
                  mock.patch.object(benchmark, "evaluate", return_value=True) as evaluate,
                  mock.patch("sys.argv", args)):
                benchmark.main()
                run, = evaluate.call_args.args
                self.assertTrue(run.engine)
                self.assertTrue(run.engine_batch)
                self.assertEqual(run.arms, [benchmark.INDEXED_BATCH, benchmark.SHARED])
                for flag in (["--smoke"], ["--cold-build-cache"], ["--service-request-timeout", "999"],
                             ["--arms", "shared-engine", "shared-gopls"], ["--contexts", "1"], ["--index-tests"]):
                    with (self.subTest(flag=flag), mock.patch("sys.argv", args + flag),
                          mock.patch("sys.stderr"), self.assertRaises(SystemExit) as exc):
                        benchmark.main()
                    self.assertEqual(exc.exception.code, 2)
                evaluate.assert_called_once()

    def test_single_operation_starts_only_the_extracted_broker_and_selects_storage(self):
        for storage in ("default", "off"):
            env = {"GOPLSD_ARTIFACT_STORE": "off"}
            args = self.args(engine=True, engine_single=storage)
            with (self.subTest(storage=storage), tempfile.TemporaryDirectory() as work,
                  mock.patch.object(benchmark.scale_request_path, "serve") as serve,
                  mock.patch.object(benchmark.scale_request_path, "control")):
                with benchmark.product(args, env, Path(work), benchmark.INDEXED, mock.Mock(), Path(work)):
                    started, runtime, daemon_env, _ = serve.call_args.args
                    command = benchmark.scale_request_path.serve_command(started, runtime)
                    self.assertEqual(command[:2], [args.broker, "serve"])
                    self.assertIn("--engine", command)
                    self.assertIn("--share-packages", command)
                    self.assertNotIn("--backend", command)
                    self.assertNotIn("--backend-manifest", command)
                    self.assertNotIn("--experimental-artifact-store", command)
                    self.assertEqual("--no-artifact-store" in command, storage == "off")
                    self.assertEqual("GOPLSD_ARTIFACT_STORE" in daemon_env, storage == "off")
                    self.assertEqual(env["GOPLSD_ARTIFACT_STORE"], "off")

    def test_single_schedule_refuses_changes_to_the_frozen_workload(self):
        with tempfile.TemporaryDirectory() as work:
            args = ["measure", "ptah", "--prepared", work, "--oracle", "oracle.json", "--output", str(Path(work) / "out"),
                    "--broker", "broker", "--backend", "gopls", "--manifest", "manifest.json", "--engine-single", "off",
                    "--arms", "indexed-mcp", "shared-gopls", "--scenarios", "saved", "--contexts", "10",
                    "--max-reference-load1", "1.5", "--extended", "--rounds", "1", "--operation", "definition"]
            with (mock.patch.object(benchmark.scale, "absolute_program", side_effect=Path),
                  mock.patch.object(benchmark.scale, "resolve_go", side_effect=Path),
                  mock.patch.object(benchmark, "evaluate", return_value=True) as evaluate,
                  mock.patch("sys.argv", args)):
                benchmark.main()
                run, = evaluate.call_args.args
                self.assertTrue(run.engine)
                self.assertEqual(run.engine_single, "off")
                for bad in (args[:-2], args + ["--rounds", "2"], args + ["--engine-batch"], args + ["--smoke"],
                            args + ["--arms", "shared-engine", "shared-gopls"], args + ["--cold-build-cache"],
                            args + ["--max-reference-load1", "nan"], args + ["--after-restart"]):
                    with (self.subTest(arguments=bad[-2:]), mock.patch("sys.argv", bad),
                          mock.patch("sys.stderr"), self.assertRaises(SystemExit) as exc):
                        benchmark.main()
                    self.assertEqual(exc.exception.code, 2)
                evaluate.assert_called_once()

    def test_resume_cannot_change_single_storage_or_reuse_native_observations(self):
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "raw.json"
            for recorded in ({}, {"engineSingle": "off"}, {"engineSingle": "default"}):
                path.write_text(json.dumps(recorded))
                for requested in ({}, {"engineSingle": "off"}, {"engineSingle": "default"}):
                    if recorded == requested:
                        benchmark.resume_observations(path, requested)
                    else:
                        with self.assertRaisesRegex(ValueError, "resume"):
                            benchmark.resume_observations(path, requested)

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
