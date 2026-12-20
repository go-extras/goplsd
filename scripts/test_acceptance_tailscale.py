"""Regressions for the Tailscale platform and feature-profile driver."""

from contextlib import ExitStack, contextmanager, redirect_stderr
from datetime import datetime, timedelta, timezone
import hashlib
import io
import json
import math
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import time
import unittest
from unittest import mock

import acceptance_guard as guard
import acceptance_tailscale as tailscale
import scale


def span(path, line, root="checkout"):
    return [root, path, line, 5, line, 9]


def answers(platform, feature, extra=()):
    return {tailscale.PLATFORM_QUERY: {"definition": [span(platform, 10)]},
            tailscale.FEATURE_QUERY: {"definition": [span(feature, 4)]},
            tailscale.SDK_QUERY: {"definition": [span("os/stat.go", 12, root="sdk")]}, **dict(extra)}


def recipes():
    return {name: tailscale.expected_recipe(name) for name in tailscale.PROFILES}


def observed_selection(wrong=None):
    rows = {}
    for name, recipe in recipes().items():
        files = recipe["definitionFiles"]
        expected = answers(files[tailscale.PLATFORM_QUERY][1], files[tailscale.FEATURE_QUERY][1])
        product = answers(tailscale.PLATFORM_FILES[False], files[tailscale.FEATURE_QUERY][1]) if name == wrong \
            else expected
        rows[name] = {"oracle": expected, "product": product}
    return rows


class CatalogTests(unittest.TestCase):
    def test_the_pinned_catalogs_hold_every_profile_of_the_story(self):
        found = tailscale.check_catalog()
        self.assertEqual(set(found), set(tailscale.PROFILES))
        self.assertEqual(found["windows-amd64"]["definitionFiles"][tailscale.PLATFORM_QUERY][1],
                         tailscale.PLATFORM_FILES[True])
        self.assertEqual(found[tailscale.OMIT_SSH]["tags"], ["ts_omit_ssh"])

    def test_recipes_separate_platform_and_feature_files(self):
        windows, omit, linux = (tailscale.expected_recipe(name) for name in ("windows-amd64", "no-ssh", "linux-arm64"))
        self.assertEqual(windows["definitionFiles"][tailscale.PLATFORM_QUERY][1], tailscale.PLATFORM_FILES[True])
        self.assertEqual(windows["definitionFiles"][tailscale.FEATURE_QUERY][1], tailscale.FEATURE_FILES[True])
        self.assertFalse(windows["packageMembership"][tailscale.CONDREGISTER]["goFiles"][tailscale.MAYBE_SSH])
        self.assertEqual(omit["target"], "linux/amd64")
        self.assertEqual(omit["definitionFiles"][tailscale.FEATURE_QUERY][1], tailscale.FEATURE_FILES[False])
        self.assertFalse(omit["packageMembership"][tailscale.CONDREGISTER]["imports"][tailscale.SSH_IMPORT])
        self.assertTrue(linux["packageMembership"][tailscale.CONDREGISTER]["goFiles"][tailscale.MAYBE_SSH])
        self.assertEqual(linux["definitionFiles"][tailscale.PLATFORM_QUERY][1], tailscale.PLATFORM_FILES[False])

    def test_the_remedy_names_the_profile_and_the_native_preflight(self):
        text = tailscale.remedy("darwin-arm64")
        self.assertIn("--profile darwin-arm64", text)
        self.assertIn("--native-preflight", text)


class SelectionTests(unittest.TestCase):
    def test_definition_file_needs_one_path(self):
        self.assertEqual(tailscale.definition_file(answers("a.go", "b.go"), tailscale.PLATFORM_QUERY),
                         ["checkout", "a.go"])
        mixed = {tailscale.PLATFORM_QUERY: {"definition": [span("a.go", 1), span("b.go", 2)]}}
        self.assertIsNone(tailscale.definition_file(mixed, tailscale.PLATFORM_QUERY))
        self.assertIsNone(tailscale.definition_file({}, tailscale.PLATFORM_QUERY))

    def test_every_profile_must_resolve_its_own_file(self):
        self.assertEqual(tailscale.selection_verdict(observed_selection(), recipes(), tailscale.PLATFORM_QUERY),
                         ("PASS", None))
        status, reason = tailscale.selection_verdict(observed_selection("windows-amd64"), recipes(),
                                                     tailscale.PLATFORM_QUERY)
        self.assertEqual(status, "FAIL")
        self.assertIn("windows-amd64", reason)

    def test_a_wrong_oracle_or_a_missing_profile_blocks(self):
        rows = observed_selection()
        rows["windows-amd64"]["oracle"] = rows["linux-amd64"]["oracle"]
        self.assertEqual(tailscale.selection_verdict(rows, recipes(), tailscale.PLATFORM_QUERY)[0], "BLOCKED")
        rows = observed_selection()
        del rows["darwin-amd64"]
        status, reason = tailscale.selection_verdict(rows, recipes(), tailscale.PLATFORM_QUERY)
        self.assertEqual(status, "BLOCKED")
        self.assertIn("darwin-amd64", reason)

    def test_membership_needs_both_probes_and_the_oracle(self):
        wanted = recipes()
        rows = {name: {"oracle": recipe["packageMembership"], "profile": recipe["packageMembership"]}
                for name, recipe in wanted.items()}
        self.assertEqual(tailscale.membership_verdict(rows, wanted), ("PASS", None))
        # Both sides come from Go, not from goplsd, so a disagreement blocks.
        wrong = dict(rows, **{"no-ssh": {"oracle": wanted["no-ssh"]["packageMembership"],
                                         "profile": wanted["linux-amd64"]["packageMembership"]}})
        self.assertEqual(tailscale.membership_verdict(wrong, wanted)[0], "BLOCKED")
        stale = dict(rows, **{"no-ssh": {"oracle": None, "profile": wanted["no-ssh"]["packageMembership"]}})
        self.assertEqual(tailscale.membership_verdict(stale, wanted)[0], "BLOCKED")
        positive = {name: row for name, row in rows.items() if name.startswith(("linux", "darwin"))}
        self.assertEqual(tailscale.membership_verdict(positive, wanted)[0], "BLOCKED")

    def test_combine_prefers_failure_then_blocking(self):
        self.assertEqual(tailscale.combine(("PASS", None), ("BLOCKED", "b"), ("FAIL", "f")), ("FAIL", "f"))
        self.assertEqual(tailscale.combine(("PASS", None), ("BLOCKED", "b")), ("BLOCKED", "b"))
        self.assertEqual(tailscale.combine(("PASS", None), ("PASS", None)), ("PASS", None))


class IsolationTests(unittest.TestCase):
    def test_one_profile_may_keep_its_key_across_checkouts(self):
        contexts = {"repository/linux-amd64": {"profile": "linux-amd64", "profileKey": "k1", "contextId": "c1"},
                    "linux/linux-amd64": {"profile": "linux-amd64", "profileKey": "k1", "contextId": "c2"},
                    "repository/no-ssh": {"profile": "no-ssh", "profileKey": "k2", "contextId": "c3"}}
        self.assertIsNone(tailscale.isolation_problem(contexts))

    def test_distinct_profiles_or_checkouts_never_share(self):
        shared_key = {"a/linux-amd64": {"profile": "linux-amd64", "profileKey": "k", "contextId": "c1"},
                      "a/no-ssh": {"profile": "no-ssh", "profileKey": "k", "contextId": "c2"}}
        self.assertIn("profile key", tailscale.isolation_problem(shared_key))
        shared_context = {"a/linux-amd64": {"profile": "linux-amd64", "profileKey": "k", "contextId": "c"},
                          "b/linux-amd64": {"profile": "linux-amd64", "profileKey": "k", "contextId": "c"}}
        self.assertIn("context", tailscale.isolation_problem(shared_context))


class OutcomeTests(unittest.TestCase):
    def test_a_refusal_needs_the_typed_code_without_fallback(self):
        code = tailscale.UNSUPPORTED["errorCode"]
        self.assertEqual(tailscale.refusal_verdict({"outcome": "REFUSED", "errorCode": code, "fallback": False}, code),
                         ("PASS", None))
        for row in ({"outcome": "REFUSED", "errorCode": "not_ready", "fallback": False},
                    {"outcome": "REFUSED", "errorCode": code, "fallback": True},
                    {"outcome": "ACCEPTED", "errorCode": None, "fallback": False},
                    {"outcome": "REFUSED", "errorCode": code, "fallback": False, "late": True},
                    {"outcome": "REFUSED", "errorCode": None, "fallback": False}, None):
            self.assertEqual(tailscale.refusal_verdict(row, code)[0], "FAIL", row)


    def test_diagnostics_separate_the_edited_build(self):
        oracle = {"edited": {"marker": True}}
        observed = {"edited": {"marker": True}, "bystander": {"marker": False}, "otherCheckout": {"marker": False},
                    "restored": {"marker": False}}
        self.assertEqual(tailscale.diagnostics_verdict(observed, oracle), ("PASS", None))
        self.assertEqual(tailscale.diagnostics_verdict(dict(observed, bystander={"marker": True}), oracle)[0], "FAIL")
        self.assertEqual(tailscale.diagnostics_verdict(dict(observed, edited={"marker": False}), oracle)[0], "FAIL")
        self.assertEqual(tailscale.diagnostics_verdict({"edited": {"marker": True}}, oracle)[0], "BLOCKED")
        self.assertEqual(tailscale.diagnostics_verdict(observed, {"edited": {"marker": False}})[0], "BLOCKED")

    def test_quiet_wait_needs_a_whole_idle_window(self):
        def wait(cores, limit=20):
            """Run quiet_wait on a clock that only its sleeps move; cores maps the time to the load."""
            clock = SimpleNamespace(now=0.0, used=0.0)

            def sleep(seconds):
                clock.used += seconds * cores(clock.now)
                clock.now += seconds

            with mock.patch.object(tailscale, "time", SimpleNamespace(monotonic=lambda: clock.now, sleep=sleep)):
                return tailscale.quiet_wait(lambda: clock.used, limit)

        self.assertEqual(wait(lambda now: 0), {"quiet": True, "waitedMs": 2000})
        self.assertEqual(wait(lambda now: 3 if now < 5 else .05), {"quiet": True, "waitedMs": 7000})
        # One burst inside the window starts the window again.
        self.assertEqual(wait(lambda now: 1 if now == 1 else 0), {"quiet": True, "waitedMs": 3500})
        self.assertEqual(wait(lambda now: 1), {"quiet": False, "waitedMs": 20000})

    def test_busiest_names_the_processes_that_used_the_wait(self):
        before = {1: ("goplsd", 100), 2: ("gopls", 500), 3: ("gopls", 50)}
        after = {1: ("goplsd", 150), 2: ("gopls", 2500), 4: ("go", 100)}
        rows = tailscale.busiest(before, after, 10, 100)
        self.assertEqual(rows, [{"pid": 2, "name": "gopls", "cores": 2.0}, {"pid": 4, "name": "go", "cores": 0.1},
                                {"pid": 1, "name": "goplsd", "cores": 0.05}])
        self.assertEqual(len(tailscale.busiest({}, {pid: ("p", pid) for pid in range(20)}, 1, 100)), 8)
        self.assertEqual(tailscale.busiest(before, after, 0, 100), [])

    @unittest.skipUnless(Path("/proc/self/stat").exists(), "needs /proc")
    def test_process_ticks_follows_children(self):
        child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"])
        self.addCleanup(child.wait)
        self.addCleanup(child.kill)
        seen = tailscale.process_ticks(os.getpid())
        self.assertIn(os.getpid(), seen)
        self.assertIn(child.pid, seen)
        self.assertEqual(tailscale.process_ticks(2 ** 22 + 1), {})

    def test_a_failed_native_check_says_nothing_about_the_file(self):
        args = SimpleNamespace(backend=Path("gopls"), timeout=1)
        for status, output in ((0, ""), (0, f"a.go:1:1: undefined: {tailscale.UNDEFINED}"), (2, "gopls: no packages")):
            done = subprocess.CompletedProcess([], status, stdout=output, stderr="")
            with self.subTest(status=status, output=output), mock.patch.object(tailscale.subprocess, "run",
                                                                               return_value=done):
                if status:
                    with self.assertRaisesRegex(tailscale.Blocked, "ended with status 2 for a.go"):
                        tailscale.native_check(args, Path("."), {}, "a.go")
                else:
                    self.assertIs(tailscale.native_check(args, Path("."), {}, "a.go")["marker"], bool(output))

    def test_a_narrowed_scope_is_not_the_catalog_profile(self):
        spec = {"moduleMode": "readonly", "indexTests": True, "original": {"patterns": ["./..."]}}
        self.assertTrue(tailscale.whole_module(spec))
        for changes in ({"indexTests": False}, {"moduleMode": "mod"}, {"original": {"patterns": ["./atomicfile"]}},
                        {"original": {}}):
            with self.subTest(changes=changes):
                self.assertFalse(tailscale.whole_module(dict(spec, **changes)))


class PerformanceTests(unittest.TestCase):
    started = datetime(2026, 12, 1, tzinfo=timezone.utc)

    def budget(self, **changes):
        value = {"format": 1, "candidateSHA256": "abc", "frozenAt": (self.started - timedelta(hours=1)).isoformat(),
                 "max": dict(tailscale.frozen_limits(ORACLE_VALUES), firstCorrectAnswerMs=1000, recoveryMs=500)}
        return dict(value, **changes)

    def test_without_a_frozen_budget_performance_is_blocked(self):
        self.assertEqual(tailscale.performance_verdict({}, None, "abc", self.started)[0], "BLOCKED")
        late = self.budget(frozenAt=(self.started + timedelta(seconds=1)).isoformat())
        self.assertEqual(tailscale.performance_verdict({}, late, "abc", self.started)[0], "BLOCKED")
        self.assertEqual(tailscale.performance_verdict({}, self.budget(), "other", self.started)[0], "BLOCKED")
        naive = self.budget(frozenAt="2026-11-30T00:00:00")
        self.assertEqual(tailscale.performance_verdict({}, naive, "abc", self.started)[0], "BLOCKED")
        unknown = self.budget(max={"wallMs": 1})
        self.assertEqual(tailscale.performance_verdict({}, unknown, "abc", self.started)[0], "BLOCKED")

    def test_measurements_are_judged_against_the_budget(self):
        measured = dict(ORACLE_VALUES, firstCorrectAnswerMs=900, recoveryMs=400)
        self.assertEqual(tailscale.performance_verdict(measured, self.budget(), "abc", self.started), ("PASS", None))
        status, reason = tailscale.performance_verdict(dict(measured, recoveryMs=501), self.budget(), "abc",
                                                       self.started)
        self.assertEqual((status, reason), ("FAIL", "performance limit exceeded: recoveryMs"))
        self.assertEqual(tailscale.performance_verdict({"firstCorrectAnswerMs": 1}, self.budget(), "abc",
                                                       self.started)[0], "BLOCKED")
        self.assertEqual(tailscale.performance_verdict({"firstCorrectAnswerMs": 1001}, self.budget(), "abc",
                                                       self.started),
                         ("FAIL", "performance limit exceeded: firstCorrectAnswerMs"))

    def test_a_partial_budget_cannot_pass_even_with_complete_measurements(self):
        for key in tailscale.BUDGET_METRICS:
            with self.subTest(key=key):
                budget = self.budget()
                del budget["max"][key]
                result = tailscale.performance_verdict(ORACLE_VALUES, budget, "abc", self.started)
                self.assertEqual(result[0], "BLOCKED")

    def test_one_missing_row_blocks_both_arms_without_masking_a_breach(self):
        for gap in ("linux-amd64.warmReferencesP95Ms", "darwin-amd64.peakSampledMemoryBytes",
                    "no-ssh.firstCorrectAnswerMs", "platformEdit.recoveryMs"):
            with self.subTest(gap=gap):
                samples = calibration_samples()
                name, metric = gap.split(".")
                if name == "platformEdit":
                    del samples["recovery"][name]
                elif name == "no-ssh":
                    del samples["navigation"][name]
                elif name == "linux-amd64":
                    del samples["navigation"][name]["metrics"][metric]
                else:
                    samples["navigation"][name]["metrics"][metric] = math.nan
                with self.assertRaises(tailscale.Blocked) as blocked:
                    tailscale.calibrated_values(samples)
                self.assertIn(gap, str(blocked.exception))
                measured, missing = tailscale.worst_metrics(**samples)
                self.assertEqual(measured, ORACLE_VALUES)
                status, reason = tailscale.performance_verdict(measured, self.budget(), "abc", self.started, missing)
                self.assertEqual(status, "BLOCKED")
                self.assertIn(gap, reason)
                samples["recovery"]["intentionalFailure"]["recoveryMs"] = 501
                measured, missing = tailscale.worst_metrics(**samples)
                self.assertEqual(tailscale.performance_verdict(measured, self.budget(), "abc", self.started, missing),
                                 ("FAIL", "performance limit exceeded: recoveryMs"))

    def test_steady_memory_starts_at_the_first_warm_round(self):
        recorded = {"memoryKind": "pssBytes", "resourceSampleLimitReached": False,
                    "operations": [{"round": 0, "startMs": 0}, {"round": 1, "startMs": 100}],
                    "ownedProcessSamples": [{"startMs": 50, "pssBytes": 900}, {"startMs": 100, "pssBytes": 10},
                                            {"startMs": 200, "pssBytes": 30}, {"startMs": 300, "pssBytes": None}]}
        self.assertEqual(tailscale.steady_memory(recorded), 20)
        self.assertIsNone(tailscale.steady_memory(dict(recorded, resourceSampleLimitReached=True)))
        self.assertIsNone(tailscale.steady_memory(dict(recorded, operations=[{"round": 0, "startMs": 0}])))


class FakeTrace:
    """Record timed operations and the processes a trace samples, without sampling real processes."""

    def __init__(self, traces):
        self.operations, self.round, self.sampled, self.started = [], 0, [], time.monotonic_ns()
        self.tree = self
        traces.append(self)

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return None

    def add(self, pid, role):
        self.sampled.append(pid)

    def exited(self, pid, role):
        pass

    @contextmanager
    def own(self, pid, role):
        self.sampled.append(pid)
        yield

    def call(self, kind, function, *args, probe=None, **kwargs):
        value = function(*args, **kwargs)
        self.operations.append({"operation": kind, "probe": probe, "round": self.round,
                                "startMs": float(len(self.operations)), "elapsedMs": 1.0, "status": "returned"})
        return value

    def millis(self, instant):
        return (instant - self.started) / 1e6

    def record(self):
        """Every sampled process counts as 1000 bytes, so the peak shows how many were loaded."""
        return {"operations": list(self.operations), "memoryKind": "pssBytes", "resourceSampleLimitReached": False,
                "ownedProcessSamples": [{"startMs": 0.0, "cpuSeconds": 1.0, "pssBytes": 1000 * len(self.sampled)}]}


ORACLE_VALUES = {"firstCorrectAnswerMs": 100.2, "warmDefinitionP95Ms": 3.0001, "warmReferencesP95Ms": 7.5,
                 "peakSampledMemoryBytes": 1001, "recoveryMs": 250.25}


def calibration_samples(drop=None):
    """Every profile and both recoveries with one slowest profile and optional missing metrics."""
    navigation = {key: value for key, value in ORACLE_VALUES.items() if key != "recoveryMs"}
    smaller = {key: value / 2 for key, value in navigation.items()}
    samples = {"navigation": {name: {"metrics": dict(smaller, steadySampledMemoryBytes=10)}
                              for name in tailscale.PROFILES},
               "recovery": {"platformEdit": {"recoveryMs": 12.0},
                            "intentionalFailure": {"recoveryMs": ORACLE_VALUES["recoveryMs"]}}}
    samples["navigation"]["linux-arm64"]["metrics"] = navigation
    for row in samples["navigation"].values():
        row["metrics"].pop(drop, None)
    if drop == "recoveryMs":
        samples["recovery"] = {}
    return samples


class CalibrationTests(unittest.TestCase):
    def test_the_owner_rule_scales_each_metric_and_rounds_up(self):
        self.assertEqual(set(tailscale.FACTORS), set(tailscale.BUDGET_METRICS))
        self.assertEqual(tailscale.RULE, {"timeFactor": 2.0, "memoryFactor": 1.5, "recoveryFactor": 2.0})
        limits = tailscale.frozen_limits(ORACLE_VALUES)
        self.assertEqual(limits, {"firstCorrectAnswerMs": 201, "warmDefinitionP95Ms": 7, "warmReferencesP95Ms": 15,
                                  "peakSampledMemoryBytes": 1502, "recoveryMs": 501})
        self.assertTrue(all(type(value) is int for value in limits.values()))

    def test_samples_reduce_to_the_worst_value_and_need_every_metric(self):
        self.assertEqual(tailscale.calibrated_values(calibration_samples()), ORACLE_VALUES)
        for metric in tailscale.BUDGET_METRICS:
            with self.assertRaises(tailscale.Blocked) as raised:
                tailscale.calibrated_values(calibration_samples(drop=metric))
            self.assertIn(metric, str(raised.exception))

    def main(self, calibrate, budget_exists=False):
        """Run --calibrate with a fake measurement; any product entry point fails the test."""
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        work = Path(directory.name)
        (work / "manifest.json").write_text("{}\n")
        broker = work / "goplsd"
        broker.write_text(f"#!/bin/sh\ntouch {work / 'broker-ran'}\n")
        broker.chmod(0o755)
        raw, budget = work / "calibration.json", work / "budget.json"
        if budget_exists:
            budget.write_text("{}\n")
        argv = ["--calibrate", "--prepared", str(work / "prepared"), "--scope", "s", "--oracle", "o",
                "--broker", str(broker), "--backend", sys.executable, "--backend-manifest", str(work / "manifest.json"),
                "--output", str(raw), "--budget-output", str(budget)]
        product = mock.Mock(side_effect=AssertionError("the calibration reached the product"))
        with mock.patch.object(tailscale.scale, "resolve_go", return_value=Path(sys.executable)), \
                mock.patch.object(tailscale, "calibrate", calibrate), \
                mock.patch.object(tailscale, "run", product), mock.patch.object(tailscale, "Story", product), \
                mock.patch.object(tailscale.scale_request_path, "serve", product), \
                mock.patch.object(tailscale.scale, "process", product):
            code = tailscale.main(argv)
        self.assertFalse((work / "broker-ran").exists())
        product.assert_not_called()
        return code, json.loads(raw.read_text()), budget, scale.digest(broker), raw

    def test_calibration_freezes_a_budget_for_the_candidate_without_starting_it(self):
        def calibrate(args, work, result):
            result["samples"].update(calibration_samples())

        before = datetime.now(timezone.utc)
        code, record, path, candidate, raw = self.main(calibrate)
        self.assertEqual((code, record["status"], record["mode"]), (0, "PASS", "calibration"))
        self.assertEqual(record["candidateSHA256"], candidate)
        self.assertEqual(record["measured"], ORACLE_VALUES)
        budget = json.loads(path.read_text())
        self.assertEqual(budget, {"format": 1, "candidateSHA256": candidate, "frozenAt": budget["frozenAt"],
                                  "max": tailscale.frozen_limits(ORACLE_VALUES), "baselineSHA256": scale.digest(raw),
                                  "rule": tailscale.RULE, "oracle": ORACLE_VALUES})
        frozen = datetime.fromisoformat(budget["frozenAt"])
        self.assertEqual(frozen.utcoffset(), timedelta(0))
        self.assertGreaterEqual(frozen, max(before, datetime.fromisoformat(record["recordedAt"])))
        within = {key: value // 1 for key, value in budget["max"].items()}
        started = frozen + timedelta(seconds=1)
        self.assertEqual(tailscale.performance_verdict(within, budget, candidate, started), ("PASS", None))
        self.assertEqual(tailscale.performance_verdict(dict(within, recoveryMs=502), budget, candidate, started),
                         ("FAIL", "performance limit exceeded: recoveryMs"))
        status, reason = tailscale.performance_verdict(within, budget, "0" * 64, started)
        self.assertEqual(status, "BLOCKED")
        self.assertIn("candidate", reason)
        status, reason = tailscale.performance_verdict(within, budget, candidate, frozen - timedelta(seconds=1))
        self.assertEqual((status, reason), ("BLOCKED", "the budget was frozen after candidate timing began"))

    def test_a_calibration_that_misses_a_metric_writes_no_budget(self):
        def calibrate(args, work, result):
            result["samples"].update(calibration_samples())
            del result["samples"]["navigation"]["linux-arm64"]["metrics"]["peakSampledMemoryBytes"]

        code, record, path, _, _ = self.main(calibrate)
        self.assertEqual((code, record["status"]), (1, "BLOCKED"))
        self.assertIn("linux-arm64.peakSampledMemoryBytes", record["reason"])
        self.assertFalse(path.exists())

        code, record, path, _, _ = self.main(mock.Mock(side_effect=tailscale.Blocked("the darwin-amd64 oracle "
                                                                                     "differs")))
        self.assertEqual((code, record["status"], record["reason"]), (1, "BLOCKED", "the darwin-amd64 oracle differs"))
        self.assertFalse(path.exists())

    def test_an_existing_budget_is_never_replaced(self):
        measured = mock.Mock()
        code, record, path, _, _ = self.main(measured, budget_exists=True)
        self.assertEqual((code, record["status"]), (1, "BLOCKED"))
        self.assertIn("never replaced", record["reason"])
        self.assertEqual(path.read_text(), "{}\n")
        measured.assert_not_called()

    def oracles(self, expected):
        """Run oracle_navigation over fake private gopls processes, one per expected answer set."""
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        work = Path(directory.name).resolve()
        (work / "repository").mkdir()
        (work / "sdk").mkdir()
        query = {"id": "q", "operations": ["definition", "references"]}
        answer = {"q": {"definition": [span("a.go", 1)], "references": [span("a.go", 1), span("b.go", 2)]}}
        bound = {name: SimpleNamespace(env={"GOOS": "linux"}, spec={"tags": ["t"], "target": "linux/amd64"},
                                       fixed={"sdk": work / "sdk"}, aliases={}, files={("checkout", "a.go")},
                                       queries=[query], expected=answer if wanted is None else wanted)
                 for name, wanted in expected.items()}
        launched, alive, during, traces = [], set(), [], []

        @contextmanager
        def process(argv, env, cwd, role, sampler, stderr_path=None):
            pid = 100 + len(launched)
            launched.append((list(argv), env["GOCACHE"], role))
            alive.add(pid)
            sampler.add(pid, role)
            try:
                yield SimpleNamespace(pid=pid, stdout=SimpleNamespace(fileno=lambda: 0),
                                      stdin=SimpleNamespace(fileno=lambda: 1))
            finally:
                alive.discard(pid)

        class Peer:
            def __init__(self, *_args, **_kwargs):
                pass

            def initialize(self, root, options=None):
                self.options = options

            def close(self):
                pass

        def ask(peer, root, spec, scope, selected, trace):
            during.append(set(alive))
            return {operation: trace.call(operation, lambda: answer["q"][operation], probe=spec["id"])
                    for operation in spec["operations"]}

        # Twenty warm rounds of one query give the twenty samples a p95 needs.
        args = SimpleNamespace(backend=Path("/private/gopls"), timeout=30, warm_repeats=20)
        with mock.patch.object(tailscale.scale, "process", process), mock.patch.object(tailscale.scale, "Peer", Peer), \
                mock.patch.object(tailscale.navigation, "query", ask), \
                mock.patch.object(tailscale.runtime, "Trace", lambda: FakeTrace(traces)):
            try:
                with ExitStack() as processes:
                    rows, running = tailscale.oracle_navigation(args, bound, work / "repository", work / "build",
                                                                processes)
                    self.assertEqual((alive, list(running.values())), (set(running), list(bound)))
            finally:
                self.assertEqual(alive, set())
        self.assertEqual({(tuple(argv), cache, role) for argv, cache, role in launched},
                         {((str(Path("/private/gopls")), "serve"), str(work / "build"), "backend")})
        return rows, traces, during

    def test_every_oracle_keeps_running_and_is_sampled_by_each_later_profile(self):
        rows, traces, during = self.oracles({"linux-amd64": None, "windows-amd64": None, "no-ssh": None})
        self.assertEqual([trace.sampled for trace in traces], [[100], [100, 101], [100, 101, 102]])
        self.assertEqual(during[-1], {100, 101, 102})
        self.assertEqual([row["runningOracles"] for row in rows.values()], [1, 2, 3])
        metrics = rows["no-ssh"]["metrics"]
        self.assertEqual(metrics["firstCorrectAnswerMs"], 2.0)
        self.assertIn("warmReferencesP95Ms", metrics)

    def test_an_oracle_that_differs_from_its_record_blocks_and_stops_every_oracle(self):
        with self.assertRaises(tailscale.Blocked) as raised:
            self.oracles({"linux-amd64": None, "windows-amd64": {"q": {"definition": []}}})
        self.assertIn("windows-amd64", str(raised.exception))

    def resident(self, **behavior):
        """Run --calibrate over fake private gopls processes; see ResidentWorld."""
        world = ResidentWorld(self, **behavior)
        code, record, budget, _, _ = self.main(world.calibrate)
        self.assertEqual(world.alive, set())
        self.assertEqual((world.tree / tailscale.EDITED_FILE).read_bytes(), WINDOWS_SOURCE)
        return world, code, record, budget

    def test_a_resident_private_gopls_follows_each_edit_and_is_timed_from_the_restore(self):
        world, code, record, budget = self.resident(stale=1)
        self.assertEqual((code, record["status"], record.get("reason")), (0, "PASS", None))
        # A stale pass is rejected after the edit and after the restore. The type error is read from what the
        # resident process publishes before it is asked again.
        restored = [("notified", "frozen"), ("answered", "comment"), ("answered", "frozen")]
        failed = [("notified", "frozen"), ("answered", "undefined"), ("answered", "frozen")]
        self.assertEqual(world.events, [
            ("answered", "frozen"), ("notified", "comment"), ("answered", "frozen"), ("answered", "comment"), *restored,
            ("answered", "frozen"), ("notified", "undefined"), ("published", "undefined"), ("answered", "undefined"),
            ("checked", "undefined"), *failed])
        # Two passes of one second and one pause; the waits before the restore are longer and are not counted.
        for row in record["samples"]["recovery"].values():
            self.assertAlmostEqual(row["recoveryMs"], 2000 + 1000 * tailscale.POLL_SECONDS, places=3)
            self.assertAlmostEqual(row["answeredAtMs"] - row["restoredAtMs"], row["recoveryMs"], places=3)
            self.assertEqual(row["rejectedPasses"], {"other answers": 1})
        self.assertEqual(json.loads(budget.read_text())["max"]["recoveryMs"], 4400)
        published = record["samples"]["recovery"]["intentionalFailure"]["edited"]["published"]
        self.assertIn(tailscale.UNDEFINED, published["message"])

    def test_every_profile_oracle_stays_loaded_and_sampled_during_the_recoveries(self):
        world, _, record, _ = self.resident()
        profiles = list(tailscale.PROFILES)
        everyone = {100 + number for number in range(len(profiles) + 1)}
        # The resident is the last process; nothing else starts for either recovery.
        self.assertEqual(world.launched, [*((name, "repository") for name in profiles),
                                          (tailscale.EDITED_PROFILE, tailscale.EDITED_WORKTREE)])
        self.assertTrue(world.during)
        self.assertEqual({frozenset(alive) for alive in world.during}, {frozenset(everyone)})
        self.assertEqual([set(trace.sampled) for trace in world.traces[len(profiles):]], [everyone] * 3)
        samples = record["samples"]
        self.assertEqual([row["runningOracles"] for row in samples["recovery"].values()], [len(everyone)] * 2)
        self.assertEqual(len(samples["recoveryResident"]["loaded"]), len(everyone))
        # The peak memory limit still comes from the navigation traces, as the candidate's does.
        self.assertEqual(record["measured"]["peakSampledMemoryBytes"], 1000 * len(profiles))
        self.assertEqual(record["recoveryMethod"], {"resident": tailscale.EDITED_PROFILE,
                                                    "note": tailscale.RECOVERY_NOTE,
                                                    "pollSeconds": tailscale.POLL_SECONDS})

    def test_resident_deadline_covers_retries_and_the_last_answer(self):
        for duration, correct in ((0.95, False), (1.0, True), (1.1, True)):
            with self.subTest(duration=duration, correct=correct):
                clock = Clock()
                deadline = clock.now + 1

                def ask(_trace):
                    clock.sleep(duration)
                    return correct

                resident = mock.Mock()
                resident.ask.side_effect = ask
                with mock.patch.multiple(tailscale.time, monotonic=clock.monotonic, sleep=clock.sleep,
                                         monotonic_ns=lambda: round(clock.now * 1e9)):
                    with self.assertRaises(tailscale.Blocked):
                        tailscale.resident_until(resident, None, bool, deadline, "late oracle")
                resident.ask.assert_called_once_with(None)
                self.assertAlmostEqual(clock.now, deadline + max(0, duration - 1))

        resident = mock.Mock()
        with self.assertRaises(tailscale.Blocked):
            tailscale.resident_until(resident, None, bool, time.monotonic(), "expired")
        resident.ask.assert_not_called()

    def test_a_resident_that_misses_a_change_blocks_the_calibration_without_a_budget(self):
        # The notifications are the comment, its restore, the undefined name and its restore.
        for ignored, reason in ((1, "did not follow the platform edit"), (2, "did not return the frozen answers"),
                                (3, "did not publish the frozen Windows type error"),
                                (4, "did not return the frozen answers")):
            with self.subTest(ignored=ignored):
                world, code, record, budget = self.resident(ignored=ignored)
                self.assertEqual((code, record["status"], record["stage"]), (1, "BLOCKED", "recovery"))
                self.assertIn(reason, record["reason"])
                self.assertNotIn("recovery", record["samples"])
                self.assertFalse(budget.exists())
                self.assertEqual(sum(kind == "notified" for kind, _ in world.events), ignored)
                # Only a pass already in flight can outlast the deadline.
                self.assertLessEqual(world.clock.now - world.notified, world.timeout + 1)

    def test_an_unconfirmed_type_error_blocks_and_restores_the_worktree(self):
        _, code, record, budget = self.resident(confirmed=False)
        self.assertEqual((code, record["status"]), (1, "BLOCKED"))
        self.assertIn("gopls check did not confirm", record["reason"])
        self.assertFalse(budget.exists())

    def test_a_resident_that_dies_after_the_edit_blocks_and_restores_the_worktree(self):
        _, code, record, budget = self.resident(dies=True)
        self.assertEqual((code, record["status"]), (1, "BLOCKED"))
        self.assertIn("protocol stream closed", record["reason"])
        self.assertFalse(budget.exists())


WINDOWS_SOURCE = (b'//go:build windows\n\npackage atomicfile\n\nimport (\n\t"os"\n\n\t"golang.org/x/sys/windows"\n)\n\n'
                  b"func rename(src, dst string) error { return nil }\n")
CALIBRATE = tailscale.calibrate


def source_state(content):
    """Name the state of the edited Windows file by the line inserted into it."""
    return ("comment" if tailscale.COMMENT_LINE in content else
            "undefined" if tailscale.UNDEFINED.encode() in content else "frozen")


def source_answers(content):
    """Every probe names the declaration in the edited file, so an inserted line moves the answers."""
    line = content[:content.index(b"func rename")].count(b"\n")
    return {"definition": [span(tailscale.EDITED_FILE, line)], "references": [span(tailscale.EDITED_FILE, line)]}


class ResidentWorld:
    """Fake private gopls processes that see a file change only when they are told about it.

    The notification numbered ignored is dropped, the next stale passes after a notification still answer from
    the state before it, and with dies the resident process ends at the first edit. Only the events of the
    process on the Windows worktree are kept.
    """

    def __init__(self, case, ignored=None, stale=0, confirmed=True, dies=False):
        directory = tempfile.TemporaryDirectory()
        case.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.prepared, self.repository = self.work / "prepared", self.work / "prepared" / "repository"
        self.tree = self.work / "tree"
        for root in (self.repository, self.tree):
            (root / tailscale.EDITED_FILE).parent.mkdir(parents=True)
            (root / tailscale.EDITED_FILE).write_bytes(WINDOWS_SOURCE)
        (self.work / "sdk").mkdir()
        (self.prepared / "source.json").write_text(json.dumps({"corpus": tailscale.CORPUS,
                                                               "revision": tailscale.REVISION}))
        self.ignored, self.stale, self.confirmed, self.dies = ignored, stale, confirmed, dies
        self.clock, self.timeout, self.notified = Clock(), 5, None
        self.launched, self.alive, self.during, self.events, self.traces = [], set(), [], [], []
        self.before = guard.snapshot_checkout(self.repository)["sha256"]

    def event(self, kind, content):
        self.events.append((kind, source_state(content)))
        self.during.append(set(self.alive))

    def disk(self):
        return (self.tree / tailscale.EDITED_FILE).read_bytes()

    @contextmanager
    def process(self, argv, env, cwd, role, sampler, stderr_path=None):
        pid = 100 + len(self.launched)
        self.launched.append((env["PROFILE"], tailscale.EDITED_WORKTREE if cwd == self.tree else cwd.name))
        self.alive.add(pid)
        sampler.add(pid, role)
        try:
            yield SimpleNamespace(pid=pid, stdout=SimpleNamespace(fileno=lambda: 0),
                                  stdin=SimpleNamespace(fileno=lambda: 1))
        finally:
            self.alive.discard(pid)

    def query(self, peer, root, spec, scope, selected, trace):
        self.clock.sleep(1)
        content = peer.answering()
        if root == self.tree:
            self.event("answered", content)
        return {operation: trace.call(operation, lambda: source_answers(content)[operation], probe=spec["id"])
                for operation in spec["operations"]}

    def check(self, args, root, env, relative):
        self.clock.sleep(60)
        self.event("checked", self.disk())
        return {"file": relative, "marker": self.confirmed and source_state(self.disk()) == "undefined"}

    def calibrate(self, args, work, result):
        world = self

        class Peer:
            def __init__(self, *_args, **_kwargs):
                self.notifications, self.lag, self.earlier, self.outbox = 0, 0, None, []

            def initialize(self, root, options=None):
                self.path = root / tailscale.EDITED_FILE
                self.seen = self.path.read_bytes()

            def answering(self):
                if self.lag:
                    self.lag -= 1
                    return self.earlier
                return self.seen

            def send(self, method, params):
                changes = [{"uri": self.path.as_uri(), "type": 2}]
                if (method, params) != ("workspace/didChangeWatchedFiles", {"changes": changes}):
                    raise AssertionError(f"unexpected notification {method} {params}")
                self.notifications += 1
                world.notified = world.clock.now
                world.event("notified", self.path.read_bytes())
                if world.dies:
                    raise EOFError("protocol stream closed")
                if self.notifications == world.ignored:
                    return
                self.earlier, self.seen, self.lag = self.seen, self.path.read_bytes(), world.stale
                self.outbox.append({"method": "$/progress", "params": {}})
                if source_state(self.seen) == "undefined":
                    # Reading the published error comes first, so the process has caught up by then.
                    self.lag = 0
                    line = self.seen[:self.seen.index(b"var _")].count(b"\n")
                    where = {"start": {"line": line, "character": 8}, "end": {"line": line, "character": 32}}
                    error = {"severity": 1, "range": where, "message": f"undefined: {tailscale.UNDEFINED} [windows]"}
                    self.outbox.append({"method": "textDocument/publishDiagnostics",
                                        "params": {"uri": self.path.as_uri(), "diagnostics": [error]}})

            def receive(self, deadline):
                if not self.outbox:
                    world.clock.now = deadline
                    raise TimeoutError("protocol response deadline")
                # Leave time for the one-second answer after the four queued notifications.
                world.clock.sleep(.5)
                message = self.outbox.pop(0)
                if message["method"] == "textDocument/publishDiagnostics":
                    world.event("published", self.seen)
                return message

            def observe(self, message):
                pass

            def close(self):
                pass

        @contextmanager
        def worktrees(*_args):
            yield {tailscale.EDITED_WORKTREE: self.tree}

        query = {"id": "q", "operations": ["definition", "references"]}
        bound = {name: SimpleNamespace(name=name, env={"PROFILE": name}, spec={"tags": ["t"], "target": "linux/amd64"},
                                       fixed={"sdk": self.work / "sdk"}, aliases={}, files=set(), queries=[query],
                                       expected={"q": source_answers(WINDOWS_SOURCE)},
                                       record={"checkouts": {"source": {"afterSHA256": self.before}}})
                 for name in tailscale.PROFILES}
        # Twenty warm rounds of one query give the twenty samples a p95 needs.
        args.prepared, args.warm_repeats, args.timeout = self.prepared, 20, self.timeout
        cell = {"status": "PASS", "evidence": {"profiles": {}, "blocked": {}}}
        with mock.patch.multiple(tailscale, bind_profiles=lambda *_args: (bound, cell), native_check=self.check,
                                 share_module_cache=lambda *_args: (None, {}), worktrees=worktrees,
                                 base_commit=lambda *_args: tailscale.REVISION), \
                mock.patch.multiple(tailscale.runtime, observed_system=lambda *_args: {"target": "linux/amd64"},
                                    Trace=lambda: FakeTrace(self.traces)), \
                mock.patch.multiple(tailscale.navigation, native_tools=lambda *_args: {}, query=self.query), \
                mock.patch.object(tailscale.oracle, "verify_prepared_checkout"), \
                mock.patch.multiple(tailscale.scale, run=lambda *_args: "go version", process=self.process,
                                    Peer=Peer), \
                mock.patch.multiple(tailscale.time, monotonic=self.clock.monotonic, sleep=self.clock.sleep,
                                    monotonic_ns=lambda: round(self.clock.now * 1e9)):
            CALIBRATE(args, work, result)


class IntentionalFailureTests(unittest.TestCase):
    def test_the_undefined_name_follows_the_import_block(self):
        content = (b"// Copyright\n\npackage atomicfile\n\nimport (\n\t\"os\"\n\n\t\"golang.org/x/sys/windows\"\n)\n\n"
                   b"func rename(src, dst string) error {\n\treturn os.Rename(src, dst)\n}\n")
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "atomicfile_windows.go"
            path.write_bytes(content)
            line = f"var _ = {tailscale.UNDEFINED}\n".encode()
            original, inserted = tailscale.insert_line(path, tailscale.IMPORTS_END, line)
            lines = path.read_bytes().splitlines(keepends=True)
            self.assertEqual((original, lines[inserted], lines[inserted - 1]), (content, line, b")\n"))
            self.assertLess(lines.index(b"import (\n"), inserted)


class RegistrationTests(unittest.TestCase):
    def test_the_registration_names_a_registered_default_profile(self):
        spec = {"target": "linux/amd64", "indexTests": True, "tags": [], "moduleMode": "readonly"}
        bound = {name: SimpleNamespace(name=name, spec=dict(spec), cache=Path("/cache"))
                 for name in ("linux-amd64", "no-ssh")}
        story = object.__new__(tailscale.Story)
        story.bound, story.repository = bound, Path("/repository")
        story.args, story.extras = SimpleNamespace(go="/go/bin/go"), {"featureLevels": {}}
        config = story.registration()
        self.assertEqual(config["defaultProfile"], "linux-amd64")
        self.assertIn(config["defaultProfile"], config["profiles"])
        self.assertNotIn("default", config["profiles"])


class SDKTests(unittest.TestCase):
    def evidence(self, **changes):
        value = {"resolved": {"path": "/sdk/bin/go", "sha256": "s", "version": "go1.27.4"},
                 "profileVersions": {"linux-amd64": "go1.27.4"}, "pinnedVersions": {"linux-amd64": "go1.27.4"},
                 "toolchainModules": {"before": {"linux-amd64": []}, "after": {"linux-amd64": []}},
                 "sdkSHA256After": "s", "serviceEnvironment": {"GOTOOLCHAIN": "local", "GOPROXY": "off"},
                 "doctor": {"linux-amd64": {"goVersions": ["go1.27.4"], "goPaths": ["/sdk/bin/go"], "expected": None},
                            tailscale.ALTERNATE_SDK: {"goVersions": ["go1.27.3"], "goPaths": ["/other/bin/go"],
                                                      "expected": {"version": "go1.27.3", "path": "/other/bin/go"}}}}
        return dict(value, **changes)

    def test_the_verified_sdk_answers_every_profile(self):
        self.assertEqual(tailscale.sdk_verdict(self.evidence()), ("PASS", None))

    def test_a_switched_or_downloaded_toolchain_fails(self):
        downloaded = self.evidence(toolchainModules={"before": {"linux-amd64": []},
                                                     "after": {"linux-amd64": ["toolchain@v0.0.1"]}})
        self.assertEqual(tailscale.sdk_verdict(downloaded)[0], "FAIL")
        other = self.evidence(doctor={"linux-amd64": {"goVersions": ["go1.28.0"], "goPaths": ["/sdk/bin/go"]}})
        self.assertEqual(tailscale.sdk_verdict(other)[0], "FAIL")
        # A profile that doctor did not report cannot hide the wrong one.
        profiles = {name: "go1.27.4" for name in ("darwin-amd64", "linux-amd64")}
        for unreported in ({}, {"darwin-amd64": {"error": "timed out", "expected": None}}):
            partial = dict(other, profileVersions=profiles, pinnedVersions=profiles,
                           doctor={**other["doctor"], **unreported})
            self.assertEqual(tailscale.sdk_verdict(partial)[0], "FAIL", unreported)

    def test_missing_sdk_evidence_blocks(self):
        for evidence in (self.evidence(doctor={}),
                         self.evidence(doctor={"linux-amd64": {"error": "unknown command"}}),
                         self.evidence(pinnedVersions={"linux-amd64": "go1.27.3"}),
                         self.evidence(serviceEnvironment={"GOTOOLCHAIN": "auto", "GOPROXY": "off"}),
                         self.evidence(toolchainModules={"before": {"linux-amd64": ["toolchain"]}}),
                         self.evidence(sdkSHA256After=None)):
            self.assertEqual(tailscale.sdk_verdict(evidence)[0], "BLOCKED", evidence)

    def test_doctor_values_are_collected_from_nested_reports(self):
        report = {"profile": {"goPath": "/a", "nested": [{"goPath": "/b"}, {"goPath": ""}]}, "goPath": None}
        self.assertEqual(sorted(tailscale.doctor_values(report, "goPath")), ["/a", "/b"])

    def test_toolchain_modules_are_found_in_either_cache_layout(self):
        with tempfile.TemporaryDirectory() as directory:
            cache = Path(directory)
            self.assertEqual(tailscale.toolchain_modules(cache), [])
            (cache / "golang.org" / "toolchain@v0.0.1-go1.28.0.linux-amd64").mkdir(parents=True)
            (cache / "cache" / "download" / "golang.org" / "toolchain").mkdir(parents=True)
            (cache / "golang.org" / "x").mkdir()
            self.assertEqual(tailscale.toolchain_modules(cache), ["toolchain@v0.0.1-go1.28.0.linux-amd64", "toolchain"])


class ReductionTests(unittest.TestCase):
    def test_no_evidence_is_never_a_pass(self):
        status, criteria = tailscale.reduce_cells({})
        self.assertEqual(status, "BLOCKED")
        self.assertTrue(all(row["status"] == "BLOCKED" for row in criteria.values()))
        cells = {cell: {"status": "PASS", "evidence": {"x": 1}} for cell in tailscale.CELLS}
        cells["sdk"] = {"status": "PASS", "evidence": {}}
        status, criteria = tailscale.reduce_cells(cells)
        self.assertEqual(status, "BLOCKED")
        self.assertEqual(criteria["verifiedSDK"]["blocked"], ["sdk"])
        self.assertEqual(criteria["platformAndFeatureMembership"]["status"], "PASS")

    def test_every_cell_decides_some_criterion_and_a_failure_wins(self):
        named = {cell for cells in tailscale.CRITERIA.values() for cell in cells}
        self.assertEqual(named, set(tailscale.CELLS))
        cells = {cell: {"status": "PASS", "evidence": {"x": 1}} for cell in tailscale.CELLS}
        self.assertEqual(tailscale.reduce_cells(cells)[0], "PASS")
        cells["platformEdit"] = {"status": "FAIL", "reason": "wrong answer"}
        cells["alternateSDK"] = {"status": "BLOCKED", "reason": "no second SDK"}
        status, criteria = tailscale.reduce_cells(cells)
        self.assertEqual(status, "FAIL")
        self.assertEqual(criteria["oracleAgreement"]["failed"], ["platformEdit"])
        self.assertEqual(criteria["noCrossIdentityCache"]["status"], "BLOCKED")
        self.assertEqual(tailscale.cell_status({"status": "SKIPPED", "evidence": {"x": 1}}), "BLOCKED")


class EditTests(unittest.TestCase):
    def test_answers_move_only_in_the_edited_file(self):
        moved = tailscale.shift_answers({"q": {"definition": [span("a.go", 3), span("a.go", 1), span("b.go", 5)]}},
                                        "a.go", 2)
        self.assertEqual(moved, {"q": {"definition": [span("a.go", 1), span("a.go", 4), span("b.go", 5)]}})
        sdk = {"q": {"references": [["sdk", "a.go", 4, 0, 4, 1]]}}
        self.assertEqual(tailscale.shift_answers(sdk, "a.go", 0), sdk)

    def test_a_line_is_inserted_after_one_whole_anchor_line(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "atomicfile_windows.go"
            path.write_bytes(b"//go:build windows\n\npackage atomicfile\n\nfunc f() {}\n")
            original, line = tailscale.insert_line(path, tailscale.PACKAGE_LINE, tailscale.COMMENT_LINE)
            self.assertEqual(line, 3)
            self.assertEqual(path.read_bytes().splitlines()[line], tailscale.COMMENT_LINE.rstrip(b"\n"))
            path.write_bytes(original)
            for content in (b"package atomicfile\npackage atomicfile\n", b"xpackage atomicfile\n", b"package x\n"):
                path.write_bytes(content)
                with self.assertRaises(tailscale.Blocked):
                    tailscale.insert_line(path, tailscale.PACKAGE_LINE, tailscale.COMMENT_LINE)
                self.assertEqual(path.read_bytes(), content)


class ParsingTests(unittest.TestCase):
    def base(self):
        return ["--prepared", "p", "--scope", "s", "--oracle", "o", "--broker", sys.executable, "--backend", sys.executable,
                "--backend-manifest", "m", "--output", "out", "--log-dir", "logs"]

    def test_scopes_and_oracles_pair_up(self):
        args = tailscale.parse_args(self.base() + ["--scope", "s2", "--oracle", "o2"])
        self.assertEqual([str(path) for path in args.scope], ["s", "s2"])
        self.assertEqual(args.warm_repeats, 5)
        with self.assertRaises(SystemExit), open(os.devnull, "w") as sink, \
                mock.patch("sys.stderr", sink):
            tailscale.parse_args(self.base() + ["--scope", "s2"])
        with self.assertRaises(SystemExit), open(os.devnull, "w") as sink, \
                mock.patch("sys.stderr", sink):
            tailscale.parse_args(self.base() + ["--warm-repeats", "21"])

    def test_calibration_takes_a_new_budget_file_and_no_service_options(self):
        calibrate = self.base()[:-2] + ["--calibrate", "--budget-output", "budget.json"]
        args = tailscale.parse_args(calibrate)
        self.assertEqual((args.calibrate, args.budget_output, args.log_dir), (True, Path("budget.json"), None))
        for argv in (calibrate[:-2], calibrate[:-1] + ["out"], calibrate + ["--log-dir", "logs"],
                     calibrate + ["--budget", "b.json"], calibrate + ["--alternate-go", "go"],
                     self.base() + ["--budget-output", "budget.json"], self.base()[:-2]):
            with self.subTest(argv=argv), self.assertRaises(SystemExit), open(os.devnull, "w") as sink, \
                    mock.patch("sys.stderr", sink):
                tailscale.parse_args(argv)

    @unittest.skipIf(os.name != "posix", "Windows needs a privilege for symbolic links")
    def test_calibration_refuses_one_file_named_through_a_link(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            (base / "real").mkdir()
            (base / "alias").symlink_to(base / "real", target_is_directory=True)
            calibrate = self.base()[:-2] + ["--calibrate"]
            tailscale.parse_args([*calibrate, "--output", str(base / "real" / "run.json"),
                                  "--budget-output", str(base / "alias" / "budget.json")])
            with redirect_stderr(io.StringIO()) as stderr, self.assertRaises(SystemExit):
                tailscale.parse_args([*calibrate, "--output", str(base / "real" / "run.json"),
                                      "--budget-output", str(base / "alias" / "run.json")])
            self.assertIn("a file other than --output", stderr.getvalue())

    def test_a_budget_is_published_whole_and_never_replaced(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "budget.json"
            tailscale.write_budget(path, {"max": {"recoveryMs": 1}})
            self.assertEqual(json.loads(path.read_text(encoding="utf-8")), {"max": {"recoveryMs": 1}})
            with self.assertRaises(FileExistsError):
                tailscale.write_budget(path, {"max": {"recoveryMs": 2}})
            self.assertEqual(json.loads(path.read_text(encoding="utf-8")), {"max": {"recoveryMs": 1}})
            failed = Path(directory) / "failed.json"
            with mock.patch.object(tailscale.os, "fsync", side_effect=OSError(27, "File too large")), \
                    self.assertRaises(OSError):
                tailscale.write_budget(failed, {"max": {"recoveryMs": 3}})
            self.assertEqual(sorted(entry.name for entry in Path(directory).iterdir()), ["budget.json"])

    def test_results_budgets_and_logs_stay_outside_the_prepared_checkout(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            (base / "prepared" / "repository").mkdir(parents=True)
            link = "prepared/repository"
            if os.name == "posix":  # Windows needs a privilege for symbolic links.
                link = "link"
                (base / link).symlink_to(base / "prepared" / "repository", target_is_directory=True)
            run = [*self.base(), "--prepared", str(base / "prepared")]
            calibrate = [*run[:-4], *run[-2:], "--calibrate", "--budget-output", "budget.json"]
            # Next to the checkout is fine.
            tailscale.parse_args([*run, "--output", str(base / "prepared" / "result.json")])
            tailscale.parse_args(calibrate)
            for argv, name, path in ((run, "--output", "prepared/repository/result.json"),
                                     (run, "--output", f"{link}/result.json"),
                                     (run, "--log-dir", "prepared/repository/logs"),
                                     (calibrate, "--output", f"{link}/raw.json"),
                                     (calibrate, "--budget-output", "prepared/repository/budget.json")):
                with self.subTest(name=name, path=path), redirect_stderr(io.StringIO()) as stderr, \
                        self.assertRaises(SystemExit):
                    tailscale.parse_args([*argv, name, str(base / path)])
                self.assertIn(f"{name} must be outside the prepared checkout", stderr.getvalue())

    def test_failure_codes_are_typed(self):
        self.assertEqual(tailscale.failure_code(scale.RPCError("tools/call", -32000, {"code": "not_ready"})),
                         "not_ready")
        self.assertEqual(tailscale.failure_code(ValueError("indexed query failed: stale_generation")),
                         "stale_generation")
        self.assertEqual(tailscale.failure_code(ValueError("changed index generation 4")), "not_ready")
        self.assertIsNone(tailscale.failure_code(ValueError("wrong answer")))
        self.assertEqual(tailscale.stderr_code("exit 1: unsupported_index_profile: freebsd/amd64"),
                         "unsupported_index_profile")
        self.assertIsNone(tailscale.stderr_code("exit 1"))

    def test_registered_settings_keep_the_profile_module_cache(self):
        spec = {"target": "windows/amd64", "indexTests": True, "tags": ["ts_omit_ssh"], "moduleMode": "readonly"}
        value = tailscale.settings(spec, Path("/sdk/bin/go"), Path("/cache/windows"), {"GOAMD64": "v3"})
        self.assertEqual((value["goos"], value["goarch"], value["go"]), ("windows", "amd64", str(Path("/sdk/bin/go"))))
        self.assertEqual(value["env"], {"GOMODCACHE": str(Path("/cache/windows")), "GOAMD64": "v3"})
        self.assertEqual(value["buildFlags"], ["-mod=readonly"])
        self.assertEqual(value["tags"], ["ts_omit_ssh"])


@unittest.skipIf(shutil.which("go") is None, "requires go")
class MainTests(unittest.TestCase):
    def test_another_source_is_blocked_before_any_agent(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            prepared = work / "prepared"
            (prepared / "repository").mkdir(parents=True)
            (prepared / "source.json").write_text('{"corpus": "tailscale", "revision": "other"}\n')
            (work / "manifest.json").write_text("{}\n")
            output = work / "result.json"
            code = tailscale.main(["--prepared", str(prepared), "--scope", "s", "--oracle", "o",
                                   "--broker", sys.executable, "--backend", sys.executable,
                                   "--backend-manifest", str(work / "manifest.json"), "--go", "go",
                                   "--output", str(output), "--log-dir", str(work / "logs")])
            result = json.loads(output.read_text())
        self.assertEqual(code, 1)
        self.assertEqual(result["status"], "BLOCKED")
        self.assertIn("pinned Tailscale revision", result["reason"])
        self.assertEqual(result["cells"], {})
        self.assertTrue(all(row["status"] == "BLOCKED" for row in result["criteria"].values()))


FILES = {
    "go.mod": "module example.com/fixture\n\ngo 1.22\n",
    "atomicfile/atomicfile.go": "package atomicfile\n\nfunc Write() error { return rename() }\n",
    "atomicfile/atomicfile_windows.go": "package atomicfile\n\nfunc rename() error { return nil }\n",
    "atomicfile/atomicfile_notwindows.go": "//go:build !windows\n\npackage atomicfile\n\n"
                                           "func rename() error { return nil }\n",
    "feature/feature_ssh_enabled.go": "//go:build !ts_omit_ssh\n\npackage feature\n\nconst SSH = true\n",
    "feature/feature_ssh_disabled.go": "//go:build ts_omit_ssh\n\npackage feature\n\nconst SSH = false\n",
}


def write_module(root, extra=None):
    for relative, content in dict(FILES, **(extra or {})).items():
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8", newline="\n")


@unittest.skipIf(shutil.which("go") is None, "requires go")
class NativeFixtureTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.root = self.work / "module"
        write_module(self.root)
        self.go = scale.resolve_go(scale.absolute_program("go"))
        self.env = dict(scale.environment(self.work, self.go, offline=True), GOFLAGS="-mod=readonly", GOWORK="off")
        Path(self.env["GOMODCACHE"]).mkdir()
        # The Go command reads its telemetry mode from the user's config
        # directory. Keep both that setting and any counters in this fixture.
        home = self.work / "home"
        self.env.update(HOME=str(home), XDG_CONFIG_HOME=str(home / ".config"), APPDATA=str(home / "AppData"))
        scale.run(self.go, "telemetry", "off", cwd=self.root, env=self.env)

    def test_preflight_has_telemetry_disabled_in_its_own_home(self):
        self.assertEqual(scale.run(self.go, "telemetry", cwd=self.root, env=self.env), "off")

    def target(self, goos, goarch, **extra):
        return dict(self.env, GOOS=goos, GOARCH=goarch, **extra)

    def test_every_target_and_tag_set_passes_the_offline_preflight(self):
        for goos, goarch, tags in (("linux", "amd64", []), ("windows", "amd64", []), ("darwin", "arm64", []),
                                   ("linux", "amd64", ["ts_omit_ssh"])):
            row = tailscale.native_preflight(self.go, self.root, self.target(goos, goarch), tags, 120,
                                             scratch=self.work)
            self.assertEqual((row["status"], row["packages"]), ("PASS", 2), (goos, goarch, tags))
            self.assertEqual(row["moduleGraph"], "not listed: no local replacement")

    def test_a_missing_module_blocks_before_any_agent(self):
        write_module(self.root, {"go.mod": FILES["go.mod"] + "\nrequire example.com/absent v1.0.0\n",
                                 "feature/use.go": 'package feature\n\nimport _ "example.com/absent"\n'})
        row = tailscale.native_preflight(self.go, self.root, self.target("windows", "amd64"), [], 120,
                                         scratch=self.work)
        self.assertEqual(row["status"], "BLOCKED")
        self.assertTrue(row["reason"])

    def test_a_missing_local_replacement_blocks_with_the_module_graph_command(self):
        write_module(self.root, {"go.mod": FILES["go.mod"] + "\nrequire example.com/local v0.0.0\n"
                                           "\nreplace example.com/local => ./missing\n"})
        row = tailscale.native_preflight(self.go, self.root, self.target("linux", "amd64"), [], 120, scratch=self.work)
        self.assertEqual(row["status"], "BLOCKED")
        self.assertIn("go list -m -json all", row["reason"])

    def profile(self, goos, goarch):
        env = self.target(goos, goarch, GOCACHE=str(self.work / "base-build"))
        fixed = {"sdk": scale.run(self.go, "env", "GOROOT", env=env), "modcache": env["GOMODCACHE"]}
        packages = tailscale.oracle_test_scope.graph(self.go, self.root, env, ["./..."], [], 120, tests=True)
        files = tailscale.oracle_test_scope.Scope({"checkout": self.root}, fixed).selected_sources(packages, True)
        return SimpleNamespace(name=f"{goos}-{goarch}", env=env, patterns=["./..."], fixed=fixed, files=files,
                               spec={"tags": [], "indexTests": True})

    def test_a_feature_level_reuses_the_oracle_only_with_the_same_selection(self):
        args = SimpleNamespace(go=self.go, timeout=120)
        profile = self.profile("linux", "amd64")
        self.assertIn(("checkout", "atomicfile/atomicfile_notwindows.go"), profile.files)
        same = tailscale.feature_level(args, profile, self.root, "GOAMD64", "v3", self.work / "same")
        self.assertTrue(same["sameSelection"], same)
        self.assertEqual(same["sdkDefault"], "v1")
        write_module(self.root, {"atomicfile/fast_v3.go": "//go:build amd64.v3\n\npackage atomicfile\n"})
        other = tailscale.feature_level(args, profile, self.root, "GOAMD64", "v3", self.work / "other")
        self.assertFalse(other["sameSelection"])
        self.assertIn("own oracle", other["reason"])
        arm = self.profile("linux", "arm64")
        invalid = tailscale.feature_level(args, arm, self.root, "GOARM64", "v7", self.work / "invalid")
        self.assertFalse(invalid["sameSelection"])
        self.assertIn("cannot be listed", invalid["reason"])
        default = tailscale.feature_level(args, profile, self.root, "GOAMD64", "v1", self.work / "default")
        self.assertFalse(default["sameSelection"])
        self.assertIn("SDK default", default["reason"])


GIT_ENV = {"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.invalid", "GIT_COMMITTER_NAME": "t",
           "GIT_COMMITTER_EMAIL": "t@example.invalid"}


@unittest.skipIf(shutil.which("git") is None, "requires git")
class WorktreeTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.repository = self.work / "repository"
        write_module(self.repository)
        self.env = tailscale.git_environment()
        self.git("init", "--quiet")
        self.git("add", "--all")
        self.git("commit", "--quiet", "-m", "fixture")
        self.head = self.git("rev-parse", "HEAD")

    def git(self, *words):
        return subprocess.run(["git", "-C", str(self.repository), *words], env=dict(self.env, **GIT_ENV), check=True,
                              capture_output=True, text=True).stdout.strip()

    def test_a_clean_checkout_uses_the_pinned_revision(self):
        self.assertEqual(tailscale.base_commit(self.repository, self.head, self.env, 60), self.head)
        with self.assertRaises(tailscale.Blocked):
            tailscale.base_commit(self.repository, "0" * 40, self.env, 60)

    def test_staged_and_untracked_bytes_reach_the_worktrees_without_touching_the_checkout(self):
        (self.repository / "atomicfile" / "atomicfile.go").write_text("package atomicfile\n\n// patched\n")
        self.git("add", "atomicfile/atomicfile.go")
        (self.repository / "notes.go").write_text("package fixture\n")
        status = self.git("status", "--porcelain")
        index = (self.repository / ".git" / "index").read_bytes()
        before = guard.snapshot_checkout(self.repository)
        base = tailscale.base_commit(self.repository, self.head, self.env, 60)
        self.assertNotEqual(base, self.head)
        self.assertEqual(self.git("status", "--porcelain"), status)
        self.assertEqual((self.repository / ".git" / "index").read_bytes(), index)
        self.assertEqual(self.git("rev-parse", "HEAD"), self.head)
        problems = []
        with tailscale.worktrees(self.repository, base, ["linux", "windows"], self.work / "trees", self.env,
                                 60, problems) as trees:
            self.assertEqual(set(trees), {"linux", "windows"})
            for root in trees.values():
                self.assertEqual(guard.snapshot_checkout(root)["sha256"], before["sha256"])
        self.assertEqual(list((self.work / "trees").iterdir()), [])
        self.assertEqual(len(self.git("worktree", "list", "--porcelain").split("\n\n")), 1)
        self.assertEqual(guard.snapshot_checkout(self.repository)["sha256"], before["sha256"])
        self.assertEqual(problems, [])

    def test_worktrees_are_removed_when_the_story_fails(self):
        problems = []
        with self.assertRaises(RuntimeError):
            with tailscale.worktrees(self.repository, self.head, ["linux"], self.work / "trees", self.env, 60,
                                     problems):
                raise RuntimeError("story failed")
        self.assertEqual(problems, [])
        self.assertEqual(list((self.work / "trees").iterdir()), [])
        self.assertEqual(len(self.git("worktree", "list", "--porcelain").split("\n\n")), 1)

    def test_cleanup_removes_its_own_broken_entries_and_keeps_foreign_ones(self):
        foreign, problems = self.work / "foreign", []
        self.git("worktree", "add", "--quiet", "--detach", str(foreign), self.head)
        # Its directory is missing now, as on an unmounted volume.
        foreign.rename(self.work / "unmounted")
        with tailscale.worktrees(self.repository, self.head, ["linux", "windows"], self.work / "trees", self.env, 60,
                                 problems) as trees:
            self.git("worktree", "lock", str(trees["linux"]))
            shutil.rmtree(trees["windows"])
        listed = self.git("worktree", "list", "--porcelain")
        self.assertIn(f"worktree {foreign.as_posix()}\n", listed)
        self.assertEqual(len(listed.split("\n\n")), 2)
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove linux failed", problems[0])

    @unittest.skipIf(os.name == "nt", "Windows does not permit newlines in directory names")
    def test_cleanup_removes_a_locked_entry_whose_path_has_a_newline(self):
        problems = []
        with tailscale.worktrees(self.repository, self.head, ["linux"], self.work / "two\nlines", self.env, 60,
                                 problems) as trees:
            self.git("worktree", "lock", str(trees["linux"]))
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove linux failed", problems[0])
        listed = self.git("worktree", "list", "--porcelain", "-z")
        self.assertEqual([field for field in listed.split("\0") if field.startswith("worktree ")],
                         [f"worktree {self.repository.as_posix()}"])


class Clock:
    """A fake monotonic clock that time.sleep advances."""

    def __init__(self):
        self.now = 1000.0

    def monotonic(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


class RetirementTests(unittest.TestCase):
    retired = {"kind": "error", "code": "stale_generation"}
    current = {"kind": "ok", "matches": True}

    def test_an_answer_from_an_old_state_after_retirement_fails(self):
        status, reason = tailscale.retired_verdict([self.retired, {"kind": "ok", "matches": False}])
        self.assertEqual(status, "FAIL")
        self.assertIn("previous state", reason)
        status, reason = tailscale.retired_verdict([self.retired, {"kind": "error", "code": "not_ready"}])
        self.assertEqual(status, "FAIL")
        self.assertIn("after a retired-binding error", reason)

    def test_one_retired_code_is_not_proof(self):
        self.assertEqual(tailscale.retired_verdict([self.retired])[0], "FAIL")
        self.assertEqual(tailscale.retired_verdict([self.retired, self.retired]), ("PASS", None))
        self.assertEqual(tailscale.retired_verdict([self.retired, self.current]), ("PASS", None))

    def test_waiting_and_following_pass_but_old_or_untyped_replies_fail(self):
        waiting = {"kind": "error", "code": "not_ready"}
        self.assertEqual(tailscale.retired_verdict([waiting, self.current]), ("PASS", None))
        self.assertEqual(tailscale.retired_verdict([waiting])[0], "FAIL")
        self.assertEqual(tailscale.retired_verdict([])[0], "FAIL")
        for outcome in ({"kind": "ok", "matches": False}, {"kind": "invalid", "message": "outside"},
                        {"kind": "error", "code": None, "message": "EOFError"},
                        {"kind": "error", "code": "backend_failure"}):
            self.assertEqual(tailscale.retired_verdict([outcome])[0], "FAIL", outcome)

    def test_a_connection_whose_profile_changed_must_not_answer(self):
        status, reason = tailscale.retired_verdict([self.current], allow_answer=False)
        self.assertEqual(status, "FAIL")
        self.assertIn("registered profile changed", reason)
        self.assertEqual(tailscale.retired_verdict([self.retired, self.retired], allow_answer=False), ("PASS", None))

    def watch(self, replies, deadline=600):
        clock, asked = Clock(), []

        def probe():
            asked.append(clock.now)
            return replies(len(asked))

        with mock.patch.object(tailscale.time, "monotonic", clock.monotonic), \
                mock.patch.object(tailscale.time, "sleep", clock.sleep):
            outcomes = tailscale.existing_connection(probe, clock.now + deadline)
        return outcomes, asked

    def test_the_watch_keeps_asking_after_retirement_for_a_bounded_time(self):
        outcomes, asked = self.watch(lambda number: self.retired)
        self.assertGreater(len(outcomes), 2)
        self.assertLessEqual(asked[-1] - asked[0], tailscale.RETIRED_WATCH_SECONDS + 1)
        self.assertEqual(tailscale.retired_verdict(outcomes), ("PASS", None))
        # An old answer that arrives after the retired code is caught.
        outcomes, _ = self.watch(lambda number: self.retired if number < 4 else {"kind": "ok", "matches": False})
        self.assertEqual(tailscale.retired_verdict(outcomes)[0], "FAIL")

    def test_the_watch_waits_while_not_ready_and_stops_at_an_answer(self):
        outcomes, _ = self.watch(lambda number: {"kind": "error", "code": "not_ready"} if number < 3 else self.current)
        self.assertEqual([row["kind"] for row in outcomes], ["error", "error", "ok"])
        outcomes, asked = self.watch(lambda number: {"kind": "error", "code": "not_ready"}, deadline=5)
        self.assertEqual(tailscale.retired_verdict(outcomes),
                         ("FAIL", "the existing connection was still not ready at the deadline"))
        self.assertLessEqual(asked[-1] - asked[0], 6)

    def test_a_connection_that_settles_after_the_deadline_fails(self):
        waiting = {"kind": "error", "code": "not_ready"}
        for settled in (self.current, self.retired):
            for deadline, status in ((1, "PASS"), (.1, "FAIL")):
                with self.subTest(settled=settled["kind"], deadline=deadline):
                    outcomes, _ = self.watch(lambda number: waiting if number < 2 else settled, deadline=deadline)
                    self.assertEqual(tailscale.retired_verdict(outcomes)[0], status)
        self.assertIn("only after the deadline", tailscale.retired_verdict(outcomes)[1])


class AlternateOracleTests(unittest.TestCase):
    def test_only_the_sdk_may_differ_from_the_primary_oracle(self):
        primary = answers("atomicfile/atomicfile_notwindows.go", "feature/buildfeatures/feature_ssh_enabled.go")
        files = tailscale.expected_recipe("linux-amd64")["definitionFiles"]
        other_sdk = dict(primary, **{tailscale.SDK_QUERY: {"definition": [span("os/stat.go", 40, root="sdk")]}})
        self.assertIsNone(tailscale.alternate_verdict(other_sdk, primary, files))
        moved = dict(other_sdk, **{tailscale.FEATURE_QUERY: {"definition": [
            span("feature/buildfeatures/feature_ssh_enabled.go", 9)]}})
        self.assertIn("checkout probes differently", tailscale.alternate_verdict(moved, primary, files))
        wrong_file = dict(primary, **{tailscale.PLATFORM_QUERY: {"definition": [
            span("atomicfile/atomicfile_windows.go", 10)]}})
        self.assertIn("pinned definition file", tailscale.alternate_verdict(wrong_file, primary, files))
        cache = dict(primary, **{tailscale.SDK_QUERY: {"definition": [span("os/stat.go", 12, root="modcache")]}})
        self.assertIn("into its SDK", tailscale.alternate_verdict(cache, primary, files))

    def test_a_failing_alternate_oracle_blocks_only_its_cell(self):
        args = SimpleNamespace(alternate_go="/other/go")
        bound = {"linux-amd64": SimpleNamespace()}
        for error in (RuntimeError("private gopls exited"), EOFError("closed"), tailscale.Blocked("mismatch")):
            with mock.patch.object(tailscale, "alternate_oracle", side_effect=error), \
                    mock.patch.object(tailscale, "feature_level", return_value={"sameSelection": False}):
                extras = tailscale.pre_agent(args, bound, Path("/repository"), Path("/work"))
            self.assertNotIn("alternate", extras)
            self.assertIn(str(error), extras["alternateReason"])


def raises(error):
    def method():
        raise error
    return method


def bare_story(timeout=30):
    story = tailscale.Story.__new__(tailscale.Story)
    story.args = SimpleNamespace(timeout=timeout, broker=Path("/bin/goplsd"))
    story.directory, story.env, story.repository, story.trees = Path("/run"), {}, Path("/repository"), {}
    story.clients, story.views, story.contexts, story.scopes, story.batch_limits = {}, {}, {}, {}, {}
    story.result = {"cells": {}, "stage": None}
    story.cells = story.result["cells"]
    return story


def view(label="repository/linux-amd64"):
    checkout, registered = label.split("/", 1)
    return SimpleNamespace(label=label, checkout=checkout, registered=registered, root=Path("/repository"))


class AttachRefusalDeadlineTests(unittest.TestCase):
    """The unsupported-target probe has one deadline for its attach and its query."""

    def probe(self, attach_seconds, query_seconds, refused_at_attach=False):
        clock, story = Clock(), bare_story(10)
        closed = []

        def open_client(_view):
            clock.sleep(attach_seconds)
            if refused_at_attach:
                raise tailscale.scale.RPCError("initialize", -32000, {"code": tailscale.UNSUPPORTED["errorCode"]})
            return SimpleNamespace(peer="peer", retries=[], stack=SimpleNamespace(close=lambda: closed.append(1)))

        def refusal(_view, _query, _peer):
            clock.sleep(query_seconds)
            return {"outcome": "REFUSED", "errorCode": tailscale.UNSUPPORTED["errorCode"], "fallback": False}

        with mock.patch.multiple(story, open_client=open_client, refusal=refusal), \
                mock.patch.multiple(tailscale.time, monotonic=clock.monotonic, sleep=clock.sleep):
            row = story.attach_refusal(view(), {"id": "q"})
        return row, closed, tailscale.refusal_verdict(row, tailscale.UNSUPPORTED["errorCode"])

    def test_a_slow_attach_and_a_quick_refusal_together_are_late(self):
        row, closed, verdict = self.probe(9, 2)
        self.assertEqual((row["late"], closed), (True, [1]))
        self.assertEqual(verdict[0], "FAIL")
        self.assertIn("only after the deadline", verdict[1])

    def test_a_late_attach_refusal_fails(self):
        row, _closed, verdict = self.probe(11, 0, refused_at_attach=True)
        self.assertEqual((row["stage"], row["late"], verdict[0]), ("attach", True, "FAIL"))

    def test_a_timely_refusal_passes(self):
        for attach, query, at_attach in ((4, 5, False), (9, 0, True)):
            with self.subTest(attach=attach, query=query, at_attach=at_attach):
                row, _closed, verdict = self.probe(attach, query, refused_at_attach=at_attach)
                self.assertEqual((row["late"], verdict), (False, ("PASS", None)))


class DeadlineTests(unittest.TestCase):
    """Each step answers correctly after SECONDS on a fake clock; --timeout decides whether that is a success."""

    SECONDS = 20
    ANSWERS = {"q": {"definition": []}}
    CONTEXT = {"profileKey": "k", "identity": {"contextId": "c", "generation": 1}}

    def check(self, step):
        for timeout in (self.SECONDS + 10, self.SECONDS):
            self.clock, self.story, self.closed = Clock(), bare_story(timeout), []
            self.story.daemon = SimpleNamespace(pid=1)
            with self.subTest(timeout=timeout), \
                    mock.patch.multiple(self.story, read=self.read, launched=self.launched), \
                    mock.patch.object(tailscale.runtime, "Trace", lambda: FakeTrace([])), \
                    mock.patch.multiple(tailscale.time, monotonic=self.clock.monotonic, sleep=self.clock.sleep):
                if timeout > self.SECONDS:
                    step()
                else:
                    with self.assertRaisesRegex(tailscale.navigation.CandidateFailure, "only after the deadline"):
                        step()
        return self.closed

    def read(self, _view, trace, queries=None, peer=None):
        self.clock.sleep(self.SECONDS)
        return self.ANSWERS, self.CONTEXT

    @contextmanager
    def launched(self, _view, frontend="indexed"):
        yield "peer"
        self.closed.append("launcher")

    def view(self):
        return SimpleNamespace(**vars(view()), expected=self.ANSWERS)

    def test_a_late_attach_fails_and_closes_its_launcher(self):
        @contextmanager
        def launched(_view, frontend="indexed"):
            self.clock.sleep(self.SECONDS)
            yield "peer"
            self.closed.append("launcher")

        with mock.patch.object(self, "launched", launched):
            self.assertEqual(self.check(lambda: self.story.open_client(view())), ["launcher"])

    def test_a_late_first_read_fails(self):
        trace = SimpleNamespace(operations=[])
        self.check(lambda: self.story.ready_read(view(), trace, self.clock.now + self.story.args.timeout))

    def test_a_late_convergence_fails(self):
        self.check(lambda: self.story.await_answers(self.view(), self.ANSWERS))

    def test_a_late_reconnect_fails_and_closes_its_launcher(self):
        self.assertEqual(self.check(lambda: self.story.reconnect(self.view())), ["launcher"])

    def test_late_native_diagnostics_fail(self):
        def tool(_name, _arguments):
            self.clock.sleep(self.SECONDS)
            return ("ok", None, {"content": [{"type": "text", "text": "No diagnostics"}]}), False

        agent = SimpleNamespace(open=lambda: None, tool=tool, close=lambda: None)
        with mock.patch.object(tailscale.overlays, "Agent", lambda *_args: agent):
            self.check(lambda: self.story.diagnose("repository", "windows-amd64", tailscale.EDITED_FILE))

    def test_a_late_refusal_is_recorded_as_late(self):
        def probe():
            self.clock.sleep(self.SECONDS)
            return {"outcome": "REFUSED", "errorCode": tailscale.LOAD_FAILURE, "fallback": False}

        def step():
            status, reason = tailscale.refusal_verdict(self.story.settled(probe), tailscale.LOAD_FAILURE)
            if status != "PASS":
                raise tailscale.navigation.CandidateFailure(reason)

        self.check(step)


class AttachTests(unittest.TestCase):
    def attach(self, errors, deadline=None):
        story, launches = bare_story(), []
        attempts = iter(errors)

        @contextmanager
        def launched(selected, frontend="indexed"):
            launches.append(selected.label)
            error = next(attempts, None)
            if error is not None:
                raise error
            yield "peer"

        clock = Clock()
        with mock.patch.object(story, "launched", launched), \
                mock.patch.object(tailscale.time, "monotonic", clock.monotonic), \
                mock.patch.object(tailscale.time, "sleep", clock.sleep):
            client = story.open_client(view(), clock.now + 30 if deadline is None else clock.now + deadline)
        return client, launches

    def test_a_timed_out_or_unready_attach_is_retried_through_a_new_launcher(self):
        timeout = scale.RPCError("initialize", -32803, {"code": "timeout", "retryable": True})
        exited = tailscale.LauncherExit("protocol stream closed; goplsd: not_ready")
        client, launches = self.attach([timeout, exited])
        self.assertEqual((client.peer, client.retries), ("peer", ["timeout", "not_ready"]))
        self.assertEqual(len(launches), 3)
        client.stack.close()

    def test_other_refusals_and_the_deadline_end_the_attach(self):
        with self.assertRaises(scale.RPCError):
            self.attach([scale.RPCError("initialize", -32603, {"code": "workspace_load_failed"})])
        with self.assertRaises(tailscale.LauncherExit):
            self.attach([tailscale.LauncherExit("protocol stream closed")])
        timeout = scale.RPCError("initialize", -32803, {"code": "timeout"})
        with self.assertRaises(scale.RPCError):
            self.attach([timeout] * 100, deadline=2)

    def launch(self, failure):
        story = bare_story()

        @contextmanager
        def process(*_args):
            yield SimpleNamespace(stdout=SimpleNamespace(fileno=lambda: 0), stdin=SimpleNamespace(fileno=lambda: 1))

        class Peer:
            def __init__(self, *_args, **_kwargs):
                pass

            def initialize(self, _root):
                if failure:
                    raise failure

        with mock.patch.object(tailscale.scale, "process", process), mock.patch.object(tailscale.scale, "Peer", Peer):
            with story.launched(view()) as peer:
                raise RuntimeError("a later stream error")

    def test_a_launcher_exit_carries_the_code_it_printed(self):
        with self.assertRaises(tailscale.LauncherExit) as raised:
            self.launch(RuntimeError("protocol stream closed; tailscale-linux-amd64: unsupported_index_profile: x"))
        self.assertEqual(raised.exception.failure, "unsupported_index_profile")
        self.assertEqual(tailscale.failure_code(raised.exception), "unsupported_index_profile")
        with self.assertRaises(tailscale.LauncherExit) as raised:
            self.launch(EOFError("protocol stream closed"))
        self.assertIsNone(raised.exception.failure)

    def test_an_error_after_the_attach_is_not_a_launcher_exit(self):
        with self.assertRaises(RuntimeError) as raised:
            self.launch(None)
        self.assertNotIsInstance(raised.exception, tailscale.LauncherExit)

    def test_a_hybrid_attach_is_retried_through_a_new_agent(self):
        story, agents = bare_story(), []
        replies = iter(["timeout", "not_ready", None])

        class Agent:
            def __init__(self, *_args):
                self.closed = False
                agents.append(self)

            def open(self):
                return next(replies)

            def tool(self, name, arguments):
                return ("ok", None, {"content": [{"text": f"x.go: undefined: {tailscale.UNDEFINED}"}]}), False

            def close(self):
                self.closed = True

        clock = Clock()
        with mock.patch.object(tailscale.overlays, "Agent", Agent), \
                mock.patch.object(tailscale.time, "monotonic", clock.monotonic), \
                mock.patch.object(tailscale.time, "sleep", clock.sleep):
            row = story.diagnose("repository", "windows-amd64", "atomicfile/atomicfile_windows.go")
        self.assertEqual(len(agents), 3)
        self.assertTrue(all(agent.closed for agent in agents))
        self.assertEqual(row["retries"], ["timeout", "not_ready"])
        self.assertTrue(row["marker"])


class ReadyReadTests(unittest.TestCase):
    def test_refused_attempts_leave_the_timing_trace(self):
        story, trace = bare_story(), SimpleNamespace(operations=[])
        replies = iter([ValueError("indexed query failed: not_ready"),
                        ValueError("indexed profile or generation changed during the saved-file replay"), None])

        def read(_view, recorded):
            recorded.operations.append({"operation": "definition", "probe": "q", "round": 0, "status": "returned"})
            error = next(replies)
            if error is not None:
                raise error
            return {"q": {"definition": []}}, {"identity": {}}

        clock = Clock()
        with mock.patch.object(story, "read", read), mock.patch.object(tailscale.time, "sleep", clock.sleep), \
                mock.patch.object(tailscale.time, "monotonic", clock.monotonic):
            answers, _, retried = story.ready_read(view(), trace, clock.now + 30)
        self.assertEqual(answers, {"q": {"definition": []}})
        self.assertEqual(len(trace.operations), 1)
        self.assertEqual(retried["codes"], ["not_ready", "not_ready"])
        self.assertEqual(len(retried["operations"]), 2)

    def test_an_untyped_error_is_not_retried(self):
        story = bare_story()
        with mock.patch.object(story, "read", side_effect=ValueError("native location outside selected source files")):
            with self.assertRaises(ValueError):
                story.ready_read(view(), SimpleNamespace(operations=[]), time.monotonic() + 30)


class PhaseTests(unittest.TestCase):
    def test_each_kind_of_error_maps_to_its_cell_status(self):
        story = bare_story()
        self.assertIsNone(story.phase("alternateSDK", raises(tailscale.Blocked("no SDK"))))
        self.assertEqual(story.cells["alternateSDK"], {"status": "BLOCKED", "reason": "no SDK"})
        self.assertIsNone(story.phase("restart", raises(tailscale.restart.Blocked("shared helper")), record=False))
        self.assertEqual(story.cells["restart"]["status"], "BLOCKED")
        for error in (KeyError("identity"), IndexError("results"), StopIteration(), OSError("pipe")):
            with self.assertRaises(tailscale.navigation.CandidateFailure):
                story.phase("worktrees", raises(error))
            self.assertEqual(story.cells["worktrees"]["status"], "FAIL", error)
        with self.assertRaises(tailscale.navigation.CandidateFailure):
            story.phase("platformEdit", raises(tailscale.navigation.CandidateFailure("wrong answer")))
        self.assertEqual(story.cells["platformEdit"], {"status": "FAIL", "reason": "wrong answer"})
        self.assertEqual(story.phase("profiles", lambda: {"status": "PASS", "evidence": {"x": 1}}),
                         {"status": "PASS", "evidence": {"x": 1}})
        self.assertEqual(story.phase("drain", lambda: {"saved": 1}, record=False), {"saved": 1})
        self.assertNotIn("drain", story.cells)

    def test_the_product_phase_turns_unexplained_errors_into_failures(self):
        result = {}
        with self.assertRaises(tailscale.navigation.CandidateFailure):
            with tailscale.product_phase(result):
                raise AttributeError("daemon")
        self.assertEqual(result["phase"], "product")
        with self.assertRaises(tailscale.Blocked):
            with tailscale.product_phase({}):
                raise tailscale.Blocked("fixture")
        error = guard.EvidenceError("read-only check changed 1 checkout files")
        self.assertEqual(tailscale.evidence_failure(error, {})["status"], "BLOCKED")
        self.assertEqual(tailscale.evidence_failure(error, {"phase": "product"})["status"], "FAIL")
        self.assertEqual(tailscale.unexpected_status({}), "BLOCKED")
        self.assertEqual(tailscale.unexpected_status({"phase": "product"}), "FAIL")


class MainStatusTests(unittest.TestCase):
    BROKER = b"a broker that never runs\n"

    def main(self, behavior):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            (work / "manifest.json").write_text("{}\n")
            (work / "scope.json").write_text("{}\n")
            output = work / "result.json"
            (work / "broker").write_bytes(self.BROKER)
            argv = ["--prepared", str(work / "prepared"), "--scope", str(work / "scope.json"), "--oracle", "o",
                    "--broker", str(work / "broker"), "--backend", str(work / "broker"),
                    "--backend-manifest", str(work / "manifest.json"),
                    "--output", str(output), "--log-dir", str(work / "logs")]
            with mock.patch.object(tailscale.scale, "resolve_go", return_value=Path(sys.executable)), \
                    mock.patch.object(tailscale, "run", behavior):
                code = tailscale.main(argv)
            return code, json.loads(output.read_text())

    @staticmethod
    def raising(error, product=False):
        def run(args, work, result):
            if product:
                result["phase"] = "product"
            raise error
        return run

    def test_errors_before_the_product_phase_are_blocked_and_after_it_fail(self):
        cases = [(tailscale.Blocked("other source"), False, "BLOCKED"), (OSError("no repository"), False, "BLOCKED"),
                 (tailscale.Blocked("no runtime directory"), True, "BLOCKED"),
                 (AttributeError("bad reply"), False, "BLOCKED"), (OSError("daemon gone"), True, "FAIL"),
                 (AttributeError("bad reply"), True, "FAIL"), (StopIteration(), True, "FAIL")]
        for error, product, status in cases:
            with self.subTest(error=repr(error), product=product):
                code, result = self.main(self.raising(error, product))
                self.assertEqual((code, result["status"]), (1, status))
                self.assertIn("recordedAt", result)
                self.assertIn("inputs", result)
                self.assertTrue(all(row["status"] != "PASS" for row in result["criteria"].values()))

    def test_a_recorded_product_failure_fails_even_with_passing_cells(self):
        def run(args, work, result):
            result["cells"].update({cell: {"status": "PASS", "evidence": {"x": 1}} for cell in tailscale.CELLS})
            result.update(phase="product", productFailure=True, reason="the daemon did not start")
        self.assertEqual(self.main(run)[1]["status"], "FAIL")

        def passing(args, work, result):
            result["cells"].update({cell: {"status": "PASS", "evidence": {"x": 1}} for cell in tailscale.CELLS})
            result["phase"] = "product"
        code, result = self.main(passing)
        self.assertEqual((code, result["status"]), (0, "PASS"))
        self.assertEqual(result["inputs"]["broker"], hashlib.sha256(self.BROKER).hexdigest())

    def test_a_failed_write_keeps_the_earlier_result_and_says_so(self):
        def full(descriptor, *_args, **_kwargs):
            os.close(descriptor)
            raise OSError("no space left on device")

        def passing(args, work, result):
            result["cells"].update({cell: {"status": "PASS", "evidence": {"x": 1}} for cell in tailscale.CELLS})

        def calibrate(args, work, result):
            result["samples"].update(calibration_samples())

        for mode in ("run", "calibrate"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                work = Path(directory)
                (work / "manifest.json").write_text("{}\n")
                (work / "result.json").write_text("earlier")
                argv = ["--prepared", str(work / "prepared"), "--scope", "s", "--oracle", "o", "--broker", sys.executable,
                        "--backend", sys.executable, "--backend-manifest", str(work / "manifest.json"),
                        "--output", str(work / "result.json")]
                argv += ["--log-dir", str(work / "logs")] if mode == "run" else \
                    ["--calibrate", "--budget-output", str(work / "budget.json")]
                with mock.patch.multiple(tailscale, run=passing, calibrate=calibrate), \
                        mock.patch.object(tailscale.scale, "resolve_go", return_value=Path(sys.executable)), \
                        mock.patch("acceptance_ptah.os.fdopen", full), redirect_stderr(io.StringIO()) as stderr:
                    self.assertEqual(tailscale.main(argv), 1)
                self.assertIn("no result was written for this PASS run: no space left", stderr.getvalue())
                self.assertEqual((work / "result.json").read_text(), "earlier")
                self.assertEqual({entry.name for entry in work.iterdir()} - {"logs"}, {"manifest.json", "result.json"})


class CheckoutTests(unittest.TestCase):
    def test_every_worktree_must_end_with_the_oracle_bytes(self):
        observed = {"repository": {"beforeSHA256": "a", "afterSHA256": "a"},
                    "worktrees": {"linux": "a", "windows": "a"}}
        self.assertEqual(tailscale.checkouts_verdict(observed)["status"], "PASS")
        changed = dict(observed, worktrees={"linux": "b", "windows": "a"})
        self.assertIn("linux", tailscale.checkouts_verdict(changed)["reason"])
        self.assertEqual(tailscale.checkouts_verdict(changed)["status"], "FAIL")
        self.assertEqual(tailscale.checkouts_verdict(dict(observed, repository={"beforeSHA256": "a",
                                                                                "afterSHA256": "b"}))["status"], "FAIL")
        self.assertEqual(tailscale.checkouts_verdict(dict(observed, worktrees={}))["status"], "BLOCKED")

    def test_a_module_cache_file_changed_by_the_product_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory).resolve()
            repository, cache = work / "prepared" / "repository", work / "cache"
            for root in (repository, cache):
                root.mkdir(parents=True)
                (root / "a.go").write_text("package a\n")
            (work / "prepared" / "source.json").write_text(json.dumps({"corpus": tailscale.CORPUS,
                                                                       "revision": tailscale.REVISION}))
            before = guard.snapshot_checkout(repository)["sha256"]
            record = {"checkouts": {"source": {"afterSHA256": before}}}
            bound = {"linux-arm64": SimpleNamespace(record=record, version="go1", ownCache=cache, cache=cache)}

            @contextmanager
            def worktrees(*_args):
                yield {}

            def observed(product):
                story, result = SimpleNamespace(run=product, doctor={}), {"cells": {}}
                args = SimpleNamespace(prepared=work / "prepared", go=Path(__file__), timeout=60)
                with mock.patch.multiple(tailscale, bind_profiles=lambda *_args: (bound, {}), worktrees=worktrees,
                                         share_module_cache=lambda *_args: (cache, {}), Story=lambda *_args: story,
                                         pre_agent=lambda *_args: {"featureLevels": {}},
                                         base_commit=lambda *_args: tailscale.REVISION, reduce_story=mock.Mock()), \
                        mock.patch.object(tailscale.runtime, "observed_system", lambda *_args: {}), \
                        mock.patch.object(tailscale.oracle, "verify_prepared_checkout"), \
                        mock.patch.object(tailscale.scale, "run", lambda *_args: "go version"):
                    tailscale.run(args, work, result)
                return dict(result["checkouts"], worktrees={"linux": before})

            self.assertEqual(tailscale.checkouts_verdict(observed(lambda: None))["status"], "PASS")
            verdict = tailscale.checkouts_verdict(observed(lambda: (cache / "a.go").write_text("package changed\n")))
        self.assertEqual((verdict["status"], verdict["reason"]),
                         ("FAIL", "module-cache files changed during the product phase: a.go"))

    def test_sdk_evidence_needs_doctor_for_every_profile(self):
        evidence = SDKTests().evidence()
        evidence["profileVersions"] = dict(evidence["profileVersions"], **{"no-ssh": "go1.27.4"})
        evidence["pinnedVersions"] = dict(evidence["pinnedVersions"], **{"no-ssh": "go1.27.4"})
        status, reason = tailscale.sdk_verdict(evidence)
        self.assertEqual(status, "BLOCKED")
        self.assertIn("no-ssh", reason)


class ModuleCacheTests(unittest.TestCase):
    def test_the_union_holds_every_entry_once(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            first, second = work / "first", work / "second"
            for cache, module in ((first, "a@v1.0.0"), (second, "b@v1.0.0")):
                (cache / "example.com" / module).mkdir(parents=True)
                (cache / "example.com" / module / "a.go").write_text(f"package {module[0]}\n")
                (cache / "cache" / "download").mkdir(parents=True)
                (cache / "cache" / "download" / "shared.mod").write_text("module shared\n")
            count = tailscale.union_module_cache([first, second], work / "union")
            self.assertEqual(count, 3)
            union = work / "union"
            self.assertEqual(sorted(path.relative_to(union).as_posix() for path in union.rglob("*") if path.is_file()),
                             ["cache/download/shared.mod", "example.com/a@v1.0.0/a.go", "example.com/b@v1.0.0/a.go"])
            self.assertEqual((union / "example.com" / "a@v1.0.0" / "a.go").read_text(), "package a\n")

    def test_an_overwritten_replaced_or_removed_file_is_named_and_a_new_one_is_not(self):
        with tempfile.TemporaryDirectory() as directory:
            cache = Path(directory)
            for name in ("kept", "overwritten", "removed", "replaced"):
                (cache / name).write_text("package a\n")
            before = tailscale.cache_state(cache)
            kept = (cache / "overwritten").stat()
            time.sleep(.05)  # Past one tick of a coarse file-system clock.
            (cache / "overwritten").write_text("package b\n")
            if os.name != "nt":  # Windows reports the creation time instead of the change time.
                os.utime(cache / "overwritten", ns=(kept.st_atime_ns, kept.st_mtime_ns))
            (cache / "new").write_text("package a\n")
            (cache / "new").replace(cache / "replaced")
            (cache / "removed").unlink()
            (cache / "lock").write_text("")
            self.assertEqual(tailscale.changed_files(before, tailscale.cache_state(cache)),
                             ["overwritten", "removed", "replaced"])

    def test_an_interrupted_extraction_blocks(self):
        with tempfile.TemporaryDirectory() as directory:
            cache = Path(directory) / "cache"
            (cache / "example.com").mkdir(parents=True)
            (cache / "example.com" / "a@v1.0.0.partial").write_text("")
            with self.assertRaises(tailscale.Blocked):
                tailscale.union_module_cache([cache], Path(directory) / "union")

    def test_a_partial_file_inside_a_module_is_module_content(self):
        with tempfile.TemporaryDirectory() as directory:
            cache = Path(directory) / "cache"
            content = cache / "github.com" / "go-openapi" / "loads@v0.25.3" / "testdata" / "path-item.partial"
            content.parent.mkdir(parents=True)
            content.write_text("{}")
            self.assertEqual(tailscale.union_module_cache([cache], Path(directory) / "union"), 1)
            self.assertTrue((Path(directory) / "union" / content.relative_to(cache)).is_file())

    def test_aliases_move_to_each_worktree(self):
        repository, worktree = Path("/prepared/repository"), Path("/work/trees/linux")
        aliases = {repository / "a/link.go": repository / "b/real.go", Path("/sdk/x.go"): Path("/sdk/y.go")}
        self.assertEqual(tailscale.rebind_aliases(aliases, repository, worktree),
                         {worktree / "a/link.go": worktree / "b/real.go", Path("/sdk/x.go"): Path("/sdk/y.go")})


class DrainedStoreTests(unittest.TestCase):
    def test_failed_saves_fail_and_an_empty_store_blocks(self):
        clean = {"pending": 0, "saved": 12, "failed": 0, "dropped": 0}
        self.assertIs(tailscale.drained_store(clean), clean)
        for saved in (dict(clean, failed=1), dict(clean, dropped=2), {"pending": 0, "saved": 0, "failed": 1}):
            with self.subTest(saved=saved), self.assertRaisesRegex(tailscale.navigation.CandidateFailure,
                                                                     "failed or dropped saves"):
                tailscale.drained_store(saved)
        for saved in ({"pending": 0, "saved": 0}, {}):
            with self.subTest(saved=saved), self.assertRaisesRegex(tailscale.Blocked, "saved no artifacts"):
                tailscale.drained_store(saved)

    def test_a_failed_save_records_the_restart_cell_as_failed(self):
        story = bare_story(30)
        with self.assertRaises(tailscale.navigation.CandidateFailure):
            story.phase("restart", lambda: tailscale.drained_store({"pending": 0, "saved": 1, "failed": 1}),
                        record=False)
        self.assertEqual(story.cells["restart"]["status"], "FAIL")
        self.assertIn("'failed': 1", story.cells["restart"]["reason"])


class RestartStoreTests(unittest.TestCase):
    """Every view must answer from restored artifacts, not only the service as a whole."""

    def restart(self, deltas):
        story = bare_story(30)
        story.bound = {"linux-amd64": SimpleNamespace(), "windows-amd64": SimpleNamespace()}
        story.extras = {"featureLevels": {}}
        story.alternate_source = None
        story.view = lambda checkout, name, profile=None: SimpleNamespace(label=f"{checkout}/{name}", expected={})
        story.reconnect = lambda view: {"runtime": {}}
        totals = {key: 0 for key in tailscale.STORE_COUNTERS}
        states = [dict(totals)]
        for delta in deltas:
            totals = {key: totals[key] + delta.get(key, 0) for key in totals}
            states.append(dict(totals))
        with mock.patch.object(tailscale.scale_indexed_mcp, "service_state", lambda *args: states.pop(0)), \
                mock.patch.object(tailscale.runtime, "metrics", lambda *args: {}), \
                mock.patch.object(tailscale, "isolation_problem", lambda contexts: None), \
                mock.patch.object(story, "missing", lambda *names: []):
            return story.restart({"saved": 1})

    def test_each_view_records_its_own_restoration(self):
        result = self.restart([{"storeHits": 5}, {"storeHits": 7, "storeMisses": 1}])
        self.assertEqual(result["status"], "PASS")
        contexts = result["evidence"]["contexts"]
        self.assertEqual(contexts["repository/linux-amd64"]["store"]["storeHits"], 5)
        self.assertEqual(contexts["repository/windows-amd64"]["store"],
                         {"storeHits": 7, "storeMisses": 1, "storeErrors": 0, "typeChecks": 0})
        self.assertEqual(result["evidence"]["store"]["storeHits"], 12)

    def test_a_view_that_type_checks_again_fails_although_another_hit_the_store(self):
        for second in ({"typeChecks": 3}, {"storeErrors": 1}, {"storeHits": 4, "typeChecks": 1}):
            with self.subTest(second=second), self.assertRaisesRegex(
                    tailscale.navigation.CandidateFailure, "repository/windows-amd64 did not answer from restored"):
                self.restart([{"storeHits": 5}, second])

    def test_no_store_hit_at_all_fails(self):
        with self.assertRaisesRegex(tailscale.navigation.CandidateFailure, "did not restore clean artifacts"):
            self.restart([{}, {}])

    def test_missing_counters_fail(self):
        with self.assertRaisesRegex(tailscale.navigation.CandidateFailure, "did not report its artifact-store"):
            tailscale.store_counters({"storeHits": 1})


class DiagnosticTextTests(unittest.TestCase):
    def test_only_text_items_count(self):
        for result, text in (
            ({"content": [{"type": "text", "text": "No diagnostics"}]}, "No diagnostics"),
            ({"content": [{"type": "text", "text": "a"}, {"type": "image"}, "b", {"text": 3}, {"text": "c"}]}, "ac"),
            (None, ""),
            ({}, ""),
            ({"content": None}, ""),
            ({"content": "text"}, ""),
            ({"content": []}, ""),
            ([], ""),
        ):
            with self.subTest(result=result):
                self.assertEqual(tailscale.diagnostic_text(result), text)


class DiagnoseTests(unittest.TestCase):
    """A hybrid diagnostic request must prove what it reports and never leak its launcher."""

    class Agent:
        instances = []

        def __init__(self, *args, opened=None, result=None):
            self.closed, self.opened, self.result = 0, opened, result
            DiagnoseTests.Agent.instances.append(self)

        def open(self):
            if isinstance(self.opened, BaseException):
                raise self.opened
            return self.opened

        def tool(self, name, arguments):
            return ("ok", None, self.result), False

        def close(self):
            self.closed += 1

    def diagnose(self, **agent):
        DiagnoseTests.Agent.instances = []
        story = tailscale.Story.__new__(tailscale.Story)
        story.args = SimpleNamespace(timeout=5)
        story.directory, story.env = Path("/runtime"), {}
        story.root = lambda checkout: Path("/trees") / checkout
        factory = lambda *args, **kwargs: DiagnoseTests.Agent(*args, **agent)
        with mock.patch.object(tailscale.overlays, "Agent", factory):
            return story.diagnose("linux", "linux-amd64", "atomicfile/atomicfile.go")

    def test_a_malformed_initialize_reply_closes_the_launcher(self):
        with self.assertRaises(AttributeError):
            self.diagnose(opened=AttributeError("'list' object has no attribute 'get'"))
        self.assertEqual([agent.closed for agent in DiagnoseTests.Agent.instances], [1])

    def test_a_result_without_text_is_not_evidence_of_absence(self):
        for result in (None, {}, {"content": []}):
            with self.subTest(result=result), self.assertRaisesRegex(tailscale.navigation.CandidateFailure,
                                                                       "returned no text"):
                self.diagnose(result=result)
            self.assertEqual([agent.closed for agent in DiagnoseTests.Agent.instances], [1])

    def test_a_clean_report_records_no_marker(self):
        row = self.diagnose(result={"content": [{"type": "text", "text": "No diagnostics"}]})
        self.assertEqual((row["marker"], row["retries"]), (False, []))


class WorktreeCleanupTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve() / "trees"
        self.calls, self.listed, self.keep, self.fail_remove = [], "", False, set()

    def git(self, repository, *words, env, timeout, index=None):
        self.calls.append(words[:2])
        if words[:2] == ("worktree", "add"):
            root = Path(words[4])
            root.mkdir()
            (root / "file.go").write_text("package a\n")
        elif words[:2] == ("worktree", "remove"):
            root = Path(words[-1])
            if words.count("--force") == 2:
                self.assertEqual((root.parent, root.exists()), (self.work, False))
                self.listed = self.listed if self.keep else ""
            elif root.name in self.fail_remove:
                raise subprocess.CalledProcessError(128, "git worktree remove")
            else:
                shutil.rmtree(root)
        return self.listed if words[:2] == ("worktree", "list") else ""

    def enter(self):
        problems = []
        with mock.patch.object(tailscale, "git", self.git):
            with tailscale.worktrees(Path("/repository"), "0" * 40, ["linux", "windows"], self.work, {}, 60,
                                     problems) as roots:
                self.assertEqual(set(roots), {"linux", "windows"})
        return problems

    def test_a_failed_remove_is_recorded_and_only_its_own_entry_removed_after_deletion(self):
        self.fail_remove = {"linux"}
        # Git prints forward slashes on every platform.
        self.listed = "".join(f"worktree {root.as_posix()}\0prunable\0\0"
                              for root in (self.work.with_name("trees-other") / "linux", self.work / "linux"))
        problems = self.enter()
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove linux failed", problems[0])
        self.assertEqual(self.calls[-3:], [("worktree", "list"), ("worktree", "remove"), ("worktree", "list")])
        self.assertEqual(list(self.work.iterdir()), [])

    def test_entries_left_after_the_cleanup_are_recorded(self):
        self.keep = True
        self.listed = f"worktree /repository\0HEAD {'0' * 40}\0\0worktree {self.work / 'linux'}\0prunable\0"
        self.assertEqual(self.enter(), ["1 worktree entries remain after the cleanup"])


if __name__ == "__main__":
    unittest.main()
