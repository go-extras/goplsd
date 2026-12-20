"""Regressions for the restart and artifact-store fault scenarios."""

from contextlib import closing, contextmanager, nullcontext, redirect_stderr
import errno
import io
import os
from pathlib import Path
import signal
import socket
import sqlite3
import stat
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from types import SimpleNamespace
from unittest import mock

import acceptance_restart as restart


def counters(hits=0, misses=0, errors=0, graphs=0, graph_misses=0):
    return {"storeHits": hits, "storeMisses": misses, "storeErrors": errors,
            "storedGraphs": graphs, "storedGraphMisses": graph_misses}


class StoreStateVerdictTests(unittest.TestCase):
    def verdict(self, state, observed, changed=3):
        return restart.store_state_verdict(state, {"changed": changed}, observed)[0]

    def test_each_state_requires_its_own_evidence(self):
        cases = {
            restart.FULL: (counters(hits=4, graphs=1), counters(hits=4, errors=1)),
            restart.EVICTED: (counters(hits=2, misses=2), counters(hits=4)),
            restart.CORRUPT: (counters(hits=2, errors=2), counters(hits=4, misses=2)),
            restart.UNRELATED: (counters(misses=4), counters(hits=1, misses=3)),
            restart.STALE_GRAPH: (counters(hits=4, graph_misses=1), counters(hits=4, graphs=1)),
        }
        for state, (passing, failing) in cases.items():
            with self.subTest(state=state):
                self.assertEqual(self.verdict(state, passing), "PASS")
                self.assertEqual(self.verdict(state, failing), "FAIL")

    def test_a_removed_graph_counts_as_an_observed_eviction(self):
        self.assertEqual(self.verdict(restart.EVICTED, counters(hits=4, graph_misses=1)), "PASS")

    def test_an_unrelated_store_must_not_restore_a_graph(self):
        self.assertEqual(self.verdict(restart.UNRELATED, counters(misses=4, graphs=1)), "FAIL")

    def test_damage_without_a_selected_payload_is_blocked(self):
        for state in (restart.EVICTED, restart.CORRUPT):
            with self.subTest(state=state):
                self.assertEqual(self.verdict(state, counters(hits=4), changed=0), "BLOCKED")


class StaleSnapshotTests(unittest.TestCase):
    def test_only_a_structured_stale_generation_refusal_passes(self):
        meta = {restart.indexed_scale.ERROR_META: {"code": "stale_generation"}}
        result = {"isError": True, "_meta": meta}
        self.assertEqual(restart.stale_snapshot_refusal(result), "stale_generation")
        for changed in (
                dict(result, isError=False), dict(result, _meta={}),
                dict(result, structuredContent={"results": [{"locations": []}]}),
                dict(result, _meta={restart.indexed_scale.ERROR_META: {"code": "not_ready"}})):
            with self.subTest(changed=changed), self.assertRaisesRegex(restart.navigation.CandidateFailure, "stale_generation"):
                restart.stale_snapshot_refusal(changed)

    def test_a_pinned_request_uses_the_frozen_probe_byte_offset(self):
        query = {"file": "probe.go", "anchor": "var Value", "token": "Value",
                 "operations": ["references"], "includeDeclaration": True}
        with tempfile.TemporaryDirectory() as work:
            path = Path(work).resolve() / "probe.go"
            for newline, offset in ((b"\n", 18), (b"\r\n", 19)):
                with self.subTest(newline=newline):
                    path.write_bytes(newline.join((b"package probe", b"var Value = 1", b"")))
                    request = restart.snapshot_request(path.parent, query, "old-token")
                    self.assertEqual(request["arguments"]["snapshot"], "old-token")
                    self.assertEqual(request["arguments"]["queries"], [{
                        "operation": "references", "uri": path.as_uri(), "byteOffset": offset, "includeDeclaration": True,
                    }])


class StaleGraphPreconditionTests(unittest.TestCase):
    def test_only_a_saved_graph_can_be_made_stale(self):
        filtered = {"directoryFilters": ["-", "+pkg"]}
        self.assertIsNone(restart.stale_graph_precondition({"graphsSaved": 1}, filtered))
        self.assertEqual(restart.stale_graph_precondition({"graphsSaved": 0, "graphsFailed": 0}, filtered)[0],
                         "NOT APPLICABLE")
        self.assertEqual(restart.stale_graph_precondition({"graphsSaved": 0, "graphsFailed": 1}, filtered)[0], "BLOCKED")
        self.assertEqual(restart.stale_graph_precondition({"graphsSaved": 0}, {"directoryFilters": []})[0], "BLOCKED")

    def test_store_states_report_a_profile_that_keeps_no_graph(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        scenarios = restart.Scenarios.__new__(restart.Scenarios)
        scenarios.work, scenarios.spec = Path(temporary.name), {"directoryFilters": ["-", "+pkg"]}

        def life(directory, store=None, **_):
            return {"answers": {"counters": counters(hits=3), "firstCorrectAtMs": 1, "elapsedMs": 1, "retries": []},
                    "saved": {"saved": 3, "graphsSaved": 0, "graphsFailed": 0}, "index": {}, "project": "p-1"}

        def prepare(store, state):
            if state == restart.STALE_GRAPH:
                raise RuntimeError("the previous life left no package graph to make stale")
            return {"state": state, "changed": 1}

        scenarios.life = life
        with mock.patch.object(restart.stores, "prepare_store", side_effect=prepare):
            results = scenarios.store_states()
        self.assertEqual(results["store-stale-graph"]["status"], "NOT APPLICABLE")
        self.assertIn("directoryFilters", results["store-stale-graph"]["reason"])
        self.assertEqual(results["store-full"]["status"], "PASS")

    def test_only_the_requested_store_state_starts_a_measured_lifetime(self):
        with tempfile.TemporaryDirectory() as work:
            scenarios = restart.Scenarios.__new__(restart.Scenarios)
            scenarios.work, scenarios.spec = Path(work), {}
            reply = {"answers": {"counters": counters(hits=3), "firstCorrectAtMs": 1, "elapsedMs": 1, "retries": []},
                     "saved": {"saved": 3}}
            with mock.patch.object(scenarios, "life", return_value=reply) as life, \
                    mock.patch.object(restart.stores, "prepare_store", return_value={"state": restart.FULL}) as prepare:
                result = scenarios.store_states([restart.FULL])
            self.assertEqual(list(result), ["store-full"])
            self.assertEqual(result["store-full"]["status"], "PASS")
            self.assertEqual(life.call_count, 2)
            prepare.assert_called_once_with(Path(work) / "store", restart.FULL)


class StartupRefusalTests(unittest.TestCase):
    def test_only_an_early_named_refusal_passes(self):
        self.assertEqual(restart.startup_refusal(1, False, "open the artifact store: owned")[0], "PASS")
        self.assertEqual(restart.startup_refusal(None, True, "")[0], "FAIL")
        self.assertEqual(restart.startup_refusal(None, False, "")[0], "FAIL")
        self.assertEqual(restart.startup_refusal(0, False, "artifact store")[0], "FAIL")
        self.assertEqual(restart.startup_refusal(2, False, "backend failed")[0], "FAIL")


class RefusedStartTests(unittest.TestCase):
    """Drive refused_start with a stand-in broker; the product is not needed."""

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name).resolve()

    def tearDown(self):
        self.temporary.cleanup()

    def broker(self, body, *, engine=False):
        program = self.root / "broker.py"
        program.write_text(textwrap.dedent(f"""\
            import pathlib, sys, time
            runtime = pathlib.Path(sys.argv[sys.argv.index("--runtime-dir") + 1])
            {body}
            """))
        args = SimpleNamespace(broker=program, backend=program, manifest=program, go=program, timeout=2, engine=engine)
        directory = self.root / "runtime"
        directory.mkdir(mode=0o700)
        popen = subprocess.Popen
        with mock.patch.object(restart.subprocess, "Popen",
                               side_effect=lambda command, **options: popen([sys.executable, *command], **options)):
            return restart.refused_start(args, directory, dict(os.environ), self.root / "store")

    def test_a_named_refusal_passes(self):
        result = self.broker('sys.stderr.write("open the artifact store: the artifact store is owned by another process\\n"); sys.exit(1)')
        self.assertEqual((result["status"], result["exitCode"]), ("PASS", 1))
        self.assertIn("owned by another process", result["stderrTail"])

    def test_engine_refusal_cannot_come_from_a_native_start(self):
        result = self.broker('assert {"--engine", "--share-packages"} <= set(sys.argv) and '
                             'not {"--backend", "--backend-manifest"}.intersection(sys.argv); '
                             'sys.stderr.write("open the artifact store: owned"); sys.exit(1)', engine=True)
        self.assertEqual(result["status"], "PASS", result)

    def test_a_replaced_program_blocks_scenario_evidence(self):
        names = {"broker": "candidateSHA256", "backend": "backendSHA256",
                 "manifest": "backendManifestSHA256", "go": "sdkSHA256", "archive": "archiveSHA256"}
        args = SimpleNamespace(engine=True)
        result = {}
        for name, key in names.items():
            path = self.root / name
            setattr(args, name, path)
            path.write_text(name)
            result[key] = restart.scale.digest(path)
        restart.verify_candidate(args, result)
        for name, key in names.items():
            with self.subTest(program=name):
                path = getattr(args, name)
                path.write_text("changed")
                with self.assertRaisesRegex(restart.Blocked, key):
                    restart.verify_candidate(args, result)
                path.write_text(name)

    def test_candidate_inputs_are_exclusive(self):
        common = ["--prepared", ".", "--scope", "scope", "--oracle", "oracle", "--main-modules", "1",
                  "--output", str(self.root / "result")]
        native = ["--broker", sys.executable, "--backend", sys.executable, "--backend-manifest", __file__]
        engine = ["--engine", "--oracle-backend", sys.executable, "--oracle-backend-manifest", __file__]
        archive = ["--archive", "engine.zip", "--sha256", "0" * 64]
        for extra in ([], native + archive, engine, engine + archive + native[:2],
                      engine + archive + native[2:], ["--engine", *archive]):
            with self.subTest(extra=extra), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as caught:
                restart.main(common + extra)
            self.assertEqual(caught.exception.code, 2)
        self.assertFalse((self.root / "result").exists())

    def test_bad_archive_still_writes_a_blocked_result(self):
        archive = self.root / "invalid.zip"
        archive.write_bytes(b"not a ZIP archive")
        output = self.root / "invalid-result.json"
        options = ["--prepared", ".", "--scope", "scope", "--oracle", "oracle", "--main-modules", "1",
                   "--output", str(output), "--engine", "--archive", str(archive),
                   "--sha256", restart.scale.digest(archive), "--oracle-backend", sys.executable,
                   "--oracle-backend-manifest", __file__]
        self.assertEqual(restart.main(options), 1)
        report = restart.json.loads(output.read_text())
        self.assertEqual(report["status"], "BLOCKED")
        self.assertEqual(report["stage"], "preflight")

    def test_a_bound_socket_fails(self):
        result = self.broker('(runtime / "broker.sock").touch(); time.sleep(30)')
        self.assertEqual(result["status"], "FAIL")
        self.assertIn("started", result["reason"])

    def test_a_hanging_start_fails_at_the_deadline(self):
        result = self.broker("time.sleep(30)")
        self.assertEqual(result["status"], "FAIL")
        self.assertIn("deadline", result["reason"])


class ModuleCacheTests(unittest.TestCase):
    def test_only_go_markers_are_interrupted_entries(self):
        for relative, interrupted in (("example.com/a@v1.0.0.partial", True),
                                      ("cache/download/example.com/a/@v/v1.0.0.partial", True),
                                      ("example.com/a@v1.0.0/testdata/item.partial", False),
                                      ("example.com/a@v1.0.0/a.go", False),
                                      ("example.com/a@v1.0.0", False)):
            with self.subTest(relative=relative):
                self.assertIs(restart.interrupted_cache_entry(Path(relative)), interrupted)

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.cache = Path(self.temporary.name).resolve() / "modcache"
        self.module = Path("k8s.io/klog/v2@v2.1.0")
        extracted = self.cache / self.module
        extracted.mkdir(parents=True)
        (extracted / "klog.go").write_text("package klog\n")
        download = self.cache / "cache/download/k8s.io/klog/v2/@v"
        download.mkdir(parents=True)
        for suffix in (".zip", ".ziphash", ".mod", ".info"):
            (download / ("v2.1.0" + suffix)).write_text(suffix)
        # The go command leaves extracted modules read-only.
        (extracted / "klog.go").chmod(0o444)
        extracted.chmod(0o555)

    def tearDown(self):
        for directory, _, _ in os.walk(self.cache):
            os.chmod(directory, stat.S_IRWXU)
        self.temporary.cleanup()

    def test_module_root_takes_the_first_module_cache_dependency(self):
        answers = {"q1": {"definition": [["sdk", "src/go/ast/ast.go", 1, 1, 1, 1]]},
                   "q2": {"definition": [["modcache", "cache/download/x/@v/list", 1, 1, 1, 1],
                                         ["modcache", "k8s.io/klog/v2@v2.1.0/klog.go", 3, 1, 3, 5]]}}
        self.assertEqual(restart.module_root(answers), self.module)
        self.assertIsNone(restart.module_root({"q": {"references": [["checkout", "a.go", 1, 1, 1, 2]]}}))

    def test_module_root_uses_the_graph_when_answers_stay_in_the_checkout(self):
        answers = {"q": {"definition": [["checkout", "a.go", 1, 1, 1, 2]]}}
        selected = {("sdk", "src/go/ast/ast.go"), ("modcache", (self.module / "klog.go").as_posix())}
        self.assertEqual(restart.module_root(answers, selected), self.module)

    def test_hiding_removes_the_tree_and_zip_until_restored(self):
        rename = Path.rename

        def require_writable_directory(source, destination):
            mode = source.lstat().st_mode
            if os.name == "posix" and stat.S_ISDIR(mode) and not mode & stat.S_IWUSR:
                raise PermissionError("renaming this directory requires owner write permission")
            return rename(source, destination)

        before = restart.cache_manifest(self.cache)
        extracted = self.cache / self.module
        mode = stat.S_IMODE(extracted.stat().st_mode)
        with mock.patch.object(Path, "rename", require_writable_directory):
            renamed = restart.hide_module(self.cache, self.module)
            self.assertFalse(extracted.exists())
            downloads = self.cache / "cache/download/k8s.io/klog/v2/@v"
            self.assertFalse((downloads / "v2.1.0.zip").exists())
            self.assertTrue((downloads / "v2.1.0.mod").exists())
            self.assertEqual(len(renamed), 3)
            self.assertEqual(stat.S_IMODE(renamed[0][1].stat().st_mode), mode)
            restart.restore_module(renamed)
        self.assertEqual(stat.S_IMODE(extracted.stat().st_mode), mode)
        self.assertEqual(restart.cache_manifest(self.cache), before)

    def test_hiding_rolls_back_a_partial_move(self):
        rename = Path.rename

        def fail_on_zip(source, destination):
            if source.suffix == ".zip":
                raise PermissionError("renaming the dependency zip failed")
            return rename(source, destination)

        before = restart.cache_manifest(self.cache)
        with mock.patch.object(Path, "rename", fail_on_zip), self.assertRaises(PermissionError):
            restart.hide_module(self.cache, self.module)
        self.assertEqual(restart.cache_manifest(self.cache), before)

    def test_a_module_that_is_not_extracted_is_blocked(self):
        with self.assertRaises(restart.Blocked):
            restart.hide_module(self.cache, Path("example.test/missing@v1.0.0"))


class CrashTests(unittest.TestCase):
    @unittest.skipUnless(os.name == "posix", "requires SIGKILL")
    def test_kill_records_the_daemon_exit_instead_of_the_shutdown_command(self):
        daemon = self.sleeper()
        before = time.monotonic()
        exit_code, killed, signal_at = restart.kill_daemon(daemon)
        self.assertEqual((exit_code, killed), (-signal.SIGKILL, True))
        self.assertLessEqual(before, signal_at)
        self.assertLessEqual(signal_at, time.monotonic())
        finished = subprocess.Popen([sys.executable, "-c", "pass"])
        finished.wait()
        self.assertEqual(restart.kill_daemon(finished), (0, False, None))

    def test_candidate_failure_survives_failed_engine_teardown(self):
        with tempfile.TemporaryDirectory() as work, tempfile.TemporaryFile() as pipe:
            runtime = Path(work)
            args = SimpleNamespace(broker=Path("goplsd"), engine=True, timeout=1)
            daemon = SimpleNamespace(pid=1234, args=["goplsd", "serve", "--engine", "--share-packages"])
            process = SimpleNamespace(stdout=pipe, stdin=pipe)
            peer = SimpleNamespace(initialize=lambda _: None, close=lambda: None)
            trace = SimpleNamespace(tree=[], own=lambda *_: nullcontext(),
                                    call=lambda _, action, *values: action(*values))
            with mock.patch.object(restart.scale_request_path, "serve", return_value=nullcontext(daemon)), \
                    mock.patch.object(restart.scale, "process", return_value=nullcontext(process)), \
                    mock.patch.object(restart.scale, "Peer", return_value=peer), \
                    mock.patch.object(restart, "saved_project", return_value={"id": "project"}), \
                    mock.patch.object(restart.navigation, "require_engine_command"), \
                    mock.patch.object(restart.scale_request_path, "control", side_effect=OSError("status unavailable")):
                invoke = lambda: restart.service(args, {}, {}, runtime, trace, runtime, registered={"id": "project"})
                with self.assertRaisesRegex(restart.navigation.CandidateFailure, "wrong answer"):
                    with invoke():
                        raise restart.navigation.CandidateFailure("wrong answer")
                with self.assertRaisesRegex(OSError, "status unavailable"):
                    with invoke():
                        pass

    def test_each_crash_point_reads_its_own_status(self):
        busy = {"manager": {"pending": 1, "active": 1}, "index": {"artifactStore": {"pending": 0}}}
        saving = {"manager": {"pending": 0}, "index": {"artifactStore": {"pending": 2}}}
        self.assertTrue(restart.crash_point("crash-active-read", busy, reading=True))
        self.assertFalse(restart.crash_point("crash-active-read", saving, reading=True))
        for name in ("crash-queued-save", "crash-shutdown"):
            with self.subTest(name=name):
                self.assertTrue(restart.crash_point(name, saving))
                self.assertFalse(restart.crash_point(name, busy))
        self.assertFalse(restart.crash_point("crash-queued-save", {"manager": {}, "index": None}))

    def test_successor_crash_requires_a_validated_unpublished_generation(self):
        prior = {"contextId": "c1", "generation": 1, "backendEpoch": 2}
        loading = {"identity": prior, "indexed": True, "state": "loading", "fresh": False}
        with tempfile.TemporaryDirectory() as work:
            marker = Path(work) / "reached"
            status = {"manager": {"contexts": [loading]}, "index": {"busySlots": 0}}
            self.assertFalse(restart.successor_publication_point(status, prior, marker))
            marker.write_text("c1 2 2\n")
            self.assertTrue(restart.successor_publication_point(status, prior, marker))
            for entry in (dict(loading, state="ready"), dict(loading, fresh=True), dict(loading, indexed=False),
                          dict(loading, identity=dict(prior, generation=2))):
                with self.subTest(entry=entry):
                    self.assertFalse(restart.successor_publication_point(
                        {"manager": {"contexts": [entry]}}, prior, marker))
            for invalid in ("c2 2 2\n", "c1 1 2\n", "c1 2 3\n", ""):
                with self.subTest(marker=invalid), self.assertRaises(restart.Blocked):
                    marker.write_text(invalid)
                    restart.successor_publication_point(status, prior, marker)

    def test_successor_edit_matches_the_manifest_with_only_that_file_changed(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            path = root / "probe.go"
            original = b"package probe\n"
            path.write_bytes(original)
            (root / "other.go").write_bytes(b"package probe\n")
            before, after, data = restart.plan_successor_edit(root, path.name)
            self.assertEqual(path.read_bytes(), original)
            self.assertEqual(before, restart.guard.snapshot_checkout(root)["sha256"])
            restart.edits.write_files(root, {path.name: data}, atomic=True)
            self.assertEqual(after, restart.guard.snapshot_checkout(root)["sha256"])
            (root / "other.go").write_bytes(b"package probe\nconst changed = 1\n")
            self.assertNotEqual(after, restart.guard.snapshot_checkout(root)["sha256"])

    def test_an_active_read_needs_an_active_request_and_the_outstanding_read(self):
        queued = {"manager": {"pending": 1, "active": 0, "queued": 1}}
        active = {"manager": {"pending": 1, "active": 1, "queued": 0}}
        self.assertFalse(restart.crash_point("crash-active-read", queued, reading=True))
        self.assertFalse(restart.crash_point("crash-active-read", active, reading=False))
        self.assertTrue(restart.crash_point("crash-active-read", active, reading=True))

    def test_only_readiness_failures_count_as_interrupted(self):
        failure = restart.navigation.CandidateFailure
        self.assertTrue(restart.interrupted(failure("saved navigation did not become ready: ['not_ready']")))
        self.assertTrue(restart.interrupted(failure("saved navigation exceeded the scenario deadline")))
        self.assertFalse(restart.interrupted(failure("saved navigation differs from the frozen oracle or failed to publish a generation")))
        self.assertFalse(restart.interrupted(failure("indexed navigation changed the frozen checkout")))

    def test_epochs_skip_contexts_without_an_identity(self):
        status = {"manager": {"contexts": [{"identity": {"backendEpoch": 7}}, {"state": "initializing"},
                                           {"identity": {"generation": 1}}]}}
        self.assertEqual(restart.epochs(status), {7})

    def test_restart_reads_the_original_registration_without_creating_it(self):
        project = {"id": "p-1", "available": True, "revision": 2, "profiles": {"default": {"goarch": "arm64"}}}
        args, directory, env = SimpleNamespace(), Path("runtime"), {}
        with mock.patch.object(restart.scale_request_path, "control", return_value=project) as control:
            self.assertEqual(restart.saved_project(args, directory, env, project), project)
            control.assert_called_once_with(args, directory, env, "project", "get", "--id", project["id"])
        for observed in (dict(project, revision=1), dict(project, available=False), dict(project, profiles={})):
            with self.subTest(observed=observed), mock.patch.object(restart.scale_request_path, "control", return_value=observed):
                with self.assertRaisesRegex(restart.navigation.CandidateFailure, "registration changed"):
                    restart.saved_project(args, directory, env, project)
        with mock.patch.object(restart.scale_request_path, "control", side_effect=subprocess.CalledProcessError(1, ["project", "get"])):
            with self.assertRaisesRegex(restart.navigation.CandidateFailure, "project is unavailable"):
                restart.saved_project(args, directory, env, project)

    def test_descendants_follow_the_whole_tree(self):
        children = restart.process_tree(" 10  1\n 11 10\n 12 11\n 13 10\n 20  1\nPID PPID\n")
        self.assertEqual(sorted(restart.descendants(children, 10)), [11, 12, 13])
        self.assertEqual(restart.descendants(children, 20), [])

    def sleeper(self):
        child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"])

        def stop():
            if child.poll() is None:
                child.kill()
            child.wait()
        self.addCleanup(stop)
        return child

    @unittest.skipUnless(os.name == "posix", "uses POSIX ps process identities")
    def test_survivors_match_both_pid_and_start_time(self):
        child = self.sleeper()
        finished = subprocess.Popen([sys.executable, "-c", "pass"])
        finished.wait()
        owned = restart.process_starts([child.pid, finished.pid])
        self.assertEqual(list(owned), [child.pid])
        self.assertEqual(restart.survivors({**owned, finished.pid: "Thu Jan  1 00:00:00 1970"}, 0.2), owned)
        # The same pid with another start time is another process.
        self.assertEqual(restart.survivors({child.pid: "Thu Jan  1 00:00:00 1970"}, 0.2), {})

    @unittest.skipUnless(os.name == "posix", "uses POSIX ps process identities and SIGKILL")
    def test_cleanup_kills_only_a_process_with_its_owned_start_time(self):
        child = self.sleeper()
        restart.kill_owned({child.pid: "Thu Jan  1 00:00:00 1970"})
        time.sleep(.2)
        self.assertIsNone(child.poll())
        restart.kill_owned(restart.process_starts([child.pid]))
        self.assertEqual(child.wait(timeout=10), -signal.SIGKILL)

    def test_crash_verdict_rejects_each_unsafe_outcome(self):
        def life(errors=0, unavailable=None, epoch=9, project="p-1"):
            return {"index": {"artifactStoreUnavailable": unavailable} if unavailable else {}, "project": project,
                    "answers": {"counters": counters(hits=3, errors=errors), "identity": {"backendEpoch": epoch}}}
        def verdict(background, orphans, restarted, name="c", evidence=None):
            return restart.crash_verdict(name, background, orphans, restarted, {7}, "p-1", evidence)[0]
        self.assertEqual(verdict({"error": "EOFError"}, [], life()), "PASS")
        self.assertEqual(verdict({"wrong": "differs"}, [], life()), "FAIL")
        self.assertEqual(verdict({}, [123], life()), "FAIL")
        self.assertEqual(verdict({}, [], life(unavailable="locked")), "FAIL")
        self.assertEqual(verdict({}, [], life(errors=1)), "FAIL")
        self.assertEqual(verdict({}, [], life(epoch=7)), "FAIL")
        self.assertEqual(verdict({}, [], life(project="p-2")), "FAIL")
        read = {"readOutstandingAtKill": True, "signalAt": 2.0}
        self.assertEqual(verdict({"answers": {}, "finishedAt": 3.0}, [], life(),
                                 "crash-active-read", read), "BLOCKED")
        self.assertEqual(verdict({"error": "EOF", "finishedAt": 1.0}, [], life(),
                                 "crash-active-read", read), "BLOCKED")
        self.assertEqual(verdict({"error": "EOF", "finishedAt": 3.0}, [], life(),
                                 "crash-active-read", read), "PASS")
        self.assertEqual(verdict({"error": "EOF", "finishedAt": 3.0}, [], life(),
                                 "crash-active-read", {"readOutstandingAtKill": False, "signalAt": 2.0}), "BLOCKED")
        for evidence in (None, {"writerHeld": False, "pendingAtKill": 2},
                         {"writerHeld": True, "pendingAtKill": 0}):
            with self.subTest(evidence=evidence):
                self.assertEqual(verdict({"error": "EOF"}, [], life(), "crash-queued-save", evidence), "BLOCKED")
        self.assertEqual(verdict({"error": "EOF"}, [], life(), "crash-queued-save",
                                 {"writerHeld": True, "pendingAtKill": 2}), "PASS")


@unittest.skipUnless(os.name == "posix", "uses a POSIX Unix socket that can be unlinked while bound")
class BeginShutdownTests(unittest.TestCase):
    """Drive begin_shutdown with a stand-in shutdown command and a real listener."""

    def setUp(self):
        temporary = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(str(self.directory / "broker.sock"))
        self.addCleanup(listener.close)
        self.daemon = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"])

        def stop():
            if self.daemon.poll() is None:
                self.daemon.kill()
            self.daemon.wait()
        self.addCleanup(stop)

    def begin(self, body, seconds=10):
        program = self.directory / "goplsd"
        program.write_text(textwrap.dedent(f"""\
            #!{sys.executable}
            import pathlib, sys
            runtime = pathlib.Path(sys.argv[sys.argv.index("--runtime-dir") + 1])
            {body}
            """))
        program.chmod(0o755)
        scenarios = restart.Scenarios.__new__(restart.Scenarios)
        scenarios.args, scenarios.env = SimpleNamespace(broker=program), dict(os.environ)
        return scenarios.begin_shutdown(self.directory, self.daemon, seconds=seconds)

    def test_a_failed_request_that_leaves_the_listener_has_not_begun(self):
        # The listener never goes, so this waits for the whole bound; the stub has exited by then.
        self.assertEqual(self.begin("sys.exit(1)", seconds=3), {"began": False, "exitCode": 1})

    def test_a_listener_withdrawn_by_a_live_daemon_has_begun(self):
        self.assertTrue(self.begin('(runtime / "broker.sock").unlink()')["began"])

    def test_an_exited_daemon_has_not_begun(self):
        self.daemon.kill()
        self.daemon.wait()
        self.assertFalse(self.begin('(runtime / "broker.sock").unlink()')["began"])

    def test_artifact_writer_stays_blocked_until_the_fault_is_released(self):
        database = self.directory / "artifacts-0123456789abcdef.db"
        with closing(sqlite3.connect(database, timeout=0)) as writer:
            writer.execute("PRAGMA journal_mode=WAL")
            writer.execute("CREATE TABLE payload (data TEXT)")
            with self.assertRaisesRegex(RuntimeError, "release the lock"), restart.hold_store_writer(self.directory):
                self.assertEqual(writer.execute("SELECT COUNT(*) FROM payload").fetchone(), (0,))
                with self.assertRaisesRegex(sqlite3.OperationalError, "locked"):
                    writer.execute("INSERT INTO payload VALUES ('before')")
                raise RuntimeError("release the lock")
            with writer:
                writer.execute("INSERT INTO payload VALUES ('after')")
            self.assertEqual(writer.execute("SELECT data FROM payload").fetchall(), [("after",)])


class OfflineMissingModuleTests(unittest.TestCase):
    """The copied module cache is the module-cache root of both lifetimes."""

    module = Path("example.test/dep@v1.0.0")

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        base = Path(temporary.name).resolve()
        checkout, sdk, cache, work = (base / name for name in ("checkout", "sdk", "modcache", "work"))
        for directory in (checkout, sdk, cache / self.module, cache / "cache/download/example.test/dep/@v", work):
            directory.mkdir(parents=True)
        (checkout / "main.go").write_text("package main\n")
        (cache / self.module / "dep.go").write_text("package dep\n")
        (cache / "cache/download/example.test/dep/@v/v1.0.0.zip").write_text("zip")
        roots, fixed = {"checkout": checkout}, {"sdk": sdk, "modcache": cache}
        files = {("checkout", "main.go"), ("modcache", (self.module / "dep.go").as_posix())}
        env = {"GOMODCACHE": str(cache)}
        spec = {"moduleCache": str(cache), "tags": [], "indexTests": False}
        expected = {"queries": [], "answers": {"q": {"definition": [["checkout", "main.go", 0, 0, 0, 3]]}}}
        layout = SimpleNamespace(roots=roots, fixed=fixed, patterns=["./..."])
        tree = (checkout, env, restart.oracle_test_scope.Scope(roots, fixed), files)
        self.scenarios = restart.Scenarios(SimpleNamespace(go="go", timeout=5), spec, env, tree, expected, 1, work, layout)
        self.copy = work / "modcache"

    def graph(self, go, root, env, patterns, tags, timeout, tests=False):
        cache = Path(env["GOMODCACHE"])
        return {"main": {"Dir": str(root), "GoFiles": ["main.go"]},
                "dep": {"Dir": str(cache / self.module), "GoFiles": ["dep.go"]}}

    def test_both_lifetimes_map_answers_in_the_copied_cache(self):
        trees = []

        def answers(peer, trace, directory, env=None, *, tree=None, **_):
            trees.append(tree)
            raise restart.scale.RPCError("tools/call", -32000, {"code": restart.LOAD_FAILURE})

        def life(directory, store=None, env=None, saves=False, *, tree=None, **_):
            trees.append(tree)

        @contextmanager
        def service(*_):
            yield None, None, "p-1"

        self.scenarios.answers, self.scenarios.life = answers, life
        with mock.patch.object(restart.oracle_test_scope, "graph", self.graph), \
                mock.patch.object(restart, "service", service), mock.patch.object(restart.runtime, "Trace", nullcontext):
            result = self.scenarios.offline_missing_module()
        self.assertEqual(result["status"], "PASS")
        self.assertEqual(len(trees), 2)
        for tree in trees:
            self.assertIsNotNone(tree)
            self.assertEqual(tree[1]["GOMODCACHE"], str(self.copy))
            self.assertEqual(tree[2].identify(self.copy / self.module / "dep.go"),
                             ("modcache", (self.module / "dep.go").as_posix()))

    def test_a_copy_that_selects_other_sources_is_blocked(self):
        def graph(*arguments, **keywords):
            packages = self.graph(*arguments, **keywords)
            packages["dep"]["GoFiles"] = []
            return packages
        restart.shutil.copytree(self.scenarios.spec["moduleCache"], self.copy)
        with mock.patch.object(restart.oracle_test_scope, "graph", graph):
            with self.assertRaises(restart.Blocked):
                self.scenarios.cache_tree(self.copy, {"GOMODCACHE": str(self.copy)})


@unittest.skipUnless(os.name == "posix", "uses a POSIX Unix socket that can be unlinked while bound")
class StaleSocketTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(dir="/tmp")
        self.path = Path(self.temporary.name) / "broker.sock"

    def tearDown(self):
        self.temporary.cleanup()

    def bind(self):
        import socket
        listener = socket.socket(socket.AF_UNIX)
        listener.bind(str(self.path))
        self.addCleanup(listener.close)

    def test_a_replaced_socket_ends_the_wait(self):
        self.assertIsNone(restart.socket_identity(self.path))
        self.bind()
        stale = restart.socket_identity(self.path)
        self.path.unlink()
        self.bind()
        restart.await_rebind(self.path, stale, SimpleNamespace(poll=lambda: None), 1)

    def test_the_stale_socket_alone_times_out_or_reports_the_exit(self):
        self.bind()
        stale = restart.socket_identity(self.path)
        with self.assertRaises(TimeoutError):
            restart.await_rebind(self.path, stale, SimpleNamespace(poll=lambda: None), 0.1)
        with self.assertRaisesRegex(RuntimeError, "exited"):
            restart.await_rebind(self.path, stale, SimpleNamespace(poll=lambda: 1), 1)


class KeyChangeTests(unittest.TestCase):
    def test_sdk_identity_binds_the_sdk_binary_and_refuses_a_launcher(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work).resolve()
            executable = root / "bin/go"
            executable.parent.mkdir()
            executable.write_bytes(b"physical Go executable")
            launcher = root / "go-wrapper"
            launcher.write_bytes(b"toolchain launcher")
            settings = restart.json.dumps({"GOVERSION": "go1.27.4", "GOROOT": str(root),
                                           "GOHOSTOS": "linux", "GOHOSTARCH": "arm64"})
            with mock.patch.object(restart.scale, "run", return_value=settings):
                path, identity = restart.sdk_identity(executable, {}, 5)
                self.assertEqual(path, root)
                self.assertEqual(identity, {"version": "go1.27.4", "host": "linux/arm64",
                                            "sha256": restart.scale.digest(executable)})
                with self.assertRaisesRegex(restart.Blocked, "not a toolchain launcher"):
                    restart.sdk_identity(launcher, {}, 5)

    @unittest.skipUnless(os.name == "posix", "requires executable symlinks")
    def test_alternate_sdk_path_selects_the_physical_go(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work).resolve() / "sdk"
            physical = root / "bin" / "go"
            physical.parent.mkdir(parents=True)
            physical.write_bytes(b"physical Go executable")
            alias = Path(work) / "go-alt"
            alias.symlink_to(physical)
            settings = restart.json.dumps({"GOVERSION": "go1.27.5", "GOROOT": str(root),
                                           "GOHOSTOS": "linux", "GOHOSTARCH": "amd64"})
            with mock.patch.object(restart.scale, "run", return_value=settings):
                selected_root, _, executable, environment = restart.selected_alternate_sdk(
                    alias, {"PATH": "fallback"}, 5)
            self.assertEqual(selected_root, root)
            self.assertEqual(executable, physical)
            self.assertEqual(environment["PATH"].split(os.pathsep), [str(root / "bin"), "fallback"])

    def test_workspace_removal_drops_its_direct_patterns_and_one_exact_use(self):
        source = b"go 1.27.0\nuse (\n\t.\n\t./api\n\t./api-client\n)\n"
        patterns = ["./...", "./api/rpc/...", "./api-client/..."]
        modules = [".", "api", "api-client"]
        change = {"module": "api", "before": "\t./api\n"}
        after, selected, members = restart.workspace_removal(source, patterns, modules, change)
        self.assertEqual(after, source.replace(b"\t./api\n", b""))
        self.assertEqual(selected, ["./...", "./api-client/..."])
        self.assertEqual(members, [".", "api-client"])
        with self.assertRaisesRegex(restart.Blocked, "pinned use entry"):
            restart.workspace_removal(source + b"\t./api\n", patterns, modules, change)
        with self.assertRaisesRegex(restart.Blocked, "no directly listed packages"):
            restart.workspace_removal(source, ["./..."], modules, change)

    def test_a_change_to_every_key_must_restore_nothing(self):
        def verdict(changed, reverted=counters(hits=5)):
            return restart.key_change_verdict(None, changed, reverted, every_key=True)[0]
        self.assertEqual(verdict(counters(misses=5)), "PASS")
        self.assertEqual(verdict(counters(hits=1, misses=4)), "FAIL")
        self.assertEqual(verdict(counters()), "BLOCKED")
        self.assertEqual(verdict(counters(misses=5), counters(misses=5)), "FAIL")
        self.assertEqual(verdict(counters(misses=4, errors=1)), "FAIL")

    def test_sdk_revert_must_recover_at_least_the_unchanged_baseline(self):
        baseline = counters(hits=5, misses=1)
        def verdict(base, reverted):
            return restart.key_change_verdict(base, counters(misses=6), reverted, every_key=True)[0]
        self.assertEqual(verdict(baseline, counters(hits=5)), "PASS")
        self.assertEqual(verdict(baseline, counters(hits=4)), "FAIL")
        self.assertEqual(verdict(counters(misses=6), counters(hits=5)), "BLOCKED")

    def test_a_partial_change_must_miss_where_the_baseline_hit(self):
        baseline = counters(hits=5, misses=1)
        def verdict(changed, reverted=counters(hits=5, misses=1), base=baseline):
            return restart.key_change_verdict(base, changed, reverted, every_key=False)[0]
        self.assertEqual(verdict(counters(hits=3, misses=3)), "PASS")
        self.assertEqual(verdict(counters(hits=5, misses=1)), "FAIL")
        self.assertEqual(verdict(counters(hits=3, misses=3), counters(hits=4, misses=2)), "FAIL")
        self.assertEqual(verdict(counters(hits=3, misses=3), counters(hits=5, errors=1)), "FAIL")
        self.assertEqual(verdict(counters(misses=6), base=counters(misses=6)), "BLOCKED")

    def test_the_embedded_asset_is_chosen_deterministically(self):
        record = {"embeddedInputs": {"b/pkg": {"x.txt": {"path": "b/x.txt", "sha256": "1"}},
                                     "a/pkg": {"z.tmpl": {"path": "a/z.tmpl", "sha256": "2"},
                                               "y.tmpl": {"path": "a/y.tmpl", "sha256": "3"}}}}
        self.assertEqual(restart.embedded_asset(record), Path("a/y.tmpl"))
        self.assertIsNone(restart.embedded_asset({"embeddedInputs": {}}))
        self.assertIsNone(restart.embedded_asset({}))

    def test_api_edit_adds_a_unique_probe_after_the_original_source(self):
        source = b"package probe\n\nfunc Original() {}\n"
        changed, query = restart.api_probe("probe.go", source)
        self.assertTrue(changed.startswith(source))
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            (root / "probe.go").write_bytes(changed)
            offset, _ = restart.oracle.query_point(root, query)
            self.assertGreater(offset, len(source))
            self.assertTrue(changed[offset:].startswith(restart.API_NAME.encode()))
        with self.assertRaisesRegex(restart.Blocked, "probe names already occur"):
            restart.api_probe("probe.go", changed)

    def test_the_changed_oracle_must_find_the_added_declaration_and_use(self):
        declaration = ["checkout", "probe.go", 4, 6, 4, 23]
        use = ["checkout", "probe.go", 5, 28, 5, 45]
        baseline = {"existing": {"definition": [["checkout", "probe.go", 2, 5, 2, 13]]}}
        api = {"definition": [declaration], "references": [declaration, use]}
        changed = dict(baseline, **{restart.API_QUERY: api})
        self.assertEqual(restart.check_api_oracle(baseline, changed, "probe.go"), api)
        for result in (baseline, dict(changed, existing={}),
                       dict(baseline, **{restart.API_QUERY: dict(api, references=[declaration])})):
            with self.subTest(result=result), self.assertRaisesRegex(restart.Blocked, "independent API oracle"):
                restart.check_api_oracle(baseline, result, "probe.go")


class FullFileSystemTests(unittest.TestCase):
    # The first-load batch of a real corpus on a small file system: the chunks that fit were saved.
    PARTIAL = {"saved": 256, "failed": 2941, "dropped": 0, "pending": 0}
    # The same batch when nothing at all was saved.
    NOTHING = {"saved": 0, "failed": 3197, "dropped": 0, "pending": 0}

    @staticmethod
    def life(unavailable=None, store=None, errors=0, saved=None, edit=None):
        index = {"artifactStore": store} if store else {}
        if unavailable:
            index["artifactStoreUnavailable"] = unavailable
        return {"index": index, "saved": saved, "edit": edit, "answers": {"counters": counters(hits=2, errors=errors)}}

    @staticmethod
    def edit(saved, failed=2941, retried=0, errors=0):
        """The recovered lifetime's cumulative save counters after the edit's batch drained."""
        return {"file": "pkg/leaf.go",
                "saved": {"saved": saved, "failed": failed, "dropped": 0, "pending": 0, "retried": retried, "retryDropped": 0, "retryReleased": 0},
                "answers": {"counters": counters(errors=errors)}}

    def verdict(self, recovered):
        full = self.life(unavailable="no space left")
        filling = self.life(store={"saved": 3, "failed": 2})
        return restart.full_filesystem_verdict(full, filling, recovered)[0]

    def test_the_capacity_policy_needs_each_phase(self):
        full = self.life(unavailable="no space left")
        filling = self.life(store={"saved": 3, "failed": 2})
        recovered = self.life(saved={"saved": 5})
        self.assertEqual(restart.full_filesystem_verdict(full, filling, recovered)[0], "PASS")
        self.assertEqual(restart.full_filesystem_verdict(self.life(), filling, recovered)[0], "FAIL")
        self.assertEqual(restart.full_filesystem_verdict(full, self.life(store={"saved": 5}), recovered)[0], "BLOCKED")
        self.assertEqual(restart.full_filesystem_verdict(full, self.life(unavailable="full"), recovered)[0], "PASS")
        for broken in (self.life(unavailable="full", saved={"saved": 5}), self.life(errors=1, saved={"saved": 5}),
                       self.life(saved={"saved": 0})):
            with self.subTest(recovered=broken):
                self.assertEqual(restart.full_filesystem_verdict(full, filling, broken)[0], "FAIL")

    def test_a_first_load_that_saved_the_chunks_that_fit_passes(self):
        # The edit's one artifact was saved, and its commit retried every refused artifact.
        recovered = self.life(saved=self.PARTIAL, edit=self.edit(saved=256 + 1 + 2941, retried=2941))
        self.assertEqual(self.verdict(recovered), "PASS")
        self.assertEqual(restart.recovery_evidence(recovered),
                         {"firstLoad": {"saved": 256, "failed": 2941, "dropped": 0, "retried": 0, "retryDropped": 0, "retryReleased": 0,
                                        "artifacts": 3197},
                          "edit": {"file": "pkg/leaf.go",
                                   "batch": {"saved": 2942, "failed": 0, "dropped": 0, "retried": 2941, "retryDropped": 0, "retryReleased": 0,
                                             "artifacts": 1},
                                   "retainedSaved": True}})

    def test_a_retry_refused_again_is_evidence_not_a_failure(self):
        recovered = self.life(saved=self.PARTIAL, edit=self.edit(saved=257, failed=2 * 2941, retried=2941))
        self.assertEqual(self.verdict(recovered), "PASS")
        edit = restart.recovery_evidence(recovered)["edit"]
        self.assertEqual((edit["batch"]["artifacts"], edit["retainedSaved"]), (1, False))
        self.assertEqual(self.verdict(self.life(saved=self.PARTIAL, edit=self.edit(saved=256, failed=2942))), "PASS")

    def test_a_first_load_that_saved_nothing_fails_even_after_a_saved_edit(self):
        self.assertEqual(self.verdict(self.life(saved=self.NOTHING, edit=self.edit(saved=1, failed=3197))), "FAIL")
        self.assertEqual(self.verdict(self.life(saved=self.NOTHING)), "FAIL")
        self.assertEqual(self.verdict(self.life(saved=None)), "FAIL")

    def test_an_unavailable_store_fails_despite_saved_chunks(self):
        self.assertEqual(self.verdict(self.life(unavailable="no space left", saved=self.PARTIAL, edit=self.edit(saved=257))), "FAIL")

    def test_a_damaged_payload_read_fails_before_or_after_the_edit(self):
        self.assertEqual(self.verdict(self.life(errors=1, saved=self.PARTIAL, edit=self.edit(saved=257))), "FAIL")
        self.assertEqual(self.verdict(self.life(saved=self.PARTIAL, edit=self.edit(saved=257, errors=1))), "FAIL")

    def test_a_first_batch_that_fit_passes_without_an_edit(self):
        recovered = self.life(saved={"saved": 3197, "failed": 0, "dropped": 0, "pending": 0})
        self.assertEqual(self.verdict(recovered), "PASS")
        self.assertEqual(restart.recovery_evidence(recovered),
                         {"firstLoad": {"saved": 3197, "failed": 0, "dropped": 0, "retried": 0, "retryDropped": 0, "retryReleased": 0,
                                        "artifacts": 3197},
                          "edit": None})

    def test_fill_writes_until_the_file_system_refuses(self):
        class Volume:
            def __init__(self, free):
                self.free, self.data = free, 0
            def write(self, block):
                if len(block) > self.free:
                    raise OSError(errno.ENOSPC, "No space left on device")
                self.free -= len(block)
                self.data += len(block)
                return len(block)
            def fileno(self):
                return -1
            def __enter__(self):
                return self
            def __exit__(self, *_):
                return False
        volume = Volume((3 << 20) + (5 << 10) + 700)
        with mock.patch("acceptance_restart.open", lambda *_, **__: volume, create=True), \
                mock.patch("os.fsync", side_effect=OSError(errno.ENOSPC, "full")):
            self.assertEqual(restart.fill(Path("filler")), volume.data)
        self.assertLess(volume.free, 512)

    def test_the_file_system_is_full_before_a_client_attaches(self):
        events = []

        @contextmanager
        def serve(*_args, **_options):
            events.append("daemon")
            yield SimpleNamespace(pid=1)

        @contextmanager
        def process(*_args):
            events.append("attach")
            yield SimpleNamespace(stdout=SimpleNamespace(fileno=lambda: 0), stdin=SimpleNamespace(fileno=lambda: 0))

        def control(_options, _directory, _env, *words):
            events.append(words[0])
            return {"id": "p", "index": {"artifactStore": {"failed": 1}}}

        with tempfile.TemporaryDirectory() as directory:
            runner = SimpleNamespace(args=SimpleNamespace(broker="goplsd", timeout=1), spec={"indexTests": True, "tags": []},
                                     env={"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0", "GOWORK": "off",
                                          "GOFLAGS": "-mod=readonly"},
                                     tree=(Path(directory),), answers=lambda *_: {"counters": {}})
            with mock.patch.object(restart.scale_request_path, "serve", serve), \
                    mock.patch.object(restart.scale_request_path, "control", control), \
                    mock.patch.object(restart.scale, "process", process), \
                    mock.patch.object(restart.scale, "Peer"), \
                    mock.patch.object(restart.indexed_scale, "wait_for_saves", lambda *_: {"failed": 1}), \
                    mock.patch.object(restart, "fill", lambda _: events.append("fill") or 7), \
                    mock.patch.object(restart.runtime, "Trace", mock.MagicMock()):
                life = restart.Scenarios.filling_life(runner, Path(directory), Path("store"), Path("filler"))
        self.assertEqual(events, ["daemon", "project", "fill", "attach", "status"])
        self.assertEqual(life["fillerBytes"], 7)

    def test_fill_raises_other_errors(self):
        class Broken:
            def write(self, block):
                raise OSError(errno.EIO, "I/O error")
            def __enter__(self):
                return self
            def __exit__(self, *_):
                return False
        with mock.patch("acceptance_restart.open", lambda *_, **__: Broken(), create=True):
            with self.assertRaises(OSError):
                restart.fill(Path("filler"))

    def test_only_an_empty_small_mount_is_accepted(self):
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(restart.Blocked, "mount point"):
                restart.dedicated_filesystem(Path(directory))
            small = SimpleNamespace(total=4 << 20)
            with mock.patch("os.path.ismount", return_value=True), mock.patch("shutil.disk_usage", return_value=small):
                self.assertEqual(restart.dedicated_filesystem(Path(directory)), Path(directory).resolve())
                (Path(directory) / "x").touch()
                with self.assertRaisesRegex(restart.Blocked, "not empty"):
                    restart.dedicated_filesystem(Path(directory))
            large = SimpleNamespace(total=4 << 30)
            with mock.patch("os.path.ismount", return_value=True), mock.patch("shutil.disk_usage", return_value=large):
                with self.assertRaisesRegex(restart.Blocked, "too large"):
                    restart.dedicated_filesystem(Path(directory))

    def test_without_a_mount_only_macos_can_make_one(self):
        with mock.patch.object(restart.sys, "platform", "linux"), self.assertRaisesRegex(restart.Blocked, "small-filesystem"):
            with restart.small_filesystem(Path("/nonexistent"), None):
                pass


class RecoveredLifeTests(unittest.TestCase):
    """Drive the recovered lifetime with stand-ins for the service and its client."""

    source = b"package leaf\n\nfunc F() {}\n"

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        (self.root / "pkg").mkdir()
        self.path = self.root / "pkg" / "leaf.go"
        self.path.write_bytes(self.source)
        self.scenarios = restart.Scenarios.__new__(restart.Scenarios)
        self.scenarios.args, self.scenarios.spec = SimpleNamespace(timeout=5), {}
        self.scenarios.expected = {"answers": {}, "checkoutSHA256": "prepared"}
        self.scenarios.queries = [{"file": "pkg/leaf.go"}]
        self.calls = []

    def run_life(self, drains, fail_edited=False):
        def answers(peer, trace, directory, env=None, *, tree=None, expected=None, previous=None, **_):
            self.calls.append({"expected": expected["checkoutSHA256"], "previous": previous, "source": self.path.read_bytes()})
            if previous is not None and fail_edited:
                raise restart.navigation.CandidateFailure("saved navigation differs from the frozen oracle")
            return {"identity": {"contextId": "c-1", "generation": len(self.calls)}, "counters": counters()}

        @contextmanager
        def service(*_):
            yield None, None, "p-1"

        class Trace:
            def __enter__(self):
                return self
            def __exit__(self, *_):
                return False
            def record(self):
                return {"operations": []}

        self.scenarios.answers = answers
        tree = (self.root, {"GOWORK": "off"}, None, set())
        with mock.patch.object(restart, "service", service), mock.patch.object(restart.runtime, "Trace", Trace), \
                mock.patch.object(restart.indexed_scale, "wait_for_saves", side_effect=drains), \
                mock.patch.object(restart.scale_request_path, "control", return_value={"index": {"artifactStore": {}}}):
            return self.scenarios.recovered_life(self.root / "runtime", None, tree)

    def test_refused_artifacts_are_followed_by_an_edit_that_is_restored(self):
        partial, after = {"saved": 2, "failed": 3, "pending": 0}, {"saved": 6, "failed": 3, "retried": 3, "pending": 0}
        result = self.run_life([partial, after])
        self.assertEqual(len(self.calls), 2)
        first, edited = self.calls
        self.assertEqual(first["source"], self.source)
        self.assertEqual(edited["source"], self.source + restart.SUCCESSOR_EDIT)
        self.assertEqual(edited["previous"], {"contextId": "c-1", "generation": 1})
        self.assertNotEqual(edited["expected"], first["expected"])
        self.assertEqual(first["expected"], restart.guard.snapshot_checkout(self.root)["sha256"])
        self.assertEqual(self.path.read_bytes(), self.source)
        self.assertEqual((result["saved"], result["edit"]["saved"], result["edit"]["file"]), (partial, after, "pkg/leaf.go"))
        self.assertEqual(restart.full_filesystem_verdict({"index": {"artifactStoreUnavailable": "full"}},
                                                         {"index": {"artifactStore": {"failed": 3}}}, result)[0], "PASS")
        self.assertTrue(restart.recovery_evidence(result)["edit"]["retainedSaved"])

    def test_a_first_load_that_saved_nothing_still_records_the_edit(self):
        result = self.run_life([{"saved": 0, "failed": 3, "pending": 0}, {"saved": 1, "failed": 3, "pending": 0}])
        self.assertEqual(len(self.calls), 2)
        self.assertEqual(result["edit"]["saved"]["saved"], 1)
        self.assertEqual(restart.full_filesystem_verdict({"index": {"artifactStoreUnavailable": "full"}},
                                                         {"index": {"artifactStore": {"failed": 3}}}, result)[0], "FAIL")

    def test_a_first_batch_that_fit_needs_no_edit(self):
        result = self.run_life([{"saved": 3, "failed": 0, "pending": 0}])
        self.assertEqual(len(self.calls), 1)
        self.assertIsNone(result["edit"])
        self.assertEqual(self.path.read_bytes(), self.source)

    def test_the_edit_is_restored_when_the_edited_answers_fail(self):
        with self.assertRaises(restart.navigation.CandidateFailure):
            self.run_life([{"saved": 0, "failed": 3, "pending": 0}], fail_edited=True)
        self.assertEqual(self.path.read_bytes(), self.source)


class EvidenceTests(unittest.TestCase):
    def test_a_lifetime_keeps_counters_timing_and_store_size(self):
        with tempfile.TemporaryDirectory() as directory:
            store = Path(directory)
            (store / "namespace").mkdir()
            (store / "namespace" / "db").write_bytes(b"x" * 10)
            (store / "namespace" / "db-wal").write_bytes(b"y" * 5)
            life = {"answers": {"counters": counters(hits=2) | {"typeChecks": 4, "compilerExportLoads": 1,
                                                             "stageNanos": {"source-import": 17}}, "firstCorrectAtMs": 12.5,
                                "elapsedMs": 30.0, "retries": []}, "saved": {"saved": 3}, "runtime": {"operations": []}}
            evidence = restart.life_evidence(life, store)
        self.assertEqual(evidence["storeBytes"], 15)
        self.assertEqual(evidence["counters"]["typeChecks"], 4)
        self.assertEqual(evidence["counters"]["storeHits"], 2)
        self.assertEqual(evidence["counters"]["compilerExportLoads"], 1)
        self.assertEqual(evidence["counters"]["stageNanos"]["source-import"], 17)
        self.assertEqual((evidence["firstCorrectAtMs"], evidence["saved"]), (12.5, {"saved": 3}))
        self.assertIsNone(restart.store_bytes(None))


class ReduceTests(unittest.TestCase):
    def test_reduction_keeps_failures_and_gaps_visible(self):
        def rows(*statuses):
            return {str(index): {"status": status} for index, status in enumerate(statuses)}
        self.assertEqual(restart.reduce(rows("PASS", "NOT APPLICABLE")), "PASS")
        self.assertEqual(restart.reduce(rows("PASS", "BLOCKED")), "BLOCKED")
        self.assertEqual(restart.reduce(rows("BLOCKED", "FAIL")), "FAIL")
        self.assertEqual(restart.reduce(rows("NOT APPLICABLE")), "BLOCKED")
        self.assertEqual(restart.reduce({}), "BLOCKED")


if __name__ == "__main__":
    unittest.main()
