"""Regressions for the Kubernetes staging workspace driver (#242)."""

import ast
from contextlib import contextmanager, redirect_stderr
from copy import deepcopy
import io
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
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
GO = shutil.which("go")
GIT = shutil.which("git")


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
    full["initialization"] = {"attempts": [{"code": "timeout", "elapsedSeconds": 120.2},
                                           {"code": None, "elapsedSeconds": 18.0}]}
    full["metrics"] = dict.fromkeys(("firstCorrectAnswerMs", "warmDefinitionP50Ms", "warmDefinitionP95Ms",
                                     "warmReferencesP50Ms", "warmReferencesP95Ms", "sampledCPUSeconds",
                                     "peakSampledMemoryBytes", "steadyMemoryBytes"), 10.0)
    excluded = lane("testExcluded", answers, context="ctx-b")
    excluded["initialization"] = {"attempts": [{"code": None, "elapsedSeconds": 30.0}]}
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
        self.assertEqual(moved["roots"], {"checkout": "/w/product/staging/api", "repository": "/w/product"})
        self.assertEqual(moved["workspace"], "/w/product/go.work")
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
        self.assertEqual(verdict([{"code": None, "elapsedSeconds": 40.0}]), ("PASS", None))
        self.assertEqual(verdict([{"code": "timeout", "elapsedSeconds": 120.1},
                                  {"code": None, "elapsedSeconds": 21.0}]), ("PASS", None))
        self.assertEqual(verdict([])[0], "BLOCKED")
        self.assertEqual(verdict([{"code": None}])[0], "BLOCKED")
        for attempts, message in (
                ([{"code": "workspace_load_failed", "elapsedSeconds": 3.0}], "not the documented"),
                ([{"code": "client error: protocol stream closed", "elapsedSeconds": 3.0}], "not the documented"),
                ([{"code": "timeout", "elapsedSeconds": 30.0}, {"code": None, "elapsedSeconds": 1.0}], "before the"),
                ([{"code": "timeout", "elapsedSeconds": 200.0}, {"code": None, "elapsedSeconds": 1.0}], "not bounded"),
                ([{"code": None, "elapsedSeconds": 140.0}], "past the"),
                ([{"code": "timeout", "elapsedSeconds": 121.0}], "no attach completed")):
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
        refused = {"outcome": "REFUSED", "errorCode": control["indexedError"]}
        return control, {"resident": dict(refused), "newClient": dict(refused, stage="attach"),
                         "diagnostic": {"message": control["diagnosticText"]}, "restored": True,
                         "moduleCacheUnchanged": True, "residentAfterRepair": {"kind": "ok", "matches": True},
                         "reconnected": {"answers": self.answers}}

    def test_vendor_failure_must_stay_explicit_and_recover(self):
        control, row = self.vendor_row()
        self.assertEqual(kubernetes.vendor_verdict(row, control, self.answers), ("PASS", None))
        errored = dict(row, residentAfterRepair={"kind": "error", "code": "stale_generation"})
        self.assertEqual(kubernetes.vendor_verdict(errored, control, self.answers)[0], "PASS")
        cases = [
            (dict(row, resident={"outcome": "ACCEPTED"}), "previous graph"),
            (dict(row, newClient={"outcome": "REFUSED", "errorCode": "not_ready"}), "not refused"),
            (dict(row, restored=False), "baseline"),
            (dict(row, moduleCacheUnchanged=False), "module cache"),
            (dict(row, residentAfterRepair={"kind": "ok", "matches": False}), "different graph"),
            (dict(row, reconnected={"answers": {}}), "reconnected"),
        ]
        for changed, message in cases:
            with self.subTest(message=message):
                status, reason = kubernetes.vendor_verdict(changed, control, self.answers)
                self.assertEqual(status, "FAIL")
                self.assertIn(message, reason)
        self.assertEqual(kubernetes.vendor_verdict(dict(row, reconnected=None), control, self.answers)[0], "BLOCKED")
        self.assertEqual(kubernetes.vendor_verdict(dict(row, diagnostic={}), control, self.answers)[0], "BLOCKED")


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
        ]
        for change, criterion, status in cases:
            with self.subTest(criterion=criterion, status=status):
                result = complete_result()
                change(result["sections"])
                self.assertEqual(kubernetes.reduce_result(result, PLAN)["criteria"][criterion]["status"], status)

    def test_a_changed_prepared_checkout_fails(self):
        result = complete_result()
        result["checkouts"]["repository"]["afterSHA256"] = "b" * 64
        verdict = kubernetes.reduce_result(result, PLAN)
        self.assertEqual(verdict["status"], "FAIL")
        self.assertEqual(verdict["criteria"]["preparedCheckout"]["status"], "FAIL")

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
    def attach(self, outcomes, timeout=600):
        calls = iter(outcomes)

        @contextmanager
        def fake(*_args, **_kwargs):
            outcome = next(calls)
            if isinstance(outcome, BaseException):
                raise outcome
            yield outcome

        attempts = []
        args = SimpleNamespace(timeout=timeout)
        tree = SimpleNamespace(root=Path("/w"))
        with mock.patch.object(kubernetes, "client", fake), tempfile.TemporaryFile() as _, \
                kubernetes.ExitStack() as stack:
            peer = kubernetes.first_attach(args, stack, Path("/r"), tree, {}, "default", SimpleNamespace(tree=None),
                                           attempts)
        return peer, attempts

    def test_first_attach_retries_only_the_documented_timeout(self):
        timeout = scale.RPCError("initialize", -32803, {"code": "timeout"})
        peer, attempts = self.attach([timeout, timeout, "peer"])
        self.assertEqual(peer, "peer")
        self.assertEqual([row["code"] for row in attempts], ["timeout", "timeout", None])
        peer, attempts = self.attach([scale.RPCError("initialize", -32603, {"code": "workspace_load_failed"}), "peer"])
        self.assertIsNone(peer)
        self.assertEqual([row["code"] for row in attempts], ["workspace_load_failed"])
        peer, attempts = self.attach([timeout, "peer"], timeout=0)
        self.assertIsNone(peer)

    def test_first_attach_records_a_client_error_before_raising_it(self):
        attempts = []

        @contextmanager
        def broken(*_args, **_kwargs):
            raise EOFError("protocol stream closed")
            yield

        with mock.patch.object(kubernetes, "client", broken), kubernetes.ExitStack() as stack:
            with self.assertRaises(EOFError):
                kubernetes.first_attach(SimpleNamespace(timeout=600), stack, Path("/r"), SimpleNamespace(root=Path("/w")),
                                        {}, "default", SimpleNamespace(tree=None), attempts)
        self.assertEqual(attempts[0]["code"], "client error: protocol stream closed")

    def test_settle_repeats_transient_refusals_until_the_deadline(self):
        rows = iter([{"errorCode": "not_ready"}, {"errorCode": "timeout"}, {"errorCode": "workspace_load_failed"}])
        with mock.patch.object(kubernetes.time, "sleep"):
            settled = kubernetes.settle(lambda: next(rows), kubernetes.time.monotonic() + 60)
        self.assertEqual(settled["attempts"], ["not_ready", "timeout", "workspace_load_failed"])
        settled = kubernetes.settle(lambda: {"errorCode": "not_ready"}, 0)
        self.assertEqual(settled["attempts"], ["not_ready"])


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

    @unittest.skipIf(GIT is None, "git is not installed")
    def test_worktrees_are_exact_copies_and_are_removed_even_after_a_failure(self):
        before = guard.snapshot_checkout(self.repository)
        git_env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
        with tempfile.TemporaryDirectory(prefix="k8s-trees-") as directory:
            work = Path(directory) / "trees"
            with self.assertRaises(RuntimeError):
                with kubernetes.worktrees(self.repository, self.revision, work, ["oracle", "product"], git_env) as roots:
                    self.assertEqual([root.name for root in roots], ["oracle", "product"])
                    for root in roots:
                        self.assertEqual(guard.snapshot_checkout(root)["sha256"], before["sha256"])
                    moved = kubernetes.rebase(self.section(self.repository), self.repository, roots[1])
                    self.assertEqual(moved["workspace"], str(roots[1] / "go.work"))
                    raise RuntimeError("scenario failed")
            self.assertFalse((work / "oracle").exists())
            listed = scale.git(self.repository, "worktree", "list", "--porcelain", env=git_env)
            self.assertEqual(listed.count("worktree "), 1)
        self.assertEqual(guard.snapshot_checkout(self.repository)["sha256"], before["sha256"])


if __name__ == "__main__":
    unittest.main()
