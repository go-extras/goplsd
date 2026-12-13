"""Regressions for the Prometheus label-implementation driver."""

from contextlib import redirect_stderr
from datetime import datetime, timedelta, timezone
import io
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

import acceptance_prometheus as prometheus


def span(path, line, root="checkout"):
    return [root, path, line, 6, line, 24]


def answers(implementation, extra=()):
    labels = prometheus.label_file(implementation)
    return {prometheus.TYPE_QUERY: {"definition": [span(labels, 30)]},
            prometheus.IMPLEMENTATION_QUERY: {"definition": [span(labels, 28)]},
            prometheus.PARSER_QUERY: {"definition": [span(prometheus.PARSER_FILE, 900)],
                                      "references": [span("promql/parser/parse.go", 61)]},
            **dict(extra)}


def recipes():
    return {name: prometheus.expected_recipe(name) for name in prometheus.PROFILES}


def observed(wrong=None, value=True):
    rows = {}
    for name, implementation in prometheus.IMPLEMENTATIONS.items():
        expected = answers(implementation)
        product = answers("stringlabels") if name == wrong else expected
        rows[name] = {"oracle": expected, "product": product, "declaredValue": value}
    return rows


def refused(code, **extra):
    return dict({"outcome": "REFUSED", "errorCode": code, "fallback": False}, **extra)


class CatalogTests(unittest.TestCase):
    def test_the_pinned_catalogs_hold_every_profile_of_the_story(self):
        found = prometheus.check_catalog()
        self.assertEqual(set(found), set(prometheus.PROFILES))
        self.assertEqual(found["slice-labels"]["tags"], ["slicelabels"])
        self.assertEqual(found["dedupe-labels"]["definitionFiles"][prometheus.IMPLEMENTATION_QUERY][1],
                         "model/labels/labels_dedupelabels.go")
        self.assertIs(found[prometheus.WITHOUT_TESTS]["indexTests"], False)

    def test_recipes_separate_the_implementations_and_the_test_scope(self):
        rows = recipes()
        files = {name: row["definitionFiles"][prometheus.TYPE_QUERY][1] for name, row in rows.items()}
        self.assertEqual(len({files[name] for name in prometheus.IMPLEMENTATIONS}), 3)
        self.assertEqual(files[prometheus.WITHOUT_TESTS], files["string-labels"])
        self.assertEqual(rows[prometheus.WITHOUT_TESTS]["refusals"],
                         {prometheus.TEST_QUERY: prometheus.TEST_REFUSAL})
        self.assertEqual(rows["string-labels"]["refusals"], {})

    def test_the_remedy_names_the_profile_and_the_native_preflight(self):
        text = prometheus.remedy("dedupe-labels")
        self.assertIn("--profile dedupe-labels", text)
        self.assertIn("--native-preflight", text)


class ImplementationTests(unittest.TestCase):
    def test_every_implementation_must_resolve_its_own_file(self):
        self.assertEqual(prometheus.implementations_verdict(observed(), recipes()), ("PASS", None))
        status, reason = prometheus.implementations_verdict(observed(wrong="dedupe-labels"), recipes())
        self.assertEqual(status, "FAIL")
        self.assertIn("dedupe-labels", reason)

    def test_the_declared_value_must_name_the_implementation(self):
        status, reason = prometheus.implementations_verdict(observed(value=False), recipes())
        self.assertEqual(status, "FAIL")
        self.assertIn("ImplementationName", reason)

    def test_a_wrong_oracle_or_a_missing_profile_blocks(self):
        rows = observed()
        rows["slice-labels"]["oracle"] = answers("dedupelabels")
        self.assertEqual(prometheus.implementations_verdict(rows, recipes())[0], "BLOCKED")
        rows = observed()
        del rows["dedupe-labels"]
        self.assertEqual(prometheus.implementations_verdict(rows, recipes())[0], "BLOCKED")

    def test_the_declared_value_is_read_from_the_definition_line(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / prometheus.label_file("slicelabels")
            path.parent.mkdir(parents=True)
            lines = ["// line"] * 28 + ['const ImplementationName = "slicelabels"']
            path.write_text("\n".join(lines) + "\n", encoding="utf-8")
            found = answers("slicelabels")
            self.assertTrue(prometheus.declared_value(directory, found, "slicelabels"))
            self.assertFalse(prometheus.declared_value(directory, found, "dedupelabels"))
            moved = {prometheus.IMPLEMENTATION_QUERY: {"definition": [span(prometheus.label_file("slicelabels"), 27)]}}
            self.assertFalse(prometheus.declared_value(directory, moved, "slicelabels"))
            self.assertFalse(prometheus.declared_value(directory, {}, "slicelabels"))


class ParserTests(unittest.TestCase):
    def rows(self):
        rows = observed()
        rows[prometheus.WITHOUT_TESTS] = dict(rows["string-labels"])
        return rows

    def test_the_parser_must_match_the_oracle_in_every_profile(self):
        self.assertEqual(prometheus.parser_verdict(self.rows()), ("PASS", None))
        rows = self.rows()
        rows["slice-labels"]["product"] = answers("slicelabels", {prometheus.PARSER_QUERY: {"definition": []}})
        self.assertEqual(prometheus.parser_verdict(rows)[0], "FAIL")

    def test_an_oracle_outside_the_generated_file_or_without_references_blocks(self):
        rows = self.rows()
        rows["string-labels"]["oracle"] = answers("stringlabels", {
            prometheus.PARSER_QUERY: {"definition": [span("promql/parser/parse.go", 3)], "references": [span("a", 1)]}})
        self.assertEqual(prometheus.parser_verdict(rows)[0], "BLOCKED")
        rows = self.rows()
        rows["dedupe-labels"]["oracle"] = answers("dedupelabels", {
            prometheus.PARSER_QUERY: {"definition": [span(prometheus.PARSER_FILE, 900)], "references": []}})
        self.assertEqual(prometheus.parser_verdict(rows)[0], "BLOCKED")
        rows = self.rows()
        del rows[prometheus.WITHOUT_TESTS]
        self.assertEqual(prometheus.parser_verdict(rows)[0], "BLOCKED")


class TestScopeTests(unittest.TestCase):
    def arms(self):
        test = {prometheus.TEST_QUERY: {"definition": [span("promql/engine.go", 400)],
                                        "references": [span("promql/engine_test.go", 50)]},
                "engine-constructor": {"references": [span("promql/engine.go", 400), span("promql/engine_test.go", 50)]}}
        included = answers("stringlabels", test)
        excluded = answers("stringlabels", {"engine-constructor": {"references": [span("promql/engine.go", 400)]}})
        refusals = {"indexed": refused(prometheus.TEST_REFUSAL), "hybrid": refused(prometheus.TEST_REFUSAL)}
        return ({"oracle": included, "product": included}, {"oracle": excluded, "product": excluded}, refusals)

    def test_the_test_probe_answers_with_tests_and_is_refused_without(self):
        self.assertEqual(prometheus.tests_verdict(*self.arms()), ("PASS", None))

    def test_a_fallback_or_another_code_fails(self):
        included, excluded, refusals = self.arms()
        refusals["hybrid"] = dict(refusals["hybrid"], fallback=True)
        self.assertEqual(prometheus.tests_verdict(included, excluded, refusals)[0], "FAIL")
        included, excluded, refusals = self.arms()
        refusals["indexed"] = refused("not_ready")
        self.assertEqual(prometheus.tests_verdict(included, excluded, refusals)[0], "FAIL")

    def test_wrong_answers_fail_and_indistinct_oracles_block(self):
        included, excluded, refusals = self.arms()
        excluded["product"] = included["product"]
        self.assertEqual(prometheus.tests_verdict(included, excluded, refusals)[0], "FAIL")
        included, excluded, refusals = self.arms()
        excluded["oracle"] = excluded["product"] = {key: value for key, value in included["oracle"].items()
                                                    if key != prometheus.TEST_QUERY}
        self.assertEqual(prometheus.tests_verdict(included, excluded, refusals)[0], "BLOCKED")
        self.assertEqual(prometheus.tests_verdict(None, excluded, refusals)[0], "BLOCKED")


class FailureTests(unittest.TestCase):
    def test_diagnostics_separate_the_edited_build(self):
        states = {"edited": {"marker": True}}
        rows = {"edited": {"marker": True}, "bystander": {"marker": False}, "otherCheckout": {"marker": False},
                "restored": {"marker": False}}
        self.assertEqual(prometheus.diagnostics_verdict(rows, states), ("PASS", None))
        self.assertEqual(prometheus.diagnostics_verdict(dict(rows, bystander={"marker": True}), states)[0], "FAIL")
        self.assertEqual(prometheus.diagnostics_verdict(rows, {"edited": {"marker": False}})[0], "BLOCKED")
        self.assertEqual(prometheus.diagnostics_verdict(dict(rows, restored=None), states)[0], "BLOCKED")

    def conflict(self):
        row = {"refusals": {"indexed": refused(prometheus.LOAD_FAILURE), "hybrid": refused(prometheus.LOAD_FAILURE)},
               "diagnostics": {"marker": True}, "valid": {"status": "PASS"}, "repaired": {"status": "PASS"},
               "retained": {"status": "PASS"}}
        return row, {"conflicting": {"marker": True}, "valid": {"marker": False}}

    def test_conflicting_tags_are_refused_shown_and_repaired(self):
        self.assertEqual(prometheus.conflicting_verdict(*self.conflict()), ("PASS", None))

    def test_an_answer_or_a_fallback_for_conflicting_tags_fails(self):
        row, states = self.conflict()
        row["refusals"]["indexed"] = {"outcome": "ACCEPTED", "errorCode": None, "fallback": False}
        self.assertEqual(prometheus.conflicting_verdict(row, states)[0], "FAIL")
        row, states = self.conflict()
        row["refusals"]["hybrid"] = refused(prometheus.LOAD_FAILURE, fallback=True)
        self.assertEqual(prometheus.conflicting_verdict(row, states)[0], "FAIL")
        row, states = self.conflict()
        row["diagnostics"] = {"marker": False}
        self.assertEqual(prometheus.conflicting_verdict(row, states)[0], "FAIL")
        row, states = self.conflict()
        del row["repaired"]
        self.assertEqual(prometheus.conflicting_verdict(row, states)[0], "FAIL")

    def test_an_oracle_that_does_not_separate_the_tags_blocks(self):
        row, _ = self.conflict()
        self.assertEqual(prometheus.conflicting_verdict(row, {"conflicting": {"marker": False},
                                                              "valid": {"marker": False}})[0], "BLOCKED")
        self.assertEqual(prometheus.conflicting_verdict(row, {"conflicting": {"marker": True},
                                                              "valid": {"marker": True}})[0], "BLOCKED")

    def test_the_undefined_name_follows_the_import_block(self):
        source = (b"//go:build slicelabels\n\npackage labels\n\nimport (\n\t\"bytes\"\n\n"
                  b"\t\"github.com/cespare/xxhash/v2\"\n)\n\nconst ImplementationName = \"slicelabels\"\n")
        offset, line = prometheus.edit_point(source, prometheus.IMPORTS_END, b"var _ = x\n", "labels_slicelabels.go")
        self.assertEqual(source[:offset].splitlines()[-1], b")")
        self.assertEqual(line, 9)

    def test_the_native_check_reports_its_marker_and_refuses_a_failed_run(self):
        args = SimpleNamespace(backend=Path("/backend/gopls"), timeout=30)
        output = "labels_dedupelabels.go:28:7: ImplementationName redeclared in this block\n"
        with mock.patch.object(prometheus.subprocess, "run",
                               return_value=subprocess.CompletedProcess([], 0, output, "")) as run:
            row = prometheus.native_check(args, "/trees/slice", {}, "model/labels/labels_slicelabels.go",
                                          prometheus.REDECLARED)
        self.assertTrue(row["marker"])
        self.assertEqual(run.call_args.args[0], [str(args.backend), "check", "-severity=error",
                                                 "model/labels/labels_slicelabels.go"])
        with mock.patch.object(prometheus.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, "", "")):
            self.assertFalse(prometheus.native_check(args, "/", {}, "x.go", prometheus.REDECLARED)["marker"])
        with mock.patch.object(prometheus.subprocess, "run", return_value=subprocess.CompletedProcess([], 2, "", "")), \
                self.assertRaises(prometheus.Blocked):
            prometheus.native_check(args, "/", {}, "x.go", prometheus.REDECLARED)


class EnvironmentTests(unittest.TestCase):
    def test_each_checkout_uses_its_own_workspace(self):
        env = prometheus.workspace_env({"GOWORK": "/prepared/repository/go.work"}, Path("/trees/slice"))
        self.assertEqual(env["GOWORK"], str(Path("/trees/slice") / "go.work"))

    def test_tags_replace_earlier_tags_and_keep_other_flags(self):
        env = prometheus.tagged_env({"GOFLAGS": "-mod=readonly -tags=old"}, ["slicelabels", "dedupelabels"])
        self.assertEqual(env["GOFLAGS"], "-mod=readonly -tags=slicelabels,dedupelabels")
        self.assertEqual(prometheus.tagged_env({}, [])["GOFLAGS"], "-tags=")

    def test_the_workspace_patterns_cover_every_module(self):
        patterns = prometheus.module_patterns()
        self.assertIn("./...", patterns)
        self.assertIn("./web/ui/mantine-ui/src/promql/tools/...", patterns)
        self.assertEqual(len(patterns), len(prometheus.WORKSPACE_MODULES))


class BaseCommitTests(unittest.TestCase):
    def test_the_worktree_base_holds_the_ignored_workspace_sum(self):
        env = prometheus.git_environment()
        with tempfile.TemporaryDirectory() as directory:
            repository = Path(directory)

            def run(*words):
                return prometheus.git(repository, *words, env=env, timeout=60)

            run("init", "-q")
            (repository / ".gitignore").write_text("/go.work.sum\n")
            (repository / "go.work").write_text("go 1.27\n\nuse .\n")
            run("add", "--all")
            run("commit", "-q", "-m", "pinned")
            revision = run("rev-parse", "HEAD")
            self.assertEqual(prometheus.base_commit(repository, revision, env, 60), revision)
            (repository / "go.work.sum").write_text("example.com/a v1.0.0 h1:x\n")
            base = prometheus.base_commit(repository, revision, env, 60)
            self.assertNotEqual(base, revision)
            self.assertEqual(run("show", f"{base}:go.work.sum"), "example.com/a v1.0.0 h1:x")
            self.assertEqual(run("status", "--porcelain", "--ignored"), "!! go.work.sum")


class RegistrationTests(unittest.TestCase):
    def story(self):
        def spec(name):
            recipe = prometheus.expected_recipe(name)
            return {"target": recipe["target"], "tags": recipe["tags"], "indexTests": recipe["indexTests"],
                    "cgo": False, "moduleMode": "readonly"}

        bound = {name: SimpleNamespace(spec=spec(name), cache=Path("/cache")) for name in prometheus.PROFILES}
        story = prometheus.Story.__new__(prometheus.Story)
        story.args, story.bound, story.repository = SimpleNamespace(go=Path("/sdk/bin/go")), bound, Path("/repo")
        return story

    def test_every_profile_finds_each_checkouts_own_workspace(self):
        registered = self.story().registration()
        self.assertIn(registered["defaultProfile"], registered["profiles"])
        self.assertEqual(set(registered["profiles"]), set(prometheus.PROFILES))
        for row in registered["profiles"].values():
            self.assertEqual(row["gowork"], "")
            self.assertEqual(row["env"], {"GOMODCACHE": str(Path("/cache"))})
        self.assertEqual(registered["profiles"]["dedupe-labels"]["tags"], ["dedupelabels"])
        self.assertIs(registered["profiles"][prometheus.WITHOUT_TESTS]["indexTests"], False)

    def test_the_tag_change_touches_one_name(self):
        plain, changed = self.story().registration(), self.story().registration(changed=True)
        self.assertEqual(changed["profiles"][prometheus.CHANGED_PROFILE]["tags"], ["dedupelabels"])
        others = {name for name in plain["profiles"] if name != prometheus.CHANGED_PROFILE}
        self.assertEqual({name: changed["profiles"][name] for name in others},
                         {name: plain["profiles"][name] for name in others})

    def test_the_conflicting_profile_is_added_and_repaired_under_one_name(self):
        story = self.story()
        invalid = story.registration(conflicting="invalid")["profiles"][prometheus.CONFLICTING]
        repaired = story.registration(conflicting="repaired")["profiles"][prometheus.CONFLICTING]
        self.assertEqual(invalid["tags"], prometheus.CONFLICTING_TAGS)
        self.assertEqual(repaired, story.registration()["profiles"][prometheus.EDITED_PROFILE])
        self.assertNotIn(prometheus.CONFLICTING, story.registration()["profiles"])


class DiagnosticsFrontendTests(unittest.TestCase):
    def diagnose(self, **options):
        selections = []

        class Agent:
            def __init__(self, args, directory, env, root, selection):
                selections.append(selection)

            def open(self):
                return None

            def tool(self, name, arguments):
                text = "labels_slicelabels.go:28:7: ImplementationName redeclared in this block"
                return ("ok", None, {"content": [{"type": "text", "text": text}]}), False

            def close(self):
                pass

        story = prometheus.Story.__new__(prometheus.Story)
        story.args, story.directory, story.env = SimpleNamespace(timeout=30), "/run", {}
        story.repository, story.trees = Path("/repo"), {}
        with mock.patch.object(prometheus.overlays, "Agent", Agent):
            row = story.diagnose(prometheus.REPOSITORY, prometheus.CONFLICTING, "model/labels/labels_slicelabels.go",
                                 marker=prometheus.REDECLARED, **options)
        return row, selections[0]

    def test_the_native_frontend_attaches_without_an_indexed_lease(self):
        row, selection = self.diagnose(frontend="native")
        self.assertEqual(selection, ["--root", Path("/repo"), "--profile", prometheus.CONFLICTING])
        self.assertEqual((row["frontend"], row["marker"]), ("native", True))

    def test_the_default_frontend_is_hybrid(self):
        row, selection = self.diagnose()
        self.assertEqual(selection, ["--root", Path("/repo"), "--hybrid", "--profile", prometheus.CONFLICTING])
        self.assertEqual(row["frontend"], "hybrid")


class AlternationTests(unittest.TestCase):
    def alternate(self, replies):
        class Trace:
            tree = None

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                return False

            def own(self, pid, role):
                return self

            def record(self):
                return {}

        story = prometheus.Story.__new__(prometheus.Story)
        story.daemon = SimpleNamespace(pid=1)
        story.views = {label: SimpleNamespace(profile={}, scope=None, files=set(), root=Path("/repo"), queries=[],
                                              expected={"q": label}) for label in ("a", "b")}
        story.clients = {label: SimpleNamespace(peer=label) for label in story.views}
        story.batch_limits = {label: 8 for label in story.views}
        story.contexts = {label: {"profile": label, "profileKey": "key-" + label, "contextId": "c-" + label}
                          for label in story.views}

        def batches(peer, profile, scope, files, root, queries, trace, limit):
            key, context = replies(peer)
            return {"q": peer}, {"profileKey": key, "identity": {"contextId": context, "generation": 2}}

        with mock.patch.object(prometheus.runtime, "Trace", Trace), \
                mock.patch.object(prometheus.navigation, "indexed_batches", batches):
            return story.alternate_batches(["a", "b"], batches=4)

    def test_a_generation_may_advance_within_the_attached_identity(self):
        result = self.alternate(lambda label: ("key-" + label, "c-" + label))
        self.assertEqual(len(result["batches"]), 4)

    def test_a_reply_from_another_context_or_profile_key_fails(self):
        for reply in (lambda label: ("key-a", "c-" + label), lambda label: ("key-" + label, "c-a")):
            with self.assertRaises(prometheus.navigation.CandidateFailure):
                self.alternate(reply)


class BindingTests(unittest.TestCase):
    def test_the_oracle_must_answer_exactly_the_pinned_selection(self):
        selected = [{"id": "a"}, {"id": "b"}]
        prometheus.selection_problem("p", {"a": 1, "b": 2}, selected)
        for answered in ({"a": 1}, {"a": 1, "b": 2, "c": 3}):
            with self.assertRaises(prometheus.Blocked):
                prometheus.selection_problem("p", answered, selected)

    def test_a_refused_query_is_not_part_of_the_selection(self):
        _, _, selected = prometheus.profiles.load_recipe({"corpus": prometheus.CORPUS}, prometheus.WITHOUT_TESTS)
        self.assertNotIn(prometheus.TEST_QUERY, {query["id"] for query in selected})

    def test_too_few_warm_rounds_are_refused_before_timing(self):
        queries = [{"operations": ["definition", "references"]}] * 12
        bound = {"string-labels": SimpleNamespace(queries=queries), "string-labels-without-tests":
                 SimpleNamespace(queries=queries[:1])}
        self.assertIn("warm definition samples", prometheus.warm_samples_problem(bound, 1, ("string-labels",)))
        self.assertIsNone(prometheus.warm_samples_problem(bound, 2, ("string-labels",)))


class PerformanceTests(unittest.TestCase):
    def budget(self, candidate="c", frozen=None, **limits):
        maxima = dict({"firstCorrectAnswerMs": 100, "warmDefinitionP95Ms": 10, "warmReferencesP95Ms": 10,
                       "peakSampledMemoryBytes": 1000, "recoveryMs": 50}, **limits)
        frozen = frozen or datetime.now(timezone.utc) - timedelta(hours=1)
        return {"format": 1, "candidateSHA256": candidate, "frozenAt": frozen.isoformat(), "max": maxima}

    def rows(self, **values):
        metrics = dict({"firstCorrectAnswerMs": 90, "warmDefinitionP95Ms": 5, "warmReferencesP95Ms": 6,
                        "peakSampledMemoryBytes": 900}, **values)
        return {name: {"metrics": dict(metrics)} for name in prometheus.BUDGETED_PROFILES}

    def test_the_test_free_profile_is_not_budgeted(self):
        rows = self.rows()
        rows[prometheus.WITHOUT_TESTS] = {"metrics": {"firstCorrectAnswerMs": 10 ** 9}}
        measured, missing = prometheus.worst_metrics(rows, {"intentionalFailure": {"recoveryMs": 40}})
        self.assertEqual(missing, [])
        self.assertEqual(measured["firstCorrectAnswerMs"], 90)

    def test_measurements_are_judged_against_the_budget(self):
        started = datetime.now(timezone.utc)
        measured, _ = prometheus.worst_metrics(self.rows(), {"intentionalFailure": {"recoveryMs": 40}})
        self.assertEqual(prometheus.performance_verdict(measured, self.budget(), "c", started), ("PASS", None))
        measured["recoveryMs"] = 51
        self.assertEqual(prometheus.performance_verdict(measured, self.budget(), "c", started)[0], "FAIL")
        self.assertEqual(prometheus.performance_verdict(measured, self.budget(candidate="d"), "c", started)[0],
                         "BLOCKED")
        self.assertEqual(prometheus.performance_verdict(measured, None, "c", started)[0], "BLOCKED")

    def test_a_missing_recovery_blocks_without_masking_a_breach(self):
        started = datetime.now(timezone.utc)
        measured, missing = prometheus.worst_metrics(self.rows(firstCorrectAnswerMs=101), {})
        self.assertEqual(missing, ["intentionalFailure.recoveryMs"])
        self.assertEqual(prometheus.performance_verdict(measured, self.budget(), "c", started, missing)[0], "FAIL")
        measured, missing = prometheus.worst_metrics(self.rows(), {})
        self.assertEqual(prometheus.performance_verdict(measured, self.budget(), "c", started, missing)[0], "BLOCKED")

    def test_the_test_free_profile_attaches_after_the_budgeted_ones(self):
        bound = {name: name for name in reversed(prometheus.PROFILES)}
        ordered = list(prometheus.in_story_order(bound))
        self.assertEqual(ordered[:3], list(prometheus.BUDGETED_PROFILES))
        self.assertEqual(ordered[-1], prometheus.WITHOUT_TESTS)
        self.assertEqual(list(prometheus.in_story_order({prometheus.WITHOUT_TESTS: 1, "dedupe-labels": 2})),
                         ["dedupe-labels", prometheus.WITHOUT_TESTS])

    def test_a_calibration_that_misses_a_metric_freezes_nothing(self):
        with self.assertRaises(prometheus.Blocked):
            prometheus.calibrated_values({"navigation": self.rows(), "recovery": {}})
        values = prometheus.calibrated_values({"navigation": self.rows(),
                                               "recovery": {"intentionalFailure": {"recoveryMs": 40}}})
        self.assertEqual(set(values), set(prometheus.BUDGET_METRICS))


class ReductionTests(unittest.TestCase):
    def test_no_evidence_is_never_a_pass(self):
        status, criteria = prometheus.reduce_cells({})
        self.assertEqual(status, "BLOCKED")
        self.assertTrue(all(row["status"] == "BLOCKED" for row in criteria.values()))
        cells = {name: {"status": "PASS", "evidence": {"x": 1}} for name in prometheus.CELLS}
        cells["parser"] = {"status": "PASS"}
        self.assertEqual(prometheus.reduce_cells(cells)[1]["distinguishingProbes"]["status"], "BLOCKED")

    def test_every_cell_decides_some_criterion_and_a_failure_wins(self):
        decided = {cell for cells in prometheus.CRITERIA.values() for cell in cells}
        self.assertEqual(decided, set(prometheus.CELLS))
        cells = {name: {"status": "PASS", "evidence": {"x": 1}} for name in prometheus.CELLS}
        self.assertEqual(prometheus.reduce_cells(cells)[0], "PASS")
        cells["conflictingTags"] = {"status": "FAIL", "reason": "cached"}
        status, criteria = prometheus.reduce_cells(cells)
        self.assertEqual(status, "FAIL")
        self.assertEqual(criteria["invalidTagsNotCached"]["failed"], ["conflictingTags"])


class ParsingTests(unittest.TestCase):
    def parse(self, *extra):
        common = ["--prepared", "/prepared", "--scope", "/s.json", "--oracle", "/o.json", "--broker", sys.executable,
                  "--backend", sys.executable, "--backend-manifest", "/m.json", "--output", "/out.json"]
        return prometheus.parse_args([*common, *extra])

    def test_a_candidate_run_needs_a_log_directory(self):
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.parse()
        self.assertEqual(self.parse("--log-dir", "/logs").log_dir, Path("/logs"))

    def test_calibration_takes_a_new_budget_file_and_no_service_options(self):
        args = self.parse("--calibrate", "--budget-output", "/budget.json")
        self.assertTrue(args.calibrate)
        for extra in (("--calibrate",), ("--calibrate", "--budget-output", "/out.json"),
                      ("--calibrate", "--budget-output", "/b.json", "--log-dir", "/logs")):
            with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                self.parse(*extra)

    def test_results_stay_outside_the_prepared_checkout(self):
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.parse("--log-dir", "/prepared/repository/logs")

    def test_a_result_never_replaces_an_input(self):
        for extra in (("--log-dir", "/logs", "--budget", "/out.json"),
                      ("--log-dir", "/logs", "--scope", "/out.json", "--oracle", "/o2.json"),
                      ("--calibrate", "--budget-output", "/o.json")):
            with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                self.parse(*extra)
        self.assertEqual(self.parse("--log-dir", "/logs", "--budget", "/budget.json").budget, Path("/budget.json"))


if __name__ == "__main__":
    unittest.main()
