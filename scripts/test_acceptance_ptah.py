"""Regressions for the Ptah released and local workspace driver (#241)."""

from contextlib import ExitStack, contextmanager, redirect_stderr
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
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
                      "generated": ["go.work"],
                      "worktreeA": {"status": "PASS", "changes": {"go.work": "removed"}, "remaining": []}},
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


def ok(matches=True, identity=None):
    return {"kind": "ok", "matches": matches, "identity": identity}


def refused(code, message="refused"):
    return {"kind": "error", "code": code, "message": message}


def unanswered():
    return {"kind": "unanswered", "message": "protocol response deadline"}


class RetiredVerdictTests(unittest.TestCase):
    def test_waiting_then_current_answers_or_repeated_retirement_pass(self):
        cases = {
            "current answer": [ok()],
            "not ready then current": [refused("not_ready"), refused("timeout"), ok()],
            "retired then current": [refused("stale_generation"), ok()],
            "retired twice": [refused("unknown_context"), refused("unknown_context")],
            "mixed retired codes": [refused("stale_generation"), refused("unavailable_root"), refused("stale_generation")],
            "retired twice, then cut by the watch": [refused("stale_generation"), refused("stale_generation"),
                                                     unanswered()],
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
            "no reply": ([unanswered()], "did not reply before the deadline"),
            "not ready, then no reply": ([refused("not_ready"), unanswered()], "did not reply before the deadline"),
            "retired, then no reply in the watch": ([refused("stale_generation"), unanswered()],
                                                    "did not reply within the watch"),
        }
        for name, (outcomes, reason) in cases.items():
            with self.subTest(case=name):
                status, observed = ptah.retired_verdict(outcomes)
                self.assertEqual(status, "FAIL")
                self.assertIn(reason, observed)
                self.assertNotIn("None", observed)


class ExistingConnectionTests(unittest.TestCase):
    def observe(self, *outcomes, deadline=30, watch=10, step=0.0):
        """Probe with the outcomes in order on a test clock, each probe taking step seconds.

        deadline is relative to the start. Return the outcomes and the cutoff each probe was given.
        """
        clock, replies, cutoffs = Clock(), iter(outcomes), []

        def probe(cutoff):
            cutoffs.append(cutoff)
            clock.advance(step)
            return next(replies)
        with mock.patch.object(ptah.time, "monotonic", clock), mock.patch.object(ptah.time, "sleep", clock.advance):
            observed = ptah.existing_connection(probe, clock() + deadline, watch)
        return observed, cutoffs

    def test_a_stale_generation_followed_by_an_old_answer_fails(self):
        observed, cutoffs = self.observe(refused("stale_generation"), ok(False), ok())
        self.assertEqual(len(cutoffs), 2)
        self.assertEqual(observed, [refused("stale_generation"), ok(False)])
        self.assertEqual(ptah.retired_verdict(observed)[0], "FAIL")

    def test_a_retired_connection_is_asked_again_after_the_deadline(self):
        # The step deadline has passed; the watch still starts at the retired-binding error.
        observed, cutoffs = self.observe(*[refused("stale_generation")] * 3, deadline=-1, step=5)
        self.assertEqual(cutoffs, [999.0, 1015.0, 1015.0])
        self.assertEqual(ptah.retired_verdict(observed), ("PASS", None))

    def test_a_retired_connection_is_watched_until_it_answers(self):
        observed, cutoffs = self.observe(refused("stale_generation"), refused("stale_generation"), ok())
        self.assertEqual(len(cutoffs), 3)
        self.assertEqual(ptah.retired_verdict(observed)[0], "PASS")

    def test_the_watch_cutoff_bounds_every_later_probe(self):
        observed, cutoffs = self.observe(refused("not_ready"), refused("stale_generation"),
                                         refused("stale_generation"), unanswered(), step=1)
        # Waiting probes end by the step deadline; after the first retired-binding error, at 1002.2, by 1012.2.
        self.assertEqual([round(cutoff, 6) for cutoff in cutoffs], [1030.0, 1030.0, 1012.2, 1012.2])
        self.assertEqual(observed[-1], unanswered())
        self.assertEqual(ptah.retired_verdict(observed), ("PASS", None))

    def test_a_follow_up_cut_by_the_watch_fails(self):
        observed, _ = self.observe(refused("stale_generation"), unanswered(), ok())
        self.assertEqual(observed, [refused("stale_generation"), unanswered()])
        self.assertIn("did not reply within the watch", ptah.retired_verdict(observed)[1])

    def test_waiting_stops_at_the_deadline_and_on_other_codes(self):
        observed, _ = self.observe(refused("not_ready"), deadline=-1)
        self.assertEqual(observed, [refused("not_ready")])
        observed, _ = self.observe(refused("not_ready"), refused("workspace_load_failed"))
        self.assertEqual(observed[-1]["code"], "workspace_load_failed")
        observed, _ = self.observe(refused("stale_generation"), refused("not_ready"))
        self.assertEqual(ptah.retired_verdict(observed)[0], "FAIL")


class ConnectionOutcomeTests(unittest.TestCase):
    def outcome(self, effect):
        with mock.patch.object(ptah, "read_answers", side_effect=effect):
            return ptah.connection_outcome(None, None, None, released(), 0)

    def test_replies_are_classified(self):
        identity = {"backendEpoch": 1, "contextId": "c-a", "generation": 9}
        self.assertEqual(self.outcome([(released(), {"identity": identity})]), ok(identity=identity))
        self.assertEqual(self.outcome([(local(), {})]), ok(False))
        error = scale.RPCError("tools/call", -32000, {"code": "stale_generation"})
        self.assertEqual(self.outcome(error)["code"], "stale_generation")
        self.assertIsNone(self.outcome(scale.RPCError("tools/call", -32603))["code"])
        self.assertEqual(self.outcome(ValueError("indexed query failed: unknown_context"))["code"], "unknown_context")
        self.assertEqual(self.outcome(ValueError("query is outside the selected source profile: x"))["kind"], "invalid")
        self.assertEqual(self.outcome(TimeoutError("protocol response deadline")), unanswered())

    def test_every_call_of_a_probe_ends_by_the_cutoff(self):
        clock = Clock()
        peer = SimpleNamespace(timeout=600, timeouts=[])

        def call(method, params):
            peer.timeouts.append(peer.timeout)
            clock.advance(4)
            return {}
        peer.call = call
        with mock.patch.object(ptah.time, "monotonic", clock):
            bounded = ptah.BoundedPeer(peer, clock() + 10)
            for _ in range(4):
                bounded.call("tools/call", {})
            self.assertEqual(ptah.BoundedPeer(peer, clock() + 900).call("tools/call", {}), {})
        self.assertEqual(peer.timeouts, [10, 6, 2, 0, 600])
        self.assertEqual(peer.timeout, 600)

    def test_a_real_peer_stops_waiting_at_the_cutoff(self):
        requests, responses = os.pipe(), os.pipe()
        for descriptor in (*requests, *responses):
            self.addCleanup(os.close, descriptor)
        # The request waits in one pipe, and no reply ever arrives in the other.
        peer = scale.Peer(responses[0], requests[1], 600, lsp=False)
        started = time.monotonic()
        with self.assertRaises(TimeoutError):
            ptah.BoundedPeer(peer, started + .2).call("tools/call", {})
        self.assertLess(time.monotonic() - started, 5)
        self.assertEqual(peer.timeout, 600)


BEFORE_EDIT = {"backendEpoch": 1, "contextId": "c-a", "generation": 8}
REPAIRED = {"backendEpoch": 1, "contextId": "c-a", "generation": 13}


class RepairedVerdictTests(unittest.TestCase):
    def test_a_later_generation_the_repaired_context_or_retirement_passes(self):
        replacement = {"backendEpoch": 2, "contextId": "c-b", "generation": 3}
        cases = {
            "later generation": ([ok(identity=dict(BEFORE_EDIT, generation=9))], REPAIRED),
            "after waiting": ([refused("not_ready"), ok(identity=REPAIRED)], REPAIRED),
            # Generations of different contexts are not compared: 3 is below the pre-edit 8.
            "replacement context": ([ok(identity=replacement)], replacement),
            "retired twice": ([refused("stale_generation"), refused("unknown_context")], REPAIRED),
        }
        for name, (outcomes, repaired) in cases.items():
            with self.subTest(case=name):
                self.assertEqual(ptah.repaired_verdict(outcomes, BEFORE_EDIT, repaired), ("PASS", None))

    def test_the_pre_edit_generation_or_an_unrelated_context_fails(self):
        cases = {
            "pre-edit generation": ([ok(identity=BEFORE_EDIT)], "generation before the exported-API edit"),
            "older generation": ([ok(identity=dict(BEFORE_EDIT, generation=5))], "generation before"),
            "unrelated context": ([ok(identity={"backendEpoch": 1, "contextId": "c-x", "generation": 20})],
                                  "context that the repaired connection does not use"),
            "no identity": ([ok()], "context that the repaired connection does not use"),
            "old answer": ([ok(False, identity=REPAIRED)], "previous source state"),
            "retired only once": ([refused("stale_generation")], "only once"),
        }
        for name, (outcomes, reason) in cases.items():
            with self.subTest(case=name):
                status, observed = ptah.repaired_verdict(outcomes, BEFORE_EDIT, REPAIRED)
                self.assertEqual(status, "FAIL")
                self.assertIn(reason, observed)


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
            "worktreeA": change(("checkouts", "worktreeA"), {"status": "PASS", "changes": {}}),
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
        result["checkouts"].update(generated=[], worktreeA={"status": "PASS", "changes": {}})
        self.assertEqual(ptah.reduce_result(result, FIXTURE)["checks"]["worktreeA"], "FAIL")
        result = complete_result()
        result["checkouts"]["worktreeA"]["changes"] = {"go.work": "changed"}
        self.assertEqual(ptah.reduce_result(result, FIXTURE)["checks"]["worktreeA"], "FAIL")
        for worktree in ({"status": "PASS", "changes": {"go.work": "removed"}, "remaining": ["go.work"]},
                         {"status": "PASS", "changes": {"go.work": "removed"}}):
            with self.subTest(worktreeA=worktree):
                result = complete_result()
                result["checkouts"]["worktreeA"] = worktree
                self.assertEqual(ptah.reduce_result(result, FIXTURE)["checks"]["worktreeA"], "FAIL")


class WorkspaceRemovalTests(unittest.TestCase):
    """Both removal checkpoints require go.work to be gone; an allowed path with new bytes is not a removal."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-removal-")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        write_files(self.root, {"go.mod": b"module example.com/root\n",
                                "go.work": FIXTURE["workspace"]["content"].encode()})
        self.baseline = guard.snapshot_checkout(self.root)

    def checkpoints(self):
        """Run the first-lifetime check, then reduce the final record; return the reduced worktreeA check."""
        ptah.check_removed(self.root, self.baseline, FIXTURE["editAuthority"], ["go.work"])
        result = complete_result()
        result["checkouts"]["worktreeA"] = ptah.worktree_a_after(self.baseline, self.root, ["go.work"])
        return ptah.reduce_result(result, FIXTURE)

    def test_a_removed_workspace_passes(self):
        (self.root / "go.work").unlink()
        verdict = self.checkpoints()
        self.assertEqual(verdict["status"], "PASS", verdict["reason"])

    def test_a_rewritten_workspace_fails_at_both_checkpoints(self):
        (self.root / "go.work").write_bytes(b"go 1.27.4\n\nuse .\n")
        with self.assertRaisesRegex(navigation.CandidateFailure, r"changed \{'go.work': 'changed'\} in worktree A"):
            self.checkpoints()
        result = complete_result()
        result["checkouts"]["worktreeA"] = ptah.worktree_a_after(self.baseline, self.root, ["go.work"])
        self.assertEqual(result["checkouts"]["worktreeA"], {"status": "PASS", "changes": {"go.work": "changed"},
                                                            "remaining": ["go.work"]})
        self.assertEqual(ptah.reduce_result(result, FIXTURE)["checks"]["worktreeA"], "FAIL")

    def test_an_entry_left_at_the_workspace_path_fails_at_both_checkpoints(self):
        """The snapshot lists only files and links, so an empty directory reads as a removal there."""
        (self.root / "go.work").unlink()
        (self.root / "go.work").mkdir()
        self.assertEqual(ptah.changes(self.baseline, guard.snapshot_checkout(self.root), ["go.work"])[1],
                         {"go.work": "removed"})
        with self.assertRaisesRegex(navigation.CandidateFailure, r"left an entry at \['go.work'\] in worktree A"):
            self.checkpoints()
        result = complete_result()
        result["checkouts"]["worktreeA"] = ptah.worktree_a_after(self.baseline, self.root, ["go.work"])
        self.assertEqual(result["checkouts"]["worktreeA"]["remaining"], ["go.work"])
        self.assertEqual(ptah.reduce_result(result, FIXTURE)["checks"]["worktreeA"], "FAIL")

    @unittest.skipUnless(ptah.os.name == "posix", "creates a symbolic link")
    def test_a_dangling_link_at_the_workspace_path_is_not_a_removal(self):
        (self.root / "go.work").unlink()
        (self.root / "go.work").symlink_to(self.root / "missing.work")
        with self.assertRaises(navigation.CandidateFailure):
            self.checkpoints()
        self.assertEqual(ptah.remaining_entries(self.root, ["go.work", "go.work.sum"]), ["go.work"])


class StoreDrainTests(unittest.TestCase):
    def test_a_store_without_a_writer_or_without_writes_is_blocked(self):
        # The daemon reports no counters when the store is unavailable; wait_for_saves then returns {}.
        for saved, reason in (({}, "no artifact store writer"),
                              ({"saved": 0, "failed": 0, "dropped": 0, "pending": 0}, "attempted no artifact writes")):
            with self.subTest(saved=saved), self.assertRaisesRegex(ptah.Blocked, reason):
                ptah.drained_store(saved)

    def test_failed_or_dropped_writes_fail_with_or_without_saves(self):
        ptah.drained_store({"saved": 6703, "failed": 0, "dropped": 0, "pending": 0})
        for saved, reason in (({"saved": 6703, "failed": 2, "dropped": 0}, "failed 2 and dropped 0"),
                              ({"saved": 6703, "failed": 0, "dropped": 1}, "failed 0 and dropped 1"),
                              ({"saved": 0, "failed": 4, "dropped": 0, "pending": 0}, "failed 4 and dropped 0"),
                              ({"saved": 0, "failed": 0, "dropped": 3, "pending": 0}, "failed 0 and dropped 3")):
            with self.subTest(saved=saved), self.assertRaisesRegex(navigation.CandidateFailure, reason):
                ptah.drained_store(saved)

    def test_the_scenario_records_the_counters_of_a_failed_drain(self):
        saved = {"saved": 6703, "failed": 2, "dropped": 0, "pending": 0}
        with tempfile.TemporaryDirectory(prefix="ptah-drain-") as directory:
            work = Path(directory).resolve()
            env = {"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0", "GOFLAGS": "-mod=readonly", "GOWORK": "off"}
            trees = {"local": SimpleNamespace(directories=["provider-sdk"]),
                     "released": SimpleNamespace(env=env, directories=["cmd"], spec={"indexTests": True, "tags": []})}

            @contextmanager
            def owned_runtime():
                yield work / "runtime"

            @contextmanager
            def running_service(*_):
                yield SimpleNamespace(pid=1)

            result = {}
            second = mock.Mock()
            with ExitStack() as stack:
                for name, value in (("running_service", running_service), ("register", lambda *_: {}),
                                    ("first_lifetime", lambda *_: None), ("second_lifetime", second)):
                    stack.enter_context(mock.patch.object(ptah, name, value))
                stack.enter_context(mock.patch.object(ptah.restart, "owned_runtime", owned_runtime))
                stack.enter_context(mock.patch.object(ptah.runtime, "Trace", FakeTrace))
                stack.enter_context(mock.patch.object(ptah.scale_indexed_mcp, "wait_for_saves", return_value=saved))
                with self.assertRaisesRegex(navigation.CandidateFailure, "failed 2 and dropped 0"):
                    ptah.run_scenario(SimpleNamespace(), work, work / "repository", FIXTURE, trees, {}, {}, {}, result)
        self.assertEqual(result["lifetimes"], {"first": {"saved": saved}})
        second.assert_not_called()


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

    @contextmanager
    def own(self, pid, role):
        yield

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
EXAMPLE = "package runtime_test\n\ntype owner struct{ provider.Sessions }\n"


def replacement(line, start, end, text):
    return {"range": {"start": {"line": line, "character": start}, "end": {"line": line, "character": end}},
            "newText": text}


class CaptureStatesTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-states-")
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        for name, text in (("provider-sdk/provider/provider.go", PROVIDER), ("provider-sdk/runtime/server.go", SERVER),
                           ("provider-sdk/runtime/serve_example_test.go", EXAMPLE), ("provider-sdk/other.go", "package sdk\n")):
            (self.root / name).parent.mkdir(parents=True, exist_ok=True)
            # The frozen edits replace bytes; text mode would write CRLF on Windows.
            (self.root / name).write_bytes(text.encode())
        self.baseline = guard.snapshot_checkout(self.root)
        self.local = SimpleNamespace(root=self.root, queries=[
            {"id": FIXTURE["rename"]["query"], "anchor": FIXTURE["rename"]["anchor"],
             "token": FIXTURE["rename"]["token"], "file": FIXTURE["rename"]["file"]}])

    def uri(self, name):
        return (self.root / name).as_uri()

    def rename(self):
        return {"changes": {self.uri("provider-sdk/provider/provider.go"): [replacement(2, 5, 13, "AcceptanceSessions")],
                            self.uri("provider-sdk/runtime/server.go"): [replacement(2, 15, 23, "AcceptanceSessions")],
                            self.uri("provider-sdk/runtime/serve_example_test.go"):
                                [replacement(2, 28, 36, "AcceptanceSessions")]}}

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
                    "--provider-sdk-scope", "p", "--sqlsyntax-scope", "q",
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
        self.assertEqual(result["driverSHA256"], scale.digest(Path(ptah.__file__)))


class OutputPathTests(unittest.TestCase):
    def main(self, place, inspect=None):
        """Run main with the output that place returns; return the exit code, stderr and whether run started.

        inspect, if given, sees the directory and the output before they are removed.
        """
        with tempfile.TemporaryDirectory(prefix="ptah-output-") as directory:
            work = Path(directory).resolve()
            repository = work / "prepared" / "repository"
            repository.mkdir(parents=True)
            (repository / "main.go").write_bytes(b"package main\n")
            (work / "manifest.json").write_text("{}")
            output = place(work, repository)
            argv = ["--prepared", str(work / "prepared"), "--scope", "s", "--oracle", "o", "--output", str(output),
                    "--provider-sdk-scope", "p", "--sqlsyntax-scope", "q",
                    "--broker", "/bin/sh", "--backend", "/bin/sh", "--backend-manifest", str(work / "manifest.json")]
            before = guard.snapshot_checkout(repository)["sha256"]

            def run(args, run_work, result):
                result.update(status="PASS")
            with mock.patch.object(ptah, "run", side_effect=run) as started, \
                    mock.patch.object(ptah.scale, "resolve_go", lambda go: go), \
                    redirect_stderr(io.StringIO()) as stderr:
                code = ptah.main(argv)
            self.assertEqual(guard.snapshot_checkout(repository)["sha256"], before)
            if inspect:
                inspect(work, output)
            return code, stderr.getvalue(), started.called, output.resolve().is_file()

    def test_an_output_inside_the_prepared_checkout_is_refused_before_the_run(self):
        code, stderr, started, written = self.main(lambda work, repository: repository / "result.json")
        self.assertEqual((code, started, written), (2, False, False))
        self.assertIn("--output must be outside the prepared checkout", stderr)

    @unittest.skipUnless(ptah.os.name == "posix", "creates a symbolic link")
    def test_an_output_reaching_the_checkout_through_a_link_is_refused(self):
        def linked_directory(work, repository):
            (work / "results").symlink_to(repository, target_is_directory=True)
            return work / "results" / "result.json"

        def linked_file(work, repository):
            (work / "result.json").symlink_to(repository / "result.json")
            return work / "result.json"
        for name, place in (("directory", linked_directory), ("file", linked_file)):
            with self.subTest(link=name):
                code, stderr, started, written = self.main(place)
                self.assertEqual((code, started, written), (2, False, False))
                self.assertIn("outside the prepared checkout", stderr)

    def test_an_output_outside_the_checkout_is_written(self):
        code, _, started, written = self.main(lambda work, repository: work / "result.json")
        self.assertEqual((code, started, written), (0, True, True))

    def test_an_output_that_cannot_be_created_is_refused_before_the_run(self):
        def directory(work, repository):
            (work / "results").mkdir()
            return work / "results"
        for name, place, reason in (("missing directory", lambda work, _: work / "missing" / "result.json",
                                     "the directory of --output does not exist"),
                                    ("directory", directory, "--output names a directory")):
            with self.subTest(case=name):
                code, stderr, started, _ = self.main(place)
                self.assertEqual((code, started), (2, False))
                self.assertIn(reason, stderr)

    @unittest.skipUnless(ptah.os.name == "posix" and ptah.os.geteuid() != 0, "needs POSIX permissions without root")
    def test_an_unwritable_output_directory_is_refused_before_the_run(self):
        def locked(work, repository):
            # Empty, so the temporary directory can still be removed.
            (work / "locked").mkdir(mode=0o500)
            return work / "locked" / "result.json"
        code, stderr, started, _ = self.main(locked)
        self.assertEqual((code, started), (2, False))
        self.assertIn("the directory of --output is not writable", stderr)

    def test_a_hard_link_to_a_checkout_file_is_replaced_not_written_through(self):
        def linked(work, repository):
            os.link(repository / "main.go", work / "result.json")
            return work / "result.json"

        def inspect(work, output):
            self.assertEqual((work / "prepared" / "repository" / "main.go").read_bytes(), b"package main\n")
            self.assertFalse(output.samefile(work / "prepared" / "repository" / "main.go"))
            self.assertEqual(json.loads(output.read_text())["status"], "PASS")
            self.assertEqual(sorted(path.name for path in work.iterdir()), ["manifest.json", "prepared", "result.json"])
        code, _, started, written = self.main(linked, inspect)
        self.assertEqual((code, started, written), (0, True, True))

    def test_a_late_write_failure_is_reported_without_a_partial_file(self):
        def inspect(work, output):
            self.assertEqual(sorted(path.name for path in work.iterdir()), ["manifest.json", "prepared"])
        with mock.patch.object(ptah.os, "replace", side_effect=OSError(28, "No space left on device")):
            code, stderr, started, written = self.main(lambda work, repository: work / "result.json", inspect)
        self.assertEqual((code, started, written), (1, True, False))
        self.assertIn("the PASS result could not be written: [Errno 28] No space left on device", stderr)

    def test_the_disposable_worktrees_are_refused(self):
        prepared, work = Path("/prepared"), Path("/tmp/si-ptah-x")
        self.assertIn("disposable worktrees", ptah.output_problem(work / "trees" / "a" / "r.json", prepared, work))
        self.assertIsNone(ptah.output_problem(Path("/results/r.json"), prepared, work))


class WorktreeCleanupTests(unittest.TestCase):
    STALE = "/elsewhere/stale"

    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-trees-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve() / "trees"
        self.calls, self.fail_add, self.fail_remove = [], set(), {}
        # Another worktree of the repository whose directory is gone; cleanup must leave it registered.
        self.registered = {self.STALE}

    def git(self, repository, *args, env):
        """Model git's worktree registrations: add registers, remove by path drops one, list prints them."""
        self.calls.append(args[:2])
        if args[:2] == ("worktree", "add"):
            root = Path(args[4])
            root.mkdir()
            (root / "file.go").write_text("package a\n")
            self.registered.add(args[4])
            if root.name in self.fail_add:
                raise subprocess.CalledProcessError(128, "git worktree add")
        elif args[:2] == ("worktree", "remove"):
            name = Path(args[3]).name
            if self.fail_remove.get(name, 0) > 0:
                self.fail_remove[name] -= 1
                raise subprocess.CalledProcessError(128, "git worktree remove")
            if args[3] not in self.registered:
                raise subprocess.CalledProcessError(128, "git worktree remove: not a working tree")
            self.registered.discard(args[3])
            if Path(args[3]).exists():
                ptah.shutil.rmtree(args[3])
        elif args[:2] == ("worktree", "list"):
            end = "\0" if "-z" in args else "\n"
            return "".join(f"worktree {left}{end}HEAD {'0' * 40}{end}detached{end}{end}"
                           for left in sorted(self.registered))
        else:
            self.fail(f"unexpected git command {args}")
        return ""

    def enter(self, body=None):
        problems = []
        with mock.patch.object(ptah.scale, "git", self.git):
            with ptah.worktrees(Path("/repository"), "0" * 40, self.work, {}, problems) as roots:
                self.assertEqual([root.name for root in roots], ["a", "b"])
                if body:
                    body()
        return problems

    def test_a_failed_remove_is_recorded_and_the_registration_dropped_by_its_path(self):
        self.fail_remove = {"a": 1}
        problems = self.enter()
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove a failed", problems[0])
        self.assertEqual(self.calls[-2:], [("worktree", "list"), ("worktree", "remove")])
        self.assertFalse((self.work / "a").exists())
        self.assertEqual(self.registered, {self.STALE})

    def test_a_registration_that_cannot_be_removed_is_recorded(self):
        self.fail_remove = {"a": 2}
        problems = self.enter()
        self.assertEqual(len(problems), 2)
        self.assertIn("the registration of worktree a remains", problems[1])
        self.assertEqual(self.registered, {self.STALE, str(self.work / "a")})

    def test_cleanup_runs_after_a_partial_add_and_a_failing_body(self):
        self.fail_add = {"b"}
        with self.assertRaises(subprocess.CalledProcessError):
            self.enter()
        self.assertEqual(list(self.work.iterdir()), [])
        self.assertEqual(self.registered, {self.STALE})
        self.calls.clear()
        self.work.rmdir()
        self.fail_add = set()

        def fail():
            raise navigation.CandidateFailure("wrong answer")
        with self.assertRaises(navigation.CandidateFailure):
            self.enter(fail)
        self.assertEqual(self.calls.count(("worktree", "remove")), 2)
        self.assertEqual(self.registered, {self.STALE})

    @unittest.skipUnless(ptah.os.name == "posix", "a file name cannot hold a newline")
    def test_a_registration_under_a_path_with_a_newline_is_dropped_by_its_path(self):
        self.work = self.work.parent / "line\nbreak" / "trees"
        self.work.parent.mkdir()
        self.fail_remove = {"a": 1}
        problems = self.enter()
        self.assertEqual(len(problems), 1)
        self.assertEqual(self.registered, {self.STALE})

    def registrations(self, repository, env):
        listed = scale.git(repository, "worktree", "list", "--porcelain", "-z", env=env)
        return [Path(field.removeprefix("worktree ")).resolve() for field in listed.split("\0")
                if field.startswith("worktree ")]

    def test_an_unrelated_stale_registration_survives_in_a_real_repository(self):
        base = self.work.parent
        repository, decoy = base / "repository", base / "decoy"
        for item in (repository, decoy):
            item.mkdir()
            (item / "a.go").write_bytes(b"package a\n")
        clean = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
        scale.git(decoy, "init", "-q", env=dict(clean, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull))
        # A caller's repository settings, as during a bisect, must not redirect the test's or the driver's git.
        inherited = {"GIT_DIR": str(decoy / ".git"), "GIT_WORK_TREE": str(decoy),
                     "GIT_INDEX_FILE": str(decoy / ".git" / "index")}
        with mock.patch.dict(os.environ, inherited):
            env = ptah.git_environment()
        self.assertFalse({key for key in env if key.startswith("GIT_")} - {"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL"})
        scale.git(repository, "-c", "init.defaultBranch=main", "init", "-q", env=env)
        scale.git(repository, "add", "a.go", env=env)
        author = {"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t",
                  "GIT_COMMITTER_EMAIL": "t@example.com"}
        scale.git(repository, "commit", "-q", "-m", "base", env=dict(env, **author))
        revision = scale.git(repository, "rev-parse", "HEAD", env=env)
        self.assertFalse((decoy / ".git" / "index").exists())
        stale = base / "stale"
        scale.git(repository, "worktree", "add", "--quiet", "--detach", str(stale), revision, env=env)
        ptah.shutil.rmtree(stale)
        real_git, failed = scale.git, []

        def git(root, *args, env):
            # The first remove of A fails, so its registration is found in git's own listing and removed.
            if args[:2] == ("worktree", "remove") and Path(args[3]).name == "a" and not failed:
                failed.append(args[3])
                raise subprocess.CalledProcessError(128, "git worktree remove")
            return real_git(root, *args, env=env)
        problems = []
        with mock.patch.object(ptah.scale, "git", git):
            with ptah.worktrees(repository, revision, self.work, env, problems) as roots:
                self.assertTrue(all((root / "a.go").is_file() for root in roots))
        self.assertEqual(len(problems), 1)
        self.assertIn("git worktree remove a failed", problems[0])
        self.assertEqual(self.registrations(repository, env), [repository.resolve(), stale.resolve()])
        self.assertEqual(list(self.work.iterdir()), [])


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


class Clock:
    """A monotonic clock that only the test moves."""

    def __init__(self):
        self.now = 1000.0

    def __call__(self):
        return self.now

    def advance(self, seconds):
        self.now += seconds


class AnswerTimingTests(unittest.TestCase):
    """Each timer ends when the correct answer arrives, not when a client or trace shuts down."""

    def setUp(self):
        self.clock = Clock()
        self.tree = SimpleNamespace(spec={"profileID": "ptah-local-workspace"}, mainModules=[".", "provider-sdk",
                                                                                            "sqlsyntax"])
        self.context = {"identity": dict(BEFORE_EDIT, generation=9), "scope": {"mainModules": 3}}
        self.reads, self.closed = 0, 0

    def install(self, stack, replies, shutdown=0.0, failure=None, trace_exit=0.0):
        replies = iter(replies)
        clock = self.clock

        def read(peer, tree, trace, queries=None, frontend="indexed"):
            self.reads += 1
            clock.advance(2)
            reply = next(replies)
            if isinstance(reply, BaseException):
                raise reply
            return reply, self.context

        @contextmanager
        def client(args, directory, tree, frontend="indexed", profile="default"):
            try:
                yield "peer"
            finally:
                self.closed += 1
                clock.advance(shutdown)
                if failure is not None:
                    raise failure

        class Trace(FakeTrace):
            def __exit__(self, *exc):
                clock.advance(trace_exit)
                return False

        for name, value in (("read_answers", read), ("client", client)):
            stack.enter_context(mock.patch.object(ptah, name, value))
        stack.enter_context(mock.patch.object(ptah.runtime, "Trace", Trace))
        stack.enter_context(mock.patch.object(ptah.time, "monotonic", clock))
        stack.enter_context(mock.patch.object(ptah.time, "sleep", clock.advance))

    def attach(self, replies, expected=None, **install):
        with ExitStack() as stack:
            self.install(stack, replies, **install)
            since = self.clock()
            return ptah.attach_answers(None, None, SimpleNamespace(pid=1), self.tree, expected or local(), since,
                                       since + 60)

    def test_the_attach_time_leaves_out_the_client_shutdown(self):
        observed = self.attach([local()], shutdown=5)
        self.assertEqual(observed["elapsedMs"], 2000)
        self.assertEqual(self.closed, 1)

    def test_refused_attempts_count_until_the_correct_answer(self):
        refusal = scale.RPCError("tools/call", -32000, {"code": "not_ready"})
        observed = self.attach([refusal, local()], shutdown=5)
        # Read, close the refused client, wait, then read the answer; the last shutdown is left out.
        self.assertAlmostEqual(observed["elapsedMs"], 9200)
        self.assertEqual((observed["retries"], self.closed), (["not_ready"], 2))

    def test_a_client_that_answers_but_does_not_shut_down_fails_without_a_retry(self):
        for failure in (subprocess.TimeoutExpired("goplsd mcp", 5),
                        ptah.ClientExit("the ptah-indexed-default client exited with status 1")):
            with self.subTest(failure=failure):
                self.reads = 0
                with self.assertRaisesRegex(navigation.CandidateFailure, "answered but did not shut down"):
                    self.attach([local(), local()], failure=failure)
                self.assertEqual(self.reads, 1)
                with self.assertRaisesRegex(navigation.CandidateFailure, "differs from the independent oracle"):
                    self.attach([released()], failure=failure)

    def test_the_await_time_leaves_out_the_trace_shutdown(self):
        with ExitStack() as stack:
            self.install(stack, [local()], trace_exit=3)
            observed = ptah.await_answers(SimpleNamespace(pid=1), "peer", self.tree, local(), self.clock() + 60,
                                          successor=BEFORE_EDIT)
        self.assertEqual(observed["elapsedMs"], 2000)


# Answers MCP initialize, reads until its input closes, then exits with the status in argv[1] or keeps running.
FAKE_CLIENT = """import json, sys, time
request = json.loads(sys.stdin.readline())
sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": {}}) + "\\n")
sys.stdout.flush()
for _ in sys.stdin:
    pass
if sys.argv[1] == "hang":
    time.sleep(60)
sys.exit(int(sys.argv[1]))
"""


class ClientExitTests(unittest.TestCase):
    """A client that scale.process has to terminate, or that exits with an error, fails after its work is done."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-client-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        (self.work / "client.py").write_text(FAKE_CLIENT, encoding="utf-8")

    def attach(self, behavior, body=None):
        real = scale.process

        def process(argv, env, cwd, role, sampler):
            self.assertEqual(argv[1:3], ["mcp", "--root"])
            return real([sys.executable, str(self.work / "client.py"), behavior], env, cwd, role, sampler)
        tree = SimpleNamespace(root=self.work, env=dict(os.environ))
        args = SimpleNamespace(broker=Path("goplsd"), timeout=30)
        with mock.patch.object(ptah.scale, "process", process), mock.patch.object(ptah, "CLIENT_EXIT_SECONDS", .5):
            with ptah.client(args, self.work / "run", tree) as peer:
                self.assertIsInstance(peer, scale.Peer)
                if body:
                    body()

    def test_a_client_that_exits_cleanly_passes(self):
        self.attach("0")

    def test_a_client_that_exits_with_an_error_fails(self):
        with self.assertRaisesRegex(ptah.ClientExit, "the ptah-indexed-default client exited with status 3"):
            self.attach("3")

    def test_a_client_that_must_be_terminated_fails(self):
        started = time.monotonic()
        with self.assertRaisesRegex(ptah.ClientExit, "still running 0.5 s after its input closed and had to be "
                                                     "terminated"):
            self.attach("hang")
        self.assertLess(time.monotonic() - started, 20)

    def test_an_error_in_the_body_is_not_replaced(self):
        def fail():
            raise navigation.CandidateFailure("wrong answer")
        with self.assertRaisesRegex(navigation.CandidateFailure, "wrong answer"):
            self.attach("3", fail)


NESTED_ONLY = "cache/download/example.com/telemetry/@v/v1.48.0.mod"
TELEMETRY = "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
TEST_ONLY_MOD = f"cache/download/{TELEMETRY}/@v/v1.48.0.mod"
TEST_ONLY = {TEST_ONLY_MOD: b"module go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp\n",
             f"cache/download/{TELEMETRY}/@v/v1.48.0.zip": b"zip bytes\n",
             f"{TELEMETRY}@v1.48.0/client.go": b"package otlptracehttp\n"}


def write_files(root, files):
    for name, content in files.items():
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_bytes(content)


def campaign_spec(cache, **changes):
    return dict({"profileID": "released", "original": {"workspace": "off"}, "target": "linux/amd64",
                 "moduleMode": "readonly", "cgo": False, "tags": [], "moduleCache": str(cache)}, **changes)


def module_version(name):
    module, _, version = name.removeprefix("cache/download/").partition("/@v/")
    return f"{module}@{version.removesuffix('.mod')}"


class FakeGo:
    """Answers the driver's Go commands over a module cache on disk.

    An offline listing fails as Go does unless GOMODCACHE holds the files it
    needs; the strict selection load also needs strict. The online listing
    downloads its files into GOMODCACHE under a temporary name, as Go does,
    and prints the package directories.
    """

    def __init__(self, replacements=(), failing=None, writes=None, needs=(NESTED_ONLY,), strict=(), downloads=None,
                 network=True, packages=(), side_effect=None):
        self.replacements, self.failing, self.writes = set(replacements), failing, writes
        self.needs, self.strict, self.downloads = needs, strict, downloads or {}
        self.network, self.packages, self.side_effect = network, packages, side_effect
        self.commands = []

    def run(self, go, *argv, cwd=None, env=None, timeout=None):
        if argv == ("env", "GOROOT"):
            return "/sdk"
        kind, _, _, name = argv
        self.commands.append(([kind, "edit"], cwd, env))
        local = Path(name).relative_to(cwd).as_posix() in self.replacements
        target = {"Path": "../replacement"} if local else {"Path": "example.com/fork", "Version": "v1.0.0"}
        return json.dumps({"Replace": [{"Old": {"Path": "example.com/original"}, "New": target}]})

    def process(self, argv, cwd, env, **_):
        command = argv[1:]
        self.commands.append((command, cwd, env))
        if command[:2] == ["env", "-json"]:
            return subprocess.CompletedProcess(argv, 0, json.dumps({
                "GOPROXY": "https://proxy.golang.org,direct", "GOSUMDB": "sum.golang.org", "GONOSUMDB": "",
                "GOPRIVATE": "", "GOFLAGS": env["GOFLAGS"]}), "")
        cache = Path(env["GOMODCACHE"])
        if "GOPROXY" not in env:
            if not self.network:
                return subprocess.CompletedProcess(argv, 1, "", f"go: {TELEMETRY}@v1.48.0: Get "
                                                                "\"https://proxy.golang.org/\": dial tcp: lookup "
                                                                "proxy.golang.org: no such host")
            for name, content in self.downloads.items():
                if not (cache / name).exists():
                    (cache / name).parent.mkdir(parents=True, exist_ok=True)
                    (cache / (name + ".tmp")).write_bytes(content)
                    os.replace(cache / (name + ".tmp"), cache / name)
            failure = self.side_effect(cwd, cache) if self.side_effect else None
            if failure:
                return subprocess.CompletedProcess(argv, 1, "", failure)
            return subprocess.CompletedProcess(argv, 0, "".join(f"{cwd / package}\n" for package in self.packages), "")
        origin = ("go list -m all" if command[:2] == ["list", "-m"] else
                  "workspace load" if "-e" in command else "selection load")
        if origin == self.writes:
            (cwd / "go.work.sum").write_text("sum\n")
        if origin == self.failing:
            return subprocess.CompletedProcess(argv, 1, "", "missing go.sum entry")
        needed = [*self.needs, *(self.strict if origin == "selection load" else ())]
        missing = [name for name in needed if not (cache / name).is_file()]
        if missing:
            return subprocess.CompletedProcess(argv, 1, "", f"go: {module_version(missing[0])}: module lookup "
                                                            "disabled by GOPROXY=off")
        return subprocess.CompletedProcess(argv, 0, "", "")

    def go_commands(self):
        return [command for command, _, _ in self.commands if command[0] == "list"]

    @contextmanager
    def installed(self):
        with mock.patch.object(ptah.scale, "run", self.run), mock.patch.object(ptah.subprocess, "run", self.process):
            yield self


class WorkspaceModulesTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-modules-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.root = self.work / "a"
        self.root.mkdir()
        self.released, self.nested = self.work / "released", self.work / "nested"
        write_files(self.released, {"cache/download/example.com/telemetry/@v/v1.48.0.lock": b""})
        write_files(self.nested, {NESTED_ONLY: b"module example.com/telemetry\n"})
        self.union = self.work / "union"
        ptah.union_module_cache([self.released, self.nested], self.union)

    def check(self, cache=None, **fake):
        observed = {"origin": None}
        args = SimpleNamespace(go=Path("/go/bin/go"), timeout=5)
        work = self.work / f"check-{len(list(self.work.glob('check-*')))}"
        with FakeGo(**fake).installed() as go:
            record = ptah.check_workspace_modules(args, campaign_spec(cache or self.union), work, self.root,
                                                  self.root / "go.work", FIXTURE, observed, ["./cmd/..."])
        return go, observed, record

    def test_the_union_cache_lets_the_whole_workspace_load_offline(self):
        go, observed, record = self.check(writes="workspace load")
        self.assertEqual(go.go_commands(), [["list", "-deps", "-test", "-e", "-tags=", "./...", "./provider-sdk/...",
                                             "./sqlsyntax/..."],
                                            ["list", "-deps", "-test", "-pgo=off", "-tags=", "./cmd/..."]])
        self.assertEqual(record, {"localReplacements": [], "moduleGraphListed": False})
        self.assertEqual(observed, {"origin": "workspace load", "commands": ["workspace load", "selection load"]})
        for _, cwd, env in go.commands:
            self.assertEqual((cwd, env["GOWORK"], env["GOMODCACHE"]), (self.root, str(self.root / "go.work"),
                                                                       str(self.union)))

    def test_the_released_cache_alone_is_blocked_naming_the_command(self):
        with self.assertRaisesRegex(ptah.Blocked, "workspace load failed offline in worktree A: go: "
                                                  "example.com/telemetry@v1.48.0: module lookup disabled"):
            self.check(cache=self.released)

    def test_a_local_replacement_lists_the_module_graph_as_goplsd_does(self):
        for declared in ("go.work", "provider-sdk/go.mod"):
            with self.subTest(declared=declared):
                go, observed, record = self.check(replacements=[declared], writes="go list -m all")
                self.assertEqual([command[:2] for command in go.go_commands()],
                                 [["list", "-m"], ["list", "-deps"], ["list", "-deps"]])
                self.assertEqual(go.go_commands()[0], ["list", "-m", "-json", "-e=false", "-mod=readonly", "all"])
                self.assertEqual(record, {"localReplacements": [declared], "moduleGraphListed": True})
                self.assertEqual(observed["origin"], "go list -m all")
                (self.root / "go.work.sum").unlink()

    def test_a_missing_checksum_is_blocked(self):
        with self.assertRaisesRegex(ptah.Blocked, "go list -m all failed offline in worktree A: missing go.sum"):
            self.check(replacements=["go.mod"], failing="go list -m all")
        with self.assertRaisesRegex(ptah.Blocked, "workspace load failed offline in worktree A: missing go.sum"):
            self.check(failing="workspace load")

    def test_the_sum_origin_is_the_first_step_that_wrote_it(self):
        _, observed, _ = self.check()
        self.assertIsNone(observed["origin"])
        (self.root / "go.work.sum").write_text("sum\n")
        _, observed, _ = self.check()
        self.assertEqual(observed["origin"], "go work init")


class WorkspaceFillTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-fill-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.root = self.work / "a"
        write_files(self.root, {"go.mod": b"module example.com/root\n", "go.sum": b"", "go.work": b"go 1.27.4\n",
                                "cmd/main.go": b"package main\n", "internal/a/a.go": b"package a\n"})
        self.released, self.nested = self.work / "released", self.work / "nested"
        write_files(self.released, {"example.com/old@v1.0.0/old.go": b"package old\n"})
        write_files(self.nested, {NESTED_ONLY: b"module example.com/telemetry\n"})
        self.union = self.work / "union"
        ptah.union_module_cache([self.released, self.nested], self.union)
        self.sources = [tree_state(cache) for cache in (self.released, self.nested)]

    def fill(self, origins=("cmd",), **fake):
        observed = {"origin": None}
        args = SimpleNamespace(go=Path("/go/bin/go"), timeout=5)
        work = self.work / f"fill-{len(list(self.work.glob('fill-*')))}"
        settings = dict({"downloads": TEST_ONLY, "packages": ["cmd", "internal/a"]}, **fake)
        with FakeGo(**settings).installed() as go:
            record = ptah.fill_workspace_cache(args, campaign_spec(self.union), work, self.root, self.root / "go.work",
                                               set(map(Path, origins)), observed)
        return go, record, observed

    def check(self, **fake):
        args = SimpleNamespace(go=Path("/go/bin/go"), timeout=5)
        work = self.work / f"check-{len(list(self.work.glob('check-*')))}"
        with FakeGo(strict=[TEST_ONLY_MOD], **fake).installed():
            return ptah.check_workspace_modules(args, campaign_spec(self.union), work, self.root, self.root / "go.work",
                                                FIXTURE, {"origin": None}, ["./cmd/...", "./internal/a/..."])

    def test_offline_loading_fails_until_the_fill_adds_the_module(self):
        with self.assertRaisesRegex(ptah.Blocked, f"selection load failed offline in worktree A: go: {TELEMETRY}"
                                                  "@v1.48.0: module lookup disabled"):
            self.check()
        go, record, observed = self.fill()
        self.check()
        listings = [(command, env) for command, _, env in go.commands if command[0] == "list"]
        self.assertEqual([command[-2:] for command, _ in listings],
                         [["{{.Dir}}", "./cmd/..."], ["./cmd/...", "./internal/a/..."]])
        for _, env in listings:
            self.assertFalse({"GOPROXY", "GOSUMDB", "GOVCS"} & env.keys())
            self.assertEqual((env["GOFLAGS"], env["GOMODCACHE"], env["GOWORK"]),
                             ("-mod=readonly", str(self.union), str(self.root / "go.work")))
        self.assertEqual(record["patterns"], ["./cmd/...", "./internal/a/..."])
        self.assertTrue(record["online"])
        self.assertEqual(record["environment"]["GOSUMDB"], "sum.golang.org")
        self.assertEqual(record["commands"][0], "go env -json GOPROXY GOSUMDB GONOSUMDB GOPRIVATE GOFLAGS")
        self.assertEqual(record["commands"][1], "go list -deps -test -pgo=off -tags= -f '{{.Dir}}' ./cmd/...")
        self.assertEqual(record["added"], {"modules": {f"{TELEMETRY}@v1.48.0": {"mod": len(TEST_ONLY[TEST_ONLY_MOD]),
                                                                                 "zip": 10}},
                                           "files": 3, "bytes": sum(map(len, TEST_ONLY.values()))})
        self.assertEqual(record["inventory"]["files"], 5)
        self.assertEqual(record["inventory"], ptah.cache_inventory(self.union))
        self.assertRegex(record["inventory"]["sha256"], "^[0-9a-f]{64}$")
        self.assertEqual([tree_state(cache) for cache in (self.released, self.nested)], self.sources)
        self.assertTrue(all((self.union / name).is_file() for name in TEST_ONLY))
        self.assertIsNone(observed["origin"])

    def test_a_network_failure_is_blocked_naming_the_command(self):
        before = ptah.cache_inventory(self.union)
        with self.assertRaises(ptah.Blocked) as caught:
            self.fill(network=False)
        self.assertIn("the online workspace fill failed: go list -deps -test -pgo=off -tags= -f '{{.Dir}}' "
                      "./cmd/...: go: ", str(caught.exception))
        self.assertIn("no such host", str(caught.exception))
        self.assertEqual(ptah.cache_inventory(self.union), before)

    def test_the_strict_gate_fails_when_a_module_is_still_missing(self):
        _, record, _ = self.fill(downloads={})
        self.assertEqual(record["added"], {"modules": {}, "files": 0, "bytes": 0})
        with self.assertRaisesRegex(ptah.Blocked, "selection load failed offline in worktree A"):
            self.check()

    def test_the_selection_follows_local_imports_like_local_dependency_scope(self):
        write_files(self.work, {"elsewhere/x.go": b"package x\n"})
        _, record, _ = self.fill(origins=("internal",), packages=["internal/a", "cmd", str(self.work / "elsewhere")])
        self.assertEqual(record["patterns"], ["./cmd/...", "./internal/..."])

    def test_only_go_work_sum_may_change_in_worktree_a(self):
        def write(name):
            def change(root, cache):
                (root / name).write_text("added\n")
            return change
        _, _, observed = self.fill(side_effect=write("go.work.sum"))
        self.assertEqual(observed["origin"], "workspace fill")
        (self.root / "go.work.sum").unlink()
        with self.assertRaisesRegex(ptah.Blocked, r"the online workspace fill changed \['go.sum'\] in worktree A"):
            self.fill(side_effect=write("go.sum"))

    def test_a_linked_file_written_in_place_is_blocked_but_a_replacement_is_not(self):
        def replace(root, cache):
            (cache / "replacement.tmp").write_bytes(b"module example.com/telemetry // new\n")
            os.replace(cache / "replacement.tmp", cache / NESTED_ONLY)
        self.fill(side_effect=replace)
        self.assertEqual([tree_state(cache) for cache in (self.released, self.nested)], self.sources)

        def append(failure=None):
            def change(root, cache):
                with (cache / "example.com/old@v1.0.0/old.go").open("ab") as linked:
                    linked.write(b"// changed\n")
                return failure
            return change
        for failure in (None, "go: lookup proxy.golang.org: no such host"):
            with self.subTest(failure=failure), self.assertRaisesRegex(
                    ptah.Blocked, "rewrote a file linked to a prepared cache: example.com/old@v1.0.0/old.go"):
                self.fill(side_effect=append(failure))

    def test_a_damaged_zip_hash_is_repaired_in_the_union_only(self):
        damaged = "cache/download/example.com/telemetry/@v/v1.48.0.ziphash"
        write_files(self.nested, {damaged: b""})
        ptah.shutil.rmtree(self.union)
        ptah.union_module_cache([self.released, self.nested], self.union)
        sources = [tree_state(cache) for cache in (self.released, self.nested)]

        def repair(failure=None):
            def change(root, cache):
                # checkMod finds no valid hash, and hashZip truncates and rewrites the file in place.
                with (cache / damaged).open("r+b") as record:
                    record.truncate(0)
                    record.write(b"h1:repaired=")
                return failure
            return change
        self.fill(side_effect=repair())
        self.assertEqual((self.union / damaged).read_bytes(), b"h1:repaired=")
        self.assertEqual([tree_state(cache) for cache in (self.released, self.nested)], sources)
        (self.union / damaged).write_bytes(b"")
        with self.assertRaisesRegex(ptah.Blocked, "the online workspace fill failed: .*checksum mismatch"):
            self.fill(side_effect=repair("go: verifying example.com/telemetry@v1.48.0: checksum mismatch"))
        self.assertEqual([tree_state(cache) for cache in (self.released, self.nested)], sources)

    def test_module_paths_are_unescaped(self):
        added = {"cache/download/github.com/!burnt!sushi/toml/@v/v1.4.0.zip": 7,
                 "cache/download/github.com/!burnt!sushi/toml/@v/v1.4.0.info": 3,
                 "cache/download/sumdb/sum.golang.org/lookup/x@v1.0.0": 9}
        self.assertEqual(ptah.added_modules(added), {"github.com/BurntSushi/toml@v1.4.0": {"zip": 7}})


def tree_state(root):
    """Paths, modes, modification times and bytes; link counts change when the union links a file."""
    state = {}
    for item in sorted(root.rglob("*")):
        info = item.lstat()
        state[item.relative_to(root).as_posix()] = (info.st_mode, info.st_mtime_ns,
                                                    item.read_bytes() if item.is_file() else None)
    return state


def read_only(root):
    """Leave a cache read-only, as Go leaves its extracted modules, and restore it for cleanup."""
    paths = sorted(root.rglob("*"), reverse=True)
    for item in paths:
        item.chmod(0o444 if item.is_file() else 0o555)
    root.chmod(0o555)

    def restore():
        for item in [root, *root.rglob("*")]:
            if item.is_dir():
                item.chmod(0o755)
    return restore


class ReadOnlyCachesTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-guard-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.cache = self.work / "released"
        write_files(self.cache, {"example.com/old@v1.0.0/old.go": b"package old\n", DAMAGED_HASH: b"",
                                 "cache/download/example.com/old/@v/v1.0.0.zip": b"zip\n"})

    def test_the_union_and_private_copies_leave_a_prepared_cache_unchanged(self):
        with ptah.read_only_caches([self.cache]) as changed:
            ptah.union_module_cache([self.cache], self.work / "union")
            copies, _ = ptah.private_caches([self.cache], self.work)
            repair_zip_hash(copies[self.cache])
            repair_zip_hash(self.work / "union")
            self.assertEqual(changed(), [])
        self.assertTrue((copies[self.cache] / "example.com/old@v1.0.0/old.go").samefile(
            self.cache / "example.com/old@v1.0.0/old.go"))
        self.assertEqual((self.cache / DAMAGED_HASH).read_bytes(), b"")

    def test_a_change_to_a_prepared_cache_is_caught(self):
        def through_link():
            os.link(self.cache / DAMAGED_HASH, self.work / "linked.ziphash")
            repair_zip_hash(self.cache)

        def added():
            (self.cache / "example.com/old@v1.0.0/new.go").write_bytes(b"package old\n")
        for name, change, path in (("in place", through_link, DAMAGED_HASH),
                                   ("added", added, "example.com/old@v1.0.0/new.go")):
            with self.subTest(change=name):
                with self.assertRaisesRegex(guard.EvidenceError, f"a prepared module cache changed: \\['{path}'\\]"):
                    with ptah.read_only_caches([self.cache]) as changed:
                        change()
                        self.assertEqual(changed(), [path])


class UnionModuleCacheTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-union-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.first, self.second = self.work / "released", self.work / "provider-sdk"
        shared = {"cache/download/example.com/shared/@v/v1.0.0.zip": b"zip\n",
                  "cache/download/example.com/shared/@v/v1.0.0.lock": b"",
                  "example.com/shared@v1.0.0/shared.go": b"package shared\n"}
        write_files(self.first, dict(shared, **{
            "cache/download/example.com/a/@v/v1.0.0.mod": b"module example.com/a\n",
            "cache/download/example.com/a/@v/list": b"v1.0.0\n",
            "example.com/a@v1.0.0/a.go": b"package a\n",
            "cache/vcs/0123/FETCH_HEAD": b"first\n",
            "cache/download/sumdb/sum.golang.org/latest": b"first tree\n"}))
        write_files(self.second, dict(shared, **{
            "cache/download/example.com/a/@v/v1.1.0.mod": b"module example.com/a\n",
            "cache/download/example.com/a/@v/list": b"v1.1.0\nv1.0.0\n",
            "example.com/a@v1.1.0/a.go": b"package a // v1.1.0\n",
            "cache/vcs/0123/FETCH_HEAD": b"second\n",
            "cache/download/sumdb/sum.golang.org/latest": b"second tree\n"}))
        (self.second / "example.com/empty@v1.0.0").mkdir()
        self.union = self.work / "union"

    def merge(self):
        restores = [read_only(cache) for cache in (self.first, self.second)]
        for restore in restores:
            self.addCleanup(restore)
        before = [tree_state(cache) for cache in (self.first, self.second)]
        try:
            return ptah.union_module_cache([self.first, self.second], self.union)
        finally:
            self.assertEqual([tree_state(cache) for cache in (self.first, self.second)], before)

    def test_module_files_are_linked_once_metadata_copied_and_version_lists_merged(self):
        counts = self.merge()
        self.assertEqual(counts, {"linked": 4, "copied": 0, "metadata": 3, "shared": 3, "versionLists": 1})
        self.assertEqual((self.union / "cache/download/example.com/a/@v/list").read_text(), "v1.0.0\nv1.1.0\n")
        self.assertFalse((self.union / "cache/download/example.com/a/@v/list").samefile(
            self.first / "cache/download/example.com/a/@v/list"))
        for name, cache in (("example.com/a@v1.0.0/a.go", self.first), ("example.com/a@v1.1.0/a.go", self.second),
                            ("cache/download/example.com/shared/@v/v1.0.0.zip", self.first)):
            self.assertTrue((self.union / name).samefile(cache / name), name)
        # Go may rewrite these in place, so they are the union's own files.
        for name, cache in (("cache/download/example.com/a/@v/v1.1.0.mod", self.second),
                            ("cache/download/example.com/shared/@v/v1.0.0.lock", self.first)):
            self.assertEqual((self.union / name).read_bytes(), (cache / name).read_bytes())
            self.assertFalse((self.union / name).samefile(cache / name), name)
        self.assertTrue((self.union / "example.com/empty@v1.0.0").is_dir())
        self.assertFalse((self.union / "cache/vcs").exists() or (self.union / "cache/download/sumdb").exists())

    def test_files_are_copied_where_links_fail(self):
        with mock.patch.object(ptah.os, "link", side_effect=OSError(18, "Invalid cross-device link")):
            counts = self.merge()
        self.assertEqual(counts, {"linked": 0, "copied": 4, "metadata": 3, "shared": 3, "versionLists": 1})
        name = "example.com/a@v1.1.0/a.go"
        self.assertEqual((self.union / name).read_bytes(), (self.second / name).read_bytes())
        self.assertFalse((self.union / name).samefile(self.second / name))

    def test_different_bytes_under_one_name_are_blocked(self):
        write_files(self.second, {"cache/download/example.com/shared/@v/v1.0.0.zip": b"other\n"})
        with self.assertRaisesRegex(ptah.Blocked,
                                    "different bytes for cache/download/example.com/shared/@v/v1.0.0.zip"):
            self.merge()

    @unittest.skipUnless(ptah.os.name == "posix", "creates a symbolic link")
    def test_a_symbolic_link_is_blocked(self):
        (self.first / "example.com/link.go").symlink_to(self.first / "example.com/a@v1.0.0/a.go")
        with self.assertRaisesRegex(ptah.Blocked, "linked or interrupted entry: example.com/link.go"):
            self.merge()

    def test_an_interrupted_extraction_is_blocked(self):
        write_files(self.first, {"cache/download/example.com/a/@v/v1.0.0.partial": b""})
        with self.assertRaisesRegex(ptah.Blocked, "interrupted entry: cache/download/example.com/a/@v/v1.0.0.partial"):
            self.merge()


def write_scope(directory, profile, repository, module, cache, **changes):
    """Write a prepared scope and its preparation record as prepare-profile does."""
    directory.mkdir(parents=True)
    spec = campaign_spec(cache, profileID=profile, original={
        "workspace": "off", "roots": {"checkout": str(repository / module), "repository": str(repository)}},
        profileManifestSHA256=scale.manifest_entry_digest(ptah.profiles.PROFILES, FIXTURE["corpus"]))
    spec.update(changes.pop("spec", {}))
    scale.dump(directory / "scope.json", spec)
    preparation = {"status": "PASS", "corpus": FIXTURE["corpus"], "profile": profile,
                   "sourceRevision": FIXTURE["revision"], "scopeSHA256": scale.digest(directory / "scope.json")}
    preparation.update(changes.pop("preparation", {}))
    scale.dump(directory / "preparation.json", preparation)
    return directory / "scope.json"


class NestedScopeTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="ptah-scope-")
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.repository = self.work / "prepared" / "repository"
        for module in ptah.NESTED.values():
            (self.repository / module).mkdir(parents=True)
        self.cache = self.work / "modcache"
        self.cache.mkdir()
        self.source = {"corpus": FIXTURE["corpus"], "revision": FIXTURE["revision"]}
        self.base = campaign_spec(self.work / "released")

    def bind(self, key="providerSDK", profile=None, module=None, **changes):
        profile = profile or FIXTURE["profiles"][key]
        path = write_scope(self.work / f"scope-{len(list(self.work.glob('scope-*')))}", profile, self.repository,
                           module or ptah.NESTED[key], self.cache, **changes)
        return ptah.nested_scope(path, FIXTURE, key, self.source, self.repository, self.base)

    def test_a_scope_of_this_source_and_catalog_is_accepted(self):
        for key in ptah.NESTED:
            with self.subTest(key=key):
                self.assertEqual(self.bind(key)["profileID"], FIXTURE["profiles"][key])

    def test_a_foreign_or_stale_scope_is_blocked(self):
        cases = {
            "wrong corpus": ({"preparation": {"corpus": "etcd"}}, "prepared for corpus 'etcd'"),
            "wrong revision": ({"preparation": {"sourceRevision": "0" * 40}}, "prepared at revision"),
            "wrong profile": ({"profile": "sqlsyntax", "module": "sqlsyntax"},
                              "is profile 'sqlsyntax', not 'provider-sdk'"),
            "test-excluded profile": ({"profile": "provider-sdk-without-tests"}, "not 'provider-sdk'"),
            "stale digest": ({"spec": {"profileManifestSHA256": "0" * 64}}, "differs from the current catalog"),
            "edited scope": ({"preparation": {"scopeSHA256": "0" * 64}}, "describes another scope"),
            "failed preparation": ({"preparation": {"status": "BLOCKED"}}, "did not pass"),
            "other checkout": ({"module": "sqlsyntax"}, "reads another prepared checkout"),
            "other target": ({"spec": {"target": "darwin/arm64"}}, "target differs"),
            "missing cache": ({"spec": {"moduleCache": str(self.work / "missing")}}, "module cache is missing"),
        }
        for name, (changes, reason) in cases.items():
            with self.subTest(case=name):
                with self.assertRaisesRegex(ptah.Blocked, "the provider-sdk scope does not belong to this run"
                                                          ) as caught:
                    self.bind(**changes)
                self.assertIn(reason, str(caught.exception))


class PreflightTests(unittest.TestCase):
    TOOLS = {"backendSHA256": "b" * 64, "backendManifestSHA256": "m" * 64, "sdkSHA256": "s" * 64,
             "goVersion": "go version go1.27.4 linux/amd64"}

    def main(self, sqlsyntax=None):
        """Run main through preflight with the scenario replaced; return the code, the result and the scenario."""
        with tempfile.TemporaryDirectory(prefix="ptah-preflight-") as directory:
            work = Path(directory).resolve()
            repository = work / "prepared" / "repository"
            for module in ptah.NESTED.values():
                (repository / module).mkdir(parents=True)
            source = {"corpus": FIXTURE["corpus"], "revision": FIXTURE["revision"]}
            scale.dump(work / "prepared" / "source.json", source)
            (work / "modcache").mkdir()
            scale.dump(work / "released.json",
                       campaign_spec(work / "modcache", profileID=FIXTURE["profiles"]["released"]))
            scale.dump(work / "oracle.json", {"answers": {name: {} for name in ROOT}, "checkouts": {
                "source": {"afterSHA256": guard.snapshot_checkout(repository)["sha256"]}}})
            scale.dump(work / "manifest.json", {"format": 1, "variant": "v0.24.0-goplsd.4"})
            # A file that exists on every platform; run digests the broker before the scenario.
            (work / "tool").write_bytes(b"tool\n")
            sdk = write_scope(work / "sdk", "provider-sdk", repository, "provider-sdk", work / "modcache")
            parser = write_scope(work / "sqlsyntax", "sqlsyntax", repository, "sqlsyntax", work / "modcache",
                                 **(sqlsyntax or {}))
            argv = ["--prepared", str(work / "prepared"), "--scope", str(work / "released.json"),
                    "--oracle", str(work / "oracle.json"), "--output", str(work / "result.json"),
                    "--provider-sdk-scope", str(sdk), "--sqlsyntax-scope", str(parser),
                    "--broker", str(work / "tool"), "--backend", str(work / "tool"),
                    "--backend-manifest", str(work / "manifest.json"), "--go", str(work / "tool")]
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(ptah.restart, "verify_inputs"))
                stack.enter_context(mock.patch.object(ptah.scale, "resolve_go", lambda go: go))
                stack.enter_context(mock.patch.object(ptah.navigation, "native_tools", return_value=self.TOOLS))
                stack.enter_context(mock.patch.object(ptah.oracle, "verify_prepared_checkout"))
                stack.enter_context(mock.patch.object(ptah.runtime, "observed_system",
                                                      return_value={"target": "linux/amd64"}))
                scenario = stack.enter_context(mock.patch.object(ptah, "scenario"))
                code = ptah.main(argv)
            return code, json.loads((work / "result.json").read_text()), scenario

    def test_a_foreign_nested_scope_is_blocked_before_any_oracle(self):
        code, result, scenario = self.main({"preparation": {"corpus": "etcd"}})
        self.assertEqual((code, result["status"], result["stage"]), (1, "BLOCKED", "preflight"))
        self.assertIn("the sqlsyntax scope does not belong to this run: it was prepared for corpus 'etcd'",
                      result["reason"])
        scenario.assert_not_called()

    def test_the_result_names_the_tools_and_the_driver_before_the_scenario(self):
        code, result, scenario = self.main()
        scenario.assert_called_once()
        # The replaced scenario records no evidence, so the run ends BLOCKED after preflight.
        self.assertEqual((code, result["status"]), (1, "BLOCKED"))
        self.assertEqual(result["tools"], dict(self.TOOLS, backendVersion="v0.24.0-goplsd.4"))
        self.assertEqual(result["driverSHA256"], scale.digest(Path(ptah.__file__)))
        self.assertEqual(result["candidateSHA256"], hashlib.sha256(b"tool\n").hexdigest())


DAMAGED_HASH = "cache/download/example.com/old/@v/v1.0.0.ziphash"


def repair_zip_hash(cache):
    """Rewrite a damaged zip hash in place, as Go's checkMod does in whatever cache it reads."""
    if (cache / DAMAGED_HASH).exists():
        with (cache / DAMAGED_HASH).open("r+b") as record:
            record.truncate(0)
            record.write(b"h1:repaired=")


class ScenarioCacheTests(unittest.TestCase):
    def test_workspace_steps_read_the_union_and_other_selections_private_copies(self):
        with tempfile.TemporaryDirectory(prefix="ptah-scenario-") as directory:
            work = Path(directory).resolve()
            caches = {name: work / name for name in ("released", "provider-sdk", "sqlsyntax")}
            write_files(caches["released"], {"example.com/old@v1.0.0/old.go": b"package old\n", DAMAGED_HASH: b""})
            write_files(caches["provider-sdk"], {NESTED_ONLY: b"module example.com/telemetry\n"})
            write_files(caches["sqlsyntax"], {"example.com/parser@v0.3.0/parser.go": b"package parser\n"})
            sources = [tree_state(cache) for cache in caches.values()]
            root_a, root_b = work / "a", work / "b"
            write_files(root_a, {"cmd/main.go": b"package main\n", "internal/released/r.go": b"package r\n"})
            root_b.mkdir()
            trees = []

            def build_tree(args, base, tree_work, repository, root, queries, gowork, modules, *, profile_id,
                           tests=True):
                trees.append((profile_id, base["moduleCache"]))
                repair_zip_hash(Path(base["moduleCache"]))
                if profile_id == "ptah-local-workspace":
                    raise ptah.Blocked("stop after the workspace check")
                return SimpleNamespace(queries=[{"id": "test", "scope": "test"}], files=set(),
                                       directories=["internal/released"])

            @contextmanager
            def worktrees(*_):
                yield root_a, root_b

            @contextmanager
            def read_only_checkout(_):
                yield {}

            scopes = {key: campaign_spec(caches[module], profileID=module) for key, module in ptah.NESTED.items()}
            result = {"checkouts": {}}
            with ExitStack() as stack:
                go = stack.enter_context(FakeGo(strict=[TEST_ONLY_MOD], downloads=TEST_ONLY,
                                                packages=["cmd", "internal/released"]).installed())
                queries = [{"id": "q", "file": "cmd/main.go", "scope": "production"}]
                for name, value in (("build_tree", build_tree), ("worktrees", worktrees),
                                    ("relative_queries", lambda *_: queries), ("native_answers", lambda *_: {}),
                                    ("prepare_workspace", lambda *_: root_a / "go.work")):
                    stack.enter_context(mock.patch.object(ptah, name, value))
                stack.enter_context(mock.patch.object(ptah.navigation, "verify_definition_files"))
                stack.enter_context(mock.patch.object(ptah.guard, "read_only_checkout", read_only_checkout))
                stack.enter_context(mock.patch.object(ptah.runtime, "Trace", FakeTrace))
                with self.assertRaisesRegex(ptah.Blocked, "stop after the workspace check"):
                    source = {"corpus": FIXTURE["corpus"], "revision": FIXTURE["revision"]}
                    ptah.scenario(SimpleNamespace(go=Path("/go/bin/go"), timeout=5), work, stack, FIXTURE, None,
                                  work / "repository", source, campaign_spec(caches["released"]), scopes, {}, result)
            # The prepared-cache guard on the stack has run; no Go step wrote to a prepared cache.
            self.assertEqual([tree_state(cache) for cache in caches.values()], sources)
            union = work / "modcache"
            self.assertEqual(trees, [("provider-sdk", str(work / "modcache-1")),
                                     ("sqlsyntax", str(work / "modcache-2")),
                                     ("ptah-released-sibling", str(work / "modcache-0")),
                                     ("ptah-workspace-removed", str(work / "modcache-0")),
                                     ("ptah-local-workspace", str(union))])
            self.assertEqual((work / "modcache-0" / DAMAGED_HASH).read_bytes(), b"h1:repaired=")
            self.assertEqual(result["moduleCacheCopies"], [
                {"linked": 1, "copied": 0, "metadata": 1, "shared": 0, "versionLists": 0},
                {"linked": 0, "copied": 0, "metadata": 1, "shared": 0, "versionLists": 0},
                {"linked": 1, "copied": 0, "metadata": 0, "shared": 0, "versionLists": 0}])
            self.assertTrue(all(env["GOMODCACHE"] == str(union) for _, _, env in go.commands))
            # Online fill first, then the offline checks; the strict load needs what the fill added.
            self.assertEqual(["GOPROXY" in env for command, _, env in go.commands if command[0] == "list"],
                             [False, True, True])
            self.assertEqual(result["workspaceFill"]["patterns"], ["./cmd/...", "./internal/released/..."])
            self.assertEqual(list(result["workspaceFill"]["added"]["modules"]), [f"{TELEMETRY}@v1.48.0"])
            self.assertEqual(result["moduleCache"], {"linked": 2, "copied": 0, "metadata": 2, "shared": 0,
                                                     "versionLists": 0})
            self.assertEqual(result["workspaceModules"], {"localReplacements": [], "moduleGraphListed": False})
            self.assertEqual(result["stage"], "workspace oracles")

    def test_the_daemon_sees_the_oracle_selection_through_the_union(self):
        with tempfile.TemporaryDirectory(prefix="ptah-served-") as directory:
            work = Path(directory).resolve()
            root, released, union, sdk = work / "b", work / "released", work / "union", work / "sdk"
            for item in (root, sdk):
                item.mkdir()
            write_files(released, {"example.com/a@v1.0.0/a.go": b"package a\n"})
            ptah.union_module_cache([released], union)
            scope = ptah.oracle_test_scope.Scope({"checkout": root}, {"sdk": sdk, "modcache": released})
            scope.selected_aliases = {root / "alias.go": root / "real.go"}
            tree = SimpleNamespace(root=root, env={"GOMODCACHE": str(released), "GOWORK": "off"}, scope=scope,
                                   files={("modcache", "example.com/a@v1.0.0/a.go")}, spec={"profileID": "b"})
            served = ptah.served_tree(tree, union)
            self.assertEqual(served.env, {"GOMODCACHE": str(union), "GOWORK": "off"})
            self.assertEqual(served.scope.identify(union / "example.com/a@v1.0.0/a.go"),
                             ("modcache", "example.com/a@v1.0.0/a.go"))
            self.assertEqual(served.scope.selected_aliases, scope.selected_aliases)
            self.assertIs(served.files, tree.files)
            self.assertEqual(tree.env["GOMODCACHE"], str(released))


class ArgumentTests(unittest.TestCase):
    def arguments(self, *extra):
        return ["--prepared", "p", "--scope", "s.json", "--oracle", "o.json", "--output", "r.json",
                "--provider-sdk-scope", "sdk/scope.json", "--sqlsyntax-scope", "sql/scope.json",
                "--broker", "/bin/goplsd", "--backend", "/bin/gopls", "--backend-manifest", "m.json", *extra]

    def test_required_arguments_parse(self):
        args = ptah.parse_args(self.arguments("--timeout", "30"))
        self.assertEqual((args.prepared, args.manifest, args.timeout, args.go), (Path("p"), Path("m.json"), 30, "go"))
        self.assertEqual({key: getattr(args, key + "_scope") for key in ptah.NESTED},
                         {"providerSDK": Path("sdk/scope.json"), "sqlsyntax": Path("sql/scope.json")})
        self.assertTrue(args.broker.is_absolute())

    def test_invalid_arguments_exit(self):
        arguments = self.arguments()
        cases = {"zero timeout": self.arguments("--timeout", "0"),
                 "no manifest": arguments[:-2],
                 "no nested scope": arguments[:8] + arguments[10:],
                 "main modules": self.arguments("--main-modules", "2")}
        for name, argv in cases.items():
            with self.subTest(case=name), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                ptah.parse_args(argv)


if __name__ == "__main__":
    unittest.main()
