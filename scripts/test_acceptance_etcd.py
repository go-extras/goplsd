"""Regressions for the etcd nested-root, go.work and local-replacement driver (#243)."""

from contextlib import ExitStack, contextmanager, redirect_stderr
import copy
from datetime import datetime, timedelta
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest import mock

import acceptance_etcd as etcd
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_restart as restart
import scale


FIXTURE = etcd.load_fixture()
GIT = shutil.which("git")


def resolved_go():
    """The SDK's own go executable: a version-manager shim may print shell code in a reduced PATH."""
    if shutil.which("go") is None:
        return None
    try:
        return str(scale.resolve_go(scale.absolute_program("go")))
    except (OSError, subprocess.SubprocessError):
        return None


GO = resolved_go()


def span(root, path, line=1):
    return [root, path, line, 4, line, 9]


def ok(matches=True):
    return {"kind": "ok", "matches": matches}


def refused(code, message="refused"):
    return {"kind": "error", "code": code, "message": message}


def variant(change):
    """Load a fixture variant through the same reader as the driver."""
    fixture = copy.deepcopy(FIXTURE)
    change(fixture)
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / "fixture.json"
        path.write_text(json.dumps(fixture), encoding="utf-8")
        return etcd.load_fixture(path)


def write(root, files):
    for name, text in files.items():
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8", newline="\n")


class ErrorCodeTest(unittest.TestCase):
    def test_every_code_of_the_service_is_known(self):
        source = (Path(__file__).resolve().parents[1] / "internal/contract/errors.go").read_text(encoding="utf-8")
        codes = set(re.findall(r'^\s+Code\w+\s+(?:Code )?= "([a-z_]+)"$', source, re.MULTILINE))
        self.assertIn("workspace_load_failed", codes)
        # "conflict" is left out on purpose: the word is common in messages of Git and the go command.
        self.assertEqual(codes ^ set(etcd.CODES), {"conflict"})


class FixtureTest(unittest.TestCase):
    def test_real_fixture_binds_to_the_pinned_profile_and_catalog(self):
        modules = etcd.check_catalog(FIXTURE)
        self.assertEqual(len(modules), FIXTURE["workspace"]["mainModules"])
        self.assertIn(FIXTURE["clientLane"]["root"], modules)
        pinned = etcd.pinned(FIXTURE, FIXTURE["clientLane"]["seeds"], etcd.EXTERNAL,
                             FIXTURE["externalReplacement"]["movedDefinitions"])
        self.assertEqual(pinned["kv-range-response"], [etcd.EXTERNAL, "etcdserverpb/rpc.pb.go"])
        self.assertEqual(pinned["client-tls-info"], ["checkout", "client/pkg/transport/listener.go"])

    def test_invalid_variants_are_rejected(self):
        def set_path(path, value):
            def change(fixture):
                target = fixture
                for key in path[:-1]:
                    target = target[key]
                target[path[-1]] = value
            return change

        cases = {
            "anchor without its token": set_path(("seeds", 0, "anchor"), "var resp *pb.Range"),
            "absolute definition": set_path(("seeds", 0, "definition"), "/api/etcdserverpb/rpc.pb.go"),
            "drive-qualified definition": set_path(("seeds", 0, "definition"), "C:/api/rpc.pb.go"),
            "drive-relative definition": set_path(("seeds", 0, "definition"), "C:api/rpc.pb.go"),
            "backslash in definition": set_path(("seeds", 0, "definition"), r"api\rpc.pb.go"),
            "seed outside the lane": set_path(("clientLane", "seeds"), ["kv-range-response", "server-range-request"]),
            "probe outside the lane": set_path(("externalReplacement", "probe", "file"), "server/use.go"),
            "probe moved elsewhere": set_path(("externalReplacement", "movedDefinitions", "sentinel-use"), "other.go"),
            "transient refusal": set_path(("externalReplacement", "restoredErrorCodes"), ["not_ready"]),
            "unknown refusal": set_path(("workspaceChanges", "sibling", "errorCodes"), ["sibling_refused"]),
            "removed module keeps its seed": set_path(("workspaceChanges", "removeUse", "excludedSeeds"), []),
            "use line mismatch": set_path(("workspaceChanges", "removeUse", "before"), "./api\n"),
            "multi-line source edit": set_path(("externalReplacement", "sentinel", "sourceEdit"), "// a\n// b\n"),
            "rename to itself": set_path(("externalReplacement", "rename", "newName"), "AcceptanceSentinel243"),
            "missing change": lambda fixture: fixture["workspaceChanges"].pop("checksums"),
        }
        for name, change in cases.items():
            with self.subTest(name), self.assertRaises((ValueError, KeyError, TypeError)):
                variant(change)

    def test_catalog_binding_rejects_foreign_lane_queries_and_shadowed_seeds(self):
        foreign = copy.deepcopy(FIXTURE)
        foreign["clientLane"]["queries"] = ["server-constructor"]
        shadow = copy.deepcopy(FIXTURE)
        shadow["seeds"][0]["id"] = "client-constructor"
        root = copy.deepcopy(FIXTURE)
        root["workspaceChanges"]["unavailable"]["module"] = "client/v3"
        for fixture in (foreign, shadow, root):
            with self.subTest(fixture=fixture["clientLane"]["queries"][0]), self.assertRaises(ValueError):
                etcd.check_catalog(fixture)


class HelperTest(unittest.TestCase):
    def test_query_spec_keeps_navigation_fields_and_derives_scope(self):
        spec = etcd.query_spec(dict(FIXTURE["seeds"][0], file="client/v3/kv_test.go"))
        self.assertEqual(spec["scope"], "test")
        self.assertNotIn("definition", spec)

    def test_without_module_drops_only_patterns_under_the_module(self):
        patterns = ["./api/...", "./api/etcdserverpb/...", "./apiserver/...", "./client/v3/..."]
        self.assertEqual(etcd.without_module(patterns, "api"), ["./apiserver/...", "./client/v3/..."])

    def test_shifted_moves_only_the_edited_file_of_one_root(self):
        answers = {"probe": {"definition": [span(etcd.EXTERNAL, "a.go", 3), span("checkout", "a.go", 3)]}}
        moved = etcd.shifted(answers, etcd.EXTERNAL, "a.go")
        self.assertEqual(moved["probe"]["definition"], [span(etcd.EXTERNAL, "a.go", 4), span("checkout", "a.go", 3)])
        self.assertEqual(answers["probe"]["definition"][0][2], 3)

    def test_references_into_names_missing_prefixes(self):
        answers = {"api": {"references": [span("checkout", "client/v3/kv.go"), span("modcache", "server/x.go")]}}
        self.assertEqual(etcd.references_into(answers, "api", ["client/v3/", "server/"]), ["server/"])

    def test_failure_code_reads_rpc_tool_race_and_stderr_failures(self):
        self.assertEqual(etcd.failure_code(scale.RPCError("tools/call", -32000, {"code": "not_ready"})), "not_ready")
        self.assertEqual(etcd.failure_code(ValueError("indexed query failed: workspace_load_failed")),
                         "workspace_load_failed")
        self.assertEqual(etcd.failure_code(ValueError("unchanged workload changed index generation")), "not_ready")
        self.assertEqual(etcd.failure_code(RuntimeError("EOF; client: unsupported_index_profile: sibling")),
                         "unsupported_index_profile")
        self.assertIsNone(etcd.failure_code(ValueError("MCP navigation reports a different source profile")))
        self.assertIsNone(etcd.failure_code(RuntimeError("EOF; client: crashed")))

    def test_refusal_verdicts(self):
        codes = ["workspace_load_failed"]
        self.assertEqual(etcd.refusal_verdict({"code": "workspace_load_failed"}, codes), ("PASS", None))
        self.assertIn("answered", etcd.refusal_verdict({"code": None, "answered": True}, codes)[1])
        self.assertIn("module_inputs_unavailable",
                      etcd.refusal_verdict({"code": "module_inputs_unavailable"}, codes)[1])

    def test_retrying_repeats_only_transient_failures(self):
        outcomes = iter([ValueError("indexed query failed: not_ready"), "answer"])

        def attempt():
            value = next(outcomes)
            if isinstance(value, Exception):
                raise value
            return value

        with mock.patch.object(etcd.time, "sleep"):
            self.assertEqual(etcd.Product.retrying(attempt, etcd.time.monotonic() + 5, "lane"), ("answer", ["not_ready"]))
            with self.assertRaises(ValueError):
                etcd.Product.retrying(lambda: (_ for _ in ()).throw(ValueError("indexed query failed: permission_denied")),
                                      etcd.time.monotonic() + 5, "lane")
            with self.assertRaises(navigation.CandidateFailure):
                etcd.Product.retrying(lambda: (_ for _ in ()).throw(ValueError("indexed query failed: not_ready")),
                                      etcd.time.monotonic() - 1, "lane")

    def test_retrying_refuses_a_success_after_the_deadline(self):
        now = [10.0]

        def attempt():
            now[0] += 4
            return "answer"

        with mock.patch.object(etcd.time, "monotonic", lambda: now[0]):
            self.assertEqual(etcd.Product.retrying(attempt, 15.0, "lane"), ("answer", []))
            with self.assertRaisesRegex(navigation.CandidateFailure, "lane succeeded only after its deadline"):
                etcd.Product.retrying(attempt, 18.0, "lane")

    def test_retrying_with_a_trace_drops_the_timings_of_refused_attempts(self):
        trace = SimpleNamespace(operations=[{"operation": "initialize", "probe": None}])
        attempts = iter([ValueError("indexed query failed: not_ready"), None])

        def attempt():
            trace.operations.append({"operation": "definition", "probe": "q"})
            error = next(attempts)
            if error:
                raise error
            return "answer"

        with mock.patch.object(etcd.time, "sleep"):
            self.assertEqual(etcd.Product.retrying(attempt, time.monotonic() + 5, "lane", trace),
                             ("answer", ["not_ready"]))
        # One returned timing per operation stays in the first round; the attach row is kept.
        self.assertEqual([row["operation"] for row in trace.operations], ["initialize", "definition"])

    def test_project_config_keeps_workspace_filters_out_of_the_nested_lane(self):
        base = {"target": "linux/amd64", "cgo": False, "indexTests": True, "tags": [], "moduleMode": "readonly",
                "moduleCache": "/cache", "directoryFilters": ["-", "+api", "+client/v3"]}
        config = etcd.project_config(Path("/repository"), base)
        workspace, lane = config["profiles"][etcd.WORKSPACE_PROFILE], config["profiles"][etcd.LANE_PROFILE]
        self.assertEqual((config["discovery"], config["defaultProfile"]), ("git", etcd.WORKSPACE_PROFILE))
        self.assertNotIn("directoryFilters", config)
        self.assertEqual(workspace["settings"]["directoryFilters"], base["directoryFilters"])
        self.assertEqual((workspace["gowork"], lane["gowork"]), ("", "off"))
        self.assertNotIn("settings", lane)
        self.assertEqual((lane["cgo"], lane["env"]["GOMODCACHE"], lane["buildFlags"]), ("0", "/cache", ["-mod=readonly"]))

    def test_sibling_use_is_relative_to_the_workspace(self):
        self.assertEqual(etcd.sibling_use(Path("/t/w"), Path("/t/s"), "api"), "\t../s/api\n")


class VerdictTest(unittest.TestCase):
    def test_combine_and_criteria_block_missing_evidence(self):
        self.assertEqual(etcd.combine([]), "BLOCKED")
        self.assertEqual(etcd.combine(["PASS", None]), "BLOCKED")
        self.assertEqual(etcd.combine(["BLOCKED", "FAIL"]), "FAIL")
        passing = {name: {"status": "PASS"} for name in (*etcd.SCENARIOS, etcd.UNAFFECTED, etcd.PERFORMANCE)}
        self.assertTrue(all(row["status"] == "PASS" for row in etcd.criteria(passing).values()))
        missing = dict(passing)
        missing.pop("sibling-module")
        rows = etcd.criteria(missing)
        self.assertEqual(rows["returnPaths"]["status"], "BLOCKED")
        self.assertIn("sibling-module: no evidence", rows["returnPaths"]["reason"])
        self.assertEqual(rows["oracleAgreement"]["status"], "PASS")
        failed = dict(passing, restart={"status": "FAIL", "reason": "store"})
        self.assertEqual(etcd.criteria(failed)["lifecycleMeasurements"]["status"], "FAIL")

    def test_every_criterion_names_known_evidence(self):
        known = set(etcd.SCENARIOS) | {etcd.UNAFFECTED, etcd.PERFORMANCE}
        for name, evidence in etcd.CRITERIA.items():
            with self.subTest(name):
                self.assertTrue(evidence and set(evidence) <= known)
        self.assertEqual({item for evidence in etcd.CRITERIA.values() for item in evidence}, known)

    def test_unaffected_verdict_requires_a_check_during_a_mutation(self):
        self.assertEqual(etcd.unaffected_verdict([])[0], "BLOCKED")
        self.assertEqual(etcd.unaffected_verdict([{"status": "PASS", "mutation": False}])[0], "BLOCKED")
        self.assertEqual(etcd.unaffected_verdict([{"status": "PASS", "mutation": True}])[0], "PASS")
        self.assertEqual(etcd.unaffected_verdict([{"status": "FAIL", "mutation": True}])[0], "FAIL")

    def test_performance_verdict_needs_a_frozen_budget_and_every_limited_metric(self):
        observed = {"firstCorrectAnswerMs": 900.0, "recoveryMs": None}
        budget = {"format": 1, "frozenAt": "2026-12-01T10:00:00+00:00", "candidateSHA256": "abc",
                  "limits": {"firstCorrectAnswerMs": 1000}}
        # One second after frozenAt in another offset; a string comparison would misorder the next cases.
        started = "2026-12-01T12:00:01+02:00"

        def verdict(supplied, candidate="abc", begun=started):
            return etcd.performance_verdict(supplied, observed, candidate, begun)

        self.assertEqual(verdict(None)["status"], "BLOCKED")
        self.assertEqual(verdict(budget, "other")["status"], "BLOCKED")
        self.assertEqual(verdict(budget)["status"], "PASS")
        self.assertEqual(verdict(dict(budget, limits={"firstCorrectAnswerMs": 800}))["status"], "FAIL")
        self.assertEqual(verdict(dict(budget, limits={"recoveryMs": 10}))["status"], "BLOCKED")
        self.assertEqual(verdict(dict(budget, limits={"unknownMs": 10}))["status"], "BLOCKED")
        self.assertEqual(verdict([budget])["status"], "BLOCKED")
        late = {"naive frozenAt": (dict(budget, frozenAt="2026-12-01"), started),
                "missing frozenAt": ({key: value for key, value in budget.items() if key != "frozenAt"}, started),
                "naive start": (budget, "2026-12-01T12:00:00"),
                "frozen at the start": (budget, "2026-12-01T12:00:00+02:00"),
                "frozen after the start": (budget, "2026-12-01T11:59:59+02:00")}
        for name, (supplied, begun) in late.items():
            with self.subTest(name):
                self.assertEqual(verdict(supplied, begun=begun)["status"], "BLOCKED")

    def test_a_measured_breach_fails_although_other_metrics_are_missing(self):
        budget = {"format": 1, "frozenAt": "2026-12-01T10:00:00+00:00", "candidateSHA256": "abc",
                  "limits": {"firstCorrectAnswerMs": 1000, "peakSampledMemoryBytes": 50, "recoveryMs": 100}}

        def verdict(first, lifetimes, recovery, supplied=budget):
            scenarios = {"root-workspace": {"status": "PASS", "metrics": {"firstCorrectAnswerMs": first}}}
            return etcd.performance_verdict(supplied, etcd.observed_metrics(scenarios, lifetimes, recovery), "abc",
                                            "2026-12-01T11:00:00+00:00", etcd.partial_metrics(lifetimes, recovery))

        measured, unsampled = {"first": {"peakSampledMemoryBytes": 40}}, {"second": {}}
        cases = {
            "first answer": ((1001, measured, {}), "FAIL", "exceeded: firstCorrectAnswerMs"),
            "one recovery": ((900, measured, {"externalRestore": 101}), "FAIL", "exceeded: recoveryMs"),
            "one lifetime": ((900, {"first": {"peakSampledMemoryBytes": 51}, **unsampled}, {}), "FAIL",
                             "exceeded: peakSampledMemoryBytes"),
            "partial values within the limits": ((900, {**measured, **unsampled}, {"externalRestore": 99}), "BLOCKED",
                                                 "unrecorded budget metrics: peakSampledMemoryBytes, recoveryMs"),
        }
        for name, (observed, status, reason) in cases.items():
            with self.subTest(name):
                row = verdict(*observed)
                self.assertEqual((row["status"], row["reason"]), (status, reason))
        # Without a valid budget there is no limit to exceed.
        late = dict(budget, frozenAt="2026-12-01T12:00:00+00:00")
        self.assertEqual(verdict(1001, measured, {}, late)["status"], "BLOCKED")

    def test_steady_memory_uses_warm_samples_only(self):
        record = {"memoryKind": "pssBytes", "resourceSampleLimitReached": False,
                  "operations": [{"round": 0, "status": "returned", "startMs": 0, "elapsedMs": 10},
                                 {"round": 1, "status": "returned", "startMs": 20, "elapsedMs": 10},
                                 {"round": 2, "status": "returned", "startMs": 30, "elapsedMs": 10}],
                  "ownedProcessSamples": [{"startMs": 5, "pssBytes": 900}, {"startMs": 22, "pssBytes": 100},
                                          {"startMs": 35, "pssBytes": 300}, {"startMs": 39, "pssBytes": 200}]}
        self.assertEqual(etcd.steady_memory(record), 200)
        self.assertIsNone(etcd.steady_memory(dict(record, resourceSampleLimitReached=True)))
        self.assertIsNone(etcd.steady_memory(dict(record, memoryKind=None)))

    def test_observed_metrics_leave_unmeasured_values_empty(self):
        scenarios = {"root-workspace": {"status": "PASS", "metrics": {"firstCorrectAnswerMs": 5.0}}}
        observed = etcd.observed_metrics(scenarios, {"first": {"peakSampledMemoryBytes": 7}}, {"externalRestore": 1})
        self.assertEqual((observed["firstCorrectAnswerMs"], observed["peakSampledMemoryBytes"]), (5.0, 7))
        self.assertIsNone(observed["recoveryMs"])
        recovery = dict.fromkeys(etcd.RECOVERIES, 2.0)
        self.assertEqual(etcd.observed_metrics({}, {}, recovery)["recoveryMs"], 2.0)
        self.assertIsNone(etcd.observed_metrics({}, {}, recovery)["firstCorrectAnswerMs"])

    def test_finish_blocks_the_run_without_a_budget_but_keeps_semantic_evidence(self):
        with tempfile.TemporaryDirectory() as directory:
            broker = Path(directory) / "broker"
            broker.write_bytes(b"candidate")
            budget = Path(directory) / "budget.json"
            limits = {"firstCorrectAnswerMs": 10, "recoveryMs": 10}
            budget.write_text(json.dumps({"format": 1, "frozenAt": "2026-12-01T00:00:00+00:00",
                                          "candidateSHA256": scale.digest(broker), "limits": limits}), encoding="utf-8")
            for supplied, status in ((None, "BLOCKED"), (budget, "PASS")):
                with self.subTest(budget=bool(supplied)):
                    result = {"scenarios": {name: {"status": "PASS"} for name in etcd.SCENARIOS},
                              "lifetimes": {"first": {"peakSampledMemoryBytes": 1}},
                              "startedAt": "2026-12-02T00:00:00+00:00"}
                    result["scenarios"]["root-workspace"]["metrics"] = {"firstCorrectAnswerMs": 5}
                    campaign = etcd.Campaign(SimpleNamespace(budget=supplied, broker=broker), Path(directory), FIXTURE,
                                             [], result)
                    campaign.budget = json.loads(supplied.read_text(encoding="utf-8")) if supplied else None
                    campaign.unaffected = SimpleNamespace(checks=[{"status": "PASS", "mutation": True}])
                    campaign.ledger = {"root-workspace": {"accepted": 3, "refused": 1, "fallback": 0}}
                    campaign.recovery = dict.fromkeys(etcd.RECOVERIES, 4)
                    campaign.finish()
                    self.assertEqual((result["status"], result["semanticStatus"]), (status, "PASS"))
                    self.assertEqual((result["coverage"]["accepted"], result["coverage"]["refused"]), (3, 1))
                    lifecycle = result["criteria"]["lifecycleMeasurements"]["status"]
                    self.assertEqual(lifecycle, status)
            # One recovery broke its limit before a blocked scenario lost the others.
            result["scenarios"]["workspace-membership"] = {"status": "BLOCKED", "reason": "oracle preflight"}
            campaign.recovery = {"externalRestore": 11}
            campaign.finish()
            self.assertEqual((result["status"], result["performance"]["reason"]), ("FAIL", "exceeded: recoveryMs"))


ANSWERS = {f"q{index}": {"definition": [span("checkout", "a.go", index + 1)],
                         "references": [span("checkout", "b.go", index + 1)]} for index in range(4)}


def timing(elapsed=0.0, memory=(900, 101, 301, 201), repeats=FIXTURE["warmRepeats"]):
    """A timed oracle record over ANSWERS with every round, and memory samples unless memory is None.

    qN's definition takes 10+N ms and its references 30+N ms. Operations
    start every 50 ms from 100 ms, so the first returns at 110 ms and the warm
    rounds run from 500 ms; only the first memory sample falls before them.
    """
    operations, start = [{"operation": "initialize", "probe": None, "round": 0, "startMs": 0.0, "elapsedMs": 50.0,
                          "status": "returned"}], 100.0
    for round_number in range(repeats + 1):
        for probe in ANSWERS:
            for operation, base in (("definition", 10), ("references", 30)):
                operations.append({"operation": operation, "probe": probe, "round": round_number, "startMs": start,
                                   "elapsedMs": float(base + int(probe[1:])), "status": "returned"})
                start += 50
    kind = None if memory is None else "pssBytes"
    samples = [dict({"startMs": at, "cpuSeconds": 1.0}, **({kind: value} if kind else {}))
               for at, value in zip((150.0, 600.0, 1200.0, 1800.0), memory or (0,) * 4)]
    return {"elapsedMs": elapsed, "runtime": {"operations": operations, "ownedProcessSamples": samples,
                                              "memoryKind": kind, "resourceSampleLimitReached": False}}


class CalibrationRuleTest(unittest.TestCase):
    def test_limits_are_the_oracle_values_times_the_rule_rounded_up(self):
        values = {"firstCorrectAnswerMs": 1234.2, "warmDefinitionP95Ms": 10, "warmReferencesP95Ms": 0.3,
                  "steadySampledMemoryBytes": 1000001, "peakSampledMemoryBytes": 2000000, "recoveryMs": 4500.25,
                  "warmDefinitionP50Ms": 9.0}
        budget = etcd.frozen_budget(values, "c" * 64, "b" * 64, "2026-12-10T08:00:00+00:00")
        self.assertEqual(budget["limits"], {"firstCorrectAnswerMs": 2469, "warmDefinitionP95Ms": 20,
                                            "warmReferencesP95Ms": 1, "steadySampledMemoryBytes": 1500002,
                                            "peakSampledMemoryBytes": 3000000, "recoveryMs": 9001})
        self.assertTrue(all(type(limit) is int for limit in budget["limits"].values()))
        self.assertEqual(budget["oracle"], {key: values[key] for key in etcd.BUDGET_METRICS})
        self.assertEqual(budget["rule"], {"timeFactor": 2.0, "memoryFactor": 1.5, "recoveryFactor": 2.0})
        self.assertEqual((budget["format"], budget["candidateSHA256"], budget["baselineSHA256"]),
                         (1, "c" * 64, "b" * 64))

    def test_an_unmeasured_value_freezes_no_budget(self):
        values = dict.fromkeys(etcd.BUDGET_METRICS, 1)
        for key in etcd.BUDGET_METRICS:
            for value in (None, -1, float("nan"), True):
                with self.subTest(key=key, value=value), self.assertRaisesRegex(etcd.Blocked, key):
                    etcd.frozen_budget(dict(values, **{key: value}), "c", "b", "2026-12-10T08:00:00+00:00")


class OracleTimingTest(unittest.TestCase):
    def test_the_private_gopls_is_timed_from_the_given_instant_with_warm_rounds(self):
        tree = SimpleNamespace(label="c-lane", spec={"tags": ["e2e"]}, filters=["-tests"], env={"GOCACHE": "/own"},
                               root=Path("/w/client/v3"), checkout=Path("/w"), scope=None, files=None,
                               queries=[{"id": "q"}])
        expected, started = {"q": {"definition": [span("checkout", "a.go")]}}, []

        @contextmanager
        def lsp(args, env, root, mode, runtime, sampler, stderr_path=None, profile_env=None):
            started.append((env["GOCACHE"], root, mode, profile_env))
            yield SimpleNamespace(initialize=lambda root, options: started.append(options))

        def query(peer, root, spec, scope, selected, trace):
            return {"definition": trace.call("definition", lambda: expected["q"]["definition"], probe=spec["id"])}

        with mock.patch.object(etcd.scale, "lsp", lsp), mock.patch.object(etcd.navigation, "query", query):
            timed = etcd.oracle_timing(SimpleNamespace(), tree, {"GOCACHE": "/shared"}, expected, 2,
                                       time.monotonic() - 2)
            with self.assertRaisesRegex(etcd.Blocked, "timed c-lane oracle differs"):
                etcd.oracle_timing(SimpleNamespace(), tree, {"GOCACHE": "/shared"}, {"q": {}})
        self.assertGreaterEqual(timed["elapsedMs"], 2000)
        self.assertEqual(started[:2], [("/shared", tree.root, "independent", {}),
                                       {"buildFlags": ["-tags=e2e"], "directoryFilters": ["-tests"]}])
        self.assertEqual([(row["operation"], row["round"]) for row in timed["runtime"]["operations"]],
                         [("initialize", 0), ("definition", 0), ("definition", 1), ("definition", 2)])


class DiagnosticsTimingTest(unittest.TestCase):
    CHECKOUT = Path.cwd() / "w"
    CLIENT = CHECKOUT / "client/v3"
    URI = (CLIENT / "probe.go").as_uri()

    @staticmethod
    def progress(token, kind, title=None):
        value = dict({"kind": kind}, **({"title": title} if title else {}))
        return {"method": "$/progress", "params": {"token": token, "value": value}}

    @staticmethod
    def publish(target, diagnostics):
        return {"method": "textDocument/publishDiagnostics", "params": {"uri": target, "diagnostics": diagnostics}}

    def run_timing(self, messages):
        tree = SimpleNamespace(label="external", spec={"tags": ["e2e"]}, filters=["-tests"], env={"GOCACHE": "/own"},
                               root=self.CLIENT, checkout=self.CHECKOUT)
        stream, calls = iter(messages), []
        # initialize returns after the initial workspace diagnosis, as scale.RPC.initialize does.
        peer = SimpleNamespace(initialize=lambda root, options: calls.append(options),
                               send=lambda **message: calls.append(message["method"]),
                               observe=lambda message: calls.append(message["method"]))

        def receive(deadline):
            message = next(stream, None)
            if message is None:
                raise TimeoutError("no message before the deadline")
            return message

        peer.receive = receive

        @contextmanager
        def lsp(args, env, root, mode, runtime, sampler, stderr_path=None, profile_env=None):
            calls.append((env["GOCACHE"], root, mode, profile_env))
            yield peer

        with mock.patch.object(etcd.scale, "lsp", lsp), \
                mock.patch.object(Path, "read_text", lambda path, **_: "package probe\n"):
            timed = etcd.diagnostics_timing(SimpleNamespace(timeout=30), tree, {"GOCACHE": "/shared"},
                                            "client/v3/probe.go")
        return timed, calls

    def test_the_private_gopls_is_timed_until_the_opened_file_diagnosis_ends(self):
        progress, publish = self.progress, self.publish
        # A publication queued before the didOpen diagnosis, one of another file, a later diagnosis begun during
        # it, and an unrelated progress token after the end.
        timed, calls = self.run_timing([
            publish(self.URI, []), progress(1, "begin", "diagnosing opened files"),
            publish((self.CHECKOUT / "other.go").as_uri(), [{"severity": 1}]), publish(self.URI, [{"severity": 2}]),
            progress(2, "begin", "diagnosing changed files"), progress(1, "end"),
            publish(self.URI, [{"severity": 2, "message": "unused"}]), progress(2, "end"),
            progress(3, "begin", "unrelated")])
        self.assertEqual(calls[:3], [("/shared", self.CLIENT, "independent", {}),
                                     {"buildFlags": ["-tags=e2e"], "directoryFilters": ["-tests"]},
                                     "textDocument/didOpen"])
        self.assertEqual(len(calls[3:]), 8)
        self.assertEqual([row["operation"] for row in timed["runtime"]["operations"]], ["initialize"])

    def test_a_publication_before_the_opened_file_diagnosis_does_not_end_the_run(self):
        with self.assertRaises(TimeoutError):
            self.run_timing([self.publish(self.URI, []), self.progress(9, "begin", "diagnosing changed files"),
                             self.progress(9, "end")])

    def test_the_run_waits_for_a_publication_after_the_diagnosis_began(self):
        with self.assertRaises(TimeoutError):
            self.run_timing([self.publish(self.URI, []), self.progress(1, "begin", "diagnosing opened files"),
                             self.progress(1, "end")])

    def test_the_last_publication_of_the_probe_decides(self):
        with self.assertRaisesRegex(etcd.Blocked, "reports an error in client/v3/probe.go of the timed external"):
            self.run_timing([self.progress(1, "begin", "diagnosing opened files"), self.publish(self.URI, []),
                             self.publish(self.URI, [{"severity": 1, "message": "undefined: Sentinel"}]),
                             self.progress(1, "end")])


class CalibrateMainTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="etcd-calibrate-")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        # Running the broker in any way leaves a marker beside it.
        self.broker = self.root / "goplsd"
        self.broker.write_text('#!/bin/sh\ntouch "$0.started"\n', encoding="utf-8")
        self.broker.chmod(0o755)
        self.manifest = self.root / "manifest.json"
        self.manifest.write_text("{}", encoding="utf-8")
        self.output, self.budget = self.root / "calibration.json", self.root / "budget.json"
        self.argv = ["--prepared", str(self.root), "--scope", "s", "--oracle", "o", "--output", str(self.output),
                     "--broker", str(self.broker), "--backend", sys.executable, "--backend-manifest", str(self.manifest)]
        self.events, self.launched = [], []

    def calibrate(self, timings):
        """Run main --calibrate with the preflight and the timed private gopls replaced by fakes."""
        records = iter(timings)

        def bind(campaign, stack):
            campaign.result.update(system={"target": "linux/amd64"}, checkouts={"repository": {}})
            campaign.tools = {"backendSHA256": "a" * 64}
            campaign.ws = SimpleNamespace(label="workspace", env={"GOCACHE": "/oracle-build"})
            campaign.ws_oracle, campaign.lane_oracle = ANSWERS, {"lane": {}}

        def disposable(campaign, stack):
            campaign.trees = {name: self.root / name for name in ("c", "w", "s")}
            campaign.baselines, campaign.external = dict.fromkeys(campaign.trees, "base"), self.root / "external"
            campaign.c_lane = SimpleNamespace(label="c-lane", env={"GOCACHE": "/c-build"})
            campaign.w_ws = SimpleNamespace(label="w-workspace", env={"GOCACHE": "/w-build"})
            campaign.states["external"] = SimpleNamespace(tree=SimpleNamespace(label="external",
                                                                               env={"GOCACHE": "/e-build"}))

        def oracle_timing(args, tree, env, expected, repeats=0, since=None):
            cache = Path(env["GOPLSCACHE"])
            # The fake oracle fills the cache, so only the first timed run can see it empty.
            self.events.append(("timed", tree.label, Path(env["GOCACHE"]).name, repeats, since is not None,
                                cache.name, cache.is_dir() and not any(cache.iterdir())))
            (cache / "filled").touch()
            return next(records)

        def diagnostics_timing(args, tree, env, relative):
            cache = Path(env["GOPLSCACHE"])
            self.events.append(("diagnostics", tree.label, Path(env["GOCACHE"]).name, relative, cache.name,
                                cache.is_dir() and not any(cache.iterdir())))
            return next(records)

        def retarget(checkout, fixture, destination):
            self.events.append("retarget " + checkout.name)
            return lambda: self.events.append("restore replacement"), lambda: self.events.append("remove probe")

        def break_workspace(checkout, key, change):
            self.events.append(f"break {key} in {checkout.name}")
            return lambda: self.events.append("repair " + key)

        real = subprocess.Popen

        def popen(argv, *args, **kwargs):
            self.launched.append([str(item) for item in argv])
            return real(argv, *args, **kwargs)

        forbidden = mock.Mock(side_effect=AssertionError("the calibration reached a goplsd path"))
        with mock.patch.multiple(etcd.Campaign, bind=bind, disposable=disposable, state_oracles=lambda campaign: None,
                                 run_product=forbidden), \
                mock.patch.multiple(etcd, oracle_timing=oracle_timing, diagnostics_timing=diagnostics_timing,
                                    retarget=retarget,
                                    break_workspace=break_workspace, lifetime=forbidden), \
                mock.patch.object(etcd.scale_request_path, "serve", forbidden), \
                mock.patch.object(etcd.scale, "process", forbidden), \
                mock.patch.object(etcd.guard, "snapshot_checkout", return_value={"sha256": "base"}), \
                mock.patch.object(etcd.scale, "resolve_go", lambda go: go), \
                mock.patch.object(subprocess, "Popen", popen), redirect_stderr(io.StringIO()):
            code = etcd.main(["--calibrate", "--budget-output", str(self.budget), *self.argv])
        forbidden.assert_not_called()
        return code, json.loads(self.output.read_text(encoding="utf-8"))

    def passing(self):
        return [timing(), timing(elapsed=1500.25, memory=(1201, 5, 5, 5)), timing(elapsed=1000.0),
                timing(elapsed=1200.0), timing(elapsed=2600.0, memory=(1100, 5, 5, 5))]

    def test_calibration_never_starts_the_broker(self):
        code, record = self.calibrate(self.passing())
        self.assertEqual((code, record["status"], record["mode"]), (0, "PASS", "calibration"))
        self.assertFalse(Path(str(self.broker) + ".started").exists())
        self.assertFalse(any(str(self.broker) in argv for argv in self.launched))
        self.assertNotIn("scenarios", record)
        # The candidate's recoveries in its order: each repair precedes a new timed oracle on the restored tree.
        self.assertEqual(self.events, [
            # The root workspace oracle starts with an empty gopls cache, as the daemon does; the recoveries reuse it.
            ("timed", "workspace", "calibration-build", FIXTURE["warmRepeats"], False, "calibration-gopls", True),
            "retarget c", "restore replacement", "remove probe",
            ("timed", "c-lane", "calibration-build", 0, True, "calibration-gopls", False),
            "break unavailable in w", "repair unavailable",
            ("timed", "w-workspace", "calibration-build", 0, True, "calibration-gopls", False),
            "break checksums in w", "repair checksums",
            ("timed", "w-workspace", "calibration-build", 0, True, "calibration-gopls", False),
            # The diagnostics oracle starts with an empty gopls cache of its own, as goplsd's backend does.
            "retarget c", ("diagnostics", "external", "calibration-build", FIXTURE["externalReplacement"]["probe"]["file"],
                           "calibration-diagnostics-gopls", True),
            "restore replacement", "remove probe"])

    def test_the_peak_budget_covers_the_native_diagnostics_oracle(self):
        timings = self.passing()
        timings[-1] = timing(elapsed=2600.0, memory=(1900, 5, 5, 5))
        code, record = self.calibrate(timings)
        self.assertEqual(code, 0)
        self.assertEqual(record["calibration"]["oracle"]["peakSampledMemoryBytes"], 1900)
        # Diagnostics time no recovery and no navigation.
        self.assertEqual(record["calibration"]["oracle"]["recoveryMs"], 1500.25)
        self.assertEqual(record["calibration"]["oracle"]["firstCorrectAnswerMs"], 110.0)

    def test_the_frozen_budget_follows_the_rule_and_binds_its_candidate_and_time(self):
        code, record = self.calibrate(self.passing())
        self.assertEqual(code, 0)
        budget = json.loads(self.budget.read_text(encoding="utf-8"))
        candidate = scale.digest(self.broker)
        self.assertEqual(set(budget), {"format", "frozenAt", "candidateSHA256", "baselineSHA256", "rule", "oracle",
                                       "limits"})
        self.assertEqual((budget["candidateSHA256"], budget["baselineSHA256"]), (candidate, scale.digest(self.output)))
        self.assertEqual(budget["oracle"], {"firstCorrectAnswerMs": 110.0, "warmDefinitionP95Ms": 13.0,
                                            "warmReferencesP95Ms": 33.0, "steadySampledMemoryBytes": 201,
                                            "peakSampledMemoryBytes": 1201, "recoveryMs": 1500.25})
        self.assertEqual(budget["limits"], {"firstCorrectAnswerMs": 220, "warmDefinitionP95Ms": 26,
                                            "warmReferencesP95Ms": 66, "steadySampledMemoryBytes": 302,
                                            "peakSampledMemoryBytes": 1802, "recoveryMs": 3001})
        self.assertEqual(budget["oracle"], record["calibration"]["oracle"])
        self.assertEqual(set(record["calibration"]["recoveries"]), set(etcd.RECOVERIES))
        self.assertTrue(record["calibration"]["workspace"]["runtime"]["ownedProcessSamples"])
        self.assertEqual((record["tool"]["backendSHA256"], record["candidateSHA256"]), ("a" * 64, candidate))
        frozen = datetime.fromisoformat(budget["frozenAt"])
        self.assertEqual(frozen.utcoffset(), timedelta(0))

        def verdict(observed, digest=candidate, started=frozen + timedelta(seconds=1)):
            return etcd.performance_verdict(budget, observed, digest, started.isoformat())

        within = dict(budget["limits"])
        self.assertEqual(verdict(within)["status"], "PASS")
        self.assertEqual(verdict(dict(within, recoveryMs=3002))["status"], "FAIL")
        self.assertEqual(verdict(within, digest="0" * 64)["status"], "BLOCKED")
        late = verdict(within, started=frozen - timedelta(seconds=1))
        self.assertEqual((late["status"], late["reason"]), ("BLOCKED", "the budget was not frozen before this run started"))

    def test_a_calibration_without_a_candidate_digest_writes_no_budget(self):
        self.broker.unlink()
        code, record = self.calibrate([])
        self.assertEqual((code, record["status"], record["stage"]), (1, "BLOCKED", "preflight"))
        self.assertIn("--broker", record["reason"])
        self.assertFalse(self.budget.exists())

    def test_a_missing_metric_writes_no_budget(self):
        timings = self.passing()
        timings[0] = timing(memory=None)
        code, record = self.calibrate(timings)
        self.assertEqual((code, record["status"]), (1, "BLOCKED"))
        self.assertIn("did not measure peakSampledMemoryBytes, steadySampledMemoryBytes", record["reason"])
        self.assertFalse(self.budget.exists())
        self.assertIsNone(record["calibration"]["oracle"]["steadySampledMemoryBytes"])
        self.assertEqual(record["calibration"]["oracle"]["recoveryMs"], 1500.25)

    def test_calibration_options_exclude_candidate_timing(self):
        fresh = str(self.root / "fresh.json")
        self.budget.write_text("{}", encoding="utf-8")
        cases = {
            "budget input": ["--calibrate", "--budget-output", fresh, "--budget", str(self.budget)],
            "daemon logs": ["--calibrate", "--budget-output", fresh, "--log-dir", str(self.root / "logs")],
            "no budget output": ["--calibrate"],
            "existing budget": ["--calibrate", "--budget-output", str(self.budget)],
            "budget over the record": ["--calibrate", "--budget-output", str(self.output)],
            "budget in a missing directory": ["--calibrate", "--budget-output", str(self.root / "missing" / "b.json")],
            "budget output without calibration": ["--budget-output", fresh],
        }
        for name, extra in cases.items():
            with self.subTest(name), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                etcd.parse_args(self.argv + extra)
        self.assertTrue(etcd.parse_args(self.argv + ["--calibrate", "--budget-output", fresh]).calibrate)


class RetiredConnectionTest(unittest.TestCase):
    def test_waiting_then_current_answers_or_repeated_retirement_pass(self):
        cases = {
            "current answer": [ok()],
            "not ready then current": [refused("not_ready"), refused("timeout"), ok()],
            "retired then current": [refused("stale_generation"), ok()],
            "retired twice": [refused("unknown_context"), refused("unknown_context")],
            "mixed retired codes": [refused("stale_generation"), refused("unavailable_root"), refused("stale_generation")],
        }
        for name, outcomes in cases.items():
            with self.subTest(case=name):
                self.assertEqual(etcd.retired_verdict(outcomes), ("PASS", None))

    def test_old_answers_untyped_errors_and_unsettled_connections_fail(self):
        cases = {
            "not asked": ([], "not asked"),
            "old answer": ([ok(False)], "previous configuration"),
            "retired then old answer": ([refused("stale_generation"), ok(False)], "previous configuration"),
            "retired then not ready": ([refused("stale_generation"), refused("not_ready")], "after a retired"),
            "retired only once": ([refused("stale_generation")], "only once"),
            "never ready": ([refused("not_ready"), refused("not_ready")], "still not ready"),
            "load failure": ([refused("workspace_load_failed")], "workspace_load_failed"),
            "untyped": ([refused(None, "EOFError: protocol stream closed")], "without a typed code: EOFError"),
            "answer outside the state": ([{"kind": "invalid", "message": "native location outside selected source files"}],
                                         "outside the current configuration: native location"),
        }
        for name, (outcomes, reason) in cases.items():
            with self.subTest(case=name):
                status, observed = etcd.retired_verdict(outcomes)
                self.assertEqual(status, "FAIL")
                self.assertIn(reason, observed)

    def observe(self, *outcomes, deadline=None, watch=10):
        replies, calls = iter(outcomes), []

        def ask():
            calls.append(None)
            return next(replies)

        with mock.patch.object(etcd.time, "sleep"):
            observed = etcd.existing_connection(ask, time.monotonic() + 30 if deadline is None else deadline, watch)
        return observed, len(calls)

    def test_a_stale_generation_followed_by_an_old_answer_fails(self):
        observed, calls = self.observe(refused("stale_generation"), ok(False), ok())
        self.assertEqual((calls, observed), (2, [refused("stale_generation"), ok(False)]))
        self.assertEqual(etcd.retired_verdict(observed)[0], "FAIL")

    def test_a_retired_connection_is_asked_again_even_after_the_deadline(self):
        observed, calls = self.observe(refused("stale_generation"), refused("stale_generation"),
                                       deadline=time.monotonic() - 1)
        self.assertEqual(calls, 2)
        self.assertEqual(etcd.retired_verdict(observed)[0], "PASS")

    def test_a_retired_connection_is_watched_until_the_watch_ends(self):
        observed, calls = self.observe(refused("stale_generation"), refused("stale_generation"), ok())
        self.assertEqual(calls, 3)
        self.assertEqual(etcd.retired_verdict(observed)[0], "PASS")
        observed, calls = self.observe(*[refused("unknown_context")] * 4, watch=0)
        self.assertEqual(calls, 2)

    def test_waiting_stops_at_the_deadline_and_on_other_codes(self):
        observed, _ = self.observe(refused("not_ready"), deadline=time.monotonic() - 1)
        self.assertEqual(observed, [refused("not_ready")])
        observed, _ = self.observe(refused("not_ready"), refused("workspace_load_failed"))
        self.assertEqual(observed[-1]["code"], "workspace_load_failed")

    def test_a_waiting_connection_must_follow_the_change_before_the_deadline(self):
        for outcomes, deadline, status in (([refused("not_ready"), ok()], 15.0, "PASS"),
                                           ([refused("not_ready"), ok()], 13.5, "FAIL"),
                                           ([refused("stale_generation"), ok()], 13.5, "PASS")):
            now, replies = [10.0], iter(outcomes)

            def ask():
                now[0] += 2
                return next(replies)

            with self.subTest(first=outcomes[0]["code"], deadline=deadline), \
                    mock.patch.object(etcd.time, "monotonic", lambda: now[0]), mock.patch.object(etcd.time, "sleep"):
                observed, reason = etcd.retired_verdict(etcd.existing_connection(ask, deadline))
                self.assertEqual(observed, status)
                self.assertEqual("only after the deadline" in (reason or ""), status == "FAIL")

    def test_replies_are_classified(self):
        product = etcd.Product(SimpleNamespace(timeout=5), None, {}, None, {})
        expected = {"q": {"definition": [span("checkout", "a.go")]}}
        tree = SimpleNamespace(mainModules=["root", "api"])
        cases = [
            ((expected, {"scope": {"mainModules": 2}}), ok()),
            (({"q": {}}, {"scope": {"mainModules": 2}}), ok(False)),
            # The same answers from the previous workspace, which has another module.
            ((expected, {"scope": {"mainModules": 3}}), ok(False)),
            (scale.RPCError("tools/call", -32803, {"code": "stale_generation"}), "stale_generation"),
            (ValueError("indexed query failed: unknown_context"), "unknown_context"),
            (ValueError("unchanged workload changed index generation"), "not_ready"),
            (scale.RPCError("tools/call", -32603), None),
            (EOFError("protocol stream closed"), None),
            (BrokenPipeError(32, "Broken pipe"), None),
        ]
        for effect, want in cases:
            with self.subTest(effect=effect):
                product.read = mock.Mock(side_effect=[effect] if isinstance(effect, BaseException) else None,
                                         return_value=effect)
                observed = product.outcome(None, tree, None, None, expected)
                self.assertEqual(observed if isinstance(want, dict) else observed["code"], want)
        product.read = mock.Mock(side_effect=ValueError("native location outside selected source files"))
        self.assertEqual(product.outcome(None, tree, None, None, expected)["kind"], "invalid")


class RenameVerdictTest(unittest.TestCase):
    def test_only_a_goplsd_permission_refusal_without_writes_passes(self):
        refusal = {"source": "goplsd", "code": "permission_denied", "text": "refused"}
        self.assertEqual(etcd.rename_verdict(refusal, True), ("PASS", None))
        self.assertIn("changed a file", etcd.rename_verdict(refusal, False)[1])
        cases = {
            "empty proposal": ({"source": "proposal", "code": None, "text": ""}, "empty proposal"),
            "proposal": ({"source": "proposal", "code": None, "text": "--- a/x.go\n+AcceptanceRenamed243"}, "not refused"),
            "native failure": ({"source": "native", "code": None, "text": "no identifier"}, "not refused"),
            "other code": ({"source": "goplsd", "code": "invalid_configuration", "text": ""}, "not refused"),
            "no reply": ({"source": "none", "code": None, "text": None}, "not refused"),
        }
        for name, (outcome, reason) in cases.items():
            with self.subTest(case=name):
                status, observed = etcd.rename_verdict(outcome, True)
                self.assertEqual(status, "FAIL")
                self.assertIn(reason, observed)


class AttachTest(unittest.TestCase):
    def product(self):
        return etcd.Product(SimpleNamespace(timeout=5, broker="goplsd"), Path("/runtime"), {}, None, {})

    def attach(self, errors, deadline=None):
        product, attempts, entered = self.product(), iter(errors), []

        @contextmanager
        def client(root, profile, trace=None):
            error = next(attempts, None)
            if error is not None:
                raise error
            entered.append(profile)
            yield (root, profile)

        product.client = client
        with ExitStack() as stack, mock.patch.object(etcd.time, "sleep"):
            peer, retries = product.attach(stack, Path("/w/client/v3"), "client-off",
                                           time.monotonic() + 30 if deadline is None else deadline)
        return peer, retries, entered

    def test_the_initialization_timeout_is_retried_through_a_new_client(self):
        timeout = scale.RPCError("initialize", -32803, {"code": "timeout", "retryable": True})
        exited = RuntimeError("protocol stream closed; etcd-indexed-default: goplsd: not_ready")
        peer, retries, entered = self.attach([timeout, exited])
        self.assertEqual((peer, retries, entered), ((Path("/w/client/v3"), "client-off"), ["timeout", "not_ready"],
                                                   ["client-off"]))

    def test_other_refusals_and_the_deadline_end_the_attach(self):
        with self.assertRaises(scale.RPCError):
            self.attach([scale.RPCError("initialize", -32803, {"code": "invalid_configuration"})])
        with self.assertRaises(navigation.CandidateFailure):
            self.attach([scale.RPCError("initialize", -32803, {"code": "timeout"})], deadline=time.monotonic() - 1)

    def test_a_success_after_the_deadline_is_a_failure(self):
        late = "succeeded only after its deadline"
        with self.assertRaisesRegex(navigation.CandidateFailure, late):
            self.attach([], deadline=time.monotonic() - 1)
        product, closed = self.product(), []
        product.args.timeout = 0
        agent = SimpleNamespace(open=lambda: None, close=lambda: closed.append(True),
                                tool=lambda name, arguments: (("ok", None, {"content": []}), False))
        with mock.patch.object(etcd.overlays, "Agent", return_value=agent), \
                self.assertRaisesRegex(navigation.CandidateFailure, late):
            with product.agent(Path("/w/client/v3"), "client-off"):
                self.fail("the late frontend was used")
        self.assertEqual(closed, [True])
        with self.assertRaisesRegex(navigation.CandidateFailure, late):
            product.diagnostics(agent, [Path("/w/a.go")])

    def test_a_refused_hybrid_attach_opens_a_new_frontend(self):
        opened, closed = [], []
        codes = iter(["timeout", "not_ready", None])

        class Agent:
            def __init__(self, args, directory, env, cwd, selection):
                opened.append(self)

            def open(self):
                return next(codes)

            def close(self):
                closed.append(self)

        product = self.product()
        with mock.patch.object(etcd.overlays, "Agent", Agent), mock.patch.object(etcd.time, "sleep"):
            with product.agent(Path("/w/client/v3"), "client-off") as agent:
                self.assertIs(agent, opened[-1])
                self.assertEqual(closed, opened[:2])
        self.assertEqual((len(opened), closed), (3, opened))
        codes = iter(["workspace_load_failed"])
        with mock.patch.object(etcd.overlays, "Agent", Agent), self.assertRaises(navigation.CandidateFailure):
            with product.agent(Path("/w/client/v3"), "client-off"):
                pass
        self.assertIs(closed[-1], opened[-1])

    def test_native_diagnostics_wait_out_a_loading_backend(self):
        product = self.product()
        replies = iter([(("error", "not_ready", None), False), (("ok", None, {"content": [{"text": "clean"}]}), False)])
        agent = SimpleNamespace(tool=lambda name, arguments: next(replies))
        with mock.patch.object(etcd.time, "sleep"):
            self.assertEqual(product.diagnostics(agent, [Path("/w/a.go")]), ("clean", ["not_ready"]))
        agent = SimpleNamespace(tool=lambda name, arguments: (("closed", None, None), True))
        with self.assertRaises(navigation.CandidateFailure):
            product.diagnostics(agent, [Path("/w/a.go")])


class ScenarioStatusTest(unittest.TestCase):
    def campaign(self):
        result = {"scenarios": {}}
        campaign = etcd.Campaign(SimpleNamespace(timeout=5, go=Path("/go")), Path("/work"), FIXTURE, [], result)
        campaign.product = SimpleNamespace(scenario=None)
        return campaign, result

    def test_only_explicit_preconditions_block_a_product_scenario(self):
        cases = {
            "candidate": (navigation.CandidateFailure("wrong answer"), "FAIL"),
            "guard": (guard.EvidenceError("checkout changed"), "FAIL"),
            "fixture": (etcd.Blocked("the frozen mutation does not occur exactly once"), "BLOCKED"),
            "shared helper": (restart.Blocked("store not drained"), "BLOCKED"),
            "broken pipe": (BrokenPipeError(32, "Broken pipe"), "FAIL"),
            "status command": (subprocess.CalledProcessError(1, "goplsd status"), "FAIL"),
            "malformed reply": (AttributeError("'list' object has no attribute 'get'"), "FAIL"),
        }
        for name, (error, status) in cases.items():
            with self.subTest(case=name):
                campaign, result = self.campaign()

                def method(row):
                    raise error
                campaign.run_scenario("sibling-module", method)
                self.assertEqual(result["scenarios"]["sibling-module"]["status"], status)
                self.assertTrue(result["scenarios"]["sibling-module"]["reason"])

    def test_a_scenario_blocked_by_its_oracle_is_not_run(self):
        campaign, result = self.campaign()
        campaign.blocked["sibling-module"] = "oracle preflight: the SDK does not select the sibling module"
        campaign.run_scenario("sibling-module", lambda row: self.fail("ran"))
        self.assertEqual(result["scenarios"]["sibling-module"]["status"], "BLOCKED")

    def test_an_unaffected_check_that_errors_is_recorded_as_failed(self):
        def awaited(peer, tree, expected, same_context=None):
            raise ValueError("native location outside selected source files")
        product = SimpleNamespace(awaited=awaited)
        unaffected = etcd.Unaffected(product, {"workspace": (None, None, {}, {"contextId": "a"})})
        with self.assertRaises(navigation.CandidateFailure):
            unaffected.check("use entry removed")
        self.assertEqual(unaffected.checks[0]["status"], "FAIL")
        self.assertIn("native location", unaffected.checks[0]["reason"])
        self.assertEqual(etcd.unaffected_verdict(unaffected.checks)[0], "FAIL")

    def test_oracle_failures_block_only_their_scenarios_and_the_restart(self):
        campaign, result = self.campaign()
        campaign.trees, campaign.baselines = {}, {}
        campaign.repository, campaign.observed = Path("/repository"), {"beforeSHA256": "a"}
        campaign.external_states = mock.Mock(side_effect=guard.EvidenceError("checkout is not a directory: c"))
        campaign.membership_states = mock.Mock()
        campaign.sibling_state = mock.Mock(side_effect=etcd.Blocked("the SDK does not select the sibling module"))
        with mock.patch.object(etcd.guard, "snapshot_checkout", return_value={"sha256": "a"}):
            campaign.state_oracles()
        self.assertEqual(set(campaign.blocked), {"external-replacement", "sibling-module", "restart"})
        with mock.patch.object(etcd.guard, "snapshot_checkout", return_value={"sha256": "changed"}), \
                self.assertRaisesRegex(etcd.Blocked, "changed the prepared checkout"):
            campaign.state_oracles()

    def test_an_external_oracle_that_misses_the_replacement_is_blocked(self):
        campaign, result = self.campaign()
        campaign.trees, campaign.external, campaign.env = {"c": Path("/trees/c")}, Path("/external/api"), {}
        campaign.base, campaign.lane_queries, result["oracle"] = {"tags": []}, [], {}
        # Private gopls resolves the sentinel use in the checkout's own API module, not in the external copy.
        answers = {"kv-range-response": {"definition": [span("checkout", "api/etcdserverpb/rpc.pb.go")]},
                   "sentinel-use": {"definition": [span(etcd.EXTERNAL, "etcdserverpb/acceptance_sentinel.go")]}}
        restored = []
        campaign.lane_tree = mock.Mock(return_value=SimpleNamespace())
        with mock.patch.object(etcd, "retarget", return_value=(lambda: restored.append("go.mod"),
                                                                lambda: restored.append("probe"))), \
                mock.patch.object(etcd, "module_inputs", return_value=[]), \
                mock.patch.object(etcd, "native_preflight", return_value={}), \
                mock.patch.object(etcd, "native_answers", return_value=(answers, {})), \
                self.assertRaisesRegex(etcd.Blocked, "kv-range-response"):
            campaign.external_states()
        self.assertEqual(restored, ["go.mod", "probe"])


class StatusMappingTest(unittest.TestCase):
    def test_guard_errors_follow_the_phase(self):
        error = guard.EvidenceError("read-only check changed 1 checkout files: ['go.work.sum']")
        self.assertIsInstance(etcd.evidence_failure(error, {}), etcd.Blocked)
        self.assertIsInstance(etcd.evidence_failure(error, {"phase": "product"}), navigation.CandidateFailure)
        self.assertEqual(etcd.unexpected_status({}), "BLOCKED")
        self.assertEqual(etcd.unexpected_status({"phase": "product"}), "FAIL")

    def test_the_product_phase_turns_unexplained_errors_into_candidate_failures(self):
        for error, kind in ((RuntimeError("daemon exited before binding its socket"), navigation.CandidateFailure),
                            (subprocess.CalledProcessError(1, "goplsd project add"), navigation.CandidateFailure),
                            (etcd.Blocked("store not drained"), etcd.Blocked)):
            with self.subTest(error=error):
                result = {}
                with self.assertRaises(kind):
                    with etcd.product_phase(result):
                        raise error
                self.assertEqual(result["phase"], "product")

    def main(self, effect, product=False, resolve=None):
        with tempfile.TemporaryDirectory(prefix="etcd-main-") as directory:
            manifest, output = Path(directory) / "manifest.json", Path(directory) / "result.json"
            manifest.write_text("{}", encoding="utf-8")

            def run(args, work, result):
                if product:
                    result["phase"] = "product"
                if isinstance(effect, BaseException):
                    raise effect
                result.update(status=effect)

            argv = ["--prepared", directory, "--scope", "s", "--oracle", "o", "--output", str(output),
                    "--broker", sys.executable, "--backend", sys.executable, "--backend-manifest", str(manifest)]
            with mock.patch.object(etcd, "run", run), \
                    mock.patch.object(etcd.scale, "resolve_go", resolve or (lambda go: go)):
                code = etcd.main(argv)
            return code, json.loads(output.read_text(encoding="utf-8"))

    def test_every_error_leaves_a_result_with_its_status(self):
        cases = {
            "oracle mismatch": (etcd.Blocked("the driver's workspace oracle differs"), False, "BLOCKED"),
            "candidate": (navigation.CandidateFailure("wrong answer"), True, "FAIL"),
            "guard before the product": (guard.EvidenceError("checkout is not a directory"), False, "BLOCKED"),
            "typed before the product": (KeyError("answers"), False, "BLOCKED"),
            "malformed before the product": (AttributeError("'list' object has no attribute 'get'"), False, "BLOCKED"),
            "malformed in the product": (AttributeError("'list' object has no attribute 'get'"), True, "FAIL"),
            "lookup in the product": (IndexError("list index out of range"), True, "FAIL"),
            "reducer in the product": (StopIteration(), True, "FAIL"),
        }
        for name, (effect, product, status) in cases.items():
            with self.subTest(case=name):
                code, result = self.main(effect, product)
                self.assertEqual((code, result["status"]), (1, status))
                self.assertTrue(result["reason"])
                self.assertIn("recordedAt", result)

    def test_a_missing_toolchain_and_a_pass_are_recorded(self):
        def missing(go):
            raise FileNotFoundError("go")
        code, result = self.main("PASS", resolve=missing)
        self.assertEqual((code, result["status"], result["stage"]), (1, "BLOCKED", "preflight"))
        code, result = self.main("PASS")
        self.assertEqual((code, result["status"]), (0, "PASS"))

    def test_a_failed_write_keeps_the_earlier_result_and_says_so(self):
        def full(descriptor, *_args, **_kwargs):
            os.close(descriptor)
            raise OSError("no space left on device")

        with tempfile.TemporaryDirectory(prefix="etcd-write-") as directory:
            output, budget = Path(directory) / "result.json", Path(directory) / "budget.json"
            argv = ["--prepared", directory, "--scope", "s", "--oracle", "o", "--output", str(output),
                    "--broker", sys.executable, "--backend", sys.executable, "--backend-manifest", str(output)]
            for extra in ([], ["--calibrate", "--budget-output", str(budget)]):
                output.write_text("earlier", encoding="utf-8")
                with self.subTest(extra=extra), \
                        mock.patch.object(etcd, "run", lambda args, work, result: result.update(status="PASS")), \
                        mock.patch.object(etcd.scale, "resolve_go", lambda go: go), \
                        mock.patch("acceptance_ptah.os.fdopen", full), redirect_stderr(io.StringIO()) as stderr:
                    self.assertEqual(etcd.main(argv + extra), 1)
                    self.assertIn("no result was written for this PASS run: no space left", stderr.getvalue())
                    self.assertEqual([entry.name for entry in Path(directory).iterdir()], ["result.json"])
                    self.assertEqual(output.read_text(encoding="utf-8"), "earlier")

    def test_results_budgets_and_logs_stay_outside_the_prepared_checkout(self):
        with tempfile.TemporaryDirectory(prefix="etcd-destinations-") as directory:
            root = Path(directory)
            checkout = root / "prepared" / "repository"
            (checkout / "logs").mkdir(parents=True)
            argv = ["--prepared", str(root / "prepared"), "--scope", "s", "--oracle", "o", "--broker", sys.executable,
                    "--backend", sys.executable, "--backend-manifest", "m"]
            outside = ["--output", str(root / "prepared" / "result.json")]
            self.assertEqual(etcd.parse_args(argv + outside + ["--log-dir", str(root)]).log_dir, root)
            for extra in (["--output", str(checkout / "result.json")],
                          ["--output", str(checkout / "logs" / ".." / "result.json")],
                          [*outside, "--log-dir", str(checkout / "logs")],
                          [*outside, "--calibrate", "--budget-output", str(checkout / "budget.json")]):
                with self.subTest(extra=extra[-2:]), redirect_stderr(io.StringIO()) as stderr, \
                        self.assertRaises(SystemExit):
                    etcd.parse_args(argv + extra)
                self.assertIn("must be outside the prepared checkout", stderr.getvalue())

    def test_inputs_are_digested_before_preflight(self):
        with tempfile.TemporaryDirectory(prefix="etcd-inputs-") as directory:
            broker = Path(directory) / "broker"
            broker.write_bytes(b"candidate")
            args = SimpleNamespace(broker=broker, backend=broker, manifest=Path(directory) / "missing.json",
                                   scope=broker, oracle=broker, budget=None)
            result = {}
            etcd.record_inputs(args, result)
        self.assertEqual(result["candidateSHA256"], result["scopeSHA256"])
        self.assertEqual(result["fixtureSHA256"], scale.digest(etcd.FIXTURE))
        self.assertNotIn("backendManifestSHA256", result)
        self.assertNotIn("budgetSHA256", result)


class ModuleInputsTest(unittest.TestCase):
    def check(self, failing=None, overlay=None):
        calls = []

        def go_status(go, cwd, env, arguments, timeout):
            calls.append(arguments)
            failed = (arguments[1] == "-m") == (failing == "go list -m all") and failing is not None
            return {"arguments": arguments[:2], "exitCode": int(failed), "stderrSHA256": "",
                    "stderrHead": ["go: missing go.sum entry"] if failed else []}

        with mock.patch.object(etcd, "go_status", go_status):
            observed = etcd.module_inputs(Path("/go"), Path("/w"), {}, ["./...", "./api/..."], ["e2e"], 5,
                                          "removed use entry", overlay)
        return calls, observed

    def test_the_module_graph_and_whole_modules_load_offline_with_go_work_sum_pinned(self):
        overlay = Path("/pins/overlay.json")
        calls, observed = self.check(overlay=overlay)
        self.assertEqual([row["step"] for row in observed], ["go list -m all", "whole-module load"])
        self.assertTrue(all(f"-overlay={overlay}" in arguments for arguments in calls))
        self.assertEqual(calls[1][-3:], ["-tags=e2e", "./...", "./api/..."])
        self.assertIn("-e=false", calls[1])
        calls, _ = self.check()
        self.assertFalse(any(argument.startswith("-overlay") for arguments in calls for argument in arguments))

    def test_a_failed_step_blocks_with_the_command_named(self):
        with self.assertRaisesRegex(etcd.Blocked, "go list -m all failed offline in the removed use entry state: "
                                                  "go: missing go.sum entry"):
            self.check(failing="go list -m all")
        with self.assertRaisesRegex(etcd.Blocked, "whole-module load failed offline"):
            self.check(failing="whole-module load")

    def test_whole_modules_cover_the_root_and_nested_modules(self):
        self.assertEqual(etcd.whole_modules([".", "api", "client/v3"]), ["./...", "./api/...", "./client/v3/..."])

    def test_the_native_preflight_blocks_when_goplsd_would_refuse_the_hybrid_attach(self):
        with mock.patch.object(etcd.profiles, "prepare_native_inputs",
                               return_value={"status": "BLOCKED", "reason": "native package metadata is incomplete"}), \
                self.assertRaisesRegex(etcd.Blocked, "native whole-module preflight fails in the external"):
            etcd.native_preflight(Path("/go"), Path("/c"), ["client/v3"], {}, [], 5, "external replacement")


LANE_ROOT = FIXTURE["clientLane"]["root"]
ZAP = "cache/download/go.uber.org/zap/@v/"
# The committed workspace selects zap v1.27.0; the GOWORK=off client lane alone selects v1.17.0.
PREPARED = {ZAP + "v1.27.0.mod": b"module go.uber.org/zap\n", ZAP + "v1.27.0.info": b'{"Version":"v1.27.0"}\n',
            ZAP + "v1.27.0.zip": b"zip v1.27.0\n", ZAP + "v1.27.0.ziphash": b"h1:workspace=\n",
            ZAP + "v1.27.0.lock": b"", ZAP + "list": b"v1.27.0\n",
            "cache/download/sumdb/sum.golang.org/latest": b"checksum tree\n", "cache/vcs/0123/FETCH_HEAD": b"mirror\n",
            "go.uber.org/zap@v1.27.0/logger.go": b"package zap\n"}
LANE_DOWNLOADS = {ZAP + "v1.17.0.mod": b"module go.uber.org/zap\n", ZAP + "v1.17.0.info": b'{"Version":"v1.17.0"}\n',
                  ZAP + "v1.17.0.zip": b"zip v1.17.0\n", "go.uber.org/zap@v1.17.0/logger.go": b"package zap // old\n"}
ADDED = {"go.uber.org/zap@v1.17.0": {"mod": len(LANE_DOWNLOADS[ZAP + "v1.17.0.mod"]),
                                     "zip": len(LANE_DOWNLOADS[ZAP + "v1.17.0.zip"])}}
ONLINE_LANE = dict(etcd.ONLINE, GOWORK="off", GOVCS="*:off")


def write_bytes(root, files):
    for name, content in files.items():
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_bytes(content)


def prepared_cache(root):
    """Model the extracted module's Unix modes separately from writable download metadata."""
    write_bytes(root, PREPARED)
    if os.name == "nt":
        # Windows read-only attributes also prevent deleting the union's hard links.
        return root, lambda: None
    module = root / "go.uber.org/zap@v1.27.0"
    (module / "logger.go").chmod(0o444)
    module.chmod(0o555)
    return root, lambda: module.chmod(0o755)


def tree_state(root):
    """Paths, modes, modification times and bytes; link counts change when the union links a file."""
    state = {}
    for item in sorted(root.rglob("*")):
        info = item.lstat()
        state[item.relative_to(root).as_posix()] = (info.st_mode, info.st_mtime_ns,
                                                    item.read_bytes() if item.is_file() else None)
    return state


def offline_env(cache):
    """The offline campaign settings over cache, with exemptions that the online fill must drop."""
    return {"GOMODCACHE": str(cache), "GOPROXY": "off", "GOSUMDB": "off", "GOVCS": "*:off",
            "GOFLAGS": "-mod=readonly", "GOTOOLCHAIN": "local", "GOPRIVATE": "go.etcd.io", "GONOSUMDB": "go.etcd.io",
            "GONOPROXY": "go.etcd.io", "GOINSECURE": "go.etcd.io"}


class FakeGo:
    """Answers the driver's Go commands over the module cache that GOMODCACHE names.

    Through a proxy a command downloads its files under a temporary name that
    it renames and leaves the extracted module read-only, as Go does; the side
    effect runs once, after the first download. Offline, the GOWORK=off lane
    fails as Go does while the cache lacks the go.mod it selects.
    """

    def __init__(self, network=True, side_effect=None):
        self.network, self.side_effect, self.commands = network, side_effect, []

    @staticmethod
    def scale_run(*argv, cwd=None, env=None, timeout=None):
        return {"version": "go version go1.27.4 linux/amd64", "env": "/sdk"}[argv[1]]

    def run(self, argv, cwd=None, env=None, **_):
        command = [str(item) for item in argv[1:]]
        self.commands.append((command, Path(cwd), env))
        if command[:2] == ["env", "-json"]:
            return subprocess.CompletedProcess(argv, 0, json.dumps({key: env.get(key, "") for key in command[2:]}), "")
        cache = Path(env["GOMODCACHE"])
        if env["GOPROXY"] != "off":
            return self.download(argv, cache)
        if env["GOWORK"] == "off" and not (cache / ZAP / "v1.17.0.mod").is_file():
            return subprocess.CompletedProcess(argv, 1, "", "go: go.uber.org/zap@v1.17.0: module lookup disabled by "
                                                            "GOPROXY=off\n")
        return subprocess.CompletedProcess(argv, 0, "", "")

    def download(self, argv, cache):
        if not self.network:
            failure = ('go: go.uber.org/zap@v1.17.0: Get "https://proxy.golang.org/go.uber.org/zap/@v/v1.17.0.mod": '
                       'dial tcp: lookup proxy.golang.org: no such host\n')
            return subprocess.CompletedProcess(argv, 1, "", failure)
        extracted = set()
        for name, content in LANE_DOWNLOADS.items():
            if (cache / name).exists():
                continue
            (cache / name).parent.mkdir(parents=True, exist_ok=True)
            (cache / (name + ".tmp")).write_bytes(content)
            os.replace(cache / (name + ".tmp"), cache / name)
            if os.name != "nt" and not name.startswith("cache/"):
                (cache / name).chmod(0o444)
                extracted.add((cache / name).parent)
        for directory in extracted:
            directory.chmod(0o555)
        effect, self.side_effect = self.side_effect, None
        failure = effect(cache) if effect else None
        return subprocess.CompletedProcess(argv, int(bool(failure)), "", failure or "")

    def online(self):
        return [(command, cwd, env) for command, cwd, env in self.commands if env["GOPROXY"] != "off"]

    @contextmanager
    def installed(self):
        with mock.patch.object(etcd.subprocess, "run", self.run), mock.patch.object(etcd.scale, "run", self.scale_run):
            yield self


class UnionModuleCacheTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="etcd-union-")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        self.prepared, restore = prepared_cache(self.root / "profile")
        self.addCleanup(restore)
        self.state = tree_state(self.prepared)
        self.union = self.root / "union"

    def fill(self, union, side_effect=None):
        go = FakeGo(side_effect=side_effect)
        with go.installed():
            return go, etcd.fill_client_lane(Path("/go/bin/go"), self.root / "client/v3", offline_env(union),
                                             self.prepared, ["e2e"], 5, {})

    def test_module_files_are_linked_and_download_metadata_copied(self):
        for name, linked in {"go.uber.org/zap@v1.27.0/logger.go": True, ZAP + "v1.27.0.zip": True,
                             ZAP + "v1.27.0.ziphash": False, ZAP + "v1.27.0.mod": False, ZAP + "list": False,
                             ZAP + "v1.27.0.lock": False, "cache/lock": False}.items():
            self.assertEqual(etcd.linkable(Path(name)), linked, name)
        self.assertEqual(etcd.union_module_cache(self.prepared, self.union), {"linked": 2, "copied": 0, "metadata": 5})
        for name in ("go.uber.org/zap@v1.27.0/logger.go", ZAP + "v1.27.0.zip"):
            self.assertTrue((self.union / name).samefile(self.prepared / name), name)
        # Go may rewrite these in place, so they are the union's own files.
        for name in ("v1.27.0.mod", "v1.27.0.info", "v1.27.0.ziphash", "v1.27.0.lock", "list"):
            self.assertEqual((self.union / ZAP / name).read_bytes(), (self.prepared / ZAP / name).read_bytes())
            self.assertFalse((self.union / ZAP / name).samefile(self.prepared / ZAP / name), name)
        self.assertFalse((self.union / "cache/vcs").exists() or (self.union / "cache/download/sumdb").exists())
        with mock.patch.object(etcd.os, "link", side_effect=OSError(18, "Invalid cross-device link")):
            counts = etcd.union_module_cache(self.prepared, self.root / "copied")
        self.assertEqual(counts, {"linked": 0, "copied": 2, "metadata": 5})
        self.assertFalse((self.root / "copied" / ZAP / "v1.27.0.zip").samefile(self.prepared / ZAP / "v1.27.0.zip"))
        self.assertEqual(tree_state(self.prepared), self.state)

    @unittest.skipUnless(os.name == "posix", "creates a symbolic link")
    def test_links_and_interrupted_downloads_are_blocked(self):
        linked, partial = self.root / "linked", self.root / "partial"
        write_bytes(linked, {"example.com/a@v1.0.0/a.go": b"package a\n"})
        (linked / "example.com/b.go").symlink_to(linked / "example.com/a@v1.0.0/a.go")
        write_bytes(partial, {"cache/download/example.com/a/@v/v1.0.0.partial": b""})
        for cache, entry in ((linked, "example.com/b.go"), (partial, "cache/download/example.com/a/@v/v1.0.0.partial")):
            with self.subTest(entry), self.assertRaisesRegex(etcd.Blocked, f"linked or interrupted entry: {entry}"):
                etcd.union_module_cache(cache, self.root / f"union-{cache.name}")

    def test_a_fill_that_rewrites_metadata_changes_only_the_union(self):
        ziphash, versions = ZAP + "v1.27.0.ziphash", ZAP + "list"

        def rewrite(cache):
            # checkMod truncates and rewrites a damaged hash in place; Go edits the version list in place.
            with (cache / ziphash).open("r+b") as record:
                record.truncate(0)
                record.write(b"h1:repaired=\n")
            with (cache / versions).open("ab") as listed:
                listed.write(b"v1.17.0\n")

        record = {}
        with etcd.module_cache(self.prepared, self.union, record) as union:
            go, fill = self.fill(union, rewrite)
            self.assertEqual(((union / ziphash).read_bytes(), (union / versions).read_bytes()),
                             (b"h1:repaired=\n", b"v1.27.0\nv1.17.0\n"))
            self.assertEqual(tree_state(self.prepared), self.state)
            # Only the proxy and the checksum database, readonly, the local toolchain and no exemption.
            self.assertEqual(len(go.commands), 3)
            for _, _, env in go.commands:
                self.assertEqual({key: env.get(key) for key in ONLINE_LANE}, ONLINE_LANE)
                self.assertFalse(set(etcd.EXEMPTIONS) & env.keys())
            self.assertEqual(fill["environment"], {key: ONLINE_LANE.get(key, "") for key in etcd.FILL_SETTINGS})
            self.assertEqual(fill["added"], {"modules": ADDED, "files": 4,
                                             "bytes": sum(map(len, LANE_DOWNLOADS.values()))})
            self.assertEqual(fill["inventory"], etcd.cache_inventory(union))
            self.assertNotEqual(fill["inventory"], record["prepared"]["before"])
            if os.name != "nt":
                self.assertFalse((union / "go.uber.org/zap@v1.17.0").stat().st_mode & 0o200)
        # The union, read-only extracted module included, is gone, and no prepared file changed its mode.
        self.assertFalse(self.union.exists())
        self.assertNotIn("cleanup", record)
        self.assertEqual(record["prepared"]["after"], record["prepared"]["before"])
        self.assertEqual(record["union"], {"linked": 2, "copied": 0, "metadata": 5})
        self.assertEqual(tree_state(self.prepared), self.state)

    def test_a_write_through_a_link_blocks_the_fill_and_trips_the_guard(self):
        name = ZAP + "v1.27.0.zip"

        def append(cache):
            with (cache / name).open("ab") as linked:
                linked.write(b"changed\n")

        with self.assertRaisesRegex(guard.EvidenceError, rf"the prepared module cache changed: \['{name}'\]"):
            with etcd.module_cache(self.prepared, self.union, {}) as union, \
                    self.assertRaisesRegex(etcd.Blocked, f"fill changed the prepared module cache: {name}"):
                self.fill(union, append)
        self.assertFalse(self.union.exists())

    @unittest.skipIf(os.name == "nt", "Windows reports the creation time, not the change time")
    def test_an_overwrite_that_sets_the_modification_time_back_is_noticed(self):
        name = "go.uber.org/zap@v1.27.0/logger.go"
        path = self.prepared / name
        with self.assertRaisesRegex(guard.EvidenceError, rf"the prepared module cache changed: \['{name}'\]"):
            with etcd.module_cache(self.prepared, self.union, {}):
                info = path.stat()
                path.chmod(0o644)
                path.write_bytes(b"package bad\n")
                path.chmod(0o444)
                # A file system with coarse timestamps may need more than one try to move the change time.
                while path.stat().st_ctime_ns == info.st_ctime_ns:
                    os.utime(path, ns=(info.st_atime_ns, info.st_mtime_ns))
                os.utime(path, ns=(info.st_atime_ns, info.st_mtime_ns))
                after = path.stat()
                self.assertEqual((after.st_size, after.st_mode, after.st_ino, after.st_mtime_ns),
                                 (info.st_size, info.st_mode, info.st_ino, info.st_mtime_ns))
        self.assertFalse(self.union.exists())

    def test_module_paths_are_unescaped(self):
        added = {"cache/download/github.com/!burnt!sushi/toml/@v/v1.4.0.zip": 7,
                 "cache/download/github.com/!burnt!sushi/toml/@v/v1.4.0.info": 3,
                 "cache/download/sumdb/sum.golang.org/lookup/x@v1.0.0": 9}
        self.assertEqual(etcd.added_modules(added), {"github.com/BurntSushi/toml@v1.4.0": {"zip": 7}})


class Stop(Exception):
    """Ends a run at its first oracle tree, once the module inputs are settled."""


class ModulePreparationTest(unittest.TestCase):
    """bind over an owned prepared source with a fake go, up to the first oracle tree."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="etcd-prepare-")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        self.prepared, restore = prepared_cache(self.root / "profile")
        self.addCleanup(restore)
        self.state = tree_state(self.prepared)
        source = self.root / "prepared"
        self.repository = source / "repository"
        write(self.repository, {"go.mod": "module go.etcd.io/etcd/v3\n\ngo 1.24\n", "go.work": "go 1.24\n",
                                f"{LANE_ROOT}/go.mod": "module go.etcd.io/etcd/client/v3\n\ngo 1.24\n"})
        scale.dump(source / "source.json", {"corpus": "etcd", "revision": FIXTURE["revision"]})
        self.scope, self.oracle = self.root / "scope.json", self.root / "oracle.json"
        scale.dump(self.scope, {"profileID": FIXTURE["workspaceProfile"], "target": "linux/amd64",
                                "moduleMode": "readonly", "cgo": False, "tags": ["e2e"], "indexTests": True,
                                "moduleCache": str(self.prepared),
                                "original": {"roots": {"checkout": str(self.repository)},
                                             "workspace": str(self.repository / "go.work"), "patterns": ["./..."]}})
        self.checkout = guard.snapshot_checkout(self.repository)["sha256"]
        scale.dump(self.oracle, {"tools": {}, "checkouts": {"source": {"afterSHA256": self.checkout}}})
        self.broker = self.root / "goplsd"
        self.broker.write_bytes(b"candidate")
        self.trees = []

    def arguments(self, calibrate=False):
        return SimpleNamespace(prepared=self.root / "prepared", scope=self.scope, oracle=self.oracle,
                               go=Path("/go/bin/go"), timeout=5, calibrate=calibrate, broker=self.broker,
                               backend=self.broker, manifest=self.broker, budget=None)

    def work(self):
        work = self.root / f"work-{len(list(self.root.glob('work-*')))}"
        work.mkdir()
        return work

    def build_tree(self, args, base, fixed, env, work, label, *rest, **options):
        self.trees.append((label, base["moduleCache"], str(fixed["modcache"]), env["GOMODCACHE"]))
        raise Stop(label)

    @contextmanager
    def installed(self, go):
        with go.installed(), mock.patch.object(etcd.runtime, "observed_system", return_value={}), \
                mock.patch.object(etcd.restart, "verify_inputs", return_value=(None, [])), \
                mock.patch.object(etcd.oracle, "read_campaign_queries", return_value=(None, [])), \
                mock.patch.object(etcd.oracle, "verify_prepared_checkout"), \
                mock.patch.object(etcd.oracle, "query_point"), mock.patch.object(etcd, "build_tree", self.build_tree):
            yield

    def run_driver(self, calibrate=False, **fake):
        go, result, work = FakeGo(**fake), {"scenarios": {}}, self.work()
        with self.installed(go), self.assertRaises((Stop, etcd.Blocked)) as raised:
            etcd.run(self.arguments(calibrate), work, result)
        # The run's stack is closed: the union is gone and the prepared cache is as before.
        self.assertFalse((work / "modcache").exists())
        self.assertEqual(tree_state(self.prepared), self.state)
        return go, result, work / "modcache", raised.exception

    def test_the_lane_fill_runs_online_before_the_offline_gate_in_both_modes(self):
        lane = self.repository / LANE_ROOT
        gate = [arguments for _, arguments in etcd.input_steps(["./..."], ["e2e"])]
        for calibrate in (False, True):
            with self.subTest(calibrate=calibrate):
                self.trees.clear()
                go, result, union, raised = self.run_driver(calibrate)
                self.assertIsInstance(raised, Stop)
                self.assertEqual([env["GOPROXY"] for _, _, env in go.commands],
                                 [ONLINE_LANE["GOPROXY"]] * 3 + ["off"] * 4)
                self.assertEqual([command for command, _, _ in go.online()],
                                 [["env", "-json", *etcd.FILL_SETTINGS], *gate])
                for _, cwd, env in go.online():
                    self.assertEqual(cwd, lane)
                    self.assertEqual({key: env.get(key) for key in ONLINE_LANE}, ONLINE_LANE)
                    self.assertFalse(set(etcd.EXEMPTIONS) & env.keys())
                offline = go.commands[3:]
                self.assertEqual([(cwd, command[:2]) for command, cwd, _ in offline],
                                 [(self.repository, ["list", "-m"]), (self.repository, ["list", "-deps"]),
                                  (lane, ["list", "-m"]), (lane, ["list", "-deps"])])
                self.assertEqual([command for command, _, _ in offline[2:]], gate)
                self.assertEqual({env["GOMODCACHE"] for _, _, env in go.commands}, {str(union)})
                record = result["moduleCache"]
                self.assertEqual(record["union"], {"linked": 2, "copied": 0, "metadata": 5})
                self.assertEqual(record["prepared"]["after"], record["prepared"]["before"])
                fill = record["fill"]
                self.assertEqual((fill["lane"], fill["online"], fill["checkoutSHA256"]),
                                 (LANE_ROOT, True, self.checkout))
                self.assertEqual([(row["step"], row["exitCode"]) for row in fill["commands"]],
                                 [("go list -m all", 0), ("whole-module load", 0)])
                self.assertEqual(fill["commands"][0]["command"], "go list -m -json -e=false -mod=readonly all")
                self.assertEqual(fill["added"]["modules"], ADDED)
                self.assertEqual([row["exitCode"] for rows in result["moduleInputs"].values() for row in rows],
                                 [0] * 4)
                # The first oracle tree reads the union through its environment, its fixed roots and its base.
                self.assertEqual(self.trees, [("workspace", str(union), str(union), str(union))])

    def test_a_failed_fill_blocks_before_the_offline_gate(self):
        go, result, _, raised = self.run_driver(network=False)
        self.assertIsInstance(raised, etcd.Blocked)
        self.assertRegex(str(raised), r"^the online client-lane fill failed: go list -m all: go: "
                                      r"go.uber.org/zap@v1.17.0: Get .*no such host")
        self.assertEqual(result["stage"], "client lane fill")
        self.assertNotIn("moduleInputs", result)
        self.assertEqual([command[:2] for command, _, _ in go.commands], [["env", "-json"], ["list", "-m"]])
        self.assertEqual([(row["step"], row["exitCode"]) for row in result["moduleCache"]["fill"]["commands"]],
                         [("go list -m all", 1)])
        self.assertEqual(self.trees, [])

    def test_the_state_oracles_and_the_daemon_read_the_union(self):
        result, work, seen = {"scenarios": {}}, self.work(), {}
        campaign = etcd.Campaign(self.arguments(), work, FIXTURE, etcd.check_catalog(FIXTURE), result)
        union = work / "modcache"

        @contextmanager
        def owned_runtime():
            (self.root / "runtime").mkdir()
            yield self.root / "runtime"

        @contextmanager
        def lifetime(args, directory, env, store, label):
            seen["daemon"] = env
            yield SimpleNamespace(pid=0), SimpleNamespace(record=dict)

        def control(args, directory, env, *command):
            seen["config"] = json.loads(Path(command[-1]).read_text(encoding="utf-8"))
            return {}

        def run_scenario(name, method, row=None):
            result["scenarios"][name] = {"status": "BLOCKED", "reason": "not run"}

        with ExitStack() as stack, self.installed(FakeGo()):
            with self.assertRaises(Stop):
                campaign.bind(stack)
            self.assertEqual((campaign.env["GOMODCACHE"], campaign.fixed["modcache"], campaign.base["moduleCache"]),
                             (str(union), union, str(union)))
            # The state oracles and their module inputs build their environments from these.
            self.assertEqual(campaign.offline(None, "external")["GOMODCACHE"], str(union))
            campaign.run_scenario = run_scenario
            with mock.patch.object(etcd.restart, "owned_runtime", owned_runtime), \
                    mock.patch.object(etcd, "lifetime", lifetime), \
                    mock.patch.object(etcd.scale_request_path, "control", control), \
                    mock.patch.object(etcd.runtime, "metrics", return_value={}):
                campaign.run_product()
        self.assertEqual(seen["daemon"]["GOMODCACHE"], str(union))
        self.assertIs(campaign.product.env, seen["daemon"])
        self.assertEqual({name: profile["env"]["GOMODCACHE"] for name, profile in seen["config"]["profiles"].items()},
                         {etcd.WORKSPACE_PROFILE: str(union), etcd.LANE_PROFILE: str(union)})
        self.assertNotIn(str(self.prepared), json.dumps(seen["config"]))
        self.assertFalse(union.exists())
        self.assertEqual(tree_state(self.prepared), self.state)


class WorktreeCleanupTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="etcd-trees-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve() / "trees"
        self.calls, self.listed, self.keep, self.fail_add, self.fail_remove = [], "", False, set(), set()

    def git(self, repository, *args, env):
        self.calls.append(args[:2])
        if args[:2] == ("worktree", "add"):
            root = Path(args[4])
            root.mkdir()
            (root / "file.go").write_text("package a\n")
            if root.name in self.fail_add:
                raise subprocess.CalledProcessError(128, "git worktree add")
        elif args[:2] == ("worktree", "remove"):
            root = Path(args[-1])
            if args.count("--force") == 2:
                self.assertFalse(root.exists())
                self.listed = self.listed if self.keep else ""
            elif root.name in self.fail_remove:
                raise subprocess.CalledProcessError(128, "git worktree remove")
            else:
                shutil.rmtree(root)
        if args[:2] == ("worktree", "list"):
            self.assertIn("-z", args)
            return self.listed
        return ""

    def enter(self, body=None):
        problems = []
        with mock.patch.object(etcd.scale, "git", self.git):
            with etcd.worktrees(Path("/repository"), "0" * 40, self.work, ("c", "w", "s"), {}, problems) as trees:
                self.assertEqual(list(trees), ["c", "w", "s"])
                if body:
                    body()
        return problems

    def test_a_failed_remove_is_recorded_and_its_entry_removed_after_deletion(self):
        self.fail_remove = {"w"}
        self.listed = f"worktree /repository\0\0worktree {self.work / 'w'}\0\0worktree /elsewhere/w\0prunable\0\0"
        problems = self.enter()
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove w failed", problems[0])
        self.assertEqual(self.calls[-3:], [("worktree", "list"), ("worktree", "remove"), ("worktree", "list")])
        self.assertEqual(list(self.work.iterdir()), [])

    def test_cleanup_runs_after_a_partial_add_and_a_failing_body(self):
        self.fail_add = {"w"}
        with self.assertRaises(subprocess.CalledProcessError):
            self.enter()
        self.assertNotIn(("worktree", "prune"), self.calls)
        self.assertEqual(list(self.work.iterdir()), [])
        self.fail_add = set()
        self.calls.clear()
        self.work.rmdir()

        def fail():
            raise navigation.CandidateFailure("wrong answer")
        with self.assertRaises(navigation.CandidateFailure):
            self.enter(fail)
        self.assertEqual(self.calls.count(("worktree", "remove")), 3)

    def test_only_entries_under_the_work_directory_are_owned(self):
        roots = [self.work, self.work / "c", self.work.with_name("trees-other") / "c"]
        self.listed = "".join(f"worktree {root.as_posix()}\0HEAD {'0' * 40}\0\0" for root in roots)
        with mock.patch.object(etcd.scale, "git", self.git):
            self.assertEqual(etcd.registered_worktrees(Path("/repository"), self.work, {}), [roots[1].as_posix()])

    def test_entries_left_after_the_cleanup_are_recorded(self):
        self.keep = True
        self.listed = f"worktree /repository\0HEAD {'0' * 40}\0\0worktree {self.work / 'c'}\0prunable\0\0"
        self.assertEqual(self.enter(), ["1 worktree entries remain after the cleanup"])


class FilesystemTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name).resolve()
        self.repository = self.root / "repository"
        write(self.repository, {
            "api/go.mod": "module go.etcd.io/etcd/api/v3\n\ngo 1.21\n",
            "api/etcdserverpb/rpc.pb.go": "package etcdserverpb\n\ntype RangeResponse struct{}\n",
            "client/v3/go.mod": ("module go.etcd.io/etcd/client/v3\n\ngo 1.21\n\n"
                                 "require go.etcd.io/etcd/api/v3 v3.6.0\n\n"
                                 "replace go.etcd.io/etcd/api/v3 => ../../api\n"),
            "client/v3/kv.go": ("package clientv3\n\nimport pb \"go.etcd.io/etcd/api/v3/etcdserverpb\"\n\n"
                                "var resp *pb.RangeResponse\n"),
        })

    def tearDown(self):
        self.directory.cleanup()

    def test_replace_once_requires_one_occurrence(self):
        path = self.repository / "client/v3/go.mod"
        original = etcd.replace_once(path, "=> ../../api", "=> /elsewhere")
        self.assertIn(b"=> /elsewhere", path.read_bytes())
        path.write_bytes(original)
        for before in ("missing", "\n"):
            with self.subTest(before), self.assertRaises(etcd.Blocked):
                etcd.replace_once(path, before, "x")
        self.assertEqual(path.read_bytes(), original)

    def test_external_copy_retarget_and_source_edit_restore_every_byte(self):
        external = etcd.external_copy(self.repository, FIXTURE, self.root / "external" / "api")
        sentinel = external / FIXTURE["externalReplacement"]["sentinel"]["file"]
        self.assertIn("AcceptanceSentinel243", sentinel.read_text(encoding="utf-8"))
        before = (self.repository / "client/v3/go.mod").read_bytes()
        restore_replacement, restore_probe = etcd.retarget(self.repository, FIXTURE, external)
        self.assertIn(f"go.etcd.io/etcd/api/v3 => {external}", (self.repository / "client/v3/go.mod").read_text())
        probe = self.repository / FIXTURE["externalReplacement"]["probe"]["file"]
        self.assertTrue(probe.is_file())
        with self.assertRaises(etcd.Blocked):
            etcd.retarget(self.repository, FIXTURE, external)
        path, original = etcd.sentinel_edit(external, FIXTURE)
        self.assertEqual(path.read_text().count("\n"), original.decode().count("\n") + 1)
        path.write_bytes(original)
        restore_replacement()
        restore_probe()
        self.assertEqual((self.repository / "client/v3/go.mod").read_bytes(), before)
        self.assertFalse(probe.exists())

    def test_break_workspace_repairs_modules_and_checksums(self):
        write(self.repository, {"go.work.sum": "example.test/x v1.0.0 h1:abc=\n"})
        for key, change in (("unavailable", {"module": "api"}), ("checksums", {"file": "go.work.sum"})):
            with self.subTest(key):
                before = etcd.guard.snapshot_checkout(self.repository)["sha256"]
                repair = etcd.break_workspace(self.repository, key, change)
                self.assertNotEqual(etcd.guard.snapshot_checkout(self.repository)["sha256"], before)
                repair()
                self.assertEqual(etcd.guard.snapshot_checkout(self.repository)["sha256"], before)
        with self.assertRaises(etcd.Blocked):
            etcd.break_workspace(self.repository, "checksums", {"file": "missing.sum"})

    def test_checksum_overlay_pins_current_bytes(self):
        sums = self.repository / "go.work.sum"
        sums.write_bytes(b"")
        overlay = etcd.checksum_overlay(self.root / "overlay", sums)
        replacement = json.loads(overlay.read_text())["Replace"]
        self.assertEqual(list(replacement), [str(sums)])
        self.assertEqual(Path(replacement[str(sums)]).read_bytes(), b"")


@unittest.skipIf(GO is None, "go is not installed")
class GoWorkspaceTest(unittest.TestCase):
    """The SDK behavior the frozen etcd mutations rely on, on an owned etcd-shaped workspace."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name).resolve()
        self.work = self.root / "w"
        replace = "replace go.etcd.io/etcd/api/v3 => {}\n"
        write(self.work, {
            "go.work": "go 1.21\n\nuse (\n\t.\n\t./api\n\t./client/v3\n\t./server\n)\n",
            "go.mod": "module go.etcd.io/etcd/v3\n\ngo 1.21\n",
            "doc.go": "package etcd\n",
            "api/go.mod": "module go.etcd.io/etcd/api/v3\n\ngo 1.21\n",
            "api/etcdserverpb/rpc.pb.go": "package etcdserverpb\n\ntype RangeResponse struct{}\n",
            "client/v3/go.mod": ("module go.etcd.io/etcd/client/v3\n\ngo 1.21\n\n"
                                 "require go.etcd.io/etcd/api/v3 v3.6.0\n\n" + replace.format("../../api")),
            "client/v3/kv.go": ("package clientv3\n\nimport pb \"go.etcd.io/etcd/api/v3/etcdserverpb\"\n\n"
                                "var resp *pb.RangeResponse\n"),
            "server/go.mod": ("module go.etcd.io/etcd/server/v3\n\ngo 1.21\n\n"
                              "require go.etcd.io/etcd/api/v3 v3.6.0\n\n" + replace.format("../api")),
            "server/key.go": ("package server\n\nimport pb \"go.etcd.io/etcd/api/v3/etcdserverpb\"\n\n"
                              "func Range(r *pb.RangeResponse) {}\n"),
        })
        (self.root / "home").mkdir()
        self.env = dict(scale.environment(self.root, Path(GO), offline=True), GOFLAGS="-mod=readonly")

    def tearDown(self):
        self.directory.cleanup()

    def go(self, cwd, *arguments, gowork=None):
        env = dict(self.env, GOWORK=str(gowork) if gowork else "off")
        return subprocess.run([GO, *arguments], cwd=cwd, env=env, capture_output=True, text=True, timeout=120,
                              check=False)

    def test_removed_use_entry_stays_reachable_through_module_replacements(self):
        work = self.work / "go.work"
        original = etcd.replace_once(work, "\t./api\n", "")
        try:
            modules = etcd.listed_main_modules(GO, self.work, dict(self.env, GOWORK=str(work)), 120)
            self.assertNotIn(str(self.work / "api"), modules)
            self.assertEqual(len(modules), 3)
            built = self.go(self.work, "list", "-deps", "./client/v3/...", "./server/...", gowork=work)
            self.assertEqual(built.returncode, 0, built.stderr)
            self.assertIn("go.etcd.io/etcd/api/v3/etcdserverpb", built.stdout)
        finally:
            work.write_bytes(original)
        self.assertEqual(len(etcd.listed_main_modules(GO, self.work, dict(self.env, GOWORK=str(work)), 120)), 4)

    def test_missing_test_import_blocks_the_whole_module_load(self):
        module = self.work / "server"
        (module / "missing_test.go").write_text('package server\n\nimport _ "example.test/missing/pkg"\n', encoding="utf-8")
        env = dict(self.env, GOWORK=str(self.work / "go.work"))
        patterns = etcd.whole_modules([".", "api", "client/v3", "server"])
        with self.assertRaisesRegex(etcd.Blocked, "whole-module load failed offline"):
            etcd.module_inputs(GO, self.work, env, patterns, [], 120, "missing test dependency")

    def test_module_inputs_pass_offline_and_block_a_missing_requirement(self):
        work = self.work / "go.work"
        overlay = etcd.checksum_overlay(self.root / "pins", self.work / "go.work.sum")
        env = dict(self.env, GOWORK=str(work))
        patterns = etcd.whole_modules([".", "api", "client/v3", "server"])
        observed = etcd.module_inputs(GO, self.work, env, patterns, [], 120, "owned workspace", overlay)
        self.assertEqual([row["exitCode"] for row in observed], [0, 0])
        self.assertFalse((self.work / "go.work.sum").exists())
        go_mod = self.work / "server/go.mod"
        go_mod.write_text(go_mod.read_text(encoding="utf-8") + "\nrequire example.test/missing v1.0.0\n",
                          encoding="utf-8")
        with self.assertRaisesRegex(etcd.Blocked, "go list -m all failed offline in the owned workspace state"):
            etcd.module_inputs(GO, self.work, env, patterns, [], 120, "owned workspace", overlay)

    def test_external_replacement_switches_the_nested_lane_and_back(self):
        fixture = copy.deepcopy(FIXTURE)
        external = etcd.external_copy(self.work, fixture, self.root / "external" / "api")
        restore_replacement, restore_probe = etcd.retarget(self.work, fixture, external)
        try:
            built = self.go(self.work / "client/v3", "vet", "./...")
            self.assertEqual(built.returncode, 0, built.stderr)
            restore_replacement()
            broken = self.go(self.work / "client/v3", "vet", "./...")
            self.assertNotEqual(broken.returncode, 0)
            self.assertIn("AcceptanceSentinel243", broken.stderr)
        finally:
            restore_replacement()
            restore_probe()
        self.assertEqual(self.go(self.work / "client/v3", "vet", "./...").returncode, 0)

    def test_hidden_module_and_sibling_module_change_workspace_loading(self):
        work = self.work / "go.work"
        repair = etcd.break_workspace(self.work, "unavailable", {"module": "server"})
        try:
            status = etcd.go_status(GO, self.work, dict(self.env, GOWORK=str(work)), ["list", "-m", "-json"], 120)
        finally:
            repair()
        self.assertNotEqual(status["exitCode"], 0)
        sibling = self.root / "s"
        shutil.copytree(self.work, sibling)
        line = etcd.sibling_use(self.work, sibling, "api")
        self.assertEqual(line, "\t../s/api\n")
        original = etcd.replace_once(work, "\t./api\n", line)
        try:
            modules = etcd.listed_main_modules(GO, self.work, dict(self.env, GOWORK=str(work)), 120)
        finally:
            work.write_bytes(original)
        self.assertIn(str((sibling / "api").resolve()), modules)


@unittest.skipIf(GIT is None, "git is not installed")
class WorktreeTest(unittest.TestCase):
    @staticmethod
    def repository(root):
        """Commit one file in an owned repository; return it, its revision and the Git environment."""
        repository = root / "repository"
        write(repository, {"a.go": "package a\n"})
        env = dict(etcd.git_environment(), GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.test",
                   GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.test")
        scale.git(repository, "init", "--quiet", env=env)
        scale.git(repository, "add", "a.go", env=env)
        scale.git(repository, "commit", "--quiet", "-m", "base", env=env)
        return repository, scale.git(repository, "rev-parse", "HEAD", env=env), env

    def test_worktrees_are_removed_with_their_entries(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            repository, revision, env = self.repository(root)
            before = etcd.guard.snapshot_checkout(repository)["sha256"]
            problems = []
            with etcd.worktrees(repository, revision, root / "trees", ("c", "w"), env, problems) as trees:
                self.assertEqual(set(trees), {"c", "w"})
                for tree in trees.values():
                    self.assertEqual(etcd.guard.snapshot_checkout(tree)["sha256"], before)
            self.assertFalse(any((root / "trees").iterdir()))
            self.assertEqual(problems, [])
            listed = scale.git(repository, "worktree", "list", "--porcelain", env=env)
            self.assertEqual(listed.count("worktree "), 1)

    @unittest.skipIf(os.name == "nt", "Windows does not permit newlines in directory names")
    def test_cleanup_retries_the_exact_locked_path_with_a_newline(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            repository, revision, env = self.repository(root)
            problems = []
            with etcd.worktrees(repository, revision, root / "two\nlines", ("c",), env, problems) as trees:
                scale.git(repository, "worktree", "lock", str(trees["c"]), env=env)
            self.assertEqual(len(problems), 1)
            self.assertIn("git worktree remove c failed", problems[0])
            listed = scale.git(repository, "worktree", "list", "--porcelain", "-z", env=env)
            self.assertEqual([field for field in listed.split("\0") if field.startswith("worktree ")],
                             [f"worktree {repository.as_posix()}"])

    def test_cleanup_removes_its_own_broken_entries_and_keeps_foreign_ones(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            repository, revision, env = self.repository(root)
            foreign, problems = root / "foreign", []
            scale.git(repository, "worktree", "add", "--quiet", "--detach", str(foreign), revision, env=env)
            # Its directory is missing now, as on an unmounted volume.
            foreign.rename(root / "unmounted")
            with etcd.worktrees(repository, revision, root / "trees", ("c", "w"), env, problems) as trees:
                scale.git(repository, "worktree", "lock", str(trees["c"]), env=env)
                shutil.rmtree(trees["w"])
            listed = scale.git(repository, "worktree", "list", "--porcelain", env=env)
            self.assertIn(f"worktree {foreign.as_posix()}\n", listed)
            self.assertEqual(listed.count("worktree "), 2)
            self.assertEqual(len(problems), 1)
            self.assertIn("git worktree remove c failed", problems[0])


class MainTest(unittest.TestCase):
    @unittest.skipIf(GO is None, "go is not installed")
    def test_missing_prepared_source_is_blocked_with_a_written_result(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            manifest = root / "manifest.json"
            manifest.write_text("{}", encoding="utf-8")
            output = root / "result.json"
            argv = ["--prepared", str(root / "missing"), "--scope", str(root / "scope.json"),
                    "--oracle", str(root / "oracle.json"), "--output", str(output), "--broker", sys.executable,
                    "--backend", sys.executable, "--backend-manifest", str(manifest), "--go", GO]
            self.assertEqual(etcd.main(argv), 1)
            result = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual((result["status"], result["stage"]), ("BLOCKED", "preflight"))
            self.assertNotIn("criteria", result)


if __name__ == "__main__":
    unittest.main()
