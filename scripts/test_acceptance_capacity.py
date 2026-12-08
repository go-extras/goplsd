"""Regressions for the capacity, cancellation and frame-limit scenarios."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import textwrap
import threading
import time
import unittest
from types import SimpleNamespace
from unittest import mock

import acceptance_capacity as capacity
import scale
import scale_indexed_mcp as indexed_scale


def location(path, line, character):
    return {"uri": path.as_uri(), "range": {"start": {"line": line, "character": character},
                                             "end": {"line": line, "character": character + 1}}}


def result(locations, context="c-1"):
    return {"structuredContent": {"results": [{"locations": locations}]},
            "_meta": {indexed_scale.CONTEXT_META: {"identity": {"contextId": context}}}}


class ClassifyTests(unittest.TestCase):
    def test_each_reply_shape_keeps_its_typed_code(self):
        self.assertEqual(capacity.classify({"error": {"code": -32000, "data": {"code": "overloaded"}}})[:2],
                         ("error", "overloaded"))
        self.assertEqual(capacity.classify({"error": {"code": -32700}})[:2], ("error", -32700))
        refused = {"result": {"isError": True, "_meta": {indexed_scale.ERROR_META: {"code": "resource_exhausted"}}}}
        self.assertEqual(capacity.classify(refused)[:2], ("error", "resource_exhausted"))
        self.assertEqual(capacity.classify({"result": {"structuredContent": {}}})[0], "ok")

    def test_refusal_codes_come_from_the_frontend_message(self):
        self.assertEqual(capacity.refusal_code("goplsd: overloaded: bounded admission capacity exhausted\n"), "overloaded")
        self.assertIsNone(capacity.refusal_code("goplsd: connection refused"))


class AnswerTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        # Fixtures are siblings with the same module path, never nested.
        self.root = Path(self.temporary.name).resolve() / "f1"
        self.other = self.root.parent / "f2"
        for root in (self.root, self.other):
            root.mkdir()
            (root / "a.go").write_text(capacity.FIXTURE_SOURCE)

    def tearDown(self):
        self.temporary.cleanup()

    def test_a_definition_must_stay_in_its_own_fixture(self):
        line, character = capacity.DEFINITION
        self.assertTrue(capacity.definition_outcome(result([location(self.root / "a.go", line, character)]), self.root)["correct"])
        moved = capacity.definition_outcome(result([location(self.other / "a.go", line, character)]), self.root)
        self.assertFalse(moved["correct"])
        self.assertFalse(capacity.definition_outcome(result([location(self.root / "a.go", 0, 0)]), self.root)["correct"])
        refused = {"isError": True, "_meta": {indexed_scale.ERROR_META: {"code": "overloaded"}}}
        self.assertIn("overloaded", capacity.definition_outcome(refused, self.root)["reason"])

    def test_a_seeded_cohort_needs_every_reply_correct(self):
        line, character = capacity.DEFINITION
        good = {"jsonrpc": "2.0", "id": 1, "result": result([location(self.root / "a.go", line, character)])}
        refs = {"jsonrpc": "2.0", "id": 2,
                "result": result([location(self.root / "a.go", 5, 12)] * (capacity.REFERENCES + 1))}
        kinds = [(1, "definition"), (2, "references")]
        self.assertIsNone(capacity.mix_failure(8, kinds, {1: good, 2: refs}, self.root))
        self.assertIn("no reply", capacity.mix_failure(8, kinds, {1: good}, self.root))
        refused = {"jsonrpc": "2.0", "id": 2, "error": {"code": -32603, "data": {"code": "overloaded"}}}
        self.assertIn("overloaded", capacity.mix_failure(8, kinds, {1: good, 2: refused}, self.root))
        short = {"jsonrpc": "2.0", "id": 2, "result": result([location(self.root / "a.go", 5, 12)])}
        self.assertIn("wrong", capacity.mix_failure(8, kinds, {1: good, 2: short}, self.root))

    def test_references_need_every_location_inside_the_fixture(self):
        inside = [location(self.root / "a.go", 5, 12)] * (capacity.REFERENCES + 1)
        self.assertTrue(capacity.references_outcome(result(inside), self.root))
        self.assertFalse(capacity.references_outcome(result(inside[1:]), self.root))
        self.assertFalse(capacity.references_outcome(result(inside[1:] + [location(self.other / "a.go", 5, 12)]), self.root))


class VerdictTests(unittest.TestCase):
    def test_pending(self):
        self.assertEqual(capacity.pending_verdict([("ok", None, True), ("error", "overloaded", False)])[0], "PASS")
        self.assertEqual(capacity.pending_verdict([("ok", None, True)] * 3)[0], "BLOCKED")
        self.assertEqual(capacity.pending_verdict([("ok", None, False), ("error", "overloaded", False)])[0], "FAIL")
        self.assertEqual(capacity.pending_verdict([("error", "timeout", False)])[0], "FAIL")
        mixed = capacity.pending_verdict([("error", -32603, False), ("error", "timeout", False)])
        self.assertEqual(mixed[0], "FAIL")

    def test_cancel(self):
        suppressed, delivered = {"outcome": "suppressed"}, {"outcome": "ok", "correct": True}
        self.assertEqual(capacity.cancel_verdict([suppressed, delivered])[0], "PASS")
        self.assertEqual(capacity.cancel_verdict([delivered])[0], "BLOCKED")
        self.assertEqual(capacity.cancel_verdict([suppressed, {"outcome": "error", "code": "cancelled"}])[0], "FAIL")
        self.assertEqual(capacity.cancel_verdict([suppressed, {"outcome": "ok", "correct": False}])[0], "FAIL")

    def test_cancel_held(self):
        held = {"pending": 2, "active": 1, "deliveries": 0}
        ok = {"jsonrpc": "2.0", "id": 4, "result": {"structuredContent": {}}}
        refused = {"jsonrpc": "2.0", "id": 4, "error": {"code": -32603, "data": {"code": "cancelled"}}}
        self.assertEqual(capacity.cancel_held_verdict(held, {}, False, True, {}, True)[0], "PASS")
        idle = {"pending": 0, "active": 0, "deliveries": 0}
        self.assertEqual(capacity.cancel_held_verdict(idle, {}, False, True, {}, True)[0], "BLOCKED")
        self.assertIn("closed", capacity.cancel_held_verdict(held, {}, True, False, {}, False)[1])
        self.assertIn("cancelled", capacity.cancel_held_verdict(held, {4: refused}, False, True, {}, True)[1])
        self.assertIn("ok", capacity.cancel_held_verdict(held, {4: ok}, False, True, {}, True)[1])
        self.assertIn("pending", capacity.cancel_held_verdict(held, {}, False, False, {}, True)[1])
        self.assertIn("resumed", capacity.cancel_held_verdict(held, {}, False, True, {4: ok}, True)[1])
        self.assertIn("after the cancellations", capacity.cancel_held_verdict(held, {}, False, True, {}, False)[1])

    def test_disconnect_initializing(self):
        idle = {"pending": 0, "active": 0, "deliveries": 0}
        # A held first attach waits on an admission; the context has no client yet.
        holding = {"context": {"state": "initializing", "clients": 0}, "load": dict(idle, pending=1, active=1)}
        self.assertEqual(capacity.disconnect_verdict(holding, True, idle, None, True, 1)[0], "PASS")
        self.assertEqual(capacity.disconnect_verdict(None, False, idle, None, True, 0)[0], "BLOCKED")
        self.assertEqual(capacity.disconnect_verdict(dict(holding, context=None), True, idle, None, True, 0)[0], "BLOCKED")
        self.assertEqual(capacity.disconnect_verdict(dict(holding, load=idle), True, idle, None, True, 0)[0], "BLOCKED")
        self.assertIn("stayed pending or attached", capacity.disconnect_verdict(holding, False, idle, None, True, 0)[1])
        busy = dict(idle, deliveries=1)
        self.assertIn("left work", capacity.disconnect_verdict(holding, True, busy, None, True, 0)[1])
        self.assertIn("overloaded", capacity.disconnect_verdict(holding, True, idle, "overloaded", False, 0)[1])
        self.assertIn("correct", capacity.disconnect_verdict(holding, True, idle, None, False, 0)[1])
        self.assertIn("graph loads", capacity.disconnect_verdict(holding, True, idle, None, True, 2)[1])

    def test_hybrid_keeper(self):
        load, idle = {"pending": 1, "active": 0, "deliveries": 0}, {"pending": 0, "active": 0, "deliveries": 0}
        timeout, ok = ("error", "timeout"), ("ok", None)
        verdict = capacity.keeper_verdict
        self.assertEqual(verdict(1, timeout, 10.2, True, load, {}, True, {}, ok)[0], "PASS")
        self.assertEqual(verdict(0, timeout, 10.2, True, load, {}, True, {}, ok)[0], "BLOCKED")
        self.assertIn("no reply", verdict(1, None, 30, False, load, {}, True, {}, ok)[1])
        self.assertIn("answered", verdict(1, ok, 1, True, load, {}, True, {}, ok)[1])
        self.assertIn("not timeout", verdict(1, ("error", "backend_failure"), 10, True, load, {}, True, {}, ok)[1])
        self.assertIn("deadline", verdict(1, timeout, 29, True, load, {}, True, {}, ok)[1])
        self.assertIn("timed-out", verdict(1, timeout, 10, False, load, {}, True, {}, ok)[1])
        self.assertEqual(verdict(1, timeout, 10, True, idle, {}, True, {}, ok)[0], "BLOCKED")
        self.assertIn("suppresses", verdict(1, timeout, 10, True, load, {5: {}}, True, {}, ok)[1])
        self.assertIn("cancelled", verdict(1, timeout, 10, True, load, {}, False, {}, ok)[1])
        self.assertIn("after its keeper's load was released", verdict(1, timeout, 10, True, load, {}, True, {5: {}}, ok)[1])
        self.assertIn("after the load", verdict(1, timeout, 10, True, load, {}, True, {}, ("error", "timeout"))[1])

    def test_slow_client(self):
        self.assertEqual(capacity.slow_verdict([10.0, 12.0], True, 2, 8, True)[0], "PASS")
        self.assertEqual(capacity.slow_verdict([10.0, None], True, 2, 8, True)[0], "FAIL")
        self.assertEqual(capacity.slow_verdict([], True, 2, 8, True)[0], "FAIL")
        self.assertEqual(capacity.slow_verdict([10.0], False, 2, 8, True)[0], "FAIL")
        self.assertEqual(capacity.slow_verdict([10.0], True, 8, 8, False)[0], "BLOCKED")
        cut = json.JSONDecodeError("Expecting ',' delimiter", '{"id":1,"result":{"a":1{"id":2}', 23)
        self.assertIn("not JSON", capacity.slow_verdict([10.0], True, 1, 8, False, cut)[1])

    def test_frames(self):
        parse = {"jsonrpc": "2.0", "id": None, "error": {"code": capacity.PARSE_ERROR}}
        self.assertEqual(capacity.malformed_verdict(parse, True)[0], "PASS")
        self.assertEqual(capacity.malformed_verdict(None, False)[0], "FAIL")
        self.assertEqual(capacity.malformed_verdict({"error": {"code": -32600}}, True)[0], "FAIL")
        self.assertEqual(capacity.malformed_verdict(parse, False)[0], "FAIL")
        self.assertEqual(capacity.oversized_verdict(None, True)[0], "PASS")
        self.assertEqual(capacity.oversized_verdict({"error": {"code": -32600}}, True)[0], "PASS")
        self.assertEqual(capacity.oversized_verdict({"result": {"structuredContent": {}}}, True)[0], "FAIL")
        self.assertEqual(capacity.oversized_verdict(None, False)[0], "FAIL")


class ReleaseTests(unittest.TestCase):
    def test_a_delivery_pin_keeps_a_request_unreleased(self):
        loads = iter([{"pending": 0, "active": 0, "deliveries": 1}] * 3 + [{"pending": 0, "active": 0, "deliveries": 0}])
        original = capacity.manager_load
        capacity.manager_load = lambda *_: next(loads)
        try:
            self.assertTrue(capacity.await_released(None, None, None, 5))
            loads = iter([{"pending": 0, "active": 0, "deliveries": 1}] * 1000)
            self.assertFalse(capacity.await_released(None, None, None, .3))
        finally:
            capacity.manager_load = original


class ColdStartVerdictTests(unittest.TestCase):
    def setUp(self):
        self.first = {"code": "timeout", "waitedSeconds": capacity.INITIALIZATION_SECONDS + 1}
        self.retry = {"name": "fresh-1", "code": None, "correct": True, "elapsedSeconds": 3}

    def verdict(self, first=None, retries=None, alive=True, held=1, graph_loads=1):
        return capacity.cold_start_verdict(first or self.first, [self.retry] if retries is None else retries,
                                           alive, held, graph_loads)

    def test_a_bounded_timeout_and_one_shared_retry_pass(self):
        self.assertEqual(self.verdict()[0], "PASS")
        self.assertEqual(self.verdict(graph_loads=0)[0], "PASS")

    def test_each_broken_promise_fails(self):
        self.assertEqual(self.verdict(held=0)[0], "BLOCKED")
        self.assertIn("still held", self.verdict(first={"code": None, "waitedSeconds": 1})[1])
        self.assertIn("not timeout", self.verdict(first={"code": "backend_failure", "waitedSeconds": 130})[1])
        self.assertIn("request deadline", self.verdict(first={"code": "timeout", "waitedSeconds": 11})[1])
        self.assertIn("not bounded", self.verdict(first={"code": "timeout", "waitedSeconds": 400})[1])
        self.assertIn("exited", self.verdict(alive=False)[1])
        self.assertIn("multiplied", self.verdict(graph_loads=3)[1])
        refused = dict(self.retry, code="overloaded", correct=False)
        self.assertIn("overloaded", self.verdict(retries=[refused])[1])
        slow = dict(self.retry, elapsedSeconds=capacity.RETRY_BUDGET_SECONDS + 1)
        self.assertIn("budget", self.verdict(retries=[slow])[1])


@unittest.skipIf(os.name == "nt" or shutil.which("go") is None, "needs a POSIX shell and a go command")
class BarrierTests(unittest.TestCase):
    def test_dependency_loads_wait_for_the_release_and_are_counted(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory).resolve()
            env = dict(os.environ, GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="-mod=readonly", GOPROXY="off",
                       GOCACHE=str(work / "cache"), GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
            root = capacity.make_fixture(work / "f1", env)
            barrier = capacity.Barrier(work / "barrier", shutil.which("go"), env)
            reported = subprocess.run([barrier.go, "env", "GOROOT"], env=env, capture_output=True, text=True,
                                      timeout=60, check=True).stdout.strip()
            self.assertEqual(Path(reported), barrier.go.parent.parent)
            command = [barrier.go, "list", "-deps", capacity.GRAPH_LOAD + "Dir", "./..."]
            held = subprocess.Popen(command, cwd=root, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                deadline = time.monotonic() + 30
                while not barrier.held() and time.monotonic() < deadline:
                    time.sleep(.05)
                time.sleep(.3)
                self.assertEqual((barrier.held(), held.poll()), (1, None))
                barrier.release()
                _, stderr = held.communicate(timeout=60)
            finally:
                if held.poll() is None:
                    held.kill()
                    held.wait()
            self.assertEqual(held.returncode, 0, stderr)
            subprocess.run(command, cwd=root, env=env, capture_output=True, timeout=60, check=True)
            subprocess.run([barrier.go, "list", "-m"], cwd=root, env=env, capture_output=True, timeout=60, check=True)
            self.assertEqual(barrier.graph_loads_after_release(), 1)
            mark = barrier.close()
            again = subprocess.Popen(command, cwd=root, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                deadline = time.monotonic() + 30
                while not barrier.held(mark) and time.monotonic() < deadline:
                    time.sleep(.05)
                self.assertEqual((barrier.held(mark), again.poll()), (1, None))
            finally:
                barrier.release()
                again.wait(timeout=60)
            self.assertEqual(again.returncode, 0)

    def test_a_keeper_barrier_holds_only_package_loader_calls(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory).resolve()
            env = dict(os.environ, GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="-mod=readonly", GOPROXY="off",
                       GOCACHE=str(work / "cache"), GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
            root = capacity.make_fixture(work / "f1", env)
            barrier = capacity.Barrier(work / "barrier", shutil.which("go"), env, hold="-deps=true")
            # The shared index's form passes; the package loader's form is held.
            subprocess.run([barrier.go, "list", "-deps", "./..."], cwd=root, env=env, capture_output=True,
                           timeout=60, check=True)
            held = subprocess.Popen([barrier.go, "list", "-deps=true", "./..."], cwd=root, env=env,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                deadline = time.monotonic() + 30
                while not barrier.held() and time.monotonic() < deadline:
                    time.sleep(.05)
                self.assertEqual((barrier.held(), held.poll()), (1, None))
            finally:
                barrier.release()
                held.wait(timeout=60)
            self.assertEqual(held.returncode, 0)


class SearchVerdictTests(unittest.TestCase):
    def setUp(self):
        self.one, self.two, self.gone = Path("/tmp/f1"), Path("/tmp/f2"), Path("/tmp/f3")
        self.expected = {"c1": ("p1", self.one, "completed"), "c2": ("p2", self.two, "completed"),
                         "c3": ("p3", self.gone, "failed")}
        provenance = {"backendEpoch": "7", "generation": "1", "sequence": "3", "revision": "r"}
        self.report = {"complete": False, "contexts": [
            {"contextId": "c1", "projectId": "p1", "root": str(self.one), "state": "completed",
             "nativeResult": {"content": []}, "provenance": provenance},
            {"contextId": "c2", "projectId": "p2", "root": str(self.two), "state": "completed",
             "nativeResult": {"content": []}, "provenance": provenance},
            {"contextId": "c3", "projectId": "p3", "root": str(self.gone), "state": "failed",
             "failure": {"code": "unavailable_root"}}]}

    def verdict(self, report=None, strict=("error", "invalid_configuration", None)):
        return capacity.search_verdict(report or self.report, self.expected, strict)

    def test_an_explicit_partial_search_and_a_failed_strict_batch_pass(self):
        self.assertEqual(self.verdict()[0], "PASS")

    def test_each_hidden_or_merged_result_fails(self):
        swapped = dict(self.report, contexts=[self.report["contexts"][1], self.report["contexts"][0], self.report["contexts"][2]])
        self.assertIn("order", self.verdict(swapped)[1])
        merged = json.loads(json.dumps(self.report))
        merged["contexts"][1]["root"] = str(self.one)
        self.assertIn("another project", self.verdict(merged)[1])
        claimed = json.loads(json.dumps(self.report))
        claimed["complete"] = True
        self.assertIn("incomplete", self.verdict(claimed)[1])
        silent = json.loads(json.dumps(self.report))
        del silent["contexts"][2]["failure"]
        self.assertIn("failure code", self.verdict(silent)[1])
        bare = json.loads(json.dumps(self.report))
        del bare["contexts"][0]["provenance"]
        self.assertIn("provenance", self.verdict(bare)[1])
        self.assertIn("strict", self.verdict(strict=("ok", None, {}))[1])


class FrameTests(unittest.TestCase):
    def test_the_oversized_frame_is_one_valid_request_above_the_limit(self):
        request = {"name": "goplsd_index_batch", "arguments": {"queries": [
            {"operation": "definition", "uri": "file:///tmp/f1/a.go", "byteOffset": 42}]}}
        frame = capacity.oversized_frame(request)
        self.assertGreater(len(frame), capacity.MAX_FRAME)
        self.assertEqual(frame.count(b"\n"), 1)
        self.assertEqual(json.loads(frame)["params"], request)


class FixtureTests(unittest.TestCase):
    def test_fixtures_share_a_module_path_in_separate_repositories(self):
        with tempfile.TemporaryDirectory() as directory:
            env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
            first = capacity.make_fixture(Path(directory) / "one", env)
            second = capacity.make_fixture(Path(directory) / "two", env, references=3)
            for root in (first, second):
                self.assertIn(f"module {capacity.FIXTURE_MODULE}\n", (root / "go.mod").read_text())
                tracked = subprocess.run(["git", "-C", str(root), "ls-files"], capture_output=True, text=True, check=True).stdout
                self.assertIn("a.go", tracked)
            self.assertEqual((second / "refs.go").read_text().count("var _ = F()"), 3)
            source = (first / "a.go").read_bytes()
            offset = capacity.references_request(first)["arguments"]["queries"][0]["byteOffset"]
            self.assertEqual(source[offset:offset + 1], b"F")
            offset = capacity.definition_request(first)["arguments"]["queries"][0]["byteOffset"]
            self.assertEqual(source[offset:offset + 3], b"F()")


class ClientTests(unittest.TestCase):
    def client(self, root, source):
        broker = root / "broker.py"
        broker.write_text(textwrap.dedent(source))
        popen = subprocess.Popen
        with mock.patch.object(capacity.subprocess, "Popen",
                               side_effect=lambda command, **options: popen([sys.executable, *command], **options)):
            return capacity.Client(SimpleNamespace(broker=broker, timeout=5), root, dict(os.environ), root)

    def test_a_refused_attach_reports_its_code(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            client = self.client(root, """\
                import sys
                sys.stderr.write("goplsd: overloaded: bounded admission capacity exhausted\\n")
                sys.exit(1)
                """)
            try:
                self.assertEqual(client.open(), "overloaded")
            finally:
                client.close()

    def test_an_initialization_error_keeps_the_session_open(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            client = self.client(root, """\
                import json, sys
                request = json.loads(sys.stdin.readline())
                error = {"code": -32603, "message": "retry", "data": {"code": "timeout"}}
                print(json.dumps({"jsonrpc": "2.0", "id": request["id"], "error": error}), flush=True)
                sys.stdin.read()
                """)
            try:
                self.assertEqual(client.open(), "timeout")
                self.assertIsNone(client.proc.poll())
            finally:
                client.close()

    def test_a_frame_that_is_not_json_ends_the_collection(self):
        read, write = os.pipe()
        peer = scale.Peer(read, write, 5, lsp=False)
        try:
            # A frame cut short, then the next frame: newline framing cannot recover.
            os.write(write, b'{"jsonrpc":"2.0","id":1,"result":{}}\n{"jsonrpc":"2.0","id":2,"res'
                            b'{"jsonrpc":"2.0","id":3,"result":{}}\n')
            replies, closed, undecodable = capacity.read_replies(peer, [1, 2, 3], 2)
            self.assertEqual((sorted(replies), closed), ([1], False))
            self.assertIsInstance(undecodable, json.JSONDecodeError)
        finally:
            os.close(read)
            os.close(write)

    def test_replies_survive_a_closed_stream(self):
        read, write = os.pipe()
        peer = scale.Peer(read, write, 5, lsp=False)
        try:
            os.write(write, b'{"jsonrpc":"2.0","id":1,"result":{}}\n')
            os.close(write)
            replies, closed = capacity.await_replies(peer, [1, 2], 2)
        finally:
            os.close(read)
        self.assertEqual((sorted(replies), closed), ([1], True))


class FakePeer:
    """Queue replies from a script as requests are sent; report a timeout once the queue is empty."""

    def __init__(self, respond):
        self.number, self.timeout, self.respond = 0, 5, respond
        self.queue, self.observed = [], []

    def send(self, **message):
        self.respond(self, message)

    def receive(self, deadline):
        if not self.queue:
            raise TimeoutError("protocol response deadline")
        return self.queue.pop(0)

    def observe(self, message):
        self.observed.append(message)


class FakeBarrier:
    def __init__(self, directory, go, env, hold="-deps"):
        self.go = go

    def held(self, since=0):
        return 1

    def release(self):
        pass

    def graph_loads_after_release(self):
        return 0


def ok_reply(number):
    return {"jsonrpc": "2.0", "id": number, "result": {"structuredContent": {}}}


def error_reply(number, code):
    return {"jsonrpc": "2.0", "id": number, "error": {"code": -32603, "data": {"code": code}}}


class ScenarioTests(unittest.TestCase):
    """Drive scenario methods with stand-in clients; the product is not needed."""

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        work = Path(temporary.name).resolve()
        self.root = work / "fixture"
        self.root.mkdir()
        (self.root / "a.go").write_text(capacity.FIXTURE_SOURCE)
        scenarios = capacity.Scenarios.__new__(capacity.Scenarios)
        scenarios.args, scenarios.work, scenarios.env = SimpleNamespace(timeout=5, go="go"), work, {}
        scenarios.fixture_env = {}
        scenarios.fixture = lambda references=0: self.root
        scenarios.register = lambda *_, **__: "p-1"
        scenarios.probe = lambda *_, **__: time.sleep(.01) or 1.0

        @contextmanager
        def service(contexts=capacity.DEFAULT_CONTEXTS, request_timeout=None):
            yield SimpleNamespace(directory=work, trace=SimpleNamespace(record=dict), stack=None, responsive=None,
                                  baselineMs=1.0, daemon=None)
        scenarios.service = service
        self.scenarios = scenarios
        for name, value in (("await_released", lambda *_: True), ("Barrier", FakeBarrier)):
            patcher = mock.patch.object(capacity, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def use(self, *clients):
        queue = list(clients)
        self.scenarios.client = lambda *_, **__: queue.pop(0)

    def test_cancel_early_sees_a_cancelled_reply_that_precedes_the_next_read(self):
        def respond(peer, message):
            if message.get("method") != "tools/call":
                return
            if message["params"]["arguments"]["queries"][0]["operation"] == "references":
                peer.cancelled = message["id"]
            else:
                peer.queue += [error_reply(peer.cancelled, "cancelled"), ok_reply(message["id"])]
        peer = FakePeer(respond)
        self.use(SimpleNamespace(open=lambda: None, peer=peer))
        result = self.scenarios.cancel_early()
        self.assertEqual(result["status"], "FAIL")
        self.assertIn("cancelled", result["reason"])
        self.assertEqual(peer.observed, [])

    def test_hybrid_keeper_rejects_a_cancelled_reply_after_the_release(self):
        if os.name == "nt":
            with self.assertRaisesRegex(capacity.Blocked, "POSIX shell"):
                self.scenarios.hybrid_keeper()
            return

        def respond(peer, message):
            if message.get("method") != "tools/call":
                return
            if message["id"] == 1:
                peer.queue.append(error_reply(1, "timeout"))
            elif message["id"] == 3:
                # The cancelled call is answered once the load is released, just before the next one.
                peer.queue += [ok_reply(2), ok_reply(3)]
        peer = FakePeer(respond)
        self.use(SimpleNamespace(open=lambda: None, peer=peer))
        with mock.patch.object(capacity, "manager_load", lambda *_: {"pending": 1, "active": 1, "deliveries": 0}):
            result = self.scenarios.hybrid_keeper()
        self.assertEqual(result["status"], "FAIL")
        self.assertIn("after its keeper's load was released", result["reason"])
        self.assertEqual(result["lateCancelled"], [("ok", None)])

    def test_slow_client_fails_a_stream_that_runs_a_cut_frame_into_the_next(self):
        read, write = os.pipe()
        sink, discard = os.pipe()
        self.addCleanup(lambda: [os.close(fd) for fd in (read, write, sink, discard)])
        os.write(write, b'{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"results":[{"locations":[{"uri":"file:///'
                        b'{"jsonrpc":"2.0","id":2,"result":{}}\n')
        self.use(SimpleNamespace(open=lambda: None, peer=scale.Peer(read, discard, 5, lsp=False)))
        with mock.patch.object(capacity, "SLOW_WRITER_SECONDS", .05):
            result = self.scenarios.slow_client()
        self.assertEqual(result["status"], "FAIL")
        self.assertIn("not JSON", result["reason"])
        frame = result["undecodableFrame"]
        self.assertTrue(0 < frame["position"] < frame["frameBytes"], frame)

    def test_disconnect_initializing_finds_the_held_attach_in_the_manager(self):
        if os.name == "nt":
            with self.assertRaisesRegex(capacity.Blocked, "POSIX shell"):
                self.scenarios.disconnect_initializing()
            return

        killed = threading.Event()

        def open_until_killed():
            killed.wait(10)
            return "refused"
        leaver = SimpleNamespace(open=open_until_killed, proc=killed, close=lambda: None)
        answer = result([location(self.root / "a.go", *capacity.DEFINITION)])
        fresh = SimpleNamespace(open=lambda: None, peer=SimpleNamespace(call=lambda *_: answer))
        self.use(leaver, fresh)
        self.scenarios.context_row = lambda *_: {"state": "initializing", "clients": 0, "active": 0, "recoveryAttempts": 0}
        load = lambda *_: {"pending": 0 if killed.is_set() else 1, "active": 0 if killed.is_set() else 1, "deliveries": 0}
        with mock.patch.object(capacity, "manager_load", load), \
                mock.patch.object(capacity.scale, "stop_process", lambda proc, force=False: proc.set()):
            outcome = self.scenarios.disconnect_initializing()
        self.assertEqual(outcome["status"], "PASS", outcome["reason"])
        self.assertEqual(outcome["loadWhileHeld"]["pending"], 1)


if __name__ == "__main__":
    unittest.main()
