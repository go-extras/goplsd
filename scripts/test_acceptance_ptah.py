"""Regressions for the Ptah released and local workspace driver (#241)."""

from contextlib import ExitStack, contextmanager, redirect_stderr
import io
import json
from pathlib import Path
import subprocess
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest import mock

import acceptance_guard as guard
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


def ok(matches=True):
    return {"kind": "ok", "matches": matches}


def refused(code, message="refused"):
    return {"kind": "error", "code": code, "message": message}


class RetiredVerdictTests(unittest.TestCase):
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
                self.assertEqual(ptah.retired_verdict(outcomes), ("PASS", None))

    def test_old_answers_untyped_errors_and_unsettled_connections_fail(self):
        cases = {
            "not asked": ([], "not asked"),
            "old answer": ([ok(False)], "previous source state"),
            "retired then old answer": ([refused("stale_generation"), ok(False)], "previous source state"),
            "retired then not ready": ([refused("stale_generation"), refused("not_ready")], "after a retired"),
            "retired only once": ([refused("stale_generation")], "only once"),
            "never ready": ([refused("not_ready"), refused("not_ready")], "still not ready"),
            "load failure": ([refused("workspace_load_failed")], "workspace_load_failed"),
            "untyped": ([refused(None, "tools/call: -32603")], "without a typed code: tools/call: -32603"),
            "answer outside the state": ([{"kind": "invalid", "message": "query is outside the selected source"}],
                                         "outside the current source state: query is outside"),
        }
        for name, (outcomes, reason) in cases.items():
            with self.subTest(case=name):
                status, observed = ptah.retired_verdict(outcomes)
                self.assertEqual(status, "FAIL")
                self.assertIn(reason, observed)
                self.assertNotIn("None", observed)


class ExistingConnectionTests(unittest.TestCase):
    def probe(self, *outcomes):
        replies = iter(outcomes)
        calls = []

        def ask():
            calls.append(None)
            return next(replies)
        return ask, calls

    def observe(self, *outcomes, deadline=None, watch=10):
        ask, calls = self.probe(*outcomes)
        with mock.patch.object(ptah.time, "sleep"):
            observed = ptah.existing_connection(ask, time.monotonic() + 30 if deadline is None else deadline, watch)
        return observed, len(calls)

    def test_a_stale_generation_followed_by_an_old_answer_fails(self):
        observed, calls = self.observe(refused("stale_generation"), ok(False), ok())
        self.assertEqual(calls, 2)
        self.assertEqual(observed, [refused("stale_generation"), ok(False)])
        self.assertEqual(ptah.retired_verdict(observed)[0], "FAIL")

    def test_a_retired_connection_is_asked_again_after_the_deadline(self):
        observed, calls = self.observe(refused("stale_generation"), refused("stale_generation"),
                                       deadline=time.monotonic() - 1)
        self.assertEqual(calls, 2)
        self.assertEqual(ptah.retired_verdict(observed)[0], "PASS")

    def test_a_retired_connection_is_watched_until_it_answers(self):
        observed, calls = self.observe(refused("stale_generation"), refused("stale_generation"), ok())
        self.assertEqual(calls, 3)
        self.assertEqual(ptah.retired_verdict(observed)[0], "PASS")

    def test_waiting_stops_at_the_deadline_and_on_other_codes(self):
        observed, _ = self.observe(refused("not_ready"), deadline=time.monotonic() - 1)
        self.assertEqual(observed, [refused("not_ready")])
        observed, _ = self.observe(refused("not_ready"), refused("workspace_load_failed"))
        self.assertEqual(observed[-1]["code"], "workspace_load_failed")
        observed, _ = self.observe(refused("stale_generation"), refused("not_ready"))
        self.assertEqual(ptah.retired_verdict(observed)[0], "FAIL")


class ConnectionOutcomeTests(unittest.TestCase):
    def outcome(self, effect):
        with mock.patch.object(ptah, "read_answers", side_effect=effect):
            return ptah.connection_outcome(None, None, None, released())

    def test_replies_are_classified(self):
        self.assertEqual(self.outcome([(released(), {})]), ok())
        self.assertEqual(self.outcome([(local(), {})]), ok(False))
        error = scale.RPCError("tools/call", -32000, {"code": "stale_generation"})
        self.assertEqual(self.outcome(error)["code"], "stale_generation")
        self.assertIsNone(self.outcome(scale.RPCError("tools/call", -32603))["code"])
        self.assertEqual(self.outcome(ValueError("indexed query failed: unknown_context"))["code"], "unknown_context")
        self.assertEqual(self.outcome(ValueError("query is outside the selected source profile: x"))["kind"], "invalid")


class DependencyEditVerdictTests(unittest.TestCase):
    def test_an_error_or_an_empty_result_passes_without_changes(self):
        cases = {"error": {"error": {"code": -32603}}, "null": {"result": None},
                 "empty document changes": {"result": {"documentChanges": []}},
                 "empty changes": {"result": {"changes": {"file:///x.go": []}}},
                 "edits without text": {"result": {"documentChanges": [
                     {"textDocument": {"uri": "file:///x.go", "version": None}, "edits": []}]}}}
        for name, reply in cases.items():
            with self.subTest(case=name):
                self.assertEqual(ptah.dependency_edit_verdict(reply, True), ("PASS", None))

    def test_a_proposal_a_change_or_no_reply_fails(self):
        edit = {"range": {"start": {"line": 0, "character": 0}, "end": {"line": 0, "character": 1}}, "newText": "y"}
        cases = {"proposal": ({"result": {"changes": {"file:///x.go": [edit]}}}, True),
                 "resource operation": ({"result": {"documentChanges": [{"kind": "create", "uri": "file:///y.go"}]}},
                                        True),
                 "not an edit": ({"result": ["x"]}, True),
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
        result = {}
        with self.assertRaises(navigation.CandidateFailure):
            with ptah.product_phase(result):
                raise ValueError("protocol error")
        self.assertEqual(result["phase"], "product")
        with self.assertRaises(ptah.Blocked):
            with ptah.product_phase({}):
                raise ptah.Blocked("fixture")
        self.assertTrue(issubclass(ptah.Blocked, restart.Blocked))

    def test_pick_keeps_missing_names_visible(self):
        self.assertEqual(ptah.pick({"a": 1, "b": 2}, ["a", "c"]), {"a": 1, "c": None})


class FakeTrace:
    tree = None

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def record(self):
        return {}


PROVIDER = """package provider

type Sessions interface {
}

func ValidateDescription(value *protocol.Description, required []string) error {
\tif value == nil {
\t\treturn nil
\t}
\treturn nil
}
"""
SERVER = "package runtime\n\nvar _ provider.Sessions\n"


def replacement(line, start, end, text):
    return {"range": {"start": {"line": line, "character": start}, "end": {"line": line, "character": end}},
            "newText": text}


class CaptureStatesTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-states-")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        for name, text in (("provider-sdk/provider/provider.go", PROVIDER), ("provider-sdk/runtime/server.go", SERVER),
                           ("provider-sdk/other.go", "package sdk\n")):
            (self.root / name).parent.mkdir(parents=True, exist_ok=True)
            (self.root / name).write_text(text)
        self.baseline = guard.snapshot_checkout(self.root)
        self.local = SimpleNamespace(root=self.root, queries=[
            {"id": FIXTURE["rename"]["query"], "anchor": FIXTURE["rename"]["anchor"],
             "token": FIXTURE["rename"]["token"], "file": FIXTURE["rename"]["file"]}])

    def uri(self, name):
        return (self.root / name).as_uri()

    def rename(self):
        return {"changes": {self.uri("provider-sdk/provider/provider.go"): [replacement(2, 5, 13, "AcceptanceSessions")],
                            self.uri("provider-sdk/runtime/server.go"): [replacement(2, 15, 23, "AcceptanceSessions")]}}

    def capture(self, proposal):
        with ExitStack() as stack:
            stack.enter_context(mock.patch.object(ptah.runtime, "Trace", FakeTrace))
            stack.enter_context(mock.patch.object(ptah, "native_answers", return_value={"q": "answer"}))
            stack.enter_context(mock.patch.object(ptah, "native_rename", return_value=proposal))
            stack.enter_context(mock.patch.object(ptah, "clean_check", return_value={"errorDiagnostics": 0}))
            stack.enter_context(mock.patch.object(ptah, "frozen_diagnostic", return_value={"message": "undefined"}))
            return ptah.capture_states(None, FIXTURE, self.local, self.baseline)

    def test_the_frozen_states_are_captured_and_restored(self):
        states = self.capture(self.rename())
        self.assertEqual(set(states), {"bodyEdit", "rename", "invalidAPI"})
        self.assertEqual(sorted(states["rename"]["files"]), FIXTURE["rename"]["expectedFiles"])
        self.assertEqual(guard.snapshot_checkout(self.root)["sha256"], self.baseline["sha256"])

    def test_an_unexpected_private_gopls_rename_is_blocked(self):
        extra = self.rename()
        extra["changes"][self.uri("provider-sdk/other.go")] = [replacement(0, 8, 11, "core")]
        resource = {"documentChanges": [{"kind": "create", "uri": self.uri("provider-sdk/new.go")}]}
        cases = {"empty": {"documentChanges": []}, "no edits": {"changes": {}}, "null": None,
                 "extra file": extra, "resource operation": resource}
        for name, proposal in cases.items():
            with self.subTest(case=name):
                with self.assertRaisesRegex(ptah.Blocked, "private gopls rename differs from the frozen fixture"):
                    self.capture(proposal)
                self.assertEqual(guard.snapshot_checkout(self.root)["sha256"], self.baseline["sha256"])

    def test_the_same_proposal_from_goplsd_is_a_candidate_failure(self):
        with self.assertRaisesRegex(navigation.CandidateFailure, "empty"):
            ptah.apply_proposal(self.root, {"documentChanges": []}, FIXTURE)
        originals, digests = ptah.apply_proposal(self.root, self.rename(), FIXTURE)
        self.assertIn("AcceptanceSessions", (self.root / "provider-sdk/runtime/server.go").read_text())
        ptah.restore_files(self.root, originals)
        self.assertEqual(guard.snapshot_checkout(self.root)["sha256"], self.baseline["sha256"])
        self.assertEqual(sorted(digests), FIXTURE["rename"]["expectedFiles"])


class StatusMappingTests(unittest.TestCase):
    def test_guard_errors_follow_the_phase(self):
        error = guard.EvidenceError("read-only check changed 1 checkout files: ['go.work.sum']")
        self.assertIsInstance(ptah.evidence_failure(error, {}), ptah.Blocked)
        self.assertIsInstance(ptah.evidence_failure(error, {"phase": "product"}), navigation.CandidateFailure)
        self.assertEqual(ptah.unexpected_status({}), "BLOCKED")
        self.assertEqual(ptah.unexpected_status({"phase": "product"}), "FAIL")

    def main(self, effect, product=False, resolve=None):
        with tempfile.TemporaryDirectory(prefix="ptah-main-") as directory:
            manifest, output = Path(directory) / "manifest.json", Path(directory) / "result.json"
            manifest.write_text("{}")

            def run(args, work, result):
                if product:
                    result["phase"] = "product"
                if isinstance(effect, BaseException):
                    raise effect
                result.update(status=effect)

            argv = ["--prepared", directory, "--scope", "s", "--oracle", "o", "--output", str(output),
                    "--broker", "/bin/sh", "--backend", "/bin/sh", "--backend-manifest", str(manifest)]
            with mock.patch.object(ptah, "run", run), \
                    mock.patch.object(ptah.scale, "resolve_go", resolve or (lambda go: go)):
                code = ptah.main(argv)
            return code, json.loads(output.read_text())

    def test_every_error_leaves_a_result_with_its_status(self):
        cases = {
            "blocked": (ptah.Blocked("fixture"), False, "BLOCKED"),
            "candidate": (navigation.CandidateFailure("wrong answer"), True, "FAIL"),
            "typed before the product": (KeyError("answers"), False, "BLOCKED"),
            "malformed before the product": (AttributeError("'list' object has no attribute 'get'"), False, "BLOCKED"),
            "malformed in the product": (AttributeError("'list' object has no attribute 'get'"), True, "FAIL"),
            "lookup in the product": (IndexError("list index out of range"), True, "FAIL"),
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
        self.assertEqual((code, result["status"]), (1, "BLOCKED"))
        code, result = self.main("PASS")
        self.assertEqual((code, result["status"]), (0, "PASS"))


class WorktreeCleanupTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-trees-")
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
            ptah.shutil.rmtree(args[3])
        elif args[:2] == ("worktree", "prune"):
            self.assertFalse((self.work / "a").exists() or (self.work / "b").exists())
        return self.listed if args[:2] == ("worktree", "list") else ""

    def enter(self, body=None):
        problems = []
        with mock.patch.object(ptah.scale, "git", self.git):
            with ptah.worktrees(Path("/repository"), "0" * 40, self.work, {}, problems) as roots:
                self.assertEqual([root.name for root in roots], ["a", "b"])
                if body:
                    body()
        return problems

    def test_a_failed_remove_is_recorded_and_pruned_after_deletion(self):
        self.fail_remove = {"a"}
        problems = self.enter()
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove a failed", problems[0])
        self.assertEqual(self.calls[-2:], [("worktree", "prune"), ("worktree", "list")])
        self.assertFalse((self.work / "a").exists())

    def test_cleanup_runs_after_a_partial_add_and_a_failing_body(self):
        self.fail_add = {"b"}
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
        self.assertEqual(self.calls.count(("worktree", "remove")), 2)

    def test_entries_left_after_prune_are_recorded(self):
        self.listed = f"worktree /repository\nHEAD {'0' * 40}\n\nworktree {self.work / 'a'}\nprunable\n"
        problems = self.enter()
        self.assertEqual(problems, ["1 worktree entries remain after prune"])


class AttachedClientTests(unittest.TestCase):
    def attach(self, errors, deadline=None):
        attempts = iter(errors)

        @contextmanager
        def fake(args, directory, tree, frontend="indexed", profile="default"):
            error = next(attempts, None)
            if error is not None:
                raise error
            yield (frontend, profile)

        with ExitStack() as stack, mock.patch.object(ptah, "client", fake), mock.patch.object(ptah.time, "sleep"):
            return ptah.attached_client(stack, None, None, None,
                                        time.monotonic() + 30 if deadline is None else deadline, "hybrid", "p")

    def test_the_init_timeout_is_retried(self):
        timeout = scale.RPCError("initialize", -32000, {"code": "timeout"})
        self.assertEqual(self.attach([timeout, timeout]), (("hybrid", "p"), ["timeout", "timeout"]))

    def test_other_refusals_and_the_deadline_end_the_attach(self):
        with self.assertRaises(scale.RPCError):
            self.attach([scale.RPCError("initialize", -32000, {"code": "invalid_configuration"})])
        with self.assertRaises(scale.RPCError):
            self.attach([scale.RPCError("initialize", -32000, {"code": "timeout"})], deadline=time.monotonic() - 1)


class WorkspaceModulesTests(unittest.TestCase):
    def check(self, failing=None, writes=None):
        commands = []

        def run(argv, cwd, env, **_):
            commands.append((argv[1:], cwd, env["GOWORK"]))
            origin = "go list -m all" if argv[1:3] == ["list", "-m"] else "workspace load"
            if origin == writes:
                (cwd / "go.work.sum").write_text("sum\n")
            failed = origin == failing
            return subprocess.CompletedProcess(argv, 1 if failed else 0, "", "missing go.sum entry" if failed else "")

        with tempfile.TemporaryDirectory(prefix="ptah-modules-") as directory:
            root = Path(directory) / "a"
            root.mkdir()
            observed = {"origin": None}
            args = SimpleNamespace(go=Path("/go/bin/go"), timeout=5)
            with mock.patch.object(ptah.oracle, "campaign_environment", return_value=({}, {})), \
                    mock.patch.object(ptah.subprocess, "run", run):
                ptah.check_workspace_modules(args, {"tags": []}, Path(directory) / "check", root,
                                             root / "go.work", FIXTURE, observed)
            return commands, observed, root

    def test_the_module_graph_and_whole_workspace_load_run_offline_in_a(self):
        commands, observed, root = self.check(writes="workspace load")
        self.assertEqual(observed["origin"], "workspace load")
        self.assertEqual([command[0][:2] for command in commands], [["list", "-m"], ["list", "-deps"]])
        self.assertEqual(commands[1][0][-3:], ["./...", "./provider-sdk/...", "./sqlsyntax/..."])
        self.assertTrue(all(cwd == root and gowork == str(root / "go.work") for _, cwd, gowork in commands))

    def test_a_missing_checksum_is_blocked(self):
        with self.assertRaisesRegex(ptah.Blocked, "go list -m all failed offline in worktree A: missing go.sum"):
            self.check(failing="go list -m all")

    def test_the_sum_origin_is_the_first_step_that_wrote_it(self):
        _, observed, _ = self.check(writes="go list -m all")
        self.assertEqual(observed["origin"], "go list -m all")
        _, observed, _ = self.check()
        self.assertIsNone(observed["origin"])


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
