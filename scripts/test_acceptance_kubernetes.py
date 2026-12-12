"""Regressions for the Kubernetes staging workspace driver (#242)."""

import ast
from contextlib import ExitStack, contextmanager, nullcontext, redirect_stderr
from copy import deepcopy
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest import mock

import acceptance_guard as guard
import acceptance_kubernetes as kubernetes
import acceptance_navigation as navigation
import acceptance_profiles as profiles
import acceptance_restart as restart
import scale


PLAN = kubernetes.load_plan()
REFUSED = {"outcome": "REFUSED", "errorCode": "unsupported_index_query", "fallback": False}
LOAD = "workspace_load_failed"
GO = shutil.which("go")
GIT = shutil.which("git")


def ok(matches=True):
    return {"kind": "ok", "matches": matches}


def refused(code, message="refused"):
    return {"kind": "error", "code": code, "message": message}


def invalid(message):
    return {"kind": "invalid", "message": message}


def span(root, path, line=1):
    return [root, path, line, 1, line, 5]


def pinned_answers():
    """Full-lane answers that satisfy the pinned definition files and cross module boundaries."""
    recipe, _, selected = profiles.load_recipe({"corpus": "kubernetes"}, "staging-vendor")
    answers = {}
    for query in selected:
        operations = {}
        if "definition" in query["operations"]:
            operations["definition"] = [span(*recipe["definitionFiles"].get(query["id"], ("sdk", "src/cmp/cmp.go")))]
        if "references" in query["operations"]:
            operations["references"] = [span("checkout", query["file"], 7),
                                        span("checkout", "staging/src/k8s.io/api/core/v1/types.go", 9)]
        answers[query["id"]] = operations
    return answers


def initialized(seconds):
    return {"initialized": True, "elapsedSeconds": seconds}


def failed(code, seconds):
    return {"initialized": False, "code": code, "elapsedSeconds": seconds}


def lane(key, answers, refusals=None, context="ctx-a", modules=36):
    return {"status": "PASS", "answers": answers, "refusals": refusals or {}, "coverage": {"total": len(answers)},
            "context": {"identity": {"contextId": context}, "scope": {"mainModules": modules}},
            "mainModules": {"reported": modules, "expected": modules}}


def complete_result():
    """A result in which every section passed and every criterion has its evidence."""
    answers = pinned_answers()
    queries = profiles.load_recipe({"corpus": "kubernetes"}, "staging-vendor")[2]
    full = lane("full", answers, {"vendor-klog-origin": dict(REFUSED)})
    full["mainModules"]["sdk"] = [{"directory": module} for module in PLAN["modules"]]
    full["crossModule"] = kubernetes.cross_module_evidence(queries, answers, PLAN["modules"])
    full["generated"] = kubernetes.generated_definitions(answers)
    full["initialization"] = {"attempts": [failed("timeout", 120.2), initialized(18.0)]}
    full["metrics"] = dict.fromkeys(("firstCorrectAnswerMs", "warmDefinitionP50Ms", "warmDefinitionP95Ms",
                                     "warmReferencesP50Ms", "warmReferencesP95Ms", "sampledCPUSeconds",
                                     "peakSampledMemoryBytes", "steadyMemoryBytes"), 10.0)
    full["navigationBudget"] = {"max": dict.fromkeys(kubernetes.NAVIGATION_METRICS, 20)}
    excluded = lane("testExcluded", answers, context="ctx-b")
    excluded["initialization"] = {"attempts": [initialized(30.0)]}
    narrowed = lane("narrowed", {"api-runtime-object": {"definition": [span("repository", "x.go")]}}, modules=1)
    narrowed["label"] = "narrowed"
    warm = {"wireP50Ms": 5.0, "wireP95Ms": 9.0, "steadyMemoryBytes": 1 << 30}
    return {
        "sections": {
            "full": full, "testExcluded": excluded, "hybridTestExcluded": lane("hybridTestExcluded", answers),
            "narrowed": narrowed, "vendor": {"status": "PASS"},
            "edits": {"status": "PASS", "verified": True, "baseline": {"warmMetrics": dict(warm)},
                      "restart": {"warmMetrics": dict(warm)}, "recoveryVerdict": {"status": "PASS"}},
        },
        "checkouts": {"repository": {"beforeSHA256": "a" * 64, "afterSHA256": "a" * 64}},
    }


class PlanTests(unittest.TestCase):
    def test_plan_follows_the_pinned_catalogs(self):
        self.assertEqual(PLAN["mainModules"]["full"], 36)
        self.assertEqual(len(PLAN["modules"]), 36)
        self.assertEqual(PLAN["narrowedRoot"], "staging/src/k8s.io/api")
        self.assertEqual(PLAN["generated"], ["scheduler-pod-deepcopy"])
        self.assertIn("scheduler-vendor-klog", PLAN["positives"]["full"])
        self.assertNotIn("vendor-klog-origin", PLAN["positives"]["full"])
        self.assertEqual(set(PLAN["positives"]["full"]) - set(PLAN["positives"]["testExcluded"]), {"set-generic-test"})

    def check_variant(self, change, message):
        source = {"corpus": "kubernetes"}
        lanes = {key: deepcopy(profiles.load_recipe(source, name)) for key, name in kubernetes.LANES.items()}
        manifest = deepcopy(profiles.load(kubernetes.controls.CONTROLS))
        change(lanes, manifest)
        with self.assertRaisesRegex(ValueError, message):
            kubernetes.check_plan(lanes, manifest)

    def test_plan_rejects_drifted_profiles_and_controls(self):
        cases = [
            (lambda lanes, _: lanes["full"][0].update(moduleMode="readonly"), "complete vendored workspace"),
            (lambda lanes, _: lanes["full"][0].update(indexedRefusals={}), "vendor-origin refusal"),
            (lambda lanes, _: lanes["testExcluded"][0].update(tags=["integration"]), "only in its test scope"),
            (lambda lanes, _: lanes["testExcluded"][0].pop("hybridRefusals"), "only in its test scope"),
            (lambda lanes, _: lanes["narrowed"][0].update(workspace="committed"), "one staging module"),
            (lambda _, manifest: manifest["controls"]["kubernetes-staging-live-edits"].update(mainModules=35),
             "complete workspace"),
            (lambda _, manifest: manifest["controls"]["kubernetes-vendor-manifest-error"].update(query="api-pod-type"),
             "positive full-workspace query"),
            (lambda _, manifest: manifest["controls"]["kubernetes-vendor-manifest-error"]["replace"].update(file="go.mod"),
             "vendor/modules.txt"),
            (lambda _, manifest: manifest["controls"].pop("kubernetes-vendor-manifest-error"), "full workspace profile"),
            (lambda lanes, _: [lanes[key][0]["definitionFiles"].pop("scheduler-pod-deepcopy")
                               for key in ("full", "testExcluded")], "generated-code"),
        ]
        for change, message in cases:
            with self.subTest(message=message):
                self.check_variant(change, message)


class HelperTests(unittest.TestCase):
    def test_rebase_moves_roots_and_the_workspace_file_but_keeps_off(self):
        section = {"roots": {"checkout": "/p/repository/staging/api", "repository": "/p/repository"},
                   "workspace": "/p/repository/go.work", "patterns": ["./..."]}
        moved = kubernetes.rebase(section, Path("/p/repository"), Path("/w/product"))
        self.assertEqual(moved["roots"], {"checkout": str(Path("/w/product/staging/api")), "repository": str(Path("/w/product"))})
        self.assertEqual(moved["workspace"], str(Path("/w/product/go.work")))
        self.assertEqual(moved["patterns"], ["./..."])
        self.assertEqual(kubernetes.rebase(dict(section, workspace="off"), Path("/p/repository"), Path("/w"))["workspace"], "off")

    def test_module_of_takes_the_deepest_workspace_module_and_skips_vendor(self):
        modules = [".", "staging/src/k8s.io/api", "staging/src/k8s.io/apimachinery"]
        self.assertEqual(kubernetes.module_of("pkg/scheduler/schedule_one.go", modules), ".")
        self.assertEqual(kubernetes.module_of("staging/src/k8s.io/api/core/v1/types.go", modules), "staging/src/k8s.io/api")
        self.assertEqual(kubernetes.module_of("staging/src/k8s.io/apimachinery2/x.go", modules), ".")
        self.assertIsNone(kubernetes.module_of("vendor/k8s.io/klog/v2/contextual.go", modules))

    def test_cross_module_evidence_needs_a_module_change_or_spread(self):
        modules = [".", "staging/src/k8s.io/api"]
        queries = [{"id": "pod", "file": "pkg/a.go"}, {"id": "local", "file": "pkg/b.go"},
                   {"id": "klog", "file": "pkg/c.go"}]
        answers = {"pod": {"definition": [span("checkout", "staging/src/k8s.io/api/types.go")],
                           "references": [span("checkout", "pkg/a.go"), span("checkout", "staging/src/k8s.io/api/x.go")]},
                   "local": {"definition": [span("checkout", "pkg/d.go")], "references": [span("checkout", "pkg/b.go")]},
                   "klog": {"definition": [span("checkout", "vendor/k8s.io/klog/v2/contextual.go")]}}
        self.assertEqual(kubernetes.cross_module_evidence(queries, answers, modules),
                         {"definitions": ["pod"], "references": {"pod": [".", "staging/src/k8s.io/api"]}})

    def test_generated_definitions_and_roots(self):
        answers = {"a": {"definition": [span("checkout", "staging/x/zz_generated.deepcopy.go")]},
                   "b": {"definition": [span("sdk", "src/cmp/cmp.go")], "references": [span("modcache", "m@v1/x.go")]}}
        self.assertEqual(kubernetes.generated_definitions(answers), ["a"])
        self.assertEqual(kubernetes.span_roots(answers), ["checkout", "modcache", "sdk"])

    def test_initialization_follows_the_documented_budget(self):
        verdict = kubernetes.initialization_verdict
        self.assertEqual(verdict([initialized(40.0)]), ("PASS", None))
        self.assertEqual(verdict([failed("timeout", 120.1), initialized(21.0)]), ("PASS", None))
        self.assertEqual(verdict([failed("not_ready", 0.4), failed("timeout", 119.0), initialized(2.0)]), ("PASS", None))
        self.assertEqual(verdict([])[0], "BLOCKED")
        self.assertEqual(verdict([{"initialized": True}])[0], "BLOCKED")
        self.assertEqual(verdict([initialized(1.0), initialized(1.0)])[0], "BLOCKED")
        for attempts, message in (
                ([failed("workspace_load_failed", 3.0)], "not the documented"),
                ([failed(None, 3.0)], "untyped error"),
                ([{"code": None, "elapsedSeconds": 3.0}], "untyped error"),
                ([failed("timeout", 30.0), initialized(1.0)], "before the"),
                ([failed("timeout", 200.0), initialized(1.0)], "not bounded"),
                ([failed("not_ready", 190.0), initialized(1.0)], "not bounded"),
                ([initialized(140.0)], "past the"),
                ([failed("timeout", 121.0)], "no attach completed"),
                ([failed("not_ready", 1.0)], "no attach completed")):
            with self.subTest(message=message):
                status, reason = verdict(attempts)
                self.assertEqual(status, "FAIL")
                self.assertIn(message, reason)

    def test_failure_code_maps_typed_refusals_and_generation_races(self):
        self.assertEqual(kubernetes.failure_code(scale.RPCError("tools/call", -32803, {"code": "timeout"})), "timeout")
        self.assertEqual(kubernetes.failure_code(ValueError("indexed query failed: workspace_load_failed")),
                         "workspace_load_failed")
        self.assertEqual(kubernetes.failure_code(ValueError("unchanged workload changed index generation")), "not_ready")
        self.assertIsNone(kubernetes.failure_code(ValueError("native location outside selected source files")))

    def test_steady_memory_uses_only_complete_warm_samples(self):
        recorded = {"memoryKind": "pssBytes", "resourceSampleLimitReached": False,
                    "operations": [{"round": 0, "status": "returned", "startMs": 0, "elapsedMs": 50},
                                   {"round": 1, "status": "returned", "startMs": 100, "elapsedMs": 10},
                                   {"round": 2, "status": "returned", "startMs": 200, "elapsedMs": 10}],
                    "ownedProcessSamples": [{"startMs": 10, "pssBytes": 1}, {"startMs": 120, "pssBytes": 5},
                                            {"startMs": 150, "pssBytes": 7}, {"startMs": 205, "pssBytes": None},
                                            {"startMs": 300, "pssBytes": 100}]}
        self.assertEqual(kubernetes.steady_memory(recorded), 6)
        self.assertIsNone(kubernetes.steady_memory(dict(recorded, resourceSampleLimitReached=True)))
        self.assertIsNone(kubernetes.steady_memory(dict(recorded, operations=recorded["operations"][:1])))

    def test_coverage_counts_accepted_refused_and_failed_probes(self):
        expected = {"a": {"definition": [span("checkout", "a.go")]}, "b": {"definition": [span("checkout", "b.go")]}}
        actual = {"a": expected["a"], "b": {"definition": [span("checkout", "c.go")]}}
        context = {"engine": "shared-index"}
        counts = kubernetes.coverage(expected, actual, {"v": "unsupported_index_query"}, {"v": dict(REFUSED)}, context)
        self.assertEqual(counts, {"accepted": 1, "refused": 1, "failed": 1, "fallbacks": 0, "total": 3})
        self.assertIsNone(kubernetes.coverage(expected, actual, {"v": "unsupported_index_query"}, {}, context))
        self.assertIsNone(kubernetes.coverage(expected, {"z": {}}, {}, {}, context))


class VerdictTests(unittest.TestCase):
    def setUp(self):
        self.answers = pinned_answers()
        self.definitions = profiles.load_recipe({"corpus": "kubernetes"}, "staging-vendor")[0]["definitionFiles"]
        self.codes = {"vendor-klog-origin": "unsupported_index_query"}

    def judge(self, row, key="full", expected=None, modules=36):
        return kubernetes.lane_verdict(row, self.answers if expected is None else expected, self.codes, key, modules,
                                       self.definitions)

    def test_lane_passes_only_with_matching_nonempty_scoped_answers(self):
        row = lane("full", self.answers, {"vendor-klog-origin": dict(REFUSED)})
        self.assertEqual(self.judge(row), ("PASS", None))
        changed = deepcopy(self.answers)
        changed["scheduler-pod-type"]["definition"] = [span("checkout", "pkg/other.go")]
        self.assertIn("scheduler-pod-type", self.judge(dict(row, answers=changed))[1])
        empty = deepcopy(self.answers)
        empty["deployment-api"]["references"] = []
        self.assertIn("no locations", self.judge(dict(row, answers=empty), expected=empty)[1])
        cached = deepcopy(self.answers)
        cached["client-http-parameter"]["definition"] = [span("modcache", "golang.org/x/net@v1/x.go")]
        self.assertIn("modcache", self.judge(dict(row, answers=cached), expected=cached)[1])
        self.assertEqual(self.judge(dict(row, answers=cached), key="narrowed", expected=cached, modules=36)[0], "PASS")
        moved = deepcopy(self.answers)
        moved["scheduler-vendor-klog"]["definition"] = [span("checkout", "staging/src/k8s.io/klog/contextual.go")]
        self.assertIn("pinned definition", self.judge(dict(row, answers=moved), expected=moved)[1])
        self.assertIn("main modules", self.judge(row, modules=35)[1])
        self.assertEqual(self.judge(dict(row, answers=None))[0], "FAIL")

    def test_lane_refusals_must_match_the_preregistered_code_without_fallback(self):
        for refusal in ({}, dict(REFUSED, errorCode="workspace_load_failed"), dict(REFUSED, fallback=True),
                        {"outcome": "ACCEPTED", "errorCode": None, "fallback": False}):
            with self.subTest(refusal=refusal):
                row = lane("full", self.answers, {"vendor-klog-origin": refusal})
                status, reason = self.judge(row)
                self.assertEqual(status, "FAIL")
                self.assertIn("vendor-klog-origin", reason)

    def vendor_row(self):
        control = PLAN["controls"]["vendor"]
        load = refused(control["indexedError"])
        return control, {"resident": [refused("not_ready"), dict(load), dict(load)],
                         "newClient": {"outcome": "REFUSED", "errorCode": control["indexedError"], "stage": "attach"},
                         "diagnostic": {"message": control["diagnosticText"]}, "restored": True,
                         "moduleCacheUnchanged": True, "residentAfterRepair": [refused("not_ready"), ok()],
                         "reconnected": {"answers": self.answers, "mainModules": 36}}

    def judge_vendor(self, row, control):
        return kubernetes.vendor_verdict(row, control, self.answers, 36)

    def test_vendor_failure_must_stay_explicit_and_recover(self):
        control, row = self.vendor_row()
        self.assertEqual(self.judge_vendor(row, control), ("PASS", None))
        retired = dict(row, residentAfterRepair=[refused("stale_generation"), refused("stale_generation")])
        self.assertEqual(self.judge_vendor(retired, control)[0], "PASS")
        cases = [
            (dict(row, resident=[refused("workspace_load_failed"), ok(False)]), "previous graph"),
            (dict(row, newClient={"outcome": "ACCEPTED"}), "previous graph"),
            (dict(row, newClient={"outcome": "REFUSED", "errorCode": "not_ready"}), "not refused"),
            (dict(row, restored=False), "baseline"),
            (dict(row, moduleCacheUnchanged=False), "module cache"),
            (dict(row, residentAfterRepair=[ok(False)]), "different graph"),
            (dict(row, residentAfterRepair=[invalid("native location outside selected source files")]), "outside"),
            (dict(row, reconnected={"answers": {}, "mainModules": 36}), "reconnected"),
            (dict(row, reconnected={"answers": self.answers, "mainModules": 35}), "35 main modules"),
        ]
        for changed, message in cases:
            with self.subTest(message=message):
                status, reason = self.judge_vendor(changed, control)
                self.assertEqual(status, "FAIL")
                self.assertIn(message, reason)
        for name in ("resident", "newClient", "residentAfterRepair", "reconnected"):
            with self.subTest(missing=name):
                self.assertEqual(self.judge_vendor(dict(row, **{name: None}), control)[0], "BLOCKED")
        self.assertEqual(self.judge_vendor(dict(row, diagnostic={}), control)[0], "BLOCKED")


class ReduceTests(unittest.TestCase):
    def test_complete_evidence_passes_every_criterion(self):
        verdict = kubernetes.reduce_result(complete_result(), PLAN)
        self.assertEqual(verdict["status"], "PASS", verdict["reason"])
        self.assertEqual(set(verdict["criteria"]), set(kubernetes.CRITERIA))

    def test_no_evidence_is_never_pass(self):
        verdict = kubernetes.reduce_result({"sections": {}}, PLAN)
        self.assertEqual(verdict["status"], "BLOCKED")
        self.assertTrue(all(row["status"] == "BLOCKED" for row in verdict["criteria"].values()))
        self.assertEqual(verdict["criteria"]["preparedCheckout"]["status"], "BLOCKED")

    def test_missing_or_blocked_sections_block_their_criteria(self):
        result = complete_result()
        del result["sections"]["narrowed"]
        result["sections"]["hybridTestExcluded"] = {"status": "BLOCKED", "reason": "missing in .; " + kubernetes.NATIVE_REMEDY}
        verdict = kubernetes.reduce_result(result, PLAN)
        self.assertEqual(verdict["status"], "BLOCKED")
        self.assertEqual(verdict["criteria"]["mainModuleScope"]["status"], "BLOCKED")
        reason = verdict["criteria"]["oracleAgreement"]["reason"]
        self.assertIn("--native-preflight", reason)
        self.assertIn("narrowed: no evidence recorded", reason)
        result["sections"]["full"].update(status="FAIL", reason="answers differ")
        self.assertEqual(kubernetes.reduce_result(result, PLAN)["criteria"]["pathContainment"]["status"], "FAIL")
        self.assertEqual(verdict["criteria"]["initialization"]["status"], "PASS")

    def test_a_failed_section_fails_while_initialization_keeps_its_own_evidence(self):
        result = complete_result()
        result["sections"]["full"].update(status="FAIL", reason="answers differ from the independent oracle")
        verdict = kubernetes.reduce_result(result, PLAN)
        self.assertEqual(verdict["status"], "FAIL")
        self.assertEqual(verdict["criteria"]["crossModuleProbes"]["status"], "FAIL")
        self.assertEqual(verdict["criteria"]["initialization"]["status"], "PASS")
        result["sections"]["testExcluded"]["initialization"]["attempts"] = [{"code": "overloaded", "elapsedSeconds": 1.0}]
        self.assertEqual(kubernetes.reduce_result(result, PLAN)["criteria"]["initialization"]["status"], "FAIL")

    def test_judges_recheck_the_recorded_evidence(self):
        cases = [
            (lambda sections: sections["full"]["mainModules"].update(reported=35), "mainModuleScope", "FAIL"),
            (lambda sections: sections["narrowed"].pop("label"), "mainModuleScope", "FAIL"),
            (lambda sections: sections["full"]["crossModule"].update(references={}), "crossModuleProbes", "BLOCKED"),
            (lambda sections: sections["edits"].update(verified=False), "crossModuleProbes", "FAIL"),
            (lambda sections: sections["full"]["refusals"].clear(), "vendorRefusals", "FAIL"),
            (lambda sections: sections["testExcluded"]["context"]["identity"].update(contextId="ctx-a"),
             "pathContainment", "FAIL"),
            (lambda sections: sections["hybridTestExcluded"]["answers"].update(x={"definition": [span("modcache", "m.go")]}),
             "pathContainment", "FAIL"),
            (lambda sections: sections["full"]["metrics"].update(warmReferencesP95Ms=None), "lifecycleMetrics", "BLOCKED"),
            (lambda sections: sections["narrowed"].pop("coverage"), "lifecycleMetrics", "BLOCKED"),
            (lambda sections: sections["edits"]["restart"]["warmMetrics"].update(steadyMemoryBytes=None),
             "lifecycleMetrics", "BLOCKED"),
            (lambda sections: sections["edits"].pop("recoveryVerdict"), "lifecycleMetrics", "BLOCKED"),
            (lambda sections: sections["edits"].update(recoveryVerdict={"status": "FAIL", "reason": "over budget"}),
             "lifecycleMetrics", "FAIL"),
            (lambda sections: (sections["edits"].update(recoveryVerdict={"status": "FAIL", "reason": "over budget"}),
                               sections["full"]["metrics"].update(warmReferencesP95Ms=None)), "lifecycleMetrics", "FAIL"),
            (lambda sections: sections["full"].update(navigationBudget={"reason": "no plan"}), "lifecycleMetrics", "BLOCKED"),
            (lambda sections: sections["full"].pop("navigationBudget"), "lifecycleMetrics", "BLOCKED"),
            (lambda sections: sections["full"]["metrics"].update(warmDefinitionP95Ms=20.5), "lifecycleMetrics", "FAIL"),
            (lambda sections: sections["full"]["metrics"].update(firstCorrectAnswerMs=21, warmDefinitionP95Ms=None),
             "lifecycleMetrics", "FAIL"),
            (lambda sections: sections["edits"]["restart"]["warmMetrics"].update(peakSampledMemoryBytes=21),
             "lifecycleMetrics", "FAIL"),
        ]
        for change, criterion, status in cases:
            with self.subTest(criterion=criterion, status=status):
                result = complete_result()
                change(result["sections"])
                self.assertEqual(kubernetes.reduce_result(result, PLAN)["criteria"][criterion]["status"], status)

    def test_a_changed_prepared_checkout_follows_the_phase(self):
        result = complete_result()
        result["checkouts"]["repository"]["afterSHA256"] = "b" * 64
        verdict = kubernetes.reduce_result(result, PLAN)
        self.assertEqual(verdict["criteria"]["preparedCheckout"]["status"], "BLOCKED")
        result["phase"] = "product"
        verdict = kubernetes.reduce_result(result, PLAN)
        self.assertEqual(verdict["status"], "FAIL")
        self.assertEqual(verdict["criteria"]["preparedCheckout"]["status"], "FAIL")
        error = guard.EvidenceError("read-only check changed 1 checkout files: ['go.work.sum']")
        self.assertIsInstance(kubernetes.evidence_failure(error, {}), kubernetes.Blocked)
        self.assertIsInstance(kubernetes.evidence_failure(error, {"phase": "product"}), navigation.CandidateFailure)

    def test_stage_problems_and_cleanup_problems_are_never_pass(self):
        result = complete_result()
        result["problems"] = [{"stage": "edits", "status": "BLOCKED", "reason": "edits: daemon log unreadable"}]
        verdict = kubernetes.reduce_result(result, PLAN)
        self.assertEqual((verdict["status"], verdict["criteria"]["stages"]["status"]), ("BLOCKED", "BLOCKED"))
        result["problems"].append({"stage": "full lane", "status": "FAIL", "reason": "the root-daemon left 2 processes"})
        self.assertEqual(kubernetes.reduce_result(result, PLAN)["status"], "FAIL")
        result = complete_result()
        result["worktreeCleanup"] = ["git worktree remove product failed: exit 128"]
        verdict = kubernetes.reduce_result(result, PLAN)
        self.assertEqual(verdict["status"], "BLOCKED")
        self.assertIn("product failed", verdict["reason"])

    def test_unchecked_daemon_processes_block_a_pass_but_not_a_failure(self):
        result = complete_result()
        result["lifetimes"] = {"root": {"orphanProcesses": 0}, "narrowed": {"orphanProcesses": 0}}
        self.assertEqual(kubernetes.reduce_result(result, PLAN)["status"], "PASS")
        result["lifetimes"]["root"] = {"orphanProcesses": None, "processCheck": "could not list: ps"}
        verdict = kubernetes.reduce_result(result, PLAN)
        self.assertEqual((verdict["status"], verdict["reason"]), ("BLOCKED", "processCleanup: root: could not list: ps"))
        result["sections"]["full"].update(status="FAIL", reason="wrong answer")
        self.assertEqual(kubernetes.reduce_result(result, PLAN)["status"], "FAIL")

    def test_stage_charges_the_running_section_and_blocks_the_rest(self):
        result = {"stage": "root lifetime", "sections": {"full": {"status": "PASS"}, "testExcluded": {"status": "RUNNING"}}}

        def failing():
            raise navigation.CandidateFailure("the daemon exited")

        kubernetes.stage(result, ["full", "testExcluded", "vendor"], failing)
        sections = result["sections"]
        self.assertEqual(sections["full"], {"status": "PASS"})
        self.assertEqual(sections["testExcluded"]["status"], "FAIL")
        self.assertEqual(sections["vendor"]["status"], "BLOCKED")
        self.assertIn("not run", sections["vendor"]["reason"])
        kubernetes.stage(result, ["edits"], lambda: (_ for _ in ()).throw(kubernetes.Blocked("no oracle")))
        self.assertEqual(sections["edits"]["status"], "BLOCKED")

    def test_isolated_records_a_failure_and_continues(self):
        sections = {"full": {"status": "RUNNING"}}
        kubernetes.isolated(sections, "full", lambda: (_ for _ in ()).throw(ValueError("broken")))
        self.assertEqual(sections["full"], {"status": "BLOCKED", "reason": "broken"})
        kubernetes.isolated(sections, "vendor", lambda: sections.update(vendor={"status": "PASS"}))
        self.assertEqual(sections["vendor"], {"status": "PASS"})


class AttachTests(unittest.TestCase):
    def attach(self, outcomes, timeout=600, frontend="indexed"):
        calls = iter(outcomes)
        seen, self.timeouts = [], []

        @contextmanager
        def fake(_args, _directory, _root, _env, chosen, profile, _sampler=None, timeout=None):
            seen.append((chosen, profile))
            self.timeouts.append(timeout)
            outcome = next(calls)
            if callable(outcome):
                outcome = outcome()
            if isinstance(outcome, BaseException):
                raise outcome
            yield outcome

        attempts = []
        args = SimpleNamespace(timeout=timeout)
        tree = SimpleNamespace(root=Path("/w"))
        with mock.patch.object(kubernetes, "client", fake), mock.patch.object(kubernetes.time, "sleep"), \
                ExitStack() as stack:
            peer = kubernetes.attach(args, stack, Path("/r"), tree, {}, frontend, "default", SimpleNamespace(tree=None),
                                     attempts)
        return peer, attempts, seen

    def test_attach_retries_the_documented_timeout_and_not_ready_through_new_clients(self):
        timeout = scale.RPCError("initialize", -32803, {"code": "timeout"})
        not_ready = scale.RPCError("initialize", -32803, {"code": "not_ready"})
        peer, attempts, seen = self.attach([timeout, not_ready, "peer"], frontend="hybrid")
        self.assertEqual(peer, "peer")
        self.assertEqual([(row["initialized"], row.get("code")) for row in attempts],
                         [(False, "timeout"), (False, "not_ready"), (True, None)])
        self.assertEqual(seen, [("hybrid", "default")] * 3)
        self.assertEqual(kubernetes.initialization_verdict([dict(row, elapsedSeconds=120.0) for row in attempts]),
                         ("PASS", None))

    def test_other_refusals_untyped_errors_and_the_deadline_end_the_attach(self):
        peer, attempts, _ = self.attach([scale.RPCError("initialize", -32603, {"code": "workspace_load_failed"}), "peer"])
        self.assertIsNone(peer)
        self.assertEqual([row["code"] for row in attempts], ["workspace_load_failed"])
        peer, attempts, _ = self.attach([scale.RPCError("initialize", -32603), "peer"])
        self.assertIsNone(peer)
        self.assertEqual(kubernetes.initialization_verdict(attempts)[0], "FAIL")
        peer, _, _ = self.attach([scale.RPCError("initialize", -32803, {"code": "timeout"}), "peer"], timeout=0)
        self.assertIsNone(peer)

    def test_one_deadline_bounds_every_attempt_and_a_late_success_is_refused(self):
        now = [1000.0]

        def after(seconds, outcome):
            def step():
                now[0] += seconds
                return outcome
            return step

        not_ready = scale.RPCError("initialize", -32803, {"code": "not_ready"})
        with mock.patch.object(kubernetes.time, "monotonic", lambda: now[0]):
            peer, attempts, _ = self.attach([after(179.0, not_ready), after(0.5, "peer")], timeout=180)
            self.assertEqual((peer, self.timeouts), ("peer", [180.0, 1.0]))
            peer, attempts, _ = self.attach([after(179.0, not_ready), after(1.5, "peer")], timeout=180)
            self.assertIsNone(peer)
            self.assertEqual(attempts[-1]["message"], "initialized after the deadline")
            self.assertEqual(kubernetes.initialization_verdict(attempts)[0], "FAIL")
            peer, attempts, seen = self.attach([after(180.0, not_ready), "peer"], timeout=180)
            self.assertIsNone(peer)
            self.assertEqual(len(seen), 1)

    def test_the_initialization_budget_does_not_limit_later_requests(self):
        peer = mock.Mock()
        process = mock.MagicMock()
        with mock.patch.object(kubernetes.scale, "process", process), \
                mock.patch.object(kubernetes.scale, "Peer", return_value=peer) as connect:
            args = SimpleNamespace(broker=Path("/b"), timeout=600)
            with kubernetes.client(args, Path("/r"), Path("/w"), {}, "indexed", "default", timeout=5) as opened:
                self.assertIs(opened, peer)
                self.assertEqual((connect.call_args.args[2], peer.timeout), (5, 600))

    def test_a_client_error_is_recorded_before_it_is_raised(self):
        peer = None
        with self.assertRaises(EOFError):
            peer, _, _ = self.attach([EOFError("protocol stream closed")])
        self.assertIsNone(peer)
        attempts = []

        @contextmanager
        def broken(*_args, **_kwargs):
            raise EOFError("protocol stream closed")
            yield

        with mock.patch.object(kubernetes, "client", broken), ExitStack() as stack, self.assertRaises(EOFError):
            kubernetes.attach(SimpleNamespace(timeout=600), stack, Path("/r"), SimpleNamespace(root=Path("/w")),
                              {}, "indexed", "default", SimpleNamespace(tree=None), attempts)
        self.assertEqual(attempts[0]["message"], "client error: protocol stream closed")
        self.assertFalse(attempts[0]["initialized"])

    def test_settle_repeats_transient_refusals_until_the_deadline(self):
        rows = iter([{"errorCode": "not_ready"}, {"errorCode": "timeout"}, {"errorCode": "workspace_load_failed"}])
        with mock.patch.object(kubernetes.time, "sleep"):
            settled = kubernetes.settle(lambda: next(rows), kubernetes.time.monotonic() + 60)
        self.assertEqual(settled["attempts"], ["not_ready", "timeout", "workspace_load_failed"])
        settled = kubernetes.settle(lambda: {"errorCode": "not_ready"}, 0)
        self.assertEqual(settled["attempts"], ["not_ready"])


class FakeTrace:
    def __init__(self):
        self.operations = []


class FirstReadTests(unittest.TestCase):
    def read(self, effects, deadline=None):
        trace = FakeTrace()
        replies = iter(effects)

        def ask():
            trace.operations.append({"operation": "definition", "status": "returned"})
            effect = next(replies)
            if isinstance(effect, BaseException):
                trace.operations[-1]["status"] = "error"
                raise effect
            return effect

        with mock.patch.object(kubernetes.time, "sleep"):
            value, retries = kubernetes.first_read(trace, ask, time.monotonic() + 60 if deadline is None else deadline)
        return value, retries, trace

    def test_waiting_codes_are_retried_and_leave_the_timing_trace(self):
        value, retries, trace = self.read([ValueError("indexed query failed: not_ready"),
                                           scale.RPCError("tools/call", -32803, {"code": "timeout"}), "answers"])
        self.assertEqual(value, "answers")
        self.assertEqual([row["code"] for row in retries], ["not_ready", "timeout"])
        self.assertEqual(trace.operations, [{"operation": "definition", "status": "returned"}])
        self.assertEqual(retries[0]["operations"], [{"operation": "definition", "status": "error"}])

    def test_other_codes_wrong_answers_and_the_deadline_raise(self):
        for error in (ValueError("indexed query failed: workspace_load_failed"),
                      ValueError("native location outside selected source files"),
                      scale.RPCError("tools/call", -32803, {"code": "stale_generation"})):
            with self.subTest(error=str(error)), self.assertRaises(ValueError):
                self.read([error, "answers"])
        with self.assertRaises(ValueError):
            self.read([ValueError("indexed query failed: not_ready"), "answers"], deadline=0)
        with self.assertRaisesRegex(navigation.CandidateFailure, "after its deadline"):
            self.read(["answers"], deadline=0)

    def test_a_client_that_recovers_after_the_deadline_is_a_failure(self):
        lane, tree = SimpleNamespace(spec={}), SimpleNamespace(root=Path("/w"), scope=None, files=set(), queries=[])
        now, budgets = [10.0], []

        @contextmanager
        def fake(*arguments):
            budgets.append(arguments[-1])
            yield "peer"

        def answers(*_args):
            now[0] += 4
            return {}, {}

        with mock.patch.object(kubernetes.time, "monotonic", lambda: now[0]), \
                mock.patch.object(kubernetes, "client", fake), \
                mock.patch.object(kubernetes.navigation, "mcp_answers", answers):
            self.assertEqual(kubernetes.reconnect(None, Path("/r"), tree, {}, lane, 10.0, 15.0)["elapsedMs"], 4000)
            with self.assertRaisesRegex(navigation.CandidateFailure, "only after the deadline"):
                kubernetes.reconnect(None, Path("/r"), tree, {}, lane, 10.0, 17.0)
            with self.assertRaisesRegex(navigation.CandidateFailure, "before the deadline"):
                kubernetes.reconnect(None, Path("/r"), tree, {}, lane, 10.0, 17.0)
        self.assertEqual(budgets, [5.0, 3.0])


class WatchTests(unittest.TestCase):
    def observe(self, *outcomes, deadline=None, seconds=10):
        replies = iter(outcomes)
        calls = []

        def ask():
            calls.append(None)
            return next(replies)

        with mock.patch.object(kubernetes.time, "sleep"):
            observed = kubernetes.watch(ask, time.monotonic() + 30 if deadline is None else deadline, seconds)
        return observed, len(calls)

    def test_a_settled_client_is_asked_again_and_an_old_answer_is_caught(self):
        observed, calls = self.observe(refused("stale_generation"), ok(False), ok())
        self.assertEqual(calls, 2)
        self.assertEqual(kubernetes.repaired_verdict(observed)[0], "FAIL")
        observed, calls = self.observe(refused(LOAD), refused(LOAD), deadline=time.monotonic() - 1)
        self.assertEqual(calls, 2)
        self.assertEqual(kubernetes.corrupted_verdict(observed, LOAD), ("PASS", None))
        observed, calls = self.observe(refused(LOAD), ok(False), deadline=time.monotonic() - 1)
        self.assertEqual(kubernetes.corrupted_verdict(observed, LOAD)[0], "FAIL")

    def test_waiting_stops_at_the_deadline_an_answer_or_an_untyped_error(self):
        observed, _ = self.observe(refused("not_ready"), deadline=time.monotonic() - 1)
        self.assertEqual(observed, [refused("not_ready")])
        observed, _ = self.observe(refused("not_ready"), ok())
        self.assertEqual(observed[-1], ok())
        observed, calls = self.observe(refused(None), ok())
        self.assertEqual(calls, 1)
        observed, calls = self.observe(invalid("outside"), ok())
        self.assertEqual(calls, 1)

    def test_the_watch_window_is_cut_to_its_seconds(self):
        observed, calls = self.observe(*[refused("stale_generation")] * 3, seconds=0)
        self.assertEqual(calls, 2)
        self.assertEqual(kubernetes.repaired_verdict(observed), ("PASS", None))

    def test_connection_outcome_classifies_replies(self):
        expected = {"a": {"definition": []}}

        def raising(error):
            def ask():
                raise error
            return ask

        self.assertEqual(kubernetes.connection_outcome(lambda: expected, expected), ok())
        self.assertEqual(kubernetes.connection_outcome(lambda: {}, expected), ok(False))
        self.assertEqual(kubernetes.connection_outcome(raising(ValueError("indexed query failed: stale_generation")),
                                                       expected)["code"], "stale_generation")
        self.assertEqual(kubernetes.connection_outcome(raising(scale.RPCError("tools/call", -32603)), expected)["kind"],
                         "error")
        self.assertEqual(kubernetes.connection_outcome(raising(ValueError("native location outside selected source files")),
                                                       expected)["kind"], "invalid")


class ResidentVerdictTests(unittest.TestCase):
    def test_corrupted_client_must_be_refused_with_the_frozen_code(self):
        self.assertEqual(kubernetes.corrupted_verdict([refused("not_ready"), refused(LOAD), refused("stale_generation")],
                                                      LOAD), ("PASS", None))
        cases = {
            "not asked": ([], "not asked"),
            "old answer": ([refused(LOAD), ok(False)], "previous graph"),
            "other code": ([refused("stale_generation"), refused(LOAD)], "not workspace_load_failed"),
            "code after": ([refused(LOAD), refused("backend_failure")], "backend_failure after"),
            "untyped": ([refused(None, "tools/call: -32603")], "untyped reply: tools/call: -32603"),
            "never refused": ([refused("not_ready"), refused("timeout")], "before the deadline"),
            "once": ([refused(LOAD)], "did not settle"),
            "only waits afterward": ([refused(LOAD), refused("not_ready"), refused("timeout")], "did not settle"),
        }
        for name, (outcomes, reason) in cases.items():
            with self.subTest(case=name):
                status, observed = kubernetes.corrupted_verdict(outcomes, LOAD)
                self.assertEqual(status, "FAIL")
                self.assertIn(reason, observed)

    def test_repaired_client_follows_the_repair_keeps_its_failure_or_retires(self):
        cases = {
            "current answer": [ok()],
            "not ready then current": [refused("not_ready"), refused("timeout"), ok()],
            "load failure then current": [refused(LOAD), ok()],
            "load failure kept": [refused(LOAD), refused(LOAD)],
            "load failure kept across a wait": [refused(LOAD), refused("not_ready"), refused(LOAD)],
            "load failure then retired": [refused(LOAD), refused("stale_generation"), refused("unknown_context")],
            "retired then current": [refused("stale_generation"), ok()],
        }
        for name, outcomes in cases.items():
            with self.subTest(case=name):
                self.assertEqual(kubernetes.repaired_verdict(outcomes), ("PASS", None))

    def test_old_or_invalid_answers_and_unsettled_clients_fail_after_the_repair(self):
        cases = {
            "not asked": ([], "not asked"),
            "old answer": ([ok(False)], "different graph"),
            "retired then old answer": ([refused("stale_generation"), ok(False)], "different graph"),
            "retired then load failure": ([refused("stale_generation"), refused(LOAD)], "after a retired"),
            "retired then not ready": ([refused("stale_generation"), refused("not_ready")], "after a retired"),
            "other code": ([refused("backend_failure")], "ended with backend_failure"),
            "untyped": ([refused(None, "tools/call: -32603")], "without a typed code: tools/call: -32603"),
            "outside the state": ([invalid("native location outside selected source files")], "outside the repaired"),
            "never ready": ([refused("not_ready"), refused("not_ready")], "still not ready"),
            "waiting after a load failure": ([refused(LOAD), refused("not_ready"), refused("not_ready")], "still not ready"),
            "once": ([refused(LOAD)], "only once"),
        }
        for name, (outcomes, reason) in cases.items():
            with self.subTest(case=name):
                status, observed = kubernetes.repaired_verdict(outcomes)
                self.assertEqual(status, "FAIL")
                self.assertIn(reason, observed)
                self.assertNotIn("None", observed)


class PhaseTests(unittest.TestCase):
    def test_product_errors_of_any_type_become_candidate_failures_and_mark_the_phase(self):
        result = {}
        for error in (OSError("broken pipe"), AttributeError("'list' object has no attribute 'get'"),
                      guard.EvidenceError("read-only check changed 1 checkout files")):
            with self.subTest(error=type(error).__name__), self.assertRaises(navigation.CandidateFailure):
                with kubernetes.product_phase(result):
                    raise error
        self.assertEqual(result["phase"], "product")
        with self.assertRaises(kubernetes.Blocked), kubernetes.product_phase():
            raise kubernetes.Blocked("no oracle")

    def test_stage_blocks_errors_outside_the_product_phase(self):
        for error in (guard.EvidenceError("read-only check changed 1 checkout files: ['go.work.sum']"),
                      AttributeError("'NoneType' object has no attribute 'items'"), StopIteration()):
            with self.subTest(error=type(error).__name__):
                result = {"stage": "edit oracle", "sections": {"edits": {"status": "RUNNING", "oracle": {}}}}

                def oracle_phase(error=error):
                    raise error

                kubernetes.stage(result, ["edits"], oracle_phase)
                self.assertEqual(result["sections"]["edits"]["status"], "BLOCKED")
                self.assertIn("oracle", result["sections"]["edits"])

        def product():
            with kubernetes.product_phase():
                raise guard.EvidenceError("read-only check changed 1 checkout files")

        result = {"stage": "edit replay", "sections": {}}
        kubernetes.stage(result, ["edits"], product)
        self.assertEqual(result["sections"]["edits"]["status"], "FAIL")

    def test_an_error_after_every_section_finished_is_kept(self):
        result = {"stage": "full lane", "sections": {"full": {"status": "PASS"}, "vendor": {"status": "PASS"}}}

        def shutdown():
            raise navigation.CandidateFailure("the root-daemon left 1 processes running after shutdown")

        kubernetes.stage(result, ["full", "vendor"], shutdown)
        self.assertEqual(result["sections"]["full"], {"status": "PASS"})
        self.assertEqual(result["problems"], [{"stage": "full lane", "status": "FAIL",
                                               "reason": "full lane: the root-daemon left 1 processes running after shutdown"}])

    def test_isolated_does_not_keep_a_pass_whose_later_evidence_failed(self):
        sections = {}

        def lane():
            sections["full"] = {"status": "PASS"}
            raise KeyError("answers")

        kubernetes.isolated(sections, "full", lane)
        self.assertEqual(sections["full"]["status"], "BLOCKED")
        sections["vendor"] = {"status": "FAIL", "reason": "old answer"}
        kubernetes.isolated(sections, "vendor", lambda: (_ for _ in ()).throw(AttributeError("x")))
        self.assertEqual(sections["vendor"], {"status": "FAIL", "reason": "old answer"})


class StatusMappingTests(unittest.TestCase):
    def main(self, effect=None, product=False, resolve=None, fill=None, reduce=None):
        with tempfile.TemporaryDirectory(prefix="k8s-main-") as directory:
            manifest, output = Path(directory) / "manifest.json", Path(directory) / "result.json"
            manifest.write_text("{}")

            def run(args, work, plan, result):
                if product:
                    result["phase"] = "product"
                if fill:
                    fill(result)
                if effect is not None:
                    raise effect

            def preflight(args, result):
                result["system"] = {"logicalCPUs": 1}

            argv = ["--prepared", directory, "--scope", "s", "--oracle", "o", "--output", str(output),
                    "--broker", "/bin/sh", "--backend", "/bin/sh", "--backend-manifest", str(manifest)]
            with ExitStack() as patches:
                patches.enter_context(mock.patch.object(kubernetes, "run", run))
                patches.enter_context(mock.patch.object(kubernetes, "preflight", preflight))
                patches.enter_context(mock.patch.object(kubernetes.scale, "resolve_go", resolve or (lambda go: go)))
                if reduce:
                    patches.enter_context(mock.patch.object(kubernetes, "reduce_result", reduce))
                code = kubernetes.main(argv)
            return code, json.loads(output.read_text())

    def test_every_error_leaves_a_result_with_its_status(self):
        cases = {
            "blocked": (kubernetes.Blocked("fixture"), False, "BLOCKED"),
            "candidate": (navigation.CandidateFailure("wrong answer"), True, "FAIL"),
            "typed before the product": (KeyError("answers"), False, "BLOCKED"),
            "malformed before the product": (AttributeError("'list' object has no attribute 'get'"), False, "BLOCKED"),
            "malformed in the product": (AttributeError("'list' object has no attribute 'get'"), True, "FAIL"),
            "lookup in the product": (IndexError("list index out of range"), True, "FAIL"),
            "exhausted iterator": (StopIteration(), False, "BLOCKED"),
        }
        for name, (effect, product, status) in cases.items():
            with self.subTest(case=name):
                code, result = self.main(effect, product)
                self.assertEqual((code, result["status"]), (1, status))
                self.assertTrue(result["reason"])
                self.assertEqual(result["system"], {"logicalCPUs": 1})
                self.assertIn("recordedAt", result)

    def test_a_missing_toolchain_an_unjudgeable_result_and_a_pass_are_recorded(self):
        def missing(go):
            raise FileNotFoundError("go")

        code, result = self.main(resolve=missing)
        self.assertEqual((code, result["status"]), (1, "BLOCKED"))

        def broken(result, plan):
            raise AttributeError("'NoneType' object has no attribute 'get'")

        code, result = self.main(fill=lambda result: result.update(complete_result()), reduce=broken)
        self.assertEqual((code, result["status"]), (1, "BLOCKED"))
        self.assertIn("could not be judged", result["reason"])
        code, result = self.main(fill=lambda result: result.update(complete_result()))
        self.assertEqual((code, result["status"]), (0, "PASS"))
        self.assertEqual(result["stage"], "complete")

    def test_evidence_that_cannot_be_written_is_not_a_pass(self):
        def unwritable(result):
            result.update(complete_result())
            result["sections"]["full"]["root"] = Path("/w/product")

        code, result = self.main(fill=unwritable)
        self.assertEqual((code, result["status"]), (1, "BLOCKED"))
        self.assertIn("could not be written", result["reason"])

    def test_a_failed_write_keeps_the_earlier_result_and_says_so(self):
        def full(descriptor, *_args, **_kwargs):
            os.close(descriptor)
            raise OSError("no space left on device")

        with tempfile.TemporaryDirectory(prefix="k8s-write-") as directory:
            output = Path(directory) / "result.json"
            output.write_text("earlier")
            argv = ["--prepared", directory, "--scope", "s", "--oracle", "o", "--output", str(output),
                    "--broker", "/bin/sh", "--backend", "/bin/sh", "--backend-manifest", str(output)]
            with mock.patch.object(kubernetes, "preflight", side_effect=kubernetes.Blocked("fixture")), \
                    mock.patch.object(kubernetes.scale, "resolve_go", lambda go: go), \
                    mock.patch("acceptance_ptah.os.fdopen", full), redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(kubernetes.main(argv), 1)
            self.assertIn("no result was written for this BLOCKED run: no space left", stderr.getvalue())
            self.assertEqual([entry.name for entry in Path(directory).iterdir()], ["result.json"])
            self.assertEqual(output.read_text(), "earlier")

    def test_preflight_records_digests_and_the_host_before_anything_else(self):
        with tempfile.TemporaryDirectory(prefix="k8s-preflight-") as directory:
            base = Path(directory)
            (base / "repository").mkdir()
            scope = base / "scope.json"
            scope.write_text("{}")
            args = SimpleNamespace(scope=scope, oracle=base / "missing.json", test_excluded_scope=None,
                                   test_excluded_oracle=None, narrowed_scope=scope, narrowed_oracle=scope,
                                   recovery_plan=None, baseline=None, navigation_plan=None, backend=scope,
                                   manifest=scope, go=scope, broker=scope, prepared=base)
            result = {}
            with mock.patch.object(kubernetes.runtime, "observed_system", return_value={"logicalCPUs": 8}) as observed:
                kubernetes.preflight(args, result)
        digest = result["inputs"]["lanes"]["full"]["scopeSHA256"]
        self.assertEqual(len(digest), 64)
        self.assertIsNone(result["inputs"]["lanes"]["full"]["oracleSHA256"])
        self.assertNotIn("testExcluded", result["inputs"]["lanes"])
        self.assertEqual(result["candidateSHA256"], digest)
        self.assertEqual(result["system"], {"logicalCPUs": 8})
        self.assertEqual(observed.call_args.args[1], base.resolve() / "repository")


class WorktreeCleanupTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="k8s-trees-")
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
        return self.listed if args[:2] == ("worktree", "list") else ""

    def enter(self, body=None):
        problems = []
        with mock.patch.object(kubernetes.scale, "git", self.git):
            with kubernetes.worktrees(Path("/repository"), "0" * 40, self.work, ["oracle", "product"], {},
                                      problems) as roots:
                self.assertEqual([root.name for root in roots], ["oracle", "product"])
                if body:
                    body()
        return problems

    def test_a_failed_remove_is_recorded_and_its_entry_removed_after_deletion(self):
        self.fail_remove = {"oracle"}
        self.listed = f"worktree /repository\n\nworktree {self.work / 'oracle'}\n\nworktree /elsewhere/oracle\nprunable\n"
        problems = self.enter()
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove oracle failed", problems[0])
        self.assertEqual(self.calls[-3:], [("worktree", "list"), ("worktree", "remove"), ("worktree", "list")])
        self.assertFalse((self.work / "oracle").exists())

    def test_cleanup_runs_after_a_partial_add_and_a_failing_body(self):
        self.fail_add = {"product"}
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
        self.assertEqual(self.calls.count(("worktree", "remove")), 2)

    def test_only_entries_under_the_work_directory_are_owned(self):
        roots = [self.work, self.work / "oracle", self.work.with_name("trees-other") / "oracle"]
        self.listed = "".join(f"worktree {root.as_posix()}\nHEAD {'0' * 40}\n\n" for root in roots)
        with mock.patch.object(kubernetes.scale, "git", self.git):
            self.assertEqual(kubernetes.registered_worktrees(Path("/repository"), self.work, {}), [roots[1].as_posix()])

    def test_entries_left_after_the_cleanup_are_recorded(self):
        self.keep = True
        self.listed = f"worktree /repository\nHEAD {'0' * 40}\n\nworktree {self.work / 'oracle'}\nprunable\n"
        self.assertEqual(self.enter(), ["1 worktree entries remain after the cleanup"])


@unittest.skipIf(kubernetes.os.name == "nt", "the driver does not list daemon processes on Windows")
class DaemonTests(unittest.TestCase):
    def run_daemon(self, survivors, body=None, listing=None, kill=None):
        @contextmanager
        def serve(*_args):
            yield SimpleNamespace(pid=4242)

        @contextmanager
        def own(_pid, _role):
            yield

        record = {}
        args = SimpleNamespace(log_dir=None, timeout=600)
        kill = kill or mock.Mock()
        with mock.patch.object(kubernetes.scale_request_path, "serve", serve), \
                mock.patch.object(kubernetes.restart, "owned_processes", listing or (lambda pid: {4343: "Mon 1"})), \
                mock.patch.object(kubernetes.restart, "survivors",
                                  kubernetes.restart.survivors if survivors is None else lambda owned, seconds: survivors), \
                mock.patch.object(kubernetes.restart, "kill_owned", kill):
            with kubernetes.daemon(args, Path("/r"), {}, SimpleNamespace(own=own), "root-daemon", record) as service:
                self.assertEqual(service.pid, 4242)
                if body:
                    body()
        return record, kill

    def test_processes_left_after_shutdown_are_killed_and_fail_the_lifetime(self):
        with self.assertRaisesRegex(navigation.CandidateFailure, "left 1 processes"):
            self.run_daemon({4343: "Mon 1"})
        record, kill = self.run_daemon({})
        self.assertEqual(record, {"orphanProcesses": 0})
        kill.assert_not_called()

    def test_a_failing_lifetime_keeps_its_own_error_and_still_kills_survivors(self):
        kill = mock.Mock()

        def body():
            raise ValueError("broker stream closed")

        with self.assertRaisesRegex(ValueError, "broker stream closed"):
            self.run_daemon({4343: "Mon 1"}, body, kill=kill)
        kill.assert_called_once_with({4343: "Mon 1"})

    def test_an_unlistable_process_tree_is_recorded(self):
        def listing(pid):
            raise subprocess.CalledProcessError(1, "ps")

        record, _ = self.run_daemon({4343: "Mon 1"}, listing=listing)
        self.assertIn("could not list", record["processCheck"])
        self.assertIsNone(record["orphanProcesses"])

    def test_a_failed_check_after_shutdown_leaves_the_orphans_unknown(self):
        def unknown(owned, seconds):
            raise subprocess.TimeoutExpired("ps", 30)

        with mock.patch.object(kubernetes.restart, "survivors", unknown):
            record, kill = self.run_daemon(None)
        self.assertIn("after shutdown", record["processCheck"])
        self.assertIsNone(record["orphanProcesses"])
        kill.assert_not_called()


def edit_outputs():
    """Private gopls edit oracle outputs that satisfy the frozen live-edits anchors."""
    control = PLAN["controls"]["edit"]
    recipe, _, positives = profiles.load_recipe({"corpus": "kubernetes"}, "staging-vendor")
    api = control["apiQuery"]
    answers = {}
    for query in [api, *positives]:
        operations = {}
        if "definition" in query["operations"]:
            location = control["apiDefinitionFile"] if query is api else recipe["definitionFiles"].get(
                query["id"], ["checkout", query["file"]])
            operations["definition"] = [[*location, 1, 0, 1, 5]]
        if "references" in query["operations"]:
            count = control["expectedReferences"] if query is api else 1
            operations["references"] = [["checkout", query["file"], line, 0, line, 5] for line in range(2, 2 + count)]
        answers[query["id"]] = operations
    outputs = {"baseline": {"answers": answers, "checkoutSHA256": "c" * 64}}
    for phase in kubernetes.edits.PHASES:
        files = control["editPhases"][phase]["files"]
        changed = deepcopy(answers)
        if phase != "leaf":
            changed["scheduler-pod-type"]["definition"][0][2:] = [7, 0, 7, 5]
        outputs[phase] = {"answers": changed, "diagnostics": {"checkedFiles": files, "errorDiagnostics": 0},
                          "changes": [{"path": name, "change": "changed", "allowed": True} for name in files]}
    return control, recipe, positives, outputs


class EditStageTests(unittest.TestCase):
    def test_the_frozen_oracle_shape_passes_and_each_disagreement_is_named(self):
        control, recipe, positives, outputs = edit_outputs()
        definitions = recipe["definitionFiles"]
        self.assertIsNone(kubernetes.edit_oracle_problem(outputs, control, positives, definitions))
        cases = [
            (lambda out: out["baseline"]["answers"]["scheduler-vendor-klog"]["definition"][0].__setitem__(1, "x.go"),
             "baseline"),
            (lambda out: out["leaf"]["answers"]["scheduler-pod-type"]["definition"][0].__setitem__(2, 9), "leaf"),
            (lambda out: out["api"].update(answers=out["baseline"]["answers"]), "api"),
            (lambda out: out["generated"]["diagnostics"].update(errorDiagnostics=1), "generated"),
            (lambda out: out["api"]["changes"].pop(), "api"),
        ]
        for change, phase in cases:
            with self.subTest(phase=phase):
                changed = deepcopy(outputs)
                change(changed)
                self.assertIn(phase, kubernetes.edit_oracle_problem(changed, control, positives, definitions))

    def stage(self, outputs, replay=None, capture=None):
        control, _, positives, _ = edit_outputs()
        record = {"answers": {query["id"]: outputs["baseline"]["answers"][query["id"]] for query in positives},
                  "checkouts": {"source": {"afterSHA256": "c" * 64}}}
        full = SimpleNamespace(spec={"profileManifestSHA256": "p"}, record=record)
        tree = SimpleNamespace(root=Path("/w"), env={}, scope=None, files=set())
        result = {"stage": "edits", "startedAt": "2026-12-09T00:00:00+00:00", "sections": {}}
        replay = replay or mock.Mock()
        with tempfile.TemporaryDirectory(prefix="k8s-edits-") as directory:
            args = SimpleNamespace(go=Path("/go"), backend=Path("/gopls"), manifest=Path("/m"), broker=Path("/b"),
                                   timeout=600, warm_repeats=0, recovery_plan=None, baseline=None)
            with mock.patch.object(kubernetes.oracle, "fixture_asset", return_value=b"patch"), \
                    mock.patch.object(kubernetes.oracle, "read_campaign_queries", return_value=({}, deepcopy(positives))), \
                    mock.patch.object(kubernetes.edits, "capture_oracle", capture or (lambda *_args, **_kwargs: outputs)), \
                    mock.patch.object(kubernetes.edits, "replay", replay), \
                    mock.patch.object(kubernetes.edits, "verify_passing_edits", return_value=False):
                kubernetes.stage(result, ["edits"], kubernetes.edits_stage, args, Path(directory), PLAN, full, tree,
                                 tree, Path("/prepared"), {"queryCatalogSHA256": "q", "revision": "r"}, result)
        return result, replay

    def test_an_oracle_that_disagrees_with_the_control_blocks_before_the_replay(self):
        _, _, _, outputs = edit_outputs()
        outputs["leaf"]["answers"] = outputs["api"]["answers"]
        result, replay = self.stage(outputs)
        self.assertEqual(result["sections"]["edits"]["status"], "BLOCKED")
        self.assertIn("frozen control: the leaf edit", result["sections"]["edits"]["reason"])
        replay.assert_not_called()
        self.assertNotIn("phase", result)

    def test_a_guard_error_while_the_oracle_runs_is_blocked(self):
        def changed(*_args, **_kwargs):
            raise guard.EvidenceError("read-only check changed 1 checkout files: ['go.work.sum']")

        result, replay = self.stage(edit_outputs()[3], capture=changed)
        self.assertEqual(result["sections"]["edits"]["status"], "BLOCKED")
        replay.assert_not_called()

    def test_the_replay_initialization_timeout_blocks_and_other_errors_fail(self):
        cases = [(scale.RPCError("initialize", -32803, {"code": "timeout"}), "BLOCKED", "only initialize"),
                 (scale.RPCError("initialize", -32603, {"code": "workspace_load_failed"}), "FAIL", "workspace_load_failed"),
                 (scale.RPCError("tools/call", -32803, {"code": "timeout"}), "FAIL", "tools/call")]
        for error, status, reason in cases:
            with self.subTest(error=str(error)):
                result, _ = self.stage(edit_outputs()[3], replay=mock.Mock(side_effect=error))
                self.assertEqual(result["sections"]["edits"]["status"], status)
                self.assertIn(reason, result["sections"]["edits"]["reason"])
                self.assertEqual(result["phase"], "product")

    def test_a_replay_that_does_not_prove_the_scenario_fails(self):
        def replay(_candidate, _tree, _spec, _control, _baseline, _renamed, _patches, proof):
            proof["phases"] = {phase: {"restored": {"elapsedAfterRestoreMs": 10.0}} for phase in kubernetes.edits.PHASES}

        result, _ = self.stage(edit_outputs()[3], replay=replay)
        edits = result["sections"]["edits"]
        self.assertEqual(edits["status"], "FAIL")
        self.assertEqual(edits["recoveryVerdict"]["status"], "BLOCKED")


class NavigationPlanTests(unittest.TestCase):
    system = {"logicalCPUs": 6}

    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="k8s-plan-")
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name) / "plan.json"
        answers = {"a": {"definition": [span("checkout", "a.go")], "references": [span("checkout", "a.go")]}}
        operations = [{"operation": operation, "probe": "a", "round": number, "status": "returned", "startMs": 100.0 * number,
                       "elapsedMs": 5.0} for number in range(21) for operation in ("definition", "references")]
        recorded = {"memoryKind": "pssBytes", "operations": operations, "resourceSampleLimitReached": False,
                    "ownedProcessSamples": [{"startMs": 1.0, "cpuSeconds": 2.0, "pssBytes": 1000}]}
        self.record = {"answers": answers, "runtime": recorded, "recordedAt": "2026-12-11T10:00:00+00:00",
                       "metrics": kubernetes.runtime.navigation_metrics(recorded, answers, 20),
                       "calibration": {"system": self.system, "cacheStates": kubernetes.runtime.CACHE_STATES,
                                       "loadBefore": [1.0, 1.0, 1.0], "loadAfter": [2.0, 1.0, 1.0]}}
        self.plan = {"format": 1, "candidateSHA256": "c", "baselineSHA256": "o", "frozenAt": "2026-12-11T10:01:00+00:00",
                     "rule": {"timeFactor": 2.0, "memoryFactor": 1.5}, "maxReferenceLoad1Before": 6,
                     "max": {"firstCorrectAnswerMs": 10, "warmDefinitionP95Ms": 10, "warmReferencesP95Ms": 10,
                             "peakSampledMemoryBytes": 1500}}

    def verify(self, repeats=20, system=None, started="2026-12-11T10:02:00+00:00"):
        self.path.write_text(json.dumps(self.plan), encoding="utf-8")
        bound = SimpleNamespace(record=self.record, oracleSHA256="o", spec={"warmRepeats": 20})
        return kubernetes.verify_navigation_plan(self.path, bound, "c", started, system or self.system, repeats)

    def test_a_plan_frozen_from_the_oracle_calibration_applies(self):
        budget = self.verify()
        self.assertEqual(budget["max"], self.plan["max"])
        self.assertEqual(budget["oracle"]["peakSampledMemoryBytes"], 1000)

    def test_a_plan_for_other_inputs_does_not_apply(self):
        def limits(**changes):
            return lambda: self.plan["max"].update(changes)

        cases = [
            (lambda: self.plan.update(candidateSHA256="other"), "different candidate or oracle"),
            (lambda: self.plan.update(baselineSHA256="other"), "different candidate or oracle"),
            (lambda: self.plan["max"].pop("warmDefinitionP95Ms"), "must limit exactly"),
            (limits(steadyMemoryBytes=1), "must limit exactly"),
            (limits(warmDefinitionP95Ms=float("inf")), "must limit exactly"),
            (lambda: self.record.update(calibration=None), "not calibrated on this host"),
            (lambda: self.record["calibration"].update(system={"logicalCPUs": 8}), "not calibrated on this host"),
            (lambda: self.record["calibration"].update(loadBefore=[7.0, 1.0, 1.0]), "load"),
            (lambda: self.record["calibration"].pop("loadAfter"), "load after the calibration"),
            (lambda: self.record["metrics"].update(warmDefinitionP95Ms=50.0), "differs from its raw timing"),
            (lambda: self.plan.update(frozenAt="2026-12-11T09:59:00+00:00"), "frozen after the calibration"),
            (lambda: self.plan.update(frozenAt="2026-12-11T10:03:00+00:00"), "before this run"),
        ]
        for change, message in cases:
            with self.subTest(message=message):
                self.setUp()
                change()
                with self.assertRaisesRegex(ValueError, message):
                    self.verify()
        self.setUp()
        with self.assertRaisesRegex(ValueError, "other warm rounds"):
            self.verify(repeats=10)

    def test_a_missing_or_unusable_plan_leaves_no_limits(self):
        args = SimpleNamespace(navigation_plan=None)
        self.assertEqual(kubernetes.navigation_budget(args, None, Path("."), "now"), {"reason": "missing frozen navigation budget"})
        args = SimpleNamespace(navigation_plan=self.path, broker=self.path, go="go", warm_repeats=20, timeout=1)
        with mock.patch.object(kubernetes.runtime, "observed_system", return_value=self.system):
            budget = kubernetes.navigation_budget(args, None, Path("."), "now")
        self.assertNotIn("max", budget)
        self.assertIn("the navigation plan does not apply", budget["reason"])


class VendorScenarioTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="k8s-vendor-")
        self.addCleanup(directory.cleanup)
        base = Path(directory.name).resolve()
        self.root, self.cache = base / "product", base / "modcache"
        write(self.root, {"vendor/modules.txt": "# k8s.io/klog/v2 v2.140.0\n## explicit; go 1.21\n",
                          "pkg/scheduler/schedule_one.go": "package scheduler\n"})
        self.cache.mkdir()
        self.manifest = self.root / "vendor/modules.txt"
        self.original = self.manifest.read_bytes()
        self.answers = pinned_answers()
        self.control = PLAN["controls"]["vendor"]
        self.tree = SimpleNamespace(root=self.root, env={}, scope=None, files=set(),
                                    queries=[{"id": self.control["query"], "file": "pkg/scheduler/schedule_one.go"}])
        self.lane = SimpleNamespace(spec={"moduleCache": str(self.cache)}, record={"answers": self.answers})

    def scenario(self, resident, after, diagnostic=None):
        replies = iter(resident)
        load = self.control["indexedError"]
        sections = {"vendor": {"status": "RUNNING"}}
        args = SimpleNamespace(go=Path("/go"), backend=Path("/gopls"), timeout=600)

        def answers(*_args):
            effect = next(after)
            if isinstance(effect, BaseException):
                raise effect
            return effect, {}

        after = iter(after)
        with ExitStack() as patches:
            patches.enter_context(mock.patch.object(kubernetes, "RETIRED_WATCH_SECONDS", 0))
            patches.enter_context(mock.patch.object(kubernetes.time, "sleep"))
            patches.enter_context(mock.patch.object(kubernetes.controls, "vendor_replacement",
                                                    lambda root, spec, replace: (self.manifest, self.original, b"broken\n")))
            patches.enter_context(mock.patch.object(kubernetes.controls, "vendor_diagnostic", diagnostic or (
                lambda *_args: {"message": self.control["diagnosticText"], "method": "private-gopls-check-stderr"})))
            patches.enter_context(mock.patch.object(kubernetes.controls, "refuse_resident_definition",
                                                    lambda *_args: next(replies)))
            patches.enter_context(mock.patch.object(kubernetes, "attach_refusal", lambda *_args: {
                "outcome": "REFUSED", "errorCode": load, "stage": "attach"}))
            patches.enter_context(mock.patch.object(kubernetes, "reconnect", lambda *_args: {
                "answers": self.answers, "mainModules": 36, "elapsedMs": 5.0, "retries": [], "runtime": {}}))
            patches.enter_context(mock.patch.object(kubernetes.navigation, "mcp_answers", answers))
            kubernetes.isolated(sections, "vendor", lambda: kubernetes.vendor_scenario(
                args, self.root.parent, Path("/r"), {}, "resident", self.lane, self.tree, self.control,
                sections["vendor"], 36))
        self.assertEqual(self.manifest.read_bytes(), self.original)
        return sections["vendor"]

    def refusal(self):
        return {"outcome": "REFUSED", "errorCode": self.control["indexedError"]}

    def test_explicit_refusals_and_a_recovered_client_pass(self):
        row = self.scenario([self.refusal(), self.refusal()], [self.answers])
        self.assertEqual((row["status"], row["reason"]), ("PASS", None))
        self.assertEqual([item["code"] for item in row["resident"]], [self.control["indexedError"]] * 2)
        self.assertTrue(row["restored"] and row["moduleCacheUnchanged"])

    def test_an_old_answer_while_corrupted_fails_and_keeps_the_evidence(self):
        row = self.scenario([self.refusal(), {"outcome": "ACCEPTED"}], [self.answers])
        self.assertEqual(row["status"], "FAIL")
        self.assertIn("previous graph", row["reason"])
        self.assertEqual(row["resident"][-1], {"kind": "ok", "matches": False})

    def test_a_host_error_during_the_repair_keeps_a_confirmed_failure(self):
        snapshots = iter([guard.snapshot_checkout, guard.snapshot_checkout])

        def snapshot(root):
            step = next(snapshots, None)
            if step is None:
                raise OSError("input/output error")
            return step(root)

        for resident, status in (([self.refusal(), {"outcome": "ACCEPTED"}], "FAIL"),
                                 ([self.refusal(), self.refusal()], "BLOCKED")):
            snapshots = iter([guard.snapshot_checkout] * 2)
            with self.subTest(status=status), mock.patch.object(kubernetes.guard, "read_only_checkout", nullcontext), \
                    mock.patch.object(kubernetes.guard, "snapshot_checkout", snapshot):
                row = self.scenario(resident, [self.answers])
                self.assertEqual(row["status"], status)
                self.assertIn("previous graph" if status == "FAIL" else "input/output error", row["reason"])

    def test_an_overwritten_cache_file_fails(self):
        cached = self.cache / "example.com/dep@v1.0.0/dep.go"
        write(self.cache, {"example.com/dep@v1.0.0/dep.go": "package dep\n"})

        def overwrite(*_args):
            cached.write_text("package bad\n")
            return {"message": self.control["diagnosticText"], "method": "private-gopls-check-stderr"}

        row = self.scenario([self.refusal(), self.refusal()], [self.answers], diagnostic=overwrite)
        self.assertEqual((row["status"], row["moduleCacheUnchanged"]), ("FAIL", False))
        self.assertIn("module cache", row["reason"])

    def test_an_answer_outside_the_repaired_graph_fails(self):
        row = self.scenario([self.refusal(), self.refusal()],
                            [ValueError("native location outside selected source files")])
        self.assertEqual(row["status"], "FAIL")
        self.assertIn("outside the repaired graph", row["reason"])

    def test_an_oracle_that_cannot_confirm_the_failure_blocks_and_restores(self):
        def unconfirmed(*_args):
            raise ValueError("the Go SDK and private gopls must report the frozen vendor load failure")

        row = self.scenario([], [], diagnostic=unconfirmed)
        self.assertEqual(row["status"], "BLOCKED")
        self.assertIsNone(row["resident"])
        self.assertIn("could not confirm", row["reason"])


class BindLaneTests(unittest.TestCase):
    def test_a_scope_outside_the_prepared_checkout_is_blocked(self):
        with tempfile.TemporaryDirectory(prefix="k8s-bind-") as directory:
            prepared = Path(directory).resolve()
            (prepared / "repository").mkdir()
            spec = {"profileID": "staging-api", **PLAN["refusals"]["narrowed"], "original": {"roots": {"checkout": "/elsewhere/staging/src/k8s.io/api",
                                                                     "repository": "/elsewhere"}}}
            loaded = {Path("s"): spec, Path("o"): {}}
            with mock.patch.object(kubernetes.profiles, "load", lambda path: loaded[path]), \
                    mock.patch.object(kubernetes.restart, "verify_inputs", return_value=({}, [])), \
                    self.assertRaisesRegex(kubernetes.Blocked, "outside the prepared checkout"):
                kubernetes.bind_lane(SimpleNamespace(), "narrowed", Path("s"), Path("o"), prepared, PLAN)


    def test_a_scope_without_its_catalog_refusals_is_blocked(self):
        for key in kubernetes.LANES:
            for name in kubernetes.REFUSALS:
                pinned = PLAN["refusals"][key]
                spec = {"profileID": PLAN["profiles"][key], **pinned, name: {} if pinned[name] else {"x": "not_ready"}}
                with self.subTest(lane=key, refusals=name), \
                        mock.patch.object(kubernetes.profiles, "load", lambda path: spec), \
                        mock.patch.object(kubernetes.restart, "verify_inputs", return_value=({}, [])), \
                        self.assertRaisesRegex(kubernetes.Blocked, name):
                    kubernetes.bind_lane(SimpleNamespace(), key, Path("s"), Path("o"), Path("/prepared"), PLAN)


class NativeInputsTests(unittest.TestCase):
    def test_one_deadline_bounds_the_whole_check(self):
        with tempfile.TemporaryDirectory(prefix="k8s-native-") as directory, \
                self.assertRaisesRegex(TimeoutError, "within 0 s"):
            kubernetes.native_inputs_problem("go", directory, {}, [], 0)


class ArgumentTests(unittest.TestCase):
    def parse(self, *extra):
        base = ["--prepared", "p", "--scope", "s", "--oracle", "o", "--broker", "/b", "--backend", "/g",
                "--backend-manifest", "m", "--output", "out"]
        with redirect_stderr(io.StringIO()):
            return kubernetes.parse_args(base + list(extra))

    def test_arguments_require_complete_pairs_and_the_initialization_window(self):
        self.assertEqual(self.parse().warm_repeats, 20)
        for extra in (["--timeout", "120"], ["--warm-repeats", "21"], ["--narrowed-scope", "x"],
                      ["--test-excluded-oracle", "x"], ["--recovery-plan", "x"], ["--log-dir", "/nonexistent/k8s"]):
            with self.subTest(extra=extra), self.assertRaises(SystemExit):
                self.parse(*extra)

    def test_results_and_logs_stay_outside_the_prepared_checkout(self):
        with tempfile.TemporaryDirectory(prefix="k8s-destinations-") as directory:
            base = Path(directory)
            (base / "prepared/repository/logs").mkdir(parents=True)
            (base / "link").symlink_to(base / "prepared/repository", target_is_directory=True)
            prepared = ("--prepared", str(base / "prepared"))
            self.assertEqual(self.parse(*prepared, "--output", str(base / "prepared/result.json")).prepared,
                             base / "prepared")
            for extra in (["--output", str(base / "prepared/repository/result.json")],
                          ["--output", str(base / "link/result.json")],
                          ["--log-dir", str(base / "prepared/repository/logs")]):
                with self.subTest(extra=extra[0]), self.assertRaises(SystemExit):
                    self.parse(*prepared, *extra)


def write(root, files):
    for name, text in files.items():
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")


WORKSPACE = {
    "go.mod": "module example.com/root\n\ngo 1.24\n\nrequire (\n\texample.com/api v0.0.0\n\texample.com/dep v1.0.0\n)\n\n"
              "replace (\n\texample.com/api => ./staging/src/example.com/api\n\texample.com/dep => ./third_party/dep\n)\n",
    "go.work": "go 1.24\n\nuse (\n\t.\n\t./staging/src/example.com/api\n)\n",
    "staging/src/example.com/api/go.mod": "module example.com/api\n\ngo 1.24\n",
    "staging/src/example.com/api/core/types.go": "package core\n\ntype Pod struct{ Name string }\n\n"
                                                 "func (in *Pod) DeepCopy() *Pod { out := *in; return &out }\n",
    "staging/src/example.com/api/core/types_test.go": "package core\n\nimport \"testing\"\n\n"
                                                      "func TestDeepCopy(t *testing.T) { _ = (&Pod{}).DeepCopy() }\n",
    "third_party/dep/go.mod": "module example.com/dep\n\ngo 1.24\n",
    "third_party/dep/log.go": "package dep\n\nfunc FromContext() string { return \"log\" }\n",
    "pkg/scheduler/schedule.go": "package scheduler\n\nimport (\n\t\"example.com/api/core\"\n\t\"example.com/dep\"\n)\n\n"
                                 "func Schedule(pod *core.Pod) string { _ = pod.DeepCopy(); return dep.FromContext() }\n",
}
MARKER = "# example.com/dep v1.0.0 => ./third_party/dep\n## explicit; go 1.24\n"


@unittest.skipIf(GO is None, "go is not installed")
class WorkspaceFixtureTests(unittest.TestCase):
    """A small vendored workspace with a staging-style local module, built offline in owned directories."""

    @classmethod
    def setUpClass(cls):
        cls.temporary = tempfile.TemporaryDirectory(prefix="k8s-fixture-")
        cls.base = Path(cls.temporary.name).resolve()
        cls.go = scale.resolve_go(scale.absolute_program(GO))
        cls.repository = cls.base / "repository"
        write(cls.repository, WORKSPACE)
        (cls.base / "home").mkdir()
        cls.cache = cls.base / "modcache"
        cls.cache.mkdir()
        cls.env = dict(scale.environment(cls.base, cls.go, offline=True), GOFLAGS="", GOMODCACHE=str(cls.cache),
                       GOWORK=str(cls.repository / "go.work"))
        subprocess.run([cls.go, "work", "vendor"], cwd=cls.repository, env=cls.env, check=True, capture_output=True,
                       timeout=120)
        cls.env["GOFLAGS"] = "-mod=vendor"
        if GIT:
            git_env = dict(cls.env, GIT_AUTHOR_DATE="2026-12-01T00:00:00Z", GIT_COMMITTER_DATE="2026-12-01T00:00:00Z")
            for command in (["init", "-q"], ["add", "-A"],
                            ["-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "f"]):
                scale.git(cls.repository, *command, env=git_env)
            cls.revision = scale.git(cls.repository, "rev-parse", "HEAD", env=git_env)

    @classmethod
    def tearDownClass(cls):
        cls.temporary.cleanup()

    def lane(self, root, tests=True):
        spec = {"profileID": "fixture", "target": "linux/amd64", "moduleMode": "vendor", "cgo": False, "tags": [],
                "indexTests": tests, "moduleCache": str(self.cache), "warmRepeats": 0}
        queries = [{"id": "pod", "file": "pkg/scheduler/schedule.go"}]
        return SimpleNamespace(key="full", spec=spec, record={}, queries=queries, refusals=[])

    def section(self, root):
        return {"roots": {"checkout": str(root)}, "workspace": str(root / "go.work"),
                "patterns": ["./...", "./staging/src/example.com/api/..."]}

    def test_native_inputs_are_complete_until_the_vendor_marker_breaks(self):
        manifest = self.repository / "vendor/modules.txt"
        original = manifest.read_bytes()
        self.assertIn(MARKER.encode(), original)
        self.assertIsNone(kubernetes.native_inputs_problem(self.go, self.repository, self.env, [], 120))
        try:
            manifest.write_bytes(original.replace(MARKER.encode(), MARKER.replace("explicit; ", "").encode()))
            problem = kubernetes.native_inputs_problem(self.go, self.repository, self.env, [], 120)
        finally:
            manifest.write_bytes(original)
        self.assertIn(kubernetes.NATIVE_REMEDY, problem)

    def selected(self, lane, section, work):
        """Run lane_tree once to learn the inventory, then again with an oracle that reports it."""
        args = SimpleNamespace(go=self.go, timeout=120)
        lane.record = {}
        with self.assertRaisesRegex(restart.Blocked, "differs from its oracle's inventory") as raised:
            kubernetes.lane_tree(args, lane, section, work / "first")
        lane.record = ast.literal_eval(str(raised.exception).split("inventory: ", 1)[1])
        return kubernetes.lane_tree(args, lane, section, work / "second")

    def test_lane_tree_selects_vendored_and_staging_sources(self):
        lane = self.lane(self.repository)
        with tempfile.TemporaryDirectory(prefix="k8s-tree-") as directory:
            tree = self.selected(lane, self.section(self.repository), Path(directory))
        self.assertEqual(tree.inventory["packages"], lane.record["packages"])
        self.assertIn(("checkout", "vendor/example.com/dep/log.go"), tree.files)
        self.assertIn(("checkout", "staging/src/example.com/api/core/types_test.go"), tree.files)
        self.assertEqual(tree.queries, lane.queries)
        self.assertEqual(tree.env["GOWORK"], str(self.repository / "go.work"))

    def test_lane_tree_rebases_narrowed_queries_onto_the_staging_root(self):
        lane = self.lane(self.repository, tests=False)
        lane.spec["moduleMode"] = "readonly"
        lane.queries = [{"id": "pod", "file": "staging/src/example.com/api/core/types.go"}]
        root = self.repository / "staging/src/example.com/api"
        section = {"roots": {"checkout": str(root), "repository": str(self.repository)}, "workspace": "off",
                   "patterns": ["./..."]}
        with tempfile.TemporaryDirectory(prefix="k8s-tree-") as directory:
            tree = self.selected(lane, section, Path(directory))
        self.assertEqual(tree.queries, [{"id": "pod", "file": "core/types.go"}])
        self.assertEqual(lane.queries[0]["file"], "staging/src/example.com/api/core/types.go")
        self.assertEqual(tree.files, {("checkout", "core/types.go")})
        self.assertEqual(tree.repository, self.repository)

    def test_lane_tree_compares_a_test_excluded_lane_with_the_mirror_of_its_oracle(self):
        with tempfile.TemporaryDirectory(prefix="k8s-tree-") as directory:
            root = Path(directory).resolve() / "repository"
            shutil.copytree(self.repository, root, symlinks=True)
            (root / "pkg/onlytests").mkdir()
            (root / "pkg/onlytests/only_test.go").write_text("package onlytests\n", encoding="utf-8")
            lane = self.lane(root, tests=False)
            args, work = SimpleNamespace(go=self.go, timeout=120), Path(directory) / "work"
            work.mkdir()
            whole = self.selected(lane, self.section(root), work / "plain").inventory
            name = "example.com/root/pkg/onlytests"
            lane.record = {"packages": whole["packages"] - 1, "selectedGoFiles": whole["selectedGoFiles"],
                           "testExcludedProof": {"removedTestOnlyPackages": [name]}}
            tree = kubernetes.lane_tree(args, lane, self.section(root), work / "mirror")
            self.assertEqual(tree.inventory, {"packages": whole["packages"] - 1,
                                              "selectedGoFiles": whole["selectedGoFiles"]})
            lane.record["testExcludedProof"] = {"removedTestOnlyPackages": []}
            with self.assertRaisesRegex(restart.Blocked, "other test-only packages"):
                kubernetes.lane_tree(args, lane, self.section(root), work / "other")

    @unittest.skipIf(GIT is None, "git is not installed")
    def test_worktrees_are_exact_copies_and_are_removed_even_after_a_failure(self):
        before = guard.snapshot_checkout(self.repository)
        git_env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
        with tempfile.TemporaryDirectory(prefix="k8s-trees-") as directory:
            work = Path(directory) / "trees"
            problems = []
            with self.assertRaises(RuntimeError):
                with kubernetes.worktrees(self.repository, self.revision, work, ["oracle", "product"], git_env,
                                          problems) as roots:
                    self.assertEqual([root.name for root in roots], ["oracle", "product"])
                    for root in roots:
                        self.assertEqual(guard.snapshot_checkout(root)["sha256"], before["sha256"])
                    moved = kubernetes.rebase(self.section(self.repository), self.repository, roots[1])
                    self.assertEqual(moved["workspace"], str(roots[1] / "go.work"))
                    raise RuntimeError("scenario failed")
            self.assertFalse((work / "oracle").exists())
            self.assertEqual(problems, [])
            listed = scale.git(self.repository, "worktree", "list", "--porcelain", env=git_env)
            self.assertEqual(listed.count("worktree "), 1)
        self.assertEqual(guard.snapshot_checkout(self.repository)["sha256"], before["sha256"])

    @unittest.skipIf(GIT is None, "git is not installed")
    def test_cleanup_removes_its_own_broken_entries_and_keeps_foreign_ones(self):
        git_env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
        with tempfile.TemporaryDirectory(prefix="k8s-foreign-") as directory:
            foreign = Path(directory).resolve() / "foreign"
            scale.git(self.repository, "worktree", "add", "--quiet", "--detach", str(foreign), self.revision, env=git_env)
            # Its directory is missing now, as on an unmounted volume.
            foreign.rename(foreign.with_name("unmounted"))
            work, problems = Path(directory) / "trees", []
            with kubernetes.worktrees(self.repository, self.revision, work, ["oracle", "product"], git_env, problems) as roots:
                scale.git(self.repository, "worktree", "lock", str(roots[0]), env=git_env)
                shutil.rmtree(roots[1])
            listed = scale.git(self.repository, "worktree", "list", "--porcelain", env=git_env)
            self.assertIn(f"worktree {foreign.as_posix()}\n", listed)
            self.assertEqual(listed.count("worktree "), 2)
            self.assertEqual(len(problems), 1)
            self.assertIn("git worktree remove oracle failed", problems[0])
            scale.git(self.repository, "worktree", "remove", "--force", str(foreign), env=git_env)


if __name__ == "__main__":
    unittest.main()
