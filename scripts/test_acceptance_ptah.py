"""Regressions for the Ptah released and local workspace driver (#241)."""

from contextlib import redirect_stderr
import io
import json
from pathlib import Path
import tempfile
import unittest

import acceptance_navigation as navigation
import acceptance_ptah as ptah
import acceptance_restart as restart
import scale


FIXTURE = ptah.load_fixture()
ROOT = FIXTURE["queries"]["root"]
SDK = [name for name in FIXTURE["queries"]["providerSDK"] if not name.endswith("-test")]


def span(root, path, line=1):
    return [root, path, line, 1, line, 5]


def definitions(field):
    return {name: {"definition": [span(*FIXTURE[field][name])]} for name in ROOT}


def released():
    return definitions("releasedDefinitions")


def local():
    answers = definitions("localDefinitions")
    answers.update({name: {"definition": [span("checkout", "provider-sdk/provider/provider.go", 9)]} for name in SDK})
    return answers


def accepted_row(code="unsupported_index_query"):
    return {"outcome": "REFUSED", "errorCode": code, "fallback": False}


def nested_evidence():
    return {
        "providerSDK": {"query": "provider-sdk-check-execution-test",
                        "included": {"matchesOracle": True, "mainModules": 1},
                        "indexed": accepted_row(), "hybrid": accepted_row()},
        "sqlsyntax": {"query": "sqlsyntax-scan-test",
                      "included": {"matchesOracle": True, "mainModules": 1},
                      "indexed": accepted_row(), "hybrid": accepted_row()},
    }


def invalid_rows(code="workspace_load_failed"):
    return {frontend: {"outcome": "REFUSED", "errorCode": code, "fallback": False}
            for frontend in ("resident", "indexed", "hybrid")}


def complete_result():
    passed = {"status": "PASS"}
    return {
        "releasedOracle": released(), "localOracle": local(), "nestedModules": nested_evidence(),
        "checkouts": {"repository": {"beforeSHA256": "a", "afterSHA256": "a"},
                      "sibling": {"beforeSHA256": "b", "afterSHA256": "b"},
                      "generated": ["go.work"], "worktreeA": {"status": "PASS", "removed": ["go.work"]}},
        "baseline": {"status": "PASS", "sibling": {"answers": released()}},
        "dependencyEdit": dict(passed), "bodyEdit": dict(passed), "rename": dict(passed),
        "invalidAPI": {"status": "PASS", "refusals": invalid_rows()},
        "repair": {"status": "PASS", "elapsedMs": 900.0},
        "workspaceRemoved": dict(passed),
        "restart": {"status": "PASS", "storeHits": 4, "storeErrors": 0},
        "workspaceRepeat": dict(passed),
    }


class FixtureTests(unittest.TestCase):
    def load_variant(self, change):
        fixture = json.loads(ptah.FIXTURE.read_text(encoding="utf-8"))
        change(fixture)
        with tempfile.TemporaryDirectory(prefix="ptah-fixture-") as directory:
            path = Path(directory) / "fixture.json"
            path.write_text(json.dumps(fixture), encoding="utf-8")
            return ptah.load_fixture(path)

    def test_the_pinned_fixture_names_its_profiles_and_edit_authority(self):
        self.assertEqual(FIXTURE["corpus"], "ptah-current")
        self.assertEqual(set(FIXTURE["profiles"]), set(ptah.PROFILE_KEYS))
        self.assertEqual(FIXTURE["workspace"]["modules"], ptah.WORKSPACE_MODULES)
        self.assertIn("go.work.sum", FIXTURE["editAuthority"])
        self.assertTrue(set(FIXTURE["rename"]["expectedFiles"]) <= set(FIXTURE["editAuthority"]))
        self.assertEqual(self.load_variant(lambda fixture: None), FIXTURE)

    def test_invalid_variants_are_rejected(self):
        def set_path(*keys, value):
            def change(fixture):
                target = fixture
                for key in keys[:-1]:
                    target = target[key]
                target[keys[-1]] = value
            return change

        cases = {
            "transient refusal": set_path("invalidAPIEdit", "errorCodes", value=["workspace_load_failed", "not_ready"]),
            "token outside anchor": set_path("rename", "token", value="Runtime"),
            "unsorted authority": set_path("editAuthority", value=["go.work.sum", "go.work",
                                                                   "provider-sdk/provider/provider.go",
                                                                   "provider-sdk/runtime/server.go"]),
            "escaping authority": set_path("editAuthority", value=["../go.work", "go.work"]),
            "missing local definition": lambda fixture: fixture["localDefinitions"].popitem(),
            "released from the checkout": set_path("releasedDefinitions", ROOT[0],
                                                   value=FIXTURE["localDefinitions"][ROOT[0]]),
            "duplicate query": set_path("queries", "sqlsyntax", value=[ROOT[0], "sqlsyntax-scan-test"]),
            "other workspace": set_path("workspace", "modules", value=[".", "provider-sdk"]),
            "swapped profile": set_path("profiles", "providerSDK", value=FIXTURE["profiles"]["sqlsyntax"]),
            "other test refusal": set_path("testRefusals", "sqlsyntax-scan-test", value="not_ready"),
            "test rename query": set_path("rename", "query", value="provider-sdk-check-execution-test"),
            "unknown dependency query": set_path("dependencyRename", "query", value="sdk-runtime-sessions"),
            "body edit outside authority": set_path("bodyEdit", "file", value="go.mod"),
            "no warm repeats": set_path("warmRepeats", value=0),
            "short revision": set_path("revision", value="50a41e4"),
        }
        for name, change in cases.items():
            with self.subTest(case=name), self.assertRaises(ValueError):
                self.load_variant(change)


class DefinitionPathTests(unittest.TestCase):
    def test_each_definition_query_has_one_path(self):
        answers = {"a": {"definition": [span("modcache", "x/a.go", 3), span("modcache", "x/a.go", 7)]},
                   "b": {"references": [span("checkout", "b.go")]}}
        self.assertEqual(ptah.expected_definition_paths(answers), {"a": ["modcache", "x/a.go"]})

    def test_two_definition_paths_are_rejected(self):
        answers = {"a": {"definition": [span("modcache", "x/a.go"), span("checkout", "a.go")]}}
        with self.assertRaisesRegex(ValueError, "2 definition paths"):
            ptah.expected_definition_paths(answers)


class BoundaryVerdictTests(unittest.TestCase):
    def test_released_local_and_sibling_resolution_passes(self):
        self.assertEqual(ptah.boundary_verdict(released(), local(), released(), FIXTURE), ("PASS", None))

    def test_extra_queries_outside_the_root_set_are_ignored(self):
        sibling = dict(released(), other={"definition": [span("checkout", "x.go")]})
        self.assertEqual(ptah.boundary_verdict(released(), local(), sibling, FIXTURE)[0], "PASS")

    def test_wrong_or_missing_resolution_fails(self):
        moved = released()
        moved[ROOT[1]] = {"definition": [span("checkout", "elsewhere.go")]}
        cases = {
            "local keeps released": (released(), released(), released()),
            "released follows local": (local(), local(), released()),
            "sibling follows local": (released(), local(), local()),
            "sibling differs": (released(), local(), moved),
            "missing root answer": ({}, local(), released()),
            "ambiguous local": (released(), dict(local(), **{ROOT[0]: {"definition": [
                span("checkout", "a.go"), span("modcache", "b.go")]}}), released()),
        }
        for name, (released_answers, local_answers, sibling) in cases.items():
            with self.subTest(case=name):
                self.assertEqual(ptah.boundary_verdict(released_answers, local_answers, sibling, FIXTURE)[0], "FAIL")


class RefusalVerdictTests(unittest.TestCase):
    def test_typed_refusals_from_every_frontend_pass(self):
        self.assertEqual(ptah.refusal_verdict(invalid_rows(), FIXTURE), ("PASS", None))

    def test_unsafe_or_missing_refusals_fail(self):
        missing = invalid_rows()
        del missing["resident"]
        fallback = invalid_rows()
        fallback["hybrid"]["fallback"] = True
        accepted = invalid_rows()
        accepted["indexed"] = {"outcome": "ACCEPTED", "errorCode": None, "fallback": False}
        cases = {"missing resident": missing, "fallback": fallback, "accepted": accepted,
                 "still not ready": invalid_rows("not_ready"), "untyped": invalid_rows(None)}
        for name, rows in cases.items():
            with self.subTest(case=name):
                self.assertEqual(ptah.refusal_verdict(rows, FIXTURE)[0], "FAIL")


class TestScopeVerdictTests(unittest.TestCase):
    def test_matching_inclusive_context_and_typed_refusals_pass(self):
        self.assertEqual(ptah.test_scope_verdict(nested_evidence(), FIXTURE), ("PASS", None))

    def test_missing_or_wrong_nested_evidence_fails(self):
        def changed(module, key, value):
            evidence = nested_evidence()
            evidence[module][key] = value
            return evidence

        partial = nested_evidence()
        del partial["sqlsyntax"]
        cases = {
            "empty": {}, "one module": partial,
            "other query": changed("sqlsyntax", "query", "sqlsyntax-scan-declaration"),
            "no oracle comparison": changed("providerSDK", "included", {"mainModules": 1}),
            "oracle mismatch": changed("providerSDK", "included", {"matchesOracle": False, "mainModules": 1}),
            "two main modules": changed("sqlsyntax", "included", {"matchesOracle": True, "mainModules": 2}),
            "indexed answers tests": changed("providerSDK", "indexed",
                                             {"outcome": "ACCEPTED", "errorCode": None, "fallback": False}),
            "hybrid falls back": changed("sqlsyntax", "hybrid", dict(accepted_row(), fallback=True)),
            "hybrid missing": changed("sqlsyntax", "hybrid", None),
        }
        for name, evidence in cases.items():
            with self.subTest(case=name):
                self.assertEqual(ptah.test_scope_verdict(evidence, FIXTURE)[0], "FAIL")


class RetiredVerdictTests(unittest.TestCase):
    def test_current_answers_or_retired_codes_pass(self):
        expected = released()
        self.assertEqual(ptah.retired_verdict({"kind": "ok", "answers": expected}, expected)[0], "PASS")
        for code in ("stale_generation", "unknown_context", "unavailable_root"):
            with self.subTest(code=code):
                self.assertEqual(ptah.retired_verdict({"kind": "error", "code": code}, expected)[0], "PASS")

    def test_previous_answers_or_other_errors_fail(self):
        self.assertEqual(ptah.retired_verdict({"kind": "ok", "answers": local()}, released())[0], "FAIL")
        for code in ("not_ready", "workspace_load_failed", None):
            with self.subTest(code=code):
                self.assertEqual(ptah.retired_verdict({"kind": "error", "code": code}, released())[0], "FAIL")


class DependencyEditVerdictTests(unittest.TestCase):
    def test_an_error_or_an_empty_result_passes_without_changes(self):
        self.assertEqual(ptah.dependency_edit_verdict({"error": {"code": -32603}}, True)[0], "PASS")
        self.assertEqual(ptah.dependency_edit_verdict({"result": None}, True)[0], "PASS")

    def test_a_proposal_a_change_or_no_reply_fails(self):
        cases = {"proposal": ({"result": {"changes": {"file:///x.go": []}}}, True),
                 "changed": ({"error": {"code": -32603}}, False), "no reply": ({}, True)}
        for name, (reply, unchanged) in cases.items():
            with self.subTest(case=name):
                self.assertEqual(ptah.dependency_edit_verdict(reply, unchanged)[0], "FAIL")


class ReduceResultTests(unittest.TestCase):
    def test_complete_evidence_passes(self):
        verdict = ptah.reduce_result(complete_result(), FIXTURE)
        self.assertEqual(verdict["status"], "PASS", verdict["reason"])

    def test_missing_evidence_is_blocked(self):
        for name in ("localOracle", "nestedModules", "checkouts", *ptah.PHASES):
            with self.subTest(missing=name):
                result = complete_result()
                del result[name]
                verdict = ptah.reduce_result(result, FIXTURE)
                self.assertEqual(verdict["status"], "BLOCKED")
                self.assertIn(name, verdict["reason"])

    def test_each_failed_check_fails(self):
        def change(path, value):
            def apply(result):
                target = result
                for key in path[:-1]:
                    target = target[key]
                target[path[-1]] = value
            return apply

        cases = {
            "boundary": change(("localOracle",), released()),
            "nestedModules": change(("nestedModules",), {}),
            "invalidAPI": change(("invalidAPI", "refusals"), invalid_rows("not_ready")),
            "rename": change(("rename", "status"), "FAIL"),
            "recovery": change(("repair", "elapsedMs"), FIXTURE["maxRecoveryMs"] + 1),
            "restartStore": change(("restart", "storeHits"), 0),
            "repositoryCheckout": change(("checkouts", "repository", "afterSHA256"), "c"),
            "siblingCheckout": change(("checkouts", "sibling"), {}),
            "worktreeA": change(("checkouts", "worktreeA"), {"status": "PASS", "removed": []}),
        }
        for name, apply in cases.items():
            with self.subTest(check=name):
                result = complete_result()
                apply(result)
                verdict = ptah.reduce_result(result, FIXTURE)
                self.assertEqual(verdict["status"], "FAIL")
                self.assertEqual(verdict["checks"][name], "FAIL")

    def test_restart_store_errors_and_missing_workspace_fail(self):
        result = complete_result()
        result["restart"]["storeErrors"] = 1
        self.assertEqual(ptah.reduce_result(result, FIXTURE)["checks"]["restartStore"], "FAIL")
        result = complete_result()
        result["checkouts"].update(generated=[], worktreeA={"status": "PASS", "removed": []})
        self.assertEqual(ptah.reduce_result(result, FIXTURE)["checks"]["worktreeA"], "FAIL")


class ReplaceOnceTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory(prefix="ptah-edit-")
        self.root = Path(self.directory.name)
        self.addCleanup(self.directory.cleanup)

    def test_replace_and_restore_round_trip(self):
        path = self.root / "a.go"
        path.write_bytes(b"package a\n\ntype Sessions interface {}\n")
        original = ptah.replace_once(path, "type Sessions", "type Renamed")
        self.assertEqual(path.read_bytes(), b"package a\n\ntype Renamed interface {}\n")
        ptah.restore(path, original)
        self.assertEqual(path.read_bytes(), original)

    def test_absent_or_repeated_text_leaves_the_file_unchanged(self):
        path = self.root / "a.go"
        content = b"x := 1\nx := 1\n"
        path.write_bytes(content)
        for before, after in (("y := 2", "z"), ("x := 1", "x := 2"), ("", "z"), ("x", "x")):
            with self.subTest(before=before), self.assertRaisesRegex(ValueError, "exactly once"):
                ptah.replace_once(path, before, after)
            self.assertEqual(path.read_bytes(), content)

    def test_restore_files_rewrites_every_original(self):
        (self.root / "dir").mkdir()
        files = {"a.go": b"a\n", "dir/b.go": b"b\n"}
        for name in files:
            (self.root / name).write_bytes(b"changed\n")
        ptah.restore_files(self.root, files)
        self.assertEqual({name: (self.root / name).read_bytes() for name in files}, files)


class RenamedQueriesTests(unittest.TestCase):
    def queries(self):
        return [{"id": FIXTURE["rename"]["query"], "anchor": FIXTURE["rename"]["anchor"],
                 "token": FIXTURE["rename"]["token"], "file": FIXTURE["rename"]["file"]},
                {"id": "other", "anchor": "type Sessions interface {", "token": "Sessions", "file": "x.go"}]

    def test_only_the_rename_query_moves_to_the_new_name(self):
        queries = self.queries()
        renamed = ptah.renamed_queries(queries, FIXTURE)
        self.assertEqual(renamed[0]["token"], FIXTURE["rename"]["newName"])
        self.assertEqual(renamed[0]["anchor"], "type AcceptanceSessions interface {")
        self.assertEqual(renamed[1], queries[1])
        self.assertEqual(queries, self.queries())

    def test_a_missing_or_mismatched_query_is_rejected(self):
        with self.assertRaisesRegex(ValueError, "not part of"):
            ptah.renamed_queries(self.queries()[1:], FIXTURE)
        mismatched = self.queries()
        mismatched[0]["token"] = "Runtime"
        with self.assertRaisesRegex(ValueError, "renamed symbol"):
            ptah.renamed_queries(mismatched, FIXTURE)


class HelperTests(unittest.TestCase):
    def test_selection_filters_follow_prepare_profile(self):
        self.assertEqual(ptah.selection_filters(["."]), [])
        self.assertEqual(ptah.selection_filters([]), [])
        self.assertEqual(ptah.selection_filters(["cmd", "internal/a"]), ["-", "+cmd", "+internal/a"])

    def test_failure_code_reads_typed_refusals(self):
        self.assertEqual(ptah.failure_code(scale.RPCError("tools/call", -32000, {"code": "not_ready"})), "not_ready")
        self.assertIsNone(ptah.failure_code(scale.RPCError("tools/call", -32000)))
        self.assertEqual(ptah.failure_code(ValueError("indexed query failed: workspace_load_failed")),
                         "workspace_load_failed")
        self.assertEqual(ptah.failure_code(ValueError("x changed index generation during a pass")), "not_ready")
        self.assertIsNone(ptah.failure_code(ValueError("a wrong answer")))

    def test_product_errors_become_candidate_failures(self):
        with self.assertRaises(navigation.CandidateFailure):
            with ptah.product_phase():
                raise ValueError("protocol error")
        with self.assertRaises(ptah.Blocked):
            with ptah.product_phase():
                raise ptah.Blocked("fixture")
        self.assertTrue(issubclass(ptah.Blocked, restart.Blocked))

    def test_pick_keeps_missing_names_visible(self):
        self.assertEqual(ptah.pick({"a": 1, "b": 2}, ["a", "c"]), {"a": 1, "c": None})


class ArgumentTests(unittest.TestCase):
    def arguments(self, *extra):
        return ["--prepared", "p", "--scope", "s.json", "--oracle", "o.json", "--output", "r.json",
                "--broker", "/bin/goplsd", "--backend", "/bin/gopls", "--backend-manifest", "m.json", *extra]

    def test_required_arguments_parse(self):
        args = ptah.parse_args(self.arguments("--timeout", "30"))
        self.assertEqual((args.prepared, args.manifest, args.timeout, args.go), (Path("p"), Path("m.json"), 30, "go"))
        self.assertTrue(args.broker.is_absolute())

    def test_invalid_arguments_exit(self):
        cases = {"zero timeout": self.arguments("--timeout", "0"),
                 "no manifest": self.arguments()[:-2],
                 "main modules": self.arguments("--main-modules", "2")}
        for name, argv in cases.items():
            with self.subTest(case=name), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                ptah.parse_args(argv)


if __name__ == "__main__":
    unittest.main()
