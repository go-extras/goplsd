"""Check the plan, the judgment, the clients and the reducer of the worktree demo without a language server."""

import contextlib
import gzip
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import queue
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
from types import SimpleNamespace
import unittest
from unittest import mock

if sys.platform == "win32":
    raise unittest.SkipTest("the demo driver needs Unix sockets and Unix process counters")

import demo_clients as clients
import demo_report as report
import demo_run
import demo_telemetry as telemetry
import demo_workload as workload

DEMO = Path(__file__).resolve().parents[1] / "research/demo"


def manifest(name="smoke"):
    return json.loads((DEMO / f"{name}.json").read_text())


def git_environment(home):
    return {"PATH": os.environ["PATH"], "HOME": home, "GIT_CONFIG_GLOBAL": os.devnull, "LC_ALL": "C"}


def checkout(work, env):
    """Create the repository of a work directory with one empty commit."""
    repository = work / "repository"
    demo_run.output("git", "init", "-q", repository, env=env)
    demo_run.git(repository, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x", env=env)
    return repository


def fixture(root, files):
    for name, text in files.items():
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_text(text)


class PlanTest(unittest.TestCase):
    def test_full_scenario_has_the_required_milestones(self):
        plan = workload.Plan(manifest("x-tools"))
        self.assertEqual(plan.trees, 16)
        self.assertEqual([task["id"] for task in plan.tasks], list(range(1, len(plan.tasks) + 1)))
        self.assertEqual([task["tree"] for task in plan.tasks if task["kind"] == "attach"], list(range(1, 17)))
        self.assertEqual([task["variant"] for task in plan.tasks if task["kind"] == "edit"], ["body", "caller", "api"])
        self.assertEqual({tree for tree, variant in plan.attached.items() if variant == "body"}, {14, 15, 16})
        joining, diverging, changing = (step for step in plan.steps if step["kind"] == "background")
        self.assertEqual([step["delayMs"] for step in diverging["during"] if step["kind"] == "edit"], [2000, 7000])
        self.assertEqual([step["tree"] for step in changing["during"] if step["kind"] == "edit"], [5])
        self.assertEqual((len(joining["lanes"]), joining["during"][0]["tree"]), (10, 11))
        self.assertTrue(all(lane[0]["tree"] <= 10 for lane in joining["lanes"]))
        last = plan.steps[-1]["lanes"]
        self.assertEqual(len(last), 16)
        self.assertEqual({(task["tree"], task["variant"]) for lane in last for task in lane if task["variant"] != "identical"},
                         {(3, "caller"), (5, "api"), (14, "body"), (15, "body"), (16, "body")})

    def test_an_impossible_scenario_is_refused(self):
        def changed(steps):
            value = manifest()
            value["stages"] = [{"id": "s", "title": "S", "steps": [{"kind": "start"}, {"kind": "attach", "trees": [1]}, *steps]}]
            return value
        for name, steps in {
            "gap": [{"kind": "attach", "trees": [3]}],
            "twice": [{"kind": "attach", "trees": [1]}],
            "query without a client": [{"kind": "queries", "trees": [2], "probes": "all", "repeat": 1}],
            "edit without its base": [{"kind": "edit", "tree": 1, "variant": "caller"}],
            "edit under a background client": [{"kind": "background", "trees": [1], "periodMs": 1, "count": 1,
                                                 "during": [{"kind": "edit", "tree": 1, "variant": "body"}]}],
            "unknown step": [{"kind": "sleep"}],
            "unknown probe": [{"kind": "queries", "trees": [1], "probes": ["other"], "repeat": 1}],
        }.items():
            with self.subTest(name), self.assertRaises(ValueError):
                workload.Plan(changed(steps))

    def test_controls_differ_only_in_the_joining_worktree(self):
        value = manifest("x-tools")
        self.assertEqual(list(value["controls"]["cases"].items()), [("none", None), ("identical", "identical"), ("body", "body"), ("api", "api")])
        plans = {case: workload.Plan(workload.control(value, case)) for case in value["controls"]["cases"]}
        base = plans["none"]
        self.assertEqual(base.trees, 10)
        self.assertEqual(len([task for task in base.tasks if task.get("group") == "background"]), 200)
        for case in ("identical", "body", "api"):
            plan = plans[case]
            self.assertEqual((plan.trees, plan.attached[11]), (11, case))
            self.assertEqual([task for task in plan.tasks if task["tree"] != 11], base.tasks)
        self.assertNotIn("variant", value["controls"]["stages"][1]["steps"][0]["during"][0])
        value["controls"]["stages"][1]["steps"][0]["during"][1]["trees"] = [10]
        with self.assertRaises(ValueError):
            workload.control(value, "body")

    def test_frozen_answers_belong_to_the_manifest(self):
        for path in DEMO.glob("*.expected.json"):
            with self.subTest(path.name):
                name = path.name.removesuffix(".expected.json")
                record = json.loads(path.read_text())
                self.assertEqual(record["manifestSHA256"], demo_run.digest(DEMO / f"{name}.json"))
                self.assertEqual(record["gopls"]["version"], manifest(name)["gopls"]["version"])
                workload.compare_scope(manifest(name), record["answers"])


class JudgmentTest(unittest.TestCase):
    def setUp(self):
        self.manifest = manifest()
        self.expected = json.loads((DEMO / "smoke.expected.json").read_text())["answers"]

    def judge(self, rows, variant):
        return workload.judge(rows, variant, "square", self.expected, self.manifest)

    def test_outcomes(self):
        before, after = self.expected["identical"]["square"], self.expected["caller"]["square"]
        self.assertEqual(len(after), len(before) + 1)
        self.assertEqual(self.judge(after, "caller"), "ok")
        self.assertEqual(self.judge([row[:2] for row in reversed(after)], "caller"), "ok")
        self.assertEqual(self.judge(before, "caller"), "stale")
        self.assertEqual(self.judge(after, "identical"), "wrong")
        self.assertEqual(self.judge(after[1:], "caller"), "wrong")
        self.assertEqual(self.judge([*after, after[0]], "caller"), "wrong")
        self.assertEqual(self.judge([], "caller"), "wrong")
        self.assertEqual(self.judge([[None, *after[0][1:]], *after[1:]], "caller"), "foreign")

    def test_text_of_the_native_tool(self):
        text = ("The object has 2 references. Their locations are listed below\nReference 1\nLocated in the file: /w/a.go\n"
                "The reference is located on line 5, which has content `func Square(side int) int {`\n\nReference 2\n"
                "Located in the file: /other/b.go\nThe reference is located on line 9, which has content `Square(3)`\n\n")
        self.assertEqual(workload.native_references(text), [("/w/a.go", 4), ("/other/b.go", 8)])
        self.assertEqual([workload.relative(Path("/w"), path) for path, _ in workload.native_references(text)], ["a.go", None])
        with self.assertRaises(ValueError):
            workload.native_references(text.replace("has 2", "has 3"))
        with self.assertRaises(ValueError):
            workload.native_references("no references found")

    def test_edits_apply_once_and_move_the_anchor(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture(root, self.manifest["files"])
            probe = self.manifest["probes"][0]
            offset, line, column = workload.point(root, probe)
            self.assertEqual((line, column), (4, 5))
            self.assertEqual((root / probe["file"]).read_bytes()[offset:offset + 6], b"Square")
            self.assertEqual(workload.apply(root, self.manifest, "body", 7), [root / "area/area.go"])
            self.assertIn("// worktree 7", (root / "area/area.go").read_text())
            workload.apply(root, self.manifest, "caller", 7)
            self.assertEqual(workload.point(root, probe)[1], 6)
            with self.assertRaises(ValueError):
                workload.apply(root, self.manifest, "body", 7)
        self.assertEqual(workload.lineage(self.manifest, "caller"), ["identical", "body", "caller"])

    def test_frozen_answers_must_show_freshness(self):
        same = dict.fromkeys(self.expected, self.expected["identical"])
        for answers in (same, {"identical": self.expected["identical"]}, dict(self.expected, api={"square": []})):
            with self.assertRaises(ValueError):
                workload.compare_scope(self.manifest, answers)


class ClientTest(unittest.TestCase):
    def test_pipe_client_matches_replies_and_reports_a_closed_process(self):
        server = ("import json,sys\n"
                  "for line in sys.stdin:\n"
                  "    m=json.loads(line)\n"
                  "    if m.get('method')=='die': sys.exit()\n"
                  "    if m.get('method')=='refuse': print(json.dumps({'jsonrpc':'2.0','id':m['id'],'error':{'code':1,'message':'no'}}),flush=True)\n"
                  "    elif m.get('method')=='quiet': pass\n"
                  "    elif 'id' in m:\n"
                  "        print(json.dumps({'jsonrpc':'2.0','method':'notifications/progress'}),flush=True)\n"
                  "        print(json.dumps({'jsonrpc':'2.0','id':m['id'],'result':m['params']}),flush=True)\n")
        client = clients.Lines([sys.executable, "-c", server], None, None, None)
        try:
            self.assertEqual(client.call("echo", {"a": 1}, 20)[0], {"a": 1})
            with self.assertRaises(TimeoutError):
                client.call("quiet", {}, .05)
            with self.assertRaises(clients.ToolRefused):
                client.call("refuse", {}, 20)
            with self.assertRaises(ConnectionError):
                client.call("die", {}, 20)
            with self.assertRaises(ConnectionError):
                client.call("echo", {}, 20)
        finally:
            client.close()

    def test_event_stream_client(self):
        events = queue.Queue()

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                self.wfile.write(b"event: endpoint\ndata: /sessions/1?sessionid=x\n\n")
                self.wfile.flush()
                while (message := events.get()) is not None:
                    self.wfile.write(b"event: message\ndata: " + json.dumps(message).encode() + b"\n\n")
                    self.wfile.flush()

            def do_POST(self):
                message = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                time.sleep((message.get("params") or {}).get("acknowledgeAfter", 0))
                self.server.paths.append(self.path)
                self.send_response(202)
                self.send_header("Content-Length", "0")
                self.end_headers()
                if "id" in message:
                    if not (message.get("params") or {}).get("silent"):
                        events.put({"jsonrpc": "2.0", "id": message["id"], "result": {"method": message["method"]}})

            def log_message(self, *_):
                pass

        with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            server.paths, server.daemon_threads = [], True
            threading.Thread(target=server.serve_forever, daemon=True).start()
            client = clients.Events(f"http://127.0.0.1:{server.server_port}/sessions/1", 20)
            try:
                client.initialize_mcp(20)
                self.assertEqual(client.call("tools/list", {}, 20)[0], {"method": "tools/list"})
                self.assertEqual(server.paths, ["/sessions/1?sessionid=x"] * 3)
                # The deadline covers the acknowledgment and the reply together.
                for wait in (.6, 5):
                    begun = time.monotonic()
                    with self.assertRaisesRegex(TimeoutError, "within 1 s"):
                        client.call("tools/call", {"acknowledgeAfter": wait, "silent": True}, 1)
                    self.assertLess(time.monotonic() - begun, 1.5)
                self.assertEqual(client.call("tools/list", {}, 20)[0], {"method": "tools/list"})
            finally:
                client.close()
                events.put(None)
                server.shutdown()

    def test_editor_session_answers_the_server_and_waits_for_its_view(self):
        with tempfile.TemporaryDirectory(prefix="gd-") as temporary:
            path, seen = Path(temporary) / "s", []
            listener = socket.socket(socket.AF_UNIX)
            listener.bind(str(path))
            listener.listen()

            def frame(message):
                data = json.dumps(message).encode()
                return b"Content-Length: %d\r\n\r\n" % len(data) + data

            def serve():
                peer, _ = listener.accept()
                with peer, peer.makefile("rb") as stream:
                    while header := stream.readline():
                        stream.readline()
                        message = json.loads(stream.read(int(header.split(b":")[1])))
                        seen.append(message.get("method", "reply"))
                        if message.get("method") == "initialized":
                            peer.sendall(frame({"jsonrpc": "2.0", "id": 9, "method": "workspace/configuration", "params": {"items": [{}, {}]}}))
                        elif "method" in message and "id" in message:
                            peer.sendall(frame({"jsonrpc": "2.0", "id": message["id"], "result": {"sessionID": "4"}}))
                        elif "result" in message:
                            seen.append(message["result"])
            thread = threading.Thread(target=serve, daemon=True)
            thread.start()
            editor = clients.Editor(path, 20)
            self.assertEqual(editor.open(Path(temporary), 20), "4")
            editor.close()
            thread.join(20)
            listener.close()
            self.assertEqual(seen[:3], ["gopls/handshake", "initialize", "initialized"])
            self.assertIn([None, None], seen)
            self.assertIn("workspace/executeCommand", seen)


class RunTest(unittest.TestCase):
    def test_a_bound_socket_is_not_yet_a_server(self):
        with tempfile.TemporaryDirectory(prefix="gd-") as temporary, socket.socket(socket.AF_UNIX) as server:
            path = str(Path(temporary) / "s")
            self.assertFalse(demo_run.accepts(socket.AF_UNIX, path))
            server.bind(path)
            self.assertFalse(demo_run.accepts(socket.AF_UNIX, path))
            server.listen()
            self.assertTrue(demo_run.accepts(socket.AF_UNIX, path))

    def test_the_first_correct_answer_makes_a_worktree_ready(self):
        first = {"kind": "query", "tree": 2}
        for verdicts, ready_after in (([True, True], 1), ([False, True, True], 2), ([False, False], None)):
            with self.subTest(verdicts=verdicts):
                written, left = [], list(verdicts)
                run = SimpleNamespace(joined={}, clients={2: None}, trace=SimpleNamespace(write=lambda kind, **fields: written.append((kind, fields["tree"]))))
                run.guarded = lambda task, _: left.pop(0) if task else run.clients.update({2: object()})
                run.query = lambda task: demo_run.Run.query(run, task)
                demo_run.Run.attach(run, {"tree": 2, "task": {}, "first": first})
                for asked in range(1, len(verdicts) + 1):
                    if asked > 1:
                        run.query(first)
                    self.assertEqual(written, [("ready", 2)] if ready_after and asked >= ready_after else [])

    def record_of(self, action):
        """Execute a run that has no samples. Return its record and the exception that it raised."""
        with tempfile.TemporaryDirectory() as temporary:
            directory, raised = Path(temporary), None

            class Unobserved:
                def __init__(self, *_):
                    self.trace, self.outcomes, self.private = demo_run.Trace(directory / "trace.jsonl"), {"ok": 1}, str
                    self.arm, self.execute = SimpleNamespace(command=["/x/gopls", "serve"]), action

                def close(self):
                    self.trace.close()
                    (directory / "answers.json.gz").write_bytes(gzip.compress(b"{}"))
                    return []
            args = SimpleNamespace(plan=SimpleNamespace(manifest={"contamination": {"maximumMeanForeignCores": 1}}))
            with mock.patch.multiple(demo_run, Run=Unobserved, record=lambda *_: {}, wait_for_idle=lambda _: []), \
                    contextlib.redirect_stdout(io.StringIO()):
                try:
                    demo_run.execute(args, report.GOPLSD, directory)
                except TimeoutError as error:
                    raised = error
            kept = json.loads((directory / "run.json").read_text())
            self.assertEqual(kept["traceSHA256"], demo_run.digest(directory / "trace.jsonl"))
            return kept, raised

    def test_an_aborted_run_keeps_its_record(self):
        late = TimeoutError("the service was not ready in time")
        kept, raised = self.record_of(mock.Mock(side_effect=late))
        self.assertIs(raised, late)
        self.assertEqual((kept["valid"], kept["invalidReason"]), (False, "the run was aborted"))

    def test_a_run_without_host_samples_is_not_valid(self):
        kept, raised = self.record_of(lambda: 0)
        self.assertIsNone(raised)
        self.assertEqual((kept["valid"], kept["invalidReason"]), (False, "the load of the host during the run is unknown"))

    def test_a_stop_signal_waits_for_the_cleanup(self):
        stop, steps = demo_run.Stop(), []
        with self.assertRaises(SystemExit) as raised, stop.hold(True):
            try:
                with stop.hold(False):
                    stop(signal.SIGTERM, None)
                    steps.append("the run went on")
            except SystemExit:
                steps.append("stopped")
            stop(signal.SIGTERM, None)
            steps.append("cleaned")
        self.assertEqual((raised.exception.code, steps), (128 + signal.SIGTERM, ["stopped", "cleaned"]))
        late = demo_run.Stop()
        with self.assertRaises(SystemExit), late.hold(True):
            with late.hold(False):
                steps.append("finished")
            late(signal.SIGTERM, None)
            steps.append("cleaned again")
        self.assertEqual(steps[2:], ["finished", "cleaned again"])

    def test_one_driver_uses_a_work_directory(self):
        with tempfile.TemporaryDirectory() as temporary:
            args = SimpleNamespace(work=Path(temporary) / "work")
            with demo_run.lock(args), self.assertRaisesRegex(RuntimeError, "another demo run"):
                demo_run.lock(args)
            demo_run.lock(args).close()

    def test_the_remains_of_a_killed_run_are_removed(self):
        with tempfile.TemporaryDirectory() as temporary, tempfile.TemporaryDirectory() as home:
            # The name of the work directory begins like that of a run.
            work, env = Path(temporary).resolve() / "gd-work", git_environment(home)
            repository, base, other = checkout(work, env), Path(temporary).resolve() / "gd-1", work / "kept"
            for root in (base / "w01", base / "w02", other):
                demo_run.git(repository, "worktree", "add", "-q", "--detach", root, "HEAD", env=env)
            shutil.rmtree(base / "w02")
            with subprocess.Popen(["sleep", "60"]) as owned, subprocess.Popen(["sleep", "60"]) as foreign:
                try:
                    demo_run.remember(base, owned, env)
                    # The number of the second process was once ours. Its start time says that it no longer is.
                    with (base / "services").open("a") as target:
                        target.write(json.dumps([foreign.pid, "Thu Jan  1 00:00:00 1970"]) + "\n")
                    threading.Thread(target=owned.wait, daemon=True).start()
                    with contextlib.redirect_stdout(io.StringIO()):
                        demo_run.reclaim(SimpleNamespace(work=work), env)
                    self.assertEqual(owned.wait(20), -signal.SIGTERM)
                    self.assertIsNone(foreign.poll())
                finally:
                    owned.kill()
                    foreign.kill()
            self.assertFalse(base.exists())
            listed = demo_run.git(repository, "worktree", "list", "--porcelain", env=env)
            self.assertEqual([line for line in listed.splitlines() if line.startswith("worktree ")], [f"worktree {repository}", f"worktree {other}"])

    def test_a_run_that_cannot_begin_leaves_nothing(self):
        with tempfile.TemporaryDirectory() as temporary, tempfile.TemporaryDirectory() as home:
            top, env = Path(temporary).resolve(), git_environment(home)
            repository, base = checkout(top / "work", env), top / "gd-1"
            base.mkdir()
            path = top / "manifest.json"
            path.write_text(json.dumps(manifest()))
            (top / "expected.json").write_text(json.dumps({"manifestSHA256": demo_run.digest(path)}))
            args = SimpleNamespace(work=top / "work", go="echo", manifest=path, expected=top / "expected.json", plan=workload.Plan(manifest()))
            with mock.patch.multiple(demo_run, environment=lambda *_: env), \
                    mock.patch.object(demo_run.tempfile, "mkdtemp", return_value=str(base)), \
                    mock.patch.object(workload, "apply", side_effect=ValueError("no such line")) as applied, \
                    self.assertRaisesRegex(ValueError, "no such line"):
                demo_run.Run(args, report.GOPLSD, top / "output")
            applied.assert_called_once()
            self.assertEqual(demo_run.linked(args, env), [])
            self.assertEqual(sorted(item.name for item in top.iterdir()), ["expected.json", "manifest.json", "work"])
            self.assertTrue((repository / ".git").exists())

    def test_queued_requests_end_with_the_stop_signal(self):
        run, action = mock.Mock(stopped=None, trace=mock.Mock(origin=0), limits={"runSeconds": 1e12}), mock.Mock()
        with mock.patch.object(demo_run, "STOP", demo_run.Stop()) as stop:
            stop.asked = signal.SIGTERM
            self.assertFalse(demo_run.Run.guarded(run, {"id": 1}, action))
        action.assert_not_called()
        run.finish.assert_called_once_with({"id": 1}, "skipped", detail="the driver received a stop signal")

    def test_recorded_text_has_no_path_of_the_host(self):
        run = SimpleNamespace(runtime=Path("/tmp/gd-1"), args=SimpleNamespace(work=Path.home() / "work", go=Path("/sdk/go/bin/go")))
        text = f"/tmp/gd-1/w01 {Path.home() / 'work/modules'} /sdk/go/src {Path.home() / 'x'}"
        self.assertEqual(demo_run.Run.private(run, text), f"RUN/w01 {Path('WORK/modules')} GOROOT/src {Path('HOME/x')}")

    def test_the_short_video_has_a_whole_speed(self):
        for ends, speed in (((10, 20), 1), ((150, 90), 1), ((150.1, 90), 2), ((890, 400), 6)):
            self.assertEqual(demo_run.short_speed({"arms": [{"end": end} for end in ends]}), speed)


class ReportTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        self.manifest_path, self.expected_path = DEMO / "smoke.json", DEMO / "smoke.expected.json"
        self.expected = json.loads(self.expected_path.read_text())["answers"]
        self.plan = workload.Plan(manifest())

    def write(self, pair, arm, pace, change=None, record=None, control=None):
        """Write a run in which every task takes the same time."""
        directory = self.root / (f"{control}-{arm}" if control else f"pair{pair:02}-{arm}")
        plan = workload.Plan(workload.control(manifest(), control)) if control else self.plan
        directory.mkdir()
        answers, events, stage = {}, [{"t": 0, "type": "run"}, {"t": 0, "type": "telemetry", "available": True}], None
        clock, results = 0.0, {}
        for task in plan.tasks:
            if task["stage"] != stage:
                stage = task["stage"]
                events.append({"t": clock, "type": "stage", "stage": stage})
            events.append({"t": clock, "type": "begin", "id": task["id"]})
            clock = round(clock + pace, 6)
            row = {"t": clock, "type": "result", "id": task["id"], "outcome": "ok", "ms": pace * 1000}
            if task["kind"] == "query":
                rows = self.expected[task["variant"]][task["probe"]]
                name = hashlib.sha256(json.dumps(rows).encode()).hexdigest()[:16]
                answers[name] = rows
                row.update(count=len(rows), answer=name)
            results[task["id"]] = row
            if change:
                change(task, row, answers)
            events.append(row)
            if task["kind"] == "attach":
                events.append({"t": clock, "type": "ready", "tree": task["tree"], "ms": pace * 1000})
            events.append({"t": clock, "type": "sample", "cpuSeconds": clock * 2, "footprintBytes": 1000 + task["id"], "descriptors": 10,
                           "processes": 2, "diskReadBytes": 0, "diskWrittenBytes": int(clock * 1e6), "hostBusySeconds": clock * 3, "driverSeconds": 0})
        failed = sum(row["outcome"] != "ok" for row in results.values())
        events.append({"t": clock, "type": "end", "outcome": "failed" if failed else "completed", "failed": failed, "reason": None})
        events.append({"t": clock, "type": "telemetry", "collectorSeconds": .1})
        (directory / "trace.jsonl").write_text("".join(json.dumps(event) + "\n" for event in events))
        (directory / "answers.json.gz").write_bytes(gzip.compress(json.dumps(answers).encode(), mtime=0))
        outcomes = dict.fromkeys(workload.OUTCOMES, 0)
        for row in results.values():
            outcomes[row["outcome"]] += 1
        (directory / "run.json").write_text(json.dumps({
            "arm": arm, "manifestSHA256": demo_run.digest(self.manifest_path), "expectedSHA256": demo_run.digest(self.expected_path),
            "traceSHA256": demo_run.digest(directory / "trace.jsonl"), "answersSHA256": demo_run.digest(directory / "answers.json.gz"),
            "outcomes": outcomes, "host": {"model": "m"}, "go": {"version": "go1"}, "gopls": {"version": "v1"}, "goplsd": {"version": "v2"},
            "driver": {}, "control": control, **(record or {})}))
        return directory

    def series(self, paces, valid=None):
        for number, (shared, goplsd) in enumerate(paces, 1):
            self.write(number, report.SHARED, shared)
            self.write(number, report.GOPLSD, goplsd)
        pairs = valid or list(range(1, len(paces) + 1))
        (self.root / "series.json").write_text(json.dumps({"manifest": "smoke-4", "pairs": pairs, "complete": True, "attempts": [
            {"pair": number, "valid": number in pairs} for number in range(1, len(paces) + 1)]}))

    def build(self):
        return report.build(self.root, self.manifest_path, self.expected_path)

    def test_series_keeps_invalid_attempts_and_shows_the_median_pair(self):
        self.series([(.2, .1), (.2, .02), (.2, .04), (.2, .06)], valid=[1, 3, 4])
        result, film = self.build()
        self.assertEqual(result["shownPair"], 4)
        self.assertEqual(len(result["attempts"]), 4)
        self.assertEqual(result["ratios"]["seconds"], {"median": .3, "min": .2, "max": .5, "count": 3})
        self.assertEqual(result["ratios"]["cpuSeconds"]["median"], .3)
        self.assertEqual(film["summary"]["pairs"], 3)
        self.assertEqual([arm["arm"] for arm in film["arms"]], list(report.ARMS))
        self.assertEqual(sum(stage["tasks"] for stage in film["stages"]), film["tasks"])
        self.assertEqual(result["outcomes"][report.GOPLSD]["ok"], 3 * len(self.plan.tasks))
        rows = result["pairs"]["4"][report.SHARED]["growth"]
        self.assertEqual([row["worktrees"] for row in rows], [1, 2, 3, 4])
        joins = {task["tree"]: task["id"] for task in self.plan.tasks if task["kind"] == "attach"}
        self.assertEqual(rows[0]["footprintBytes"], 1000 + joins[2] - 1)
        curve = film["summary"]["growth"][report.GOPLSD]
        self.assertEqual([row["worktrees"] for row in curve], [1, 2, 3, 4])
        times = [result["pairs"][number][report.GOPLSD]["growth"][0]["firstAnswerMs"] for number in ("1", "3", "4")]
        self.assertEqual(curve[0]["firstAnswerMs"], sorted(times)[1])
        first = film["arms"][0]["samples"][-1]
        self.assertAlmostEqual(first["cores"], 2, places=3)

    def test_a_recorded_verdict_is_judged_again(self):
        target = next(task["id"] for task in self.plan.tasks if task.get("variant") == "caller" and task["kind"] == "query")

        def stale(task, row, answers):
            if task["id"] == target:
                name = next(name for name, rows in answers.items() if rows == self.expected["body"]["square"])
                row.update(answer=name, count=len(answers[name]))
        self.write(1, report.GOPLSD, .1, stale)
        with self.assertRaisesRegex(ValueError, "does not match its answer"):
            report.Reduced(self.root / "pair01-goplsd", self.manifest_path, self.expected_path)

        def honest(task, row, answers):
            stale(task, row, answers)
            if task["id"] == target:
                row["outcome"] = "stale"
        self.write(2, report.GOPLSD, .1, honest)
        summary = report.Reduced(self.root / "pair02-goplsd", self.manifest_path, self.expected_path).summary()
        self.assertEqual((summary["outcome"], summary["outcomes"]["stale"], summary["failedKinds"]), ("failed", 1, ["stale"]))
        self.assertEqual(summary["answers"]["count"], sum(task["kind"] == "query" for task in self.plan.tasks) - 1)

    def test_the_cost_of_one_more_worktree_excludes_the_busy_ones(self):
        self.series([(.2, .1)])
        attempts = []
        for case in ("none", "body"):
            for arm, pace in ((report.SHARED, .2), (report.GOPLSD, .1)):
                self.write(0, arm, pace, control=case)
                attempts.append({"directory": f"{case}-{arm}", "case": case, "arm": arm, "repeat": 1, "valid": True})
        (self.root / "controls.json").write_text(json.dumps({"attempts": attempts}))
        result, film = report.build(self.root, self.manifest_path, self.expected_path, self.root)
        joined, alone = (workload.Plan(workload.control(manifest(), case)).tasks for case in ("body", "none"))
        extra = len(joined) - len(alone)
        self.assertGreater(extra, 1)
        for arm, pace in ((report.SHARED, .2), (report.GOPLSD, .1)):
            added = result["controls"]["added"][arm]["body"]
            self.assertAlmostEqual(added["cpuSeconds"]["median"], 2 * pace * extra, places=3)
            self.assertEqual((added["footprintBytes"]["median"], added["firstAnswerMs"]["median"]), (extra, pace * 1000))
            self.assertEqual(result["controls"]["outcomes"][arm]["ok"], len(joined) + len(alone))
        self.assertEqual((film["summary"]["joining"], film["summary"]["added"]), (3, result["controls"]["added"]))

    def test_a_failed_join_has_no_cost(self):
        def refused(task, row, _):
            if task["kind"] == "attach" and task["tree"] == 3:
                row["outcome"] = "refused"
        self.series([(.2, .1)])
        attempts = []
        for case in ("none", "body"):
            for arm in report.ARMS:
                self.write(0, arm, .1, control=case, change=refused if (case, arm) == ("body", report.GOPLSD) else None)
                attempts.append({"directory": f"{case}-{arm}", "case": case, "arm": arm, "repeat": 1, "valid": True})
        (self.root / "controls.json").write_text(json.dumps({"attempts": attempts}))
        result, film = report.build(self.root, self.manifest_path, self.expected_path, self.root)
        self.assertEqual(result["controls"]["added"][report.GOPLSD], {})
        self.assertIn("body", result["controls"]["added"][report.SHARED])
        self.assertEqual(film["summary"]["controlFailures"], {report.SHARED: 0, report.GOPLSD: 1})

    def test_a_worktree_that_did_not_join_has_no_level(self):
        def refused(task, row, _):
            if task["kind"] == "attach" and task["tree"] == 2:
                row["outcome"] = "refused"
        reduced = report.Reduced(self.write(1, report.GOPLSD, .1, change=refused), self.manifest_path, self.expected_path)
        levels = {row["worktrees"]: row["footprintBytes"] for row in reduced.growth()}
        self.assertIsNone(levels.pop(2))
        self.assertTrue(levels and all(levels.values()))

    def test_an_unknown_descriptor_count_is_not_zero(self):
        directory = self.write(1, report.GOPLSD, .1)
        reduced = report.Reduced(directory, self.manifest_path, self.expected_path)
        self.assertEqual(reduced.summary()["peakDescriptors"], 10)
        reduced.samples[0]["descriptors"] = None
        self.assertEqual(reduced.summary()["peakDescriptors"], 10)
        for sample in reduced.samples:
            sample["descriptors"] = None
        self.assertIsNone(reduced.summary()["peakDescriptors"])

    def test_the_rate_counts_the_last_step_only(self):
        pace = .1
        summary = report.Reduced(self.write(1, report.GOPLSD, pace), self.manifest_path, self.expected_path).summary()
        self.assertGreater(len(summary["stages"]), 1)
        self.assertEqual(summary["sustainedAnswersPerSecond"], 1 / pace)

    def test_changed_evidence_is_refused(self):
        self.series([(.2, .1)])
        path = self.root / "pair01-goplsd/trace.jsonl"
        path.write_text(path.read_text().replace('"ms": 100.0', '"ms": 10.0', 1))
        with self.assertRaisesRegex(ValueError, "traceSHA256"):
            self.build()

    def test_runs_with_different_programs_are_refused(self):
        self.write(1, report.SHARED, .2)
        self.write(1, report.GOPLSD, .1, record={"goplsd": {"version": "other"}})
        (self.root / "series.json").write_text(json.dumps({"manifest": "smoke-4", "pairs": [1], "complete": True, "attempts": [{"pair": 1}]}))
        with self.assertRaisesRegex(ValueError, "different programs"):
            self.build()

    def test_foreign_load_excludes_the_product_and_the_driver(self):
        directory = self.write(1, report.GOPLSD, .1)
        self.assertAlmostEqual(demo_run.foreign_cores(directory / "trace.jsonl"), 1, places=2)

    def test_a_curve_has_no_point_where_a_pair_has_no_value(self):
        def pair(*values):
            return {report.GOPLSD: {"growth": [{"worktrees": tree, "firstAnswerMs": value, "footprintBytes": 1} for tree, value in enumerate(values, 1)]}}
        rows = report.median_growth({1: pair(1, 2, 3), 2: pair(3, None)}, report.GOPLSD)
        self.assertEqual([row["firstAnswerMs"] for row in rows], [2, None, None])

    def test_percentiles_use_the_nearest_rank(self):
        self.assertEqual([report.rank(range(1, 21), share) for share in (.5, .95, 1)], [10, 19, 20])
        self.assertIsNone(report.rank([], .5))


class IdleTest(unittest.TestCase):
    def test_this_host_can_be_observed(self):
        readings, missed = telemetry.quiet(manifest()["preflight"], .05)
        self.assertEqual(missed, [])
        self.assertIn("load1", readings)


if __name__ == "__main__":
    unittest.main()
