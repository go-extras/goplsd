import contextlib
import json
from pathlib import Path
import sys
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest import mock


if sys.platform == "darwin":
    import scale_agent_worktrees_darwin as agent_scale
else:
    agent_scale = None


@unittest.skipUnless(sys.platform == "darwin", "Darwin process-tree harness")
class AgentWorktreeDarwinTests(unittest.TestCase):
    class Tree:
        def __init__(self, _backend):
            self.lock = threading.Lock()
            self.roots = {}
            self.peak = 0

        def read(self, memory):
            return {
                "cpuSeconds": 0.0,
                "physicalFootprintBytes": 0 if memory else None,
                "physicalFootprintByRoleBytes": {} if memory else None,
                "processCount": 0,
                "rootProcessCount": 0,
                "descriptors": 0 if memory else None,
            }

    class Thread:
        ident = 1

        def __init__(self, **_kwargs):
            pass

        def start(self):
            pass

        def join(self):
            pass

    class Client:
        def initialize(self):
            raise RuntimeError("initialize failed")

    @contextlib.contextmanager
    def failing_agent(self, *_args, **_kwargs):
        yield self.Client()

    def run_failure(self, seed, product=None, interrupt_reason=None, interrupt_phase=None, tree=None, limit=None):
        if product is None:
            product = contextlib.nullcontext()
        with tempfile.TemporaryDirectory() as directory:
            prepared = Path(directory)
            config = prepared / "repository" / ".git" / "config"
            config.parent.mkdir(parents=True)
            config.write_text("[core]\n\trepositoryformatversion = 0\n", encoding="utf-8")
            probe = SimpleNamespace(root=prepared / "worktree")
            targets = [[probe, probe]]
            args = SimpleNamespace(
                backend=prepared / "backend",
                footprint_limit_gib=1,
                go=prepared / "go",
                maximum_fd_drop=100,
                rounds=8,
                arms=[agent_scale.benchmark.shared.INDEPENDENT] if limit is not None else [agent_scale.benchmark.SHARED],
                max_reference_load1=limit,
                timeout=60,
                runtime_parent=prepared,
                start_fd_floor=100,
                stop_fd_floor=50,
            )
            def guard_thread(**kwargs):
                guard = kwargs["args"][2]

                def interrupt():
                    if interrupt_reason:
                        guard["stopReason"] = interrupt_reason
                    raise KeyboardInterrupt

                thread = self.Thread(**kwargs)
                if interrupt_phase:
                    setattr(thread, interrupt_phase, interrupt)
                elif interrupt_reason:
                    guard["stopReason"] = interrupt_reason
                return thread

            patches = (
                mock.patch.object(agent_scale, "descriptor_headroom", return_value=1000),
                mock.patch.object(agent_scale, "ProductTree", tree or self.Tree),
                # Stub only the sampler. Warm requests need real executor threads.
                mock.patch.object(agent_scale, "threading", mock.Mock(wraps=threading, Thread=guard_thread)),
                mock.patch.object(agent_scale.oracle, "environment", return_value={}),
                mock.patch.object(agent_scale.benchmark, "product", return_value=product),
                mock.patch.object(agent_scale.benchmark, "agent", side_effect=self.failing_agent),
            )
            with contextlib.ExitStack() as stack:
                for patch in patches:
                    stack.enter_context(patch)
                return agent_scale.run_cell(
                    args, args.arms[0], targets, prepared, [probe, probe] if seed else None
                )

    def test_failed_clients_and_guard_keep_the_checked_load(self):
        before = (1.25, 2, 3)
        with mock.patch.object(agent_scale.benchmark, "reference_start", return_value=before):
            for seed in (False, True):
                row = self.run_failure(seed=seed, limit=2)
                self.assertEqual(row["failurePhase"], "seed-initialize" if seed else "client-initialize")
                self.assertEqual(row["referenceLoadBefore"], list(before))
            row = self.run_failure(seed=False, limit=2, interrupt_reason="descriptor floor", interrupt_phase="start")
            self.assertEqual(row["failurePhase"], "resource-guard")
            self.assertEqual(row["referenceLoadBefore"], list(before))

    def test_seed_is_followed_by_a_second_load_check_without_resetting_caches(self):
        preflight = [1.25, 2, 3]
        timed = [1.75, 4, 5]
        for load in (timed, ValueError("load over limit")):
            with (self.subTest(blocked=load != timed),
                  mock.patch.object(agent_scale.benchmark, "reference_start", return_value=preflight) as first,
                  mock.patch.object(agent_scale.acceptance_runtime, "reference_start", side_effect=[load]) as again,
                  mock.patch.object(self.Client, "initialize", side_effect=[(1, 2), RuntimeError("client")]) as init,
                  mock.patch.object(agent_scale.benchmark, "observe_query", return_value={}) as query):
                row = self.run_failure(seed=True, limit=2)
                first.assert_called_once()
                again.assert_called_once_with(2, 60, agent_scale.benchmark.shared.INDEPENDENT)
                self.assertEqual(row["seedReferenceLoadBefore"], preflight)
                self.assertEqual(query.call_count, 2)
                if load == timed:
                    self.assertEqual(row["referenceLoadBefore"], timed)
                    self.assertEqual(row["failurePhase"], "client-initialize")
                    self.assertEqual(init.call_count, 2)
                else:
                    self.assertNotIn("referenceLoadBefore", row)
                    self.assertEqual(row["failurePhase"], "reference-preflight")
                    init.assert_called_once()

    def test_seed_initialize_failure_is_preserved_without_guard_sample(self):
        row = self.run_failure(seed=True)
        self.assertEqual(row["failurePhase"], "seed-initialize")
        self.assertEqual(row["failure"], "initialize failed")
        self.assertEqual(row["descriptorGuard"]["validProductSamples"], 0)
        self.assertEqual(row["agentClients"], 0)

    def test_first_client_failure_is_preserved_without_guard_sample(self):
        row = self.run_failure(seed=False)
        self.assertEqual(row["failurePhase"], "client-initialize")
        self.assertEqual(row["failure"], "initialize failed")
        self.assertEqual(row["descriptorGuard"]["validProductSamples"], 0)
        self.assertEqual(row["agentClients"], 0)

    def test_client_failure_after_the_product_exits_is_preserved(self):
        class ExitedTree(self.Tree):
            def read(self, memory):
                sample = super().read(memory)
                if memory:
                    sample["cpuSeconds"] = None
                return sample

        row = self.run_failure(seed=False, tree=ExitedTree)
        self.assertEqual(row["failurePhase"], "client-initialize")
        self.assertEqual(row["failure"], "initialize failed")
        self.assertIsNone(row["attachTreeCPUSeconds"])

    def test_incomplete_attachment_has_no_cpu_delta(self):
        for fault in ("empty", "unstable", "unreadable"):
            class MissingTree(self.Tree):
                def read(self, memory):
                    if not memory:
                        return {"cpuSeconds": 3.25}
                    if fault == "unstable":
                        raise RuntimeError("unstable process-tree sample")
                    if fault == "unreadable":
                        raise OSError("secondary sampling error")
                    return super().read(memory)

            with self.subTest(fault=fault):
                row = self.run_failure(seed=False, tree=MissingTree)
                self.assertEqual(row["failurePhase"], "client-initialize")
                self.assertEqual(row["failure"], "initialize failed")
                self.assertEqual(row["agentClients"], 0)
                self.assertIsNone(row["attachTreeCPUSeconds"])
                self.assertIsNone(row["steady"][0]["cpuSeconds"])

    def test_warm_failure_retains_the_completed_attachment_measurement(self):
        class CountedTree(self.Tree):
            counters = iter((3.25, 4.75, 5.0))

            def read(self, memory):
                if memory:
                    return dict(super().read(memory), cpuSeconds=None)
                return {"cpuSeconds": next(self.counters)}

        with (mock.patch.object(self.Client, "initialize", return_value=(1, 2)),
              mock.patch.object(agent_scale.benchmark, "initial_queries", return_value=([{}, {}], 3)),
              mock.patch.object(agent_scale.benchmark, "burst", side_effect=RuntimeError("warm query failed"))):
            row = self.run_failure(seed=False, tree=CountedTree)
        self.assertEqual(row["failurePhase"], "warm-query")
        self.assertEqual(row["failure"], "warm query failed")
        self.assertEqual(row["agentClients"], 1)
        self.assertEqual(row["verifiedQueryPairs"], 2)
        self.assertEqual(row["attachTreeCPUSeconds"], 1.5)

    def test_client_shutdown_failure_keeps_the_first_failure(self):
        @contextlib.contextmanager
        def agent(*_args, **_kwargs):
            yield self.Client()
            raise RuntimeError("protocol stream closed; client: /private/runtime/goplsd.sock")

        with mock.patch.object(self, "failing_agent", agent):
            row = self.run_failure(seed=False)
        self.assertEqual(row["failurePhase"], "client-initialize")
        self.assertEqual(row["failure"], "initialize failed")
        self.assertEqual(row["cleanupFailure"], "RuntimeError")

    def test_product_start_failure_is_preserved_without_guard_sample(self):
        product = mock.MagicMock()
        product.__enter__.side_effect = RuntimeError("daemon exited before binding its socket")
        row = self.run_failure(seed=False, product=product)
        self.assertEqual(row["failurePhase"], "product-start")
        self.assertEqual(row["failure"], "daemon exited before binding its socket")
        self.assertEqual(row["descriptorGuard"]["validProductSamples"], 0)
        self.assertEqual(row["agentClients"], 0)

    def test_guard_interrupt_is_recorded_and_user_interrupt_propagates(self):
        product = mock.MagicMock()
        product.__enter__.side_effect = KeyboardInterrupt
        reason = "excessive process-tree memory pressure"
        row = self.run_failure(seed=False, product=product, interrupt_reason=reason)
        self.assertEqual(row["failurePhase"], "resource-guard")
        self.assertEqual(row["failure"], reason)
        with self.assertRaises(KeyboardInterrupt):
            self.run_failure(seed=False, product=product)

    def test_guard_interrupt_is_recorded_during_start_and_join(self):
        reason = "system descriptor pressure"
        for phase in ("start", "join"):
            with self.subTest(phase=phase):
                row = self.run_failure(seed=False, interrupt_reason=reason, interrupt_phase=phase)
                self.assertEqual(row["failurePhase"], "resource-guard")
                self.assertEqual(row["descriptorGuard"]["stopReason"], reason)
                with self.assertRaises(KeyboardInterrupt):
                    self.run_failure(seed=False, interrupt_phase=phase)

    def test_insufficient_headroom_blocks_before_the_product_starts(self):
        with mock.patch.object(agent_scale, "descriptor_headroom", return_value=49999):
            with self.assertRaisesRegex(agent_scale.benchmark.ReferenceBlocked, "49999 free, need 50000"):
                with agent_scale.product_guard(None, None):
                    self.fail("guard admitted a measurement without descriptor headroom")

    def test_oracle_must_match_the_default_analysis_target(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "oracle.json"
            path.write_text(json.dumps({"corpus": "small", "manifestSHA256": "fixture", "analysisTarget": "linux/arm64"}))
            args = SimpleNamespace(oracle=path, prepared=path.parent, corpus="small", go="go")
            with mock.patch.object(agent_scale.oracle, "verify_prepared", return_value={"manifestSHA256": "fixture"}):
                with self.assertRaisesRegex(ValueError, "prepared corpus and oracle differ"):
                    agent_scale.evaluate(args)

    def test_independent_reference_accepts_a_load_limit_with_no_engine(self):
        with tempfile.TemporaryDirectory() as work:
            args = ["measure", "ptah", "--prepared", work, "--oracle", "oracle.json", "--output", str(Path(work) / "out"),
                    "--broker", "broker", "--backend", "gopls", "--manifest", "manifest.json", "--go", "go",
                    "--arms", "independent-gopls", "--max-reference-load1", "2.5"]
            with (mock.patch.object(agent_scale.scale, "absolute_program", side_effect=Path),
                  mock.patch.object(agent_scale.scale, "resolve_go", side_effect=Path),
                  mock.patch.object(agent_scale.resource, "setrlimit"),
                  mock.patch.object(agent_scale, "evaluate") as evaluate,
                  mock.patch("sys.argv", args)):
                agent_scale.main()
                run, = evaluate.call_args.args
                self.assertTrue(agent_scale.benchmark.reference_checks(run))
                self.assertFalse(getattr(run, "engine", False))
                with mock.patch("sys.argv", args + ["--arms", "shared-gopls"]), mock.patch("sys.stderr"):
                    with self.assertRaises(SystemExit) as exc:
                        agent_scale.main()
                    self.assertEqual(exc.exception.code, 2)
                evaluate.assert_called_once()

    def test_frozen_x_tools_indexed_schedules(self):
        with tempfile.TemporaryDirectory() as work:
            oracle = agent_scale.oracle
            manifest = Path(work) / "x-tools.json"
            manifest.write_bytes(oracle.engine_manifest_bytes(oracle.engine_manifest("x-tools")))
            args = ["measure", "x-tools", "--prepared", work, "--oracle", "oracle.json", "--go", "go",
                    "--output", str(Path(work) / "out"), "--broker", "broker", "--backend", "gopls",
                    "--manifest", "manifest.json", "--contexts", "10", "--worktree-state", "diverged",
                    "--max-reference-load1", "1.5"]
            for flags in (["--engine-batch", "--arms", "indexed-batch", "shared-gopls"],
                          ["--engine-single", "off", "--operation", "definition", "--rounds", "1",
                           "--arms", "indexed-mcp", "shared-gopls"]):
                with (self.subTest(mode=flags[0]), mock.patch.object(oracle, "MANIFEST", manifest),
                      mock.patch.object(agent_scale.scale, "absolute_program", side_effect=Path),
                      mock.patch.object(agent_scale.scale, "resolve_go", side_effect=Path),
                      mock.patch.object(agent_scale.resource, "setrlimit"),
                      mock.patch.object(agent_scale, "evaluate", return_value=True) as evaluate,
                      mock.patch("sys.argv", args + flags)):
                    agent_scale.main()
                    run, = evaluate.call_args.args
                    self.assertTrue(agent_scale.benchmark.indexed_engine(run))
                    self.assertEqual(run.corpus, "x-tools")
                    self.assertEqual(run.arms, flags[-2:])
                    with mock.patch("sys.argv", args + flags + ["--cold-build-cache"]), mock.patch("sys.stderr"):
                        with self.assertRaises(SystemExit) as exc:
                            agent_scale.main()
                        self.assertEqual(exc.exception.code, 2)
                    evaluate.assert_called_once()

    def test_single_engine_schedule_selects_the_indexed_pair(self):
        with tempfile.TemporaryDirectory() as work:
            args = ["measure", "ptah", "--prepared", work, "--oracle", "oracle.json", "--output", str(Path(work) / "out"),
                    "--broker", "broker", "--backend", "gopls", "--manifest", "manifest.json", "--go", "go",
                    "--engine-single", "default", "--operation", "references", "--rounds", "8",
                    "--arms", "indexed-mcp", "shared-gopls", "--max-reference-load1", "4.5"]
            with (mock.patch.object(agent_scale.scale, "absolute_program", side_effect=Path),
                  mock.patch.object(agent_scale.scale, "resolve_go", side_effect=Path),
                  mock.patch.object(agent_scale.resource, "setrlimit"),
                  mock.patch.object(agent_scale, "evaluate") as evaluate,
                  mock.patch("sys.argv", args)):
                agent_scale.main()
                run, = evaluate.call_args.args
                self.assertTrue(run.engine and run.extended)
                self.assertEqual(run.engine_single, "default")
                for flag in (["--contexts", "5"], ["--repetitions", "1"], ["--cold-build-cache"],
                             ["--arms", "indexed-batch", "shared-gopls"], ["--seed-clean-base"]):
                    with (self.subTest(flag=flag), mock.patch("sys.argv", args + flag),
                          mock.patch("sys.stderr"), self.assertRaises(SystemExit) as exc):
                        agent_scale.main()
                    self.assertEqual(exc.exception.code, 2)
                evaluate.assert_called_once()

    def test_engine_batch_records_nearest_ranks_for_both_arms(self):
        with tempfile.TemporaryDirectory() as directory:
            prepared = Path(directory)
            config = prepared / "repository" / ".git" / "config"
            config.parent.mkdir(parents=True)
            config.write_text("[core]\n\trepositoryformatversion = 0\n")
            targets = [[SimpleNamespace(root=prepared, offset=8 * i)] * 2 for i in range(10)]
            args = SimpleNamespace(backend=prepared / "backend", go=prepared / "go", runtime_parent=prepared,
                                   footprint_limit_gib=1, maximum_fd_drop=100, start_fd_floor=100, stop_fd_floor=50,
                                   engine_batch=True, rounds=8)
            benchmark = agent_scale.benchmark
            service = dict(indexedContexts=10, nativeBackends=0, nativeSessions=0, editorSessions=0)

            def burst(_client, target, rounds):
                return [{"ms": 80 - target[0].offset - i} for i in range(rounds)]

            with (
                mock.patch.object(agent_scale, "descriptor_headroom", return_value=1000),
                mock.patch.object(agent_scale, "ProductTree", self.Tree),
                mock.patch.object(agent_scale, "guard_product", side_effect=lambda *a: a[2].update(validProductSamples=1)),
                mock.patch.object(agent_scale.oracle, "environment", return_value={}),
                mock.patch.object(benchmark, "reference_start", return_value=(0, 0, 0)),
                mock.patch.object(benchmark, "product", return_value=contextlib.nullcontext()),
                mock.patch.object(benchmark, "agent", side_effect=lambda *a: contextlib.nullcontext(
                    SimpleNamespace(initialize=lambda: (1, 2)))),
                mock.patch.object(benchmark, "observe_query", return_value={"ms": 1}),
                mock.patch.object(benchmark, "burst", side_effect=burst),
                mock.patch.object(benchmark, "service_state", return_value=service),
                mock.patch.object(benchmark, "indexed_engine_state", return_value={}),
                mock.patch.object(agent_scale.time, "sleep"),
            ):
                for arm in (benchmark.INDEXED_BATCH, benchmark.SHARED):
                    with self.subTest(arm=arm):
                        row = agent_scale.run_cell(args, arm, targets, prepared, None)
                        self.assertEqual((row["warmP50Ms"], row["warmP95Ms"]), (40, 76))
                args.engine_batch = False
                row = agent_scale.run_cell(args, benchmark.SHARED, targets, prepared, None)
                self.assertEqual(row["warmP50Ms"], 40.5)

    def test_store_operation_burst_keeps_the_guard_and_workload_counts(self):
        with tempfile.TemporaryDirectory() as directory:
            prepared = Path(directory)
            config = prepared / "repository" / ".git" / "config"
            config.parent.mkdir(parents=True)
            config.write_text("[core]\n\trepositoryformatversion = 0\n", encoding="utf-8")
            targets = [[SimpleNamespace(root=prepared / f"worktree-{number}", expected={"references": []})] * 2
                       for number in range(2)]
            args = SimpleNamespace(
                backend=prepared / "backend", go=prepared / "go", runtime_parent=prepared,
                footprint_limit_gib=1, maximum_fd_drop=100, start_fd_floor=100, stop_fd_floor=50,
                operation="references", rounds=8,
            )
            arm = agent_scale.benchmark.INDEXED_SINGLE_STORE
            writing = {"saved": 0, "pending": 1}
            settled = {"saved": 1, "pending": 0}
            service = {"indexedContexts": 2, "nativeBackends": 0, "nativeSessions": 0, "editorSessions": 0,
                       "artifactStore": writing}
            footprint_samples = []

            class CountingTree(self.Tree):
                def read(self, memory):
                    if memory:
                        footprint_samples.append(memory)
                    return super().read(memory)

            def wait_for_saves(*_args):
                self.assertEqual(len(footprint_samples), 5)
                return settled

            def operation_burst(_client, _target, operation, count, gate):
                gate.wait(timeout=2)
                self.assertEqual((operation, count), ("references", 8))
                return [{"operation": operation, "ms": 10}] * count

            with (
                mock.patch.object(agent_scale, "descriptor_headroom", return_value=1000),
                mock.patch.object(agent_scale, "ProductTree", CountingTree),
                mock.patch.object(agent_scale, "guard_product", side_effect=lambda *a: a[2].update(validProductSamples=1)),
                mock.patch.object(agent_scale.oracle, "environment", return_value={}),
                mock.patch.object(agent_scale.benchmark, "product", return_value=contextlib.nullcontext()) as product,
                mock.patch.object(agent_scale.benchmark, "agent", side_effect=lambda *a: contextlib.nullcontext(
                    SimpleNamespace(initialize=lambda: (1, 2)))),
                mock.patch.object(agent_scale.benchmark, "observe_query", return_value={"ms": 10}),
                mock.patch.object(agent_scale.benchmark, "operation_burst", side_effect=operation_burst),
                mock.patch.object(agent_scale.benchmark, "service_state", side_effect=lambda *_args: service.copy()),
                mock.patch.object(agent_scale.benchmark, "wait_for_saves", side_effect=wait_for_saves) as drain,
                mock.patch.object(agent_scale.time, "sleep"),
            ):
                row = agent_scale.run_cell(args, arm, targets, prepared, None)
                drain.side_effect = TimeoutError("the artifact store did not finish saving")
                timed_out = agent_scale.run_cell(args, arm, targets, prepared, None)
            self.assertEqual(product.call_args.args[3], arm)
            self.assertEqual(row["verifiedOperations"], 16)
            self.assertEqual(row["verifiedQueryPairs"], 4)
            self.assertEqual(row["artifactStoreAroundWarm"], {"before": writing, "after": writing})
            self.assertEqual(row["service"]["artifactStore"], settled)
            self.assertEqual(timed_out["failurePhase"], "store-writer-settle")
            self.assertEqual(timed_out["requestedAgentClients"], 2)
            self.assertEqual(timed_out["service"]["artifactStore"], writing)
            self.assertEqual(timed_out["verifiedOperations"], 16)
            self.assertEqual(len(timed_out["steady"]), 5)

    @contextlib.contextmanager
    def comparison(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            fixture = {"corpus": "small", "manifestSHA256": "fixture"}
            args = SimpleNamespace(
                corpus="small", prepared=base, oracle=base / "oracle.json", output=base / "raw.json",
                go="go", broker="goplsd", backend="gopls", manifest=base / "manifest",
                contexts=1, rounds=1, repetitions=1, arms=[agent_scale.benchmark.INDEXED],
                worktree_state="identical", seed_clean_base=False, operation="definition", resume=False,
            )
            args.oracle.write_text(json.dumps({**fixture, "tools": {}, "variants": {"identical": {}}}))
            row = {"mode": args.arms[0], "agentClients": 1, "requestedAgentClients": 1,
                   "failurePhase": "store-writer-settle", "failure": "deadline"}
            with (
                mock.patch.object(agent_scale.oracle, "verify_prepared", return_value=fixture),
                mock.patch.object(agent_scale.oracle, "query_fixture", return_value={}),
                mock.patch.object(agent_scale.oracle, "validate_tools"),
                mock.patch.object(agent_scale, "system_record", return_value={}),
                mock.patch.object(agent_scale, "executable_record", return_value={}),
                mock.patch.object(agent_scale.scale, "run", return_value="go version"),
                mock.patch.object(agent_scale.scale, "digest", return_value="digest"),
                mock.patch.object(agent_scale, "worktree_targets", side_effect=lambda *a: contextlib.nullcontext(([], None))),
                mock.patch.object(agent_scale, "run_cell", return_value=row) as run,
            ):
                yield args, run

    def test_engine_header_reports_workspace_discovery(self):
        for workspace in (False, True):
            with self.subTest(workspace=workspace), self.comparison() as (args, run):
                args.arms = [agent_scale.benchmark.ENGINE]
                run.return_value = {"mode": args.arms[0], "attachMs": [1], "warmP50Ms": 1}
                args.max_reference_load1 = 1.5
                with (
                    mock.patch.object(agent_scale.oracle, "query_fixture", return_value={"workspace": workspace}),
                    mock.patch.object(agent_scale, "executable_record", return_value={"sha256": "a" * 64}),
                    mock.patch.object(agent_scale.scale, "host_info", return_value={}),
                ):
                    agent_scale.evaluate(args)
                profile = json.loads(args.output.read_text())["analysisProfile"]
                self.assertEqual(profile["GOMAXPROCS"], "4")
                if workspace:
                    self.assertNotIn("GOWORK", profile)
                else:
                    self.assertEqual(profile["GOWORK"], "off")

    def test_resume_rejects_a_different_operation_and_accepts_older_batch(self):
        with self.comparison() as (args, run):
            agent_scale.evaluate(args)
            args.resume = True
            args.operation = None
            with self.assertRaisesRegex(ValueError, "resume output does not match"):
                agent_scale.evaluate(args)
            batch = json.loads(args.output.read_text())
            del batch["operation"], batch["maxReferenceLoad1"]
            args.output.write_text(json.dumps(batch))
            agent_scale.evaluate(args)
            args.operation = "references"
            with self.assertRaisesRegex(ValueError, "resume output does not match"):
                agent_scale.evaluate(args)
            run.assert_called_once()

    def test_independent_control_isolates_go_caches_and_records_the_load_limit(self):
        with self.comparison() as (args, run):
            arm = "independent-gopls"
            args.max_reference_load1 = 2.5
            args.arms = [arm]
            run.return_value = {"mode": arm, "referenceLoadBefore": [2.4, 2, 1], "attachMs": [2], "warmP50Ms": 1}
            with (mock.patch.object(agent_scale.scale, "host_info", return_value={}),
                  mock.patch.object(agent_scale, "executable_record", return_value={"sha256": "digest"})):
                agent_scale.evaluate(args)
                record = json.loads(args.output.read_text())
                self.assertTrue(args.isolated_go_caches)
                self.assertEqual(record["maxReferenceLoad1Before"], 2.5)
                self.assertIn("per-observation copy", record["cache"]["goBuild"])
                self.assertEqual(record["observations"][0]["referenceLoadBefore"][0], 2.4)
                self.assertNotIn("pairedEngineFootprint", record)
                args.resume = True
                agent_scale.evaluate(args)
                for args.max_reference_load1 in (None, 5):
                    with self.assertRaisesRegex(ValueError, "resume output does not match"):
                        agent_scale.evaluate(args)
                run.assert_called_once()

    def test_reference_load_checked_before_each_cell_and_bound_on_resume(self):
        with self.comparison() as (args, run):
            args.max_reference_load1 = 4.5
            args.timeout = 0
            args.repetitions = 2
            before, busy = (4.5, 5, 6), (4.6, 5, 6)
            with mock.patch.object(agent_scale.os, "getloadavg", side_effect=[before, busy, busy]):
                with self.assertRaisesRegex(ValueError, "exceeds the frozen limit"):
                    agent_scale.evaluate(args)
            record = json.loads(args.output.read_text())
            self.assertEqual(len(record["observations"]), 1)
            self.assertEqual(record["observations"][0]["hostLoadBefore"], list(before))
            args.resume = True
            for args.max_reference_load1 in (None, 5):
                with self.assertRaisesRegex(ValueError, "resume output does not match"):
                    agent_scale.evaluate(args)
            run.assert_called_once()

    def test_standalone_batch_records_failed_broker_verification_before_stopping(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            fixture = {"corpus": "ptah", "manifestSHA256": "fixture"}
            args = SimpleNamespace(
                corpus="ptah", prepared=base, oracle=base / "oracle.json", output=base / "raw.json",
                go="go", broker="goplsd", backend="gopls", manifest=base / "manifest",
                contexts=10, rounds=8, repetitions=5, arms=[agent_scale.benchmark.INDEXED_BATCH, agent_scale.benchmark.SHARED],
                engine_batch=True, max_reference_load1=1.5, worktree_state="diverged", seed_clean_base=False,
                operation=None, resume=False,
            )
            args.oracle.write_text(json.dumps({**fixture, "tools": {}, "variants": {"identical": {}}}))
            with (
                mock.patch.object(agent_scale.oracle, "verify_prepared", return_value=fixture),
                mock.patch.object(agent_scale.oracle, "query_fixture", return_value={}),
                mock.patch.object(agent_scale.oracle, "validate_tools"),
                mock.patch.object(agent_scale, "system_record", return_value={}),
                mock.patch.object(agent_scale, "executable_record", return_value={"sha256": "b" * 64}),
                mock.patch.object(agent_scale.scale, "host_info", return_value={}),
                mock.patch.object(agent_scale.scale, "run", return_value="go version"),
                mock.patch.object(agent_scale.scale, "digest", return_value="digest"),
                mock.patch.object(agent_scale, "worktree_targets", side_effect=lambda *a: contextlib.nullcontext(([], None))),
                mock.patch.object(agent_scale, "measure_cell", side_effect=ValueError("changed broker")) as run,
            ):
                with self.assertRaisesRegex(RuntimeError, "changed broker"):
                    agent_scale.evaluate(args)
                self.assertTrue(args.engine and args.isolated_go_caches)
                self.assertEqual(args.broker_sha256, "b" * 64)
                raw = json.loads(args.output.read_text())
                self.assertIs(raw["engineBatch"], True)
                self.assertNotIn("pairedEngineFootprint", raw)
                self.assertEqual(raw["observations"][0]["failure"], "changed broker")
                args.resume = True
                with self.assertRaisesRegex(RuntimeError, "changed broker"):
                    agent_scale.evaluate(args)
                self.assertEqual([call.args[1] for call in run.call_args_list], args.arms)
                self.assertEqual(len(json.loads(args.output.read_text())["observations"]), 2)

    def test_paired_footprint_requires_a_valid_observation_for_every_arm_and_round(self):
        shared, engine = agent_scale.benchmark.SHARED, agent_scale.benchmark.ENGINE
        rows = [
            {"repeat": 0, "mode": shared, "steadyPhysicalFootprintBytes": 100},
            {"repeat": 0, "mode": engine, "steadyPhysicalFootprintBytes": 50},
            {"repeat": 1, "mode": shared, "steadyPhysicalFootprintBytes": 1000},
            {"repeat": 1, "mode": engine, "steadyPhysicalFootprintBytes": 750},
        ]
        result = agent_scale.paired_engine_footprint(rows, 2)
        self.assertEqual(result["medianRatio"], 0.625)
        self.assertEqual([pair["ratio"] for pair in result["pairs"]], [0.5, 0.75])
        rows[-1]["failure"] = "deadline"
        self.assertIsNone(agent_scale.paired_engine_footprint(rows, 2)["medianRatio"])

    def test_engine_cell_preserves_cold_cache_and_records_session_topology(self):
        with tempfile.TemporaryDirectory() as directory:
            prepared = Path(directory)
            config = prepared / "repository" / ".git" / "config"
            config.parent.mkdir(parents=True)
            config.write_text("[core]\n\trepositoryformatversion = 0\n", encoding="utf-8")
            targets = [[SimpleNamespace(root=prepared / "w01")]]
            args = SimpleNamespace(
                backend=prepared / "backend", go=prepared / "go", runtime_parent=prepared,
                footprint_limit_gib=1, maximum_fd_drop=100, start_fd_floor=100, stop_fd_floor=50,
                rounds=1, isolated_go_caches=True, cold_build_cache=True, broker_sha256="d" * 64,
                arms=[agent_scale.benchmark.ENGINE], max_reference_load1=None, timeout=1,
            )
            arm = agent_scale.benchmark.ENGINE
            engine = {"engine": "embedded", "sessions": {"editors": 1, "opened": 0}, "work": {"checks": 2}}
            identity = "embedded:github.com/go-extras/golang-tools/gopls@v0.24.0-goplsd.14:go1.27.5:sha256:" + args.broker_sha256
            with (
                mock.patch.object(agent_scale, "descriptor_headroom", return_value=1000),
                mock.patch.object(agent_scale, "ProductTree", self.Tree),
                mock.patch.object(agent_scale, "guard_product", side_effect=lambda *a: a[2].update(validProductSamples=1)),
                mock.patch.object(agent_scale.benchmark, "product", return_value=contextlib.nullcontext()) as product,
                mock.patch.object(agent_scale.benchmark, "agent", return_value=contextlib.nullcontext(
                    SimpleNamespace(initialize=lambda: (1, 2)))),
                mock.patch.object(agent_scale.benchmark, "observe_query", return_value={"ms": 10}),
                mock.patch.object(agent_scale.benchmark.shared, "seed_caches") as seed,
                mock.patch.object(agent_scale.benchmark.scale_request_path, "control",
                                  return_value={"backendProcesses": engine, "backend": identity}) as control,
                mock.patch.object(agent_scale.time, "sleep"),
            ):
                row = agent_scale.run_cell(args, arm, targets, prepared, None)
            runtime = product.call_args.args[2]
            env = product.call_args.args[1]
            seed.assert_called_once_with(prepared, runtime, build=False)
            self.assertEqual(env["GOCACHE"], str(runtime / "gocache"))
            self.assertEqual(env["GOMODCACHE"], str(runtime / "modcache"))
            control.assert_called_once_with(args, runtime, env, "status")
            self.assertEqual(row["engine"], dict(engine, brokerSHA256=args.broker_sha256))
            self.assertEqual(len(row["referenceLoadBefore"]), 3)
            self.assertIn("firstCorrectMs", row["initial"][0])


if __name__ == "__main__":
    unittest.main()
