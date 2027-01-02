"""Tests for the frozen steady development mix of #341 step 2."""

from collections import Counter
import copy
import threading
import unittest

import scale
import steady_mix


def workload(**changes):
    value = {
        "format": 1, "corpus": "fixture",
        "navigation": [{"file": f"api/n{index}.go", "anchor": f"func N{index}", "token": f"N{index}",
                        "includeDeclaration": True} for index in range(6)],
        "search": ["Alpha", "Beta", "Gamma"],
        "files": ["api/a.go", "api/b.go", "core/c.go", "core/d.go"],
        "packages": ["example.test/api", "example.test/core"],
        "symbols": [{"file": "api/a.go", "symbol": "Alpha.Read"}],
        "renames": [{"file": "core/c.go", "symbol": "Gamma", "newName": "Delta"}],
        "editorFiles": ["editor/one.go", "editor/two.go"],
        "profile": {"goos": "linux", "goarch": "amd64", "cgo": False}, "indexEligible": True,
    }
    value.update(changes)
    return value


class WorkloadTests(unittest.TestCase):
    def test_workload_is_checked_before_a_schedule_is_drawn(self):
        steady_mix.validate_workload(workload())
        for change, message in (({"format": 2}, "format 1"), ({"search": []}, "nonempty search"),
                                ({"files": ["api/a.go", "api/a.go", "core/c.go"]}, "repeats"),
                                ({"files": ["api/a.go", "core/c.go"]}, "at least 3"),
                                ({"navigation": [{"file": "api/a.go", "anchor": "", "token": "A"}]}, "anchor"),
                                ({"renames": [{"file": "core/c.go", "symbol": "Gamma"}]}, "newName"),
                                ({"profile": {"goos": "linux", "goarch": "amd64"}}, "profile"),
                                ({"indexEligible": None}, "indexEligible"),
                                ({"editorFiles": ["api/z.go"]}, "share a package.*api"),
                                ({"editorFiles": ["api/z.go"], "files": ["core/c.go", "core/d.go", "core/e.go"]},
                                 "share a package.*api")):
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, message):
                steady_mix.validate_workload(workload(**change))

    def test_profiles_with_tags_or_tests_are_refused(self):
        for profile in ({"tags": ["integration"]}, {"indexTests": True}):
            with self.subTest(profile=profile), self.assertRaisesRegex(ValueError, "build tags or test scope"):
                steady_mix.validate_workload(workload(profile=dict(workload()["profile"], **profile)))

    def test_sources_pin_every_referenced_file(self):
        referenced = steady_mix.referenced_files(workload()) | {"go.mod"}
        blobs = {path: f"{number:040x}" for number, path in enumerate(sorted(referenced))}
        sources = {"repository": "example/fixture", "revision": "a" * 40, "module": "example.test", "blobs": blobs}
        steady_mix.validate_workload(workload(sources=sources))
        missing = dict(blobs)
        missing.pop("api/n0.go")
        for change in ({"blobs": missing}, {"blobs": dict(blobs, extra="b" * 40)}, {"revision": "HEAD"},
                       {"blobs": dict(blobs, **{"go.mod": "short"})}):
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, "pin the revision"):
                steady_mix.validate_workload(workload(sources=dict(sources, **change)))
        with self.assertRaisesRegex(ValueError, "pinned module"):
            steady_mix.validate_workload(workload(sources=dict(sources, module="other.test")))


class SourceTests(unittest.TestCase):
    def setUp(self):
        self.files = {
            "go.mod": "module example.test\n\ngo 1.27\n",
            **{f"api/n{index}.go": f"package api\n\nfunc N{index}() {{}}\n" for index in range(6)},
            "api/a.go": "package api\n\ntype Alpha struct{}\n\nfunc (Alpha) Read() {}\n",
            "api/b.go": "package api\n",
            "core/c.go": "package core\n\nfunc Gamma() {}\n",
            "core/d.go": "package core\n",
            "editor/one.go": "package editor\n\nfunc one() {}\n",
            "editor/two.go": "package editor\n",
        }

    def problems(self, **changes):
        files = dict(self.files, **changes)
        return steady_mix.source_problems(workload(), [path for path, text in files.items() if text is not None],
                                          lambda path: files[path])

    def test_a_fitting_checkout_has_no_problems(self):
        self.assertEqual(self.problems(), [])

    def test_each_misfit_is_named(self):
        cases = {
            "missing file: core/d.go": {"core/d.go": None},
            "anchor is not unique: api/n1.go": {"api/n1.go": "package api\n\nfunc N1() {}\nfunc N1x() {}\n"},
            "symbol is not declared: core/c.go: Gamma": {"core/c.go": "package core\n\nvar Gamma = 1\n"},
            "package is not in the root module: example.test/core": {"core/go.mod": "module example.test/core\n"},
            "editor file names a probed symbol: editor/one.go: N3": {"editor/one.go": "package editor\n\nvar _ = N3\n"},
            "editor file is not always built: editor/two.go": {"editor/two.go": "//go:build linux\n\npackage editor\n"},
        }
        for expected, change in cases.items():
            with self.subTest(expected=expected):
                problems = self.problems(**change)
                self.assertTrue(any(problem.startswith(expected) for problem in problems), problems)


class ScheduleTests(unittest.TestCase):
    def test_schedule_is_reproducible_and_bound_to_its_inputs(self):
        first = steady_mix.schedule(workload(), 7, 2, 2)
        self.assertEqual(first, steady_mix.schedule(workload(), 7, 2, 2))
        self.assertNotEqual(first["scheduleSHA256"], steady_mix.schedule(workload(), 8, 2, 2)["scheduleSHA256"])
        self.assertNotEqual(first["scheduleSHA256"],
                            steady_mix.schedule(workload(search=["Other"]), 7, 2, 2)["scheduleSHA256"])
        steady_mix.verify_schedule(first)
        altered = copy.deepcopy(first)
        altered["events"][0]["at"] += 1
        with self.assertRaisesRegex(ValueError, "differs from its digest"):
            steady_mix.verify_schedule(altered)
        # Each worktree draws from its own stream, so adding one changes no other.
        wider = steady_mix.schedule(workload(), 7, 3, 2)
        self.assertEqual([event for event in first["events"] if event["worktree"] == 1],
                         [event for event in wider["events"] if event["worktree"] == 1])

    def test_every_minute_has_the_frozen_counts(self):
        frozen = steady_mix.schedule(workload(), 11, 3, 4)
        per_minute = Counter((event["worktree"], event["minute"], event["client"], event["kind"]) for event in frozen["events"])
        for worktree in range(3):
            for minute in range(4):
                for kind, count in steady_mix.AGENT_MINUTE.items():
                    self.assertEqual(per_minute[worktree, minute, "agent", kind], count, (worktree, minute, kind))
                finish = "save" if minute % 2 == 0 else "discard"
                for kind, count in dict(steady_mix.EDITOR_MINUTE, save=int(finish == "save"),
                                        discard=int(finish == "discard")).items():
                    self.assertEqual(per_minute[worktree, minute, "editor", kind], count, (worktree, minute, kind))
        self.assertEqual(steady_mix.navigation_counts(frozen),
                         {"definition@1": 120, "definition@8": 120, "pair": 48, "references@1": 120, "references@8": 120})
        for event in frozen["events"]:
            self.assertTrue(event["minute"] * 60 <= event["at"] < (event["minute"] + 1) * 60, event)
        self.assertEqual(len({event["id"] for event in frozen["events"]}), len(frozen["events"]))
        self.assertEqual([event["at"] for event in frozen["events"]], sorted(event["at"] for event in frozen["events"]))

    def test_agent_inputs_index_the_workload(self):
        frozen = steady_mix.schedule(workload(), 3, 1, 3)
        sizes = {key: len(value) for key, value in workload().items() if isinstance(value, list)}
        for event in (event for event in frozen["events"] if event["client"] == "agent"):
            for key, size in (("probe", sizes["navigation"]), ("query", sizes["search"]), ("file", sizes["files"]),
                              ("package", sizes["packages"]), ("symbol", sizes["symbols"]), ("rename", sizes["renames"])):
                if key in event:
                    self.assertIn(event[key], range(size))
            if event["kind"].endswith("-window"):
                self.assertEqual(len(event["probes"]), steady_mix.WINDOW_REQUESTS)
            if event["kind"] == "diagnostics":
                self.assertEqual(len(set(event["files"])), steady_mix.DIAGNOSTIC_FILES)

    def test_editor_minute_types_the_template_and_ends_with_save_or_discard(self):
        for minute, finish in ((4, "save"), (5, "discard")):
            events = steady_mix.editor_minute(2, minute, "editor/one.go")
            typed = "".join(event["text"] for event in events if event["kind"] == "change")
            self.assertEqual(typed, steady_mix.EDIT_TEMPLATE.format(name=f"goplsdSteadyMixW02M{minute:02d}"))
            offsets = [event["offset"] for event in events if event["kind"] == "change"]
            self.assertEqual(offsets, sorted(offsets))
            completions = [event for event in events if event["kind"] == "completion"]
            self.assertEqual([event["at"] for event in completions], [4.25, 8.25, 12.25, 16.25, 20.25])
            self.assertEqual([event["at"] for event in events if event["kind"] == "editor-diagnostics"],
                             [5.5, 10.5, 15.5, 20.5])
            end = [event for event in events if event["kind"] in ("save", "discard")]
            self.assertEqual([(event["kind"], event["at"]) for event in end], [(finish, 50.0)])
            self.assertEqual(events[-1]["kind"], "close")
            hover = next(event for event in events if event["kind"] == "hover")
            self.assertTrue(typed[hover["offset"]:].startswith("len("))
        with self.assertRaisesRegex(ValueError, "shorter"):
            steady_mix.edit_chunks("short")


def timing_evidence(event):
    if event["kind"].endswith("-window"):
        return {"samples": [1.0] * len(event["probes"]), "peak_in_flight": steady_mix.IN_FLIGHT}
    if event["client"] == "editor" and event["kind"] not in steady_mix.ANSWERED_EDITOR_KINDS:
        return {}
    return {"samples": [1.0]}


class LedgerTests(unittest.TestCase):
    def setUp(self):
        self.frozen = steady_mix.schedule(workload(), 5, 1, 1)
        self.ledger = steady_mix.Ledger(self.frozen)

    def fill(self):
        for event in self.frozen["events"]:
            self.ledger.record(event, "correct", 1.0, **timing_evidence(event))

    def test_complete_correct_run_passes(self):
        self.fill()
        report = steady_mix.reduce(self.ledger)
        self.assertEqual(report["status"], "PASS", report["reasons"])
        self.assertEqual(report["kinds"]["search"]["scheduled"], 12)
        self.assertEqual(report["kinds"]["search"]["p95Ms"], 1.0)

    def test_each_window_needs_its_own_overlap_and_sample_for_every_probe(self):
        self.fill()
        row = next(r for r in self.ledger.rows.values() if r["kind"] == "references-window")
        for patch in ({"peakInFlight": None}, {"peakInFlight": 7}, {"peakInFlight": 9},
                      {"samples": []}, {"samples": [1.0] * 9}, {"samples": [1.0] * 11},
                      {"samples": [1.0] * 9 + [float("nan")]}):
            with self.subTest(patch=patch):
                self.ledger.rows[row["id"]] = dict(row, **patch)
                report = steady_mix.reduce(self.ledger)
                self.assertEqual(report["status"], "BLOCKED")
                self.assertEqual(report["unmeasured"], [row["id"]])
                self.assertIsNone(report["kinds"]["references-window"]["p95Ms"])
        self.ledger.rows[row["id"]] = dict(row, outcome="incorrect", samples=[])
        self.assertEqual(steady_mix.reduce(self.ledger)["status"], "FAIL")

    def test_an_elapsed_event_time_cannot_replace_the_window_measurements(self):
        for event in self.frozen["events"]:
            self.ledger.record(event, "correct", 1.0)
        report = steady_mix.reduce(self.ledger)
        self.assertEqual(report["status"], "BLOCKED")
        for kind in ("definition-window", "definition", "batch", "completion"):
            self.assertEqual(report["kinds"][kind]["samples"], 0)
        self.assertEqual(report["kinds"]["open"]["samples"], 1)

    def test_window_samples_and_routes_are_reduced_per_request(self):
        for event in self.frozen["events"]:
            if event["kind"] == "definition-window":
                self.ledger.record(event, "correct", 50.0, samples=[float(value) for value in range(1, 11)],
                                   routes=["shared-index"] * 10, peak_in_flight=8)
            else:
                routes = ["goplsd-engine"] if event["kind"] == "search" else None
                self.ledger.record(event, "correct", 1.0, routes=routes, **timing_evidence(event))
        report = steady_mix.reduce(self.ledger)
        self.assertEqual(report["status"], "PASS")
        kinds = report["kinds"]
        self.assertEqual((kinds["definition-window"]["samples"], kinds["definition-window"]["p95Ms"]), (10, 10.0))
        self.assertEqual(kinds["definition-window"]["routes"], {"shared-index": 10})
        self.assertEqual(kinds["search"]["routes"], {"goplsd-engine": 12})

    def test_refused_requests_count_as_unanswered_routes(self):
        for event in self.frozen["events"]:
            if event["kind"] == "definition-window":
                self.ledger.record(event, "refused", 5.0, samples=[1.0] * 10, routes=[None] + ["shared-index"] * 9)
            else:
                self.ledger.record(event, "correct", 1.0)
        report = steady_mix.reduce(self.ledger)
        self.assertEqual(report["status"], "FAIL")
        self.assertEqual(report["kinds"]["definition-window"]["routes"], {"shared-index": 9, "unanswered": 1})

    def test_failures_missing_and_late_operations_fail_the_cell(self):
        event = self.frozen["events"][0]
        with self.assertRaisesRegex(ValueError, "unknown steady-mix outcome"):
            self.ledger.record(event, "fine", 1.0)
        with self.assertRaisesRegex(ValueError, "unscheduled"):
            self.ledger.record(dict(event, id="other"), "correct", 1.0)
        self.ledger.record(event, "stale", 1.0)
        with self.assertRaisesRegex(ValueError, "recorded twice"):
            self.ledger.record(event, "correct", 1.0)
        report = steady_mix.reduce(self.ledger)
        self.assertEqual(report["status"], "FAIL")
        self.assertIn("1 operations failed: stale=1", report["reasons"])
        self.assertEqual(report["missingCount"], len(self.frozen["events"]) - 1)

        late = steady_mix.Ledger(self.frozen)
        for event in self.frozen["events"]:
            late.record(event, "preregistered-refusal" if event["kind"] == "search" else "correct", 1.0,
                        started_late_s=6.0 if event["kind"] == "hover" else 0.0, **timing_evidence(event))
        report = steady_mix.reduce(late)
        self.assertEqual(report["reasons"], ["2 operations started more than 5 s late, so the mix ran below its rate"])
        self.assertEqual(report["kinds"]["search"]["passed"], 12)

    def test_percentiles_use_nearest_rank(self):
        self.assertIsNone(steady_mix.percentile([], .95))
        self.assertEqual(steady_mix.percentile(list(range(1, 101)), .95), 95)
        self.assertEqual(steady_mix.percentile([3, 1, 2], .5), 2)


class RunTests(unittest.TestCase):
    def test_interrupt_stops_streams_before_the_next_request(self):
        ready, released = threading.Event(), threading.Event()
        event = dict(id="first", at=0, client="agent", worktree=0, kind="search", minute=0)
        frozen = dict(events=[event, dict(event, id="next", at=30)])
        ledger = steady_mix.Ledger(frozen)

        def foreground(origin):
            self.assertTrue(ready.wait(5))
            raise KeyboardInterrupt

        def background(request):
            ready.set()
            return ("correct" if released.wait(3) else "timeout"), None

        with self.assertRaises(KeyboardInterrupt):
            steady_mix.run(frozen, {("agent", 0): background}, ledger, during=foreground,
                           interrupt=released.set)
        self.assertEqual(ledger.missing(), ["next"])
        self.assertEqual(ledger.rows["first"]["outcome"], "correct")

    def test_streams_run_every_event_and_count_exceptions(self):
        frozen = steady_mix.schedule(workload(), 9, 2, 1)
        seen = Counter()
        lock = threading.Lock()

        def executor(event):
            with lock:
                seen[event["client"], event["worktree"]] += 1
            if event["kind"] == "hover":
                raise TimeoutError("hover deadline")
            if event["kind"] == "rename-proposal":
                raise ValueError("bad edit set")
            return "correct", None

        executors = {(client, worktree): executor for client in ("agent", "editor") for worktree in range(2)}
        ledger = steady_mix.Ledger(frozen)
        report = steady_mix.run(frozen, executors, ledger, clock=lambda: 0.0, sleep=lambda seconds: None)
        self.assertEqual(sum(seen.values()), len(frozen["events"]))
        self.assertEqual(report["status"], "FAIL")
        self.assertEqual(report["outcomes"]["timeout"], 4)
        self.assertEqual(report["outcomes"]["error"], 2)
        self.assertEqual(report["missingCount"], 0)
        with self.assertRaisesRegex(ValueError, "no executor"):
            steady_mix.run(frozen, {}, steady_mix.Ledger(frozen))

    def test_a_stopped_or_slow_run_fails(self):
        frozen = steady_mix.schedule(workload(), 9, 1, 1)
        stop = threading.Event()
        stop.set()
        executors = {(client, 0): lambda event: ("correct", None) for client in ("agent", "editor")}
        report = steady_mix.run(frozen, executors, steady_mix.Ledger(frozen), clock=lambda: 0.0,
                                sleep=lambda seconds: None, stop=stop)
        self.assertEqual(report["missingCount"], len(frozen["events"]))
        ticks = iter(range(0, 10 ** 6, 100))
        report = steady_mix.run(frozen, executors, steady_mix.Ledger(frozen), clock=lambda: float(next(ticks)),
                                sleep=lambda seconds: None)
        self.assertEqual(report["status"], "FAIL")
        self.assertGreater(report["lateCount"], 0)


class WindowPeer:
    """Answer the newest outstanding request first and record concurrency."""

    def __init__(self, error_on=None):
        self.timeout, self.number = 5, 0
        self.outstanding, self.most = [], 0
        self.error_on = error_on

    def send(self, **message):
        self.outstanding.append(message)
        self.most = max(self.most, len(self.outstanding))

    def receive(self, deadline):
        message = self.outstanding.pop()
        if message["params"] == self.error_on:
            return {"id": message["id"], "error": {"code": -32603, "data": "failed"}}
        return {"id": message["id"], "result": {"echo": message["params"]}}

    def observe(self, message):
        raise AssertionError("unexpected server request")


class WindowTests(unittest.TestCase):
    def test_window_keeps_requests_in_flight_and_preserves_order(self):
        peer = WindowPeer()
        requests = [("tools/call", index) for index in range(10)]
        results, overlap = steady_mix.call_window(peer, requests, 8)
        self.assertEqual([result["echo"] for result, _ in results], list(range(10)))
        self.assertEqual((overlap, peer.most), (8, 8))
        results, overlap = steady_mix.call_window(WindowPeer(), requests[:3], 8)
        self.assertEqual(overlap, 3)
        with self.assertRaises(scale.RPCError):
            steady_mix.call_window(WindowPeer(error_on=4), requests, 8)
        with self.assertRaisesRegex(ValueError, "positive"):
            steady_mix.call_window(WindowPeer(), requests, 0)


if __name__ == "__main__":
    unittest.main()
