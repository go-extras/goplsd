"""Regressions for the etcd nested-root, go.work and local-replacement driver (#243)."""

from contextlib import ExitStack, contextmanager
import copy
import json
from pathlib import Path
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
        path.write_text(text, encoding="utf-8")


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
        budget = {"format": 1, "frozenAt": "2026-12-01", "candidateSHA256": "abc",
                  "limits": {"firstCorrectAnswerMs": 1000}}
        self.assertEqual(etcd.performance_verdict(None, observed, "abc")["status"], "BLOCKED")
        self.assertEqual(etcd.performance_verdict(budget, observed, "other")["status"], "BLOCKED")
        self.assertEqual(etcd.performance_verdict(budget, observed, "abc")["status"], "PASS")
        self.assertEqual(etcd.performance_verdict(dict(budget, limits={"firstCorrectAnswerMs": 800}), observed,
                                                  "abc")["status"], "FAIL")
        self.assertEqual(etcd.performance_verdict(dict(budget, limits={"recoveryMs": 10}), observed, "abc")["status"],
                         "BLOCKED")
        self.assertEqual(etcd.performance_verdict(dict(budget, limits={"unknownMs": 10}), observed, "abc")["status"],
                         "BLOCKED")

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
            budget.write_text(json.dumps({"format": 1, "frozenAt": "2026-12-01", "candidateSHA256": scale.digest(broker),
                                          "limits": limits}), encoding="utf-8")
            for supplied, status in ((None, "BLOCKED"), (budget, "PASS")):
                with self.subTest(budget=bool(supplied)):
                    result = {"scenarios": {name: {"status": "PASS"} for name in etcd.SCENARIOS},
                              "lifetimes": {"first": {"peakSampledMemoryBytes": 1}}}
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

    def test_replies_are_classified(self):
        product = etcd.Product(SimpleNamespace(timeout=5), None, {}, None, {})
        expected = {"q": {"definition": [span("checkout", "a.go")]}}
        cases = [
            ((expected, {}), ok()),
            (({"q": {}}, {}), ok(False)),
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
                observed = product.outcome(None, None, None, None, expected)
                self.assertEqual(observed if isinstance(want, dict) else observed["code"], want)
        product.read = mock.Mock(side_effect=ValueError("native location outside selected source files"))
        self.assertEqual(product.outcome(None, None, None, None, expected)["kind"], "invalid")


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
        calls, observed = self.check(overlay=Path("/pins/overlay.json"))
        self.assertEqual([row["step"] for row in observed], ["go list -m all", "whole-module load"])
        self.assertTrue(all("-overlay=/pins/overlay.json" in arguments for arguments in calls))
        self.assertEqual(calls[1][-3:], ["-tags=e2e", "./...", "./api/..."])
        self.assertIn("-e", calls[1])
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


class WorktreeCleanupTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="etcd-trees-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve() / "trees"
        self.calls, self.listed, self.fail_add, self.fail_remove = [], "", set(), set()

    def git(self, repository, *args, env):
        self.calls.append(args[:2])
        if args[:2] == ("worktree", "add"):
            root = Path(args[4])
            root.mkdir()
            (root / "file.go").write_text("package a\n")
            if root.name in self.fail_add:
                raise subprocess.CalledProcessError(128, "git worktree add")
        elif args[:2] == ("worktree", "remove"):
            if Path(args[3]).name in self.fail_remove:
                raise subprocess.CalledProcessError(128, "git worktree remove")
            shutil.rmtree(args[3])
        elif args[:2] == ("worktree", "prune"):
            self.assertFalse(any(self.work.iterdir()))
        return self.listed if args[:2] == ("worktree", "list") else ""

    def enter(self, body=None):
        problems = []
        with mock.patch.object(etcd.scale, "git", self.git):
            with etcd.worktrees(Path("/repository"), "0" * 40, self.work, ("c", "w", "s"), {}, problems) as trees:
                self.assertEqual(list(trees), ["c", "w", "s"])
                if body:
                    body()
        return problems

    def test_a_failed_remove_is_recorded_and_pruned_after_deletion(self):
        self.fail_remove = {"w"}
        problems = self.enter()
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove w failed", problems[0])
        self.assertEqual(self.calls[-2:], [("worktree", "prune"), ("worktree", "list")])

    def test_cleanup_runs_after_a_partial_add_and_a_failing_body(self):
        self.fail_add = {"w"}
        with self.assertRaises(subprocess.CalledProcessError):
            self.enter()
        self.assertIn(("worktree", "prune"), self.calls)
        self.assertEqual(list(self.work.iterdir()), [])
        self.fail_add = set()
        self.calls.clear()
        self.work.rmdir()

        def fail():
            raise navigation.CandidateFailure("wrong answer")
        with self.assertRaises(navigation.CandidateFailure):
            self.enter(fail)
        self.assertEqual(self.calls.count(("worktree", "remove")), 3)

    def test_entries_left_after_prune_are_recorded(self):
        self.listed = f"worktree /repository\nHEAD {'0' * 40}\n\nworktree {self.work / 'c'}\nprunable\n"
        self.assertEqual(self.enter(), ["1 worktree entries remain after prune"])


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
    def test_worktrees_are_removed_and_pruned(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            repository = root / "repository"
            write(repository, {"a.go": "package a\n"})
            env = dict(etcd.git_environment(), GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.test",
                       GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.test")
            scale.git(repository, "init", "--quiet", env=env)
            scale.git(repository, "add", "a.go", env=env)
            scale.git(repository, "commit", "--quiet", "-m", "base", env=env)
            revision = scale.git(repository, "rev-parse", "HEAD", env=env)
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
