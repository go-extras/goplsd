"""Regressions for the go-ethereum cgo routing and pure-Go isolation driver."""

from contextlib import redirect_stderr
from datetime import datetime, timedelta, timezone
import io
import json
import os
from pathlib import Path, PurePosixPath
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_go_ethereum as geth


PREAMBLE = '''package secp256k1

/*
#cgo CFLAGS: -I./libsecp256k1
#include "./libsecp256k1/src/secp256k1.c"
#  include "ext.h"
#include <stdlib.h>
*/
import "C"
'''


def span(path, line, root="checkout"):
    return [root, path, line, 5, line, 21]


def answers(name):
    cgo = name in geth.CGO_PROFILES
    found = {query: {"definition": [span(geth.RECOVER_FILES[cgo], 30 + index)]}
             for index, query in enumerate(geth.RECOVER_QUERIES)}
    found[geth.KZG_QUERY] = {"definition": [span(geth.KZG_FILES[name], 40)]}
    found["block-header"] = {"definition": [span("core/types/block.go", 70)],
                             "references": [span("core/types/block.go", 70), span("core/chain.go", 12)]}
    if cgo:
        found[geth.WRAPPER_QUERY] = {"definition": [span(geth.SECP_FILE, 90)]}
    return found


def native_context(**scope):
    return {"engine": "native-gopls", "coverage": "native-workspace",
            "scope": dict({"testScope": "native-workspace", "cgoEnabled": True}, **scope)}


def native_row(name, **changes):
    row = {"oracle": answers(name), "answers": answers(name), "context": native_context(),
           "wanted": geth.expected_recipe(name)["definitionFiles"], "engine": "native-gopls",
           "codes": dict(geth.HYBRID_REFUSALS),
           "refusals": {geth.DEPENDENCY_QUERY: {"outcome": "REFUSED", "errorCode": "permission_denied",
                                                "fallback": False}},
           "diagnostics": {relative: {"errors": []} for relative in geth.CLEAN_FILES},
           "oracleDiagnostics": {relative: {"marker": False} for relative in geth.CLEAN_FILES}}
    return dict(row, **changes)


def refused(code):
    return {"outcome": "REFUSED", "errorCode": code, "fallback": False, "late": False}



class SelectionTests(unittest.TestCase):
    def test_the_prepared_scope_selects_the_whole_root_module(self):
        self.assertTrue(geth.whole_module({"directoryFilters": [], "original": {"patterns": ["./..."]}}))
        self.assertFalse(geth.whole_module({"directoryFilters": ["-", "+crypto"], "original": {"patterns": ["./crypto/..."]}}))
        self.assertFalse(geth.whole_module({"directoryFilters": [], "original": {"patterns": ["./crypto/..."]}}))


class ModuleBoundaryTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.git("init", "-q")
        (self.root / "go.mod").write_text("module example.test/root\n")
        for root, module in geth.NESTED_MODULES.items():
            directory = self.root / root
            directory.mkdir(parents=True)
            (directory / "go.mod").write_text(f"module {module}\n")
        self.git("add", ".")
        revision = patch.object(geth, "REVISION", self.git("write-tree"))
        revision.start()
        self.addCleanup(revision.stop)

    def git(self, *args):
        return geth.scale.git(self.root, *args, env=geth.git_environment())

    def test_only_checkout_files_inside_module_boundaries_are_excluded(self):
        files = {("checkout", "cmd/keeper2/source.go"), ("modcache", "cmd/keeper/source.go")}
        rows = geth.nested_module_evidence(self.root, files)
        self.assertEqual(len(rows), 3)
        for root, module in geth.NESTED_MODULES.items():
            self.assertEqual(rows[root]["module"], module)
            self.assertEqual(rows[root]["selectedGoFiles"], 0)
            with self.subTest(root=root), self.assertRaisesRegex(geth.Blocked, "crosses"):
                geth.nested_module_evidence(self.root, files | {("checkout", root + "/source.go")})

    def test_mismatched_declaration_is_blocked(self):
        (self.root / "cmd/keeper/go.mod").write_text("module example.test/other\n")
        with self.assertRaisesRegex(geth.Blocked, "different module"):
            geth.nested_module_evidence(self.root, set())

    def test_unaccounted_module_is_blocked(self):
        (self.root / "extra").mkdir()
        (self.root / "extra/go.mod").write_text("module example.test/extra\n")
        self.git("add", "extra/go.mod")
        with patch.object(geth, "REVISION", self.git("write-tree")), self.assertRaisesRegex(geth.Blocked, "set of"):
            geth.nested_module_evidence(self.root, set())


class CatalogTests(unittest.TestCase):
    def test_the_pinned_catalogs_hold_every_profile(self):
        found = geth.check_catalog()
        self.assertEqual(set(found), set(geth.PROFILES))
        self.assertEqual(found[geth.CKZG]["tags"], ["ckzg"])
        self.assertEqual(found[geth.CGO]["indexedAdmission"], geth.INDEX_PROFILE_CODE)
        self.assertNotIn("indexedAdmission", found[geth.INDEXED])

    def test_the_suite_expects_native_routing_only_for_cgo(self):
        recipes = geth.check_catalog()
        routes = {name: geth.expected_routes(recipes[name], list(answers(name))) for name in geth.PROFILES}
        self.assertEqual(geth.route_engine(routes[geth.INDEXED]["indexed"]), "shared-index")
        self.assertEqual(geth.route_engine(routes[geth.INDEXED]["hybrid"]), "shared-index")
        self.assertEqual(geth.route_engine(routes[geth.CGO]["hybrid"]), "native-gopls")
        self.assertEqual(geth.admission_code(routes[geth.CKZG]), geth.INDEX_PROFILE_CODE)
        self.assertIsNone(geth.admission_code(routes[geth.INDEXED]))

    def test_the_header_comes_from_the_preamble(self):
        self.assertEqual(geth.preamble_includes(PREAMBLE), ["./libsecp256k1/src/secp256k1.c", "ext.h"])
        self.assertEqual(geth.preamble_includes("package x\n\nimport \"C\"\n"), [])
        self.assertEqual(geth.preamble_includes("package x\n"), [])

    def test_the_header_must_lie_in_the_package_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / geth.SECP_DIR).mkdir(parents=True)
            (root / geth.SECP_FILE).write_text(PREAMBLE)
            with self.assertRaises(geth.Blocked):
                geth.header_layout(root)
            (root / geth.HEADER).write_text("static int x;\n")
            self.assertEqual(geth.header_layout(root)["header"], geth.HEADER)
            (root / geth.SECP_FILE).write_text(PREAMBLE.replace('"ext.h"', '"other.h"'))
            with self.assertRaises(geth.Blocked):
                geth.header_layout(root)

    def test_the_appended_header_line_is_restorable(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "ext.h"
            path.write_bytes(b"int x;\n")
            original = geth.append_line(path, geth.HEADER_LINE)
            self.assertEqual(path.read_bytes(), b"int x;\n#error goplsdGethHeaderMarker\n")
            self.assertEqual(original, b"int x;\n")
            path.write_bytes(b"int x;")
            with self.assertRaises(geth.Blocked):
                geth.append_line(path, geth.HEADER_LINE)


class RouteTests(unittest.TestCase):
    def verdict(self, observed, oracle_answers=None):
        engines = {"indexed": "shared-index", "hybrid": "shared-index", "native": None}
        return geth.routes_verdict(geth.INDEXED, observed, oracle_answers or answers(geth.INDEXED),
                                   geth.expected_recipe(geth.INDEXED)["definitionFiles"], engines)

    def routes(self):
        return {"indexed": {"answers": answers(geth.INDEXED), "engine": "shared-index"},
                "hybrid": {"answers": answers(geth.INDEXED), "engine": "shared-index"},
                "native": {"answers": answers(geth.INDEXED), "engine": None}}

    def test_every_route_answers_the_pure_go_oracle(self):
        self.assertEqual(self.verdict(self.routes()), ("PASS", None))

    def test_a_cgo_answer_or_another_engine_fails(self):
        rows = self.routes()
        rows["native"]["answers"] = answers(geth.CGO)
        status, reason = self.verdict(rows)
        self.assertEqual(status, "FAIL")
        self.assertIn("recover_cgo.go", reason)
        rows = self.routes()
        rows["hybrid"]["engine"] = "native-gopls"
        self.assertEqual(self.verdict(rows)[0], "FAIL")

    def test_a_differing_answer_outside_the_pinned_files_fails(self):
        rows = self.routes()
        rows["indexed"]["answers"] = dict(answers(geth.INDEXED), **{"block-header": {"definition": []}})
        self.assertEqual(self.verdict(rows), ("FAIL", "pure-go via indexed differs from its oracle for block-header"))

    def test_a_wrong_oracle_or_a_missing_route_blocks(self):
        self.assertEqual(self.verdict(self.routes(), answers(geth.CGO))[0], "BLOCKED")
        rows = self.routes()
        del rows["native"]
        self.assertEqual(self.verdict(rows)[0], "BLOCKED")


class NativeTests(unittest.TestCase):
    def test_both_cgo_profiles_route_natively(self):
        rows = {name: native_row(name) for name in geth.CGO_PROFILES}
        self.assertEqual(geth.native_cgo_verdict(rows), ("PASS", None))

    def test_the_ckzg_answer_differs_from_native_cgo(self):
        rows = {name: native_row(name) for name in geth.CGO_PROFILES}
        rows[geth.CKZG]["answers"] = answers(geth.CGO)
        self.assertEqual(geth.native_cgo_verdict(rows)[0], "FAIL")

    def test_scope_refusal_and_diagnostics_are_judged(self):
        cases = [native_row(geth.CGO, context=native_context(cgoEnabled=False)),
                 native_row(geth.CGO, context=dict(native_context(), coverage="index")),
                 native_row(geth.CGO, refusals={geth.DEPENDENCY_QUERY: {"outcome": "ACCEPTED", "errorCode": None,
                                                                        "fallback": True}}),
                 native_row(geth.CGO, diagnostics={relative: {"errors": ["1:1-1:2: [Error] x"]}
                                                   for relative in geth.CLEAN_FILES})]
        for row in cases:
            rows = {geth.CGO: row, geth.CKZG: native_row(geth.CKZG)}
            self.assertEqual(geth.native_cgo_verdict(rows)[0], "FAIL")

    def test_an_unclean_oracle_or_a_missing_profile_blocks(self):
        row = native_row(geth.CGO, oracleDiagnostics={relative: {"marker": True} for relative in geth.CLEAN_FILES})
        self.assertEqual(geth.native_cgo_verdict({geth.CGO: row, geth.CKZG: native_row(geth.CKZG)})[0], "BLOCKED")
        self.assertEqual(geth.native_cgo_verdict({geth.CGO: native_row(geth.CGO)})[0], "BLOCKED")

    def test_only_error_lines_of_the_asked_file_count(self):
        text = ("File `/w/crypto/recover_cgo.go` has the following diagnostics:\n"
                "3:1-3:9: [Error] undefined: goplsdGethUndefined\n4:1-4:2: [Warning] unused\n\n"
                "File `/w/crypto/crypto.go` has the following diagnostics:\n1:1-1:2: [Error] other\n\n")
        self.assertEqual(geth.error_lines(text, Path("/w/crypto/recover_cgo.go")),
                         ["3:1-3:9: [Error] undefined: goplsdGethUndefined"])
        self.assertEqual(geth.error_lines("No diagnostics.", Path("/w/crypto/recover_cgo.go")), [])

    def test_a_refused_native_query_keeps_its_code(self):
        self.assertEqual(geth.native_failure(ValueError(geth.NATIVE_FAILURE + "not_ready")), "not_ready")
        self.assertIsNone(geth.native_failure(ValueError("other")))


class RefusalTests(unittest.TestCase):
    def rows(self):
        catalog = {"batch": False, "problem": None}
        return {geth.INDEXED: {"catalog": {"batch": True, "problem": None}},
                **{name: {"indexed": refused(geth.INDEX_PROFILE_CODE), "code": geth.INDEX_PROFILE_CODE,
                          "catalog": dict(catalog)} for name in geth.CGO_PROFILES}}

    def test_strict_indexed_refuses_cgo_and_only_pure_go_offers_batches(self):
        self.assertEqual(geth.indexed_refusal_verdict(self.rows()), ("PASS", None))

    def test_an_indexed_answer_or_another_code_fails(self):
        rows = self.rows()
        rows[geth.CGO]["indexed"] = {"outcome": "ACCEPTED", "errorCode": None, "fallback": False}
        self.assertEqual(geth.indexed_refusal_verdict(rows)[0], "FAIL")
        rows = self.rows()
        rows[geth.CKZG]["indexed"] = refused("workspace_load_failed")
        self.assertEqual(geth.indexed_refusal_verdict(rows)[0], "FAIL")

    def test_batch_support_follows_eligibility(self):
        rows = self.rows()
        rows[geth.CGO]["catalog"]["batch"] = True
        self.assertEqual(geth.indexed_refusal_verdict(rows)[0], "FAIL")
        rows = self.rows()
        rows[geth.INDEXED]["catalog"]["batch"] = False
        self.assertEqual(geth.indexed_refusal_verdict(rows)[0], "FAIL")

    def test_a_missing_profile_blocks(self):
        rows = self.rows()
        del rows[geth.CKZG]
        self.assertEqual(geth.indexed_refusal_verdict(rows)[0], "BLOCKED")


class CkzgTests(unittest.TestCase):
    def wanted(self):
        return {name: geth.expected_recipe(name)["definitionFiles"][geth.KZG_QUERY]
                for name in (geth.INDEXED, geth.CKZG)}

    def observed(self, rounds=3):
        return {name: {"oracle": answers(name)[geth.KZG_QUERY], "rounds": [answers(name)[geth.KZG_QUERY]] * rounds}
                for name in (geth.INDEXED, geth.CKZG)}

    def test_simultaneous_rounds_keep_both_files(self):
        self.assertEqual(geth.ckzg_verdict(self.observed(), self.wanted()), ("PASS", None))

    def test_one_crossed_round_fails(self):
        observed = self.observed()
        observed[geth.CKZG]["rounds"][1] = answers(geth.INDEXED)[geth.KZG_QUERY]
        self.assertEqual(geth.ckzg_verdict(observed, self.wanted()),
                         ("FAIL", "native-cgo-ckzg resolved kzg-commitment-wrapper to ['checkout', "
                                  "'crypto/kzg4844/kzg4844_ckzg_nocgo.go'] in simultaneous round 1"))

    def test_no_rounds_or_a_missing_profile_blocks(self):
        self.assertEqual(geth.ckzg_verdict(self.observed(rounds=0), self.wanted())[0], "BLOCKED")
        observed = self.observed()
        del observed[geth.INDEXED]
        self.assertEqual(geth.ckzg_verdict(observed, self.wanted())[0], "BLOCKED")


class WrapperTests(unittest.TestCase):
    states = {"edited": {"marker": True}, "bystander": {"marker": False}, "restored": {"marker": False}}
    rows = {"edited": {"marker": True}, "bystander": {"marker": False}, "otherCheckout": {"marker": False},
            "restored": {"marker": False}}

    def test_only_the_edited_cgo_build_reports_the_error(self):
        refusal = refused(geth.INDEX_PROFILE_CODE)
        self.assertEqual(geth.wrapper_verdict(self.rows, self.states, refusal, geth.INDEX_PROFILE_CODE), ("PASS", None))
        self.assertEqual(geth.wrapper_verdict(dict(self.rows, bystander={"marker": True}), self.states, refusal,
                                              geth.INDEX_PROFILE_CODE)[0], "FAIL")

    def test_the_indexed_refusal_keeps_its_code_during_the_error(self):
        status, reason = geth.wrapper_verdict(self.rows, self.states, refused("workspace_load_failed"),
                                              geth.INDEX_PROFILE_CODE)
        self.assertEqual(status, "FAIL")
        self.assertIn("strict indexed", reason)
        status, _ = geth.wrapper_verdict(self.rows, dict(self.states, edited={"marker": False}),
                                         refused("workspace_load_failed"), geth.INDEX_PROFILE_CODE)
        self.assertEqual(status, "FAIL")
        self.assertEqual(geth.wrapper_verdict(self.rows, dict(self.states, edited={"marker": False}),
                                              refused(geth.INDEX_PROFILE_CODE), geth.INDEX_PROFILE_CODE)[0], "BLOCKED")

    def test_the_wrapper_edit_moves_the_cgo_answers(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "recover_cgo.go"
            path.write_bytes(b"package crypto\n\nimport (\n" + geth.IMPORTS_END + b"\nfunc Ecrecover() {}\n")
            original, line = geth.insert_line(path, geth.IMPORTS_END, geth.EDIT_LINE)
            self.assertEqual(line, 5)
            self.assertEqual(path.read_bytes().splitlines()[line], geth.EDIT_LINE.rstrip())
            path.write_bytes(original)
        moved = geth.tailscale.shift_answers(answers(geth.CGO), geth.WRAPPER_FILE, line)
        self.assertEqual(moved[geth.RECOVER_QUERIES[0]]["definition"], [span(geth.WRAPPER_FILE, 31)])
        self.assertEqual(moved[geth.WRAPPER_QUERY], answers(geth.CGO)[geth.WRAPPER_QUERY])


class HeaderTests(unittest.TestCase):
    states = {"before": {"marker": False}, "changed": {"marker": True}, "restored": {"marker": False}}

    def observed(self, **changes):
        rows = {"changedWithoutReload": {"diagnostics": {"marker": False}},
                "changedAfterReload": {"diagnostics": {"marker": True}},
                "restoredWithoutReload": {"diagnostics": {"marker": True}},
                "restoredAfterReload": {"diagnostics": {"marker": False}, "answers": {"status": "PASS"}}}
        rows.update(changes)
        return rows

    def test_only_the_frozen_reload_is_judged(self):
        self.assertEqual(geth.header_verdict(self.observed(), self.states), ("PASS", None))
        fresher = self.observed(changedWithoutReload={"diagnostics": {"marker": True}},
                                restoredWithoutReload={"diagnostics": {"error": "refused"}})
        self.assertEqual(geth.header_verdict(fresher, self.states), ("PASS", None))
        self.assertEqual([key for key, value in geth.HEADER_EXPECTATION.items() if value is not None],
                         ["changedAfterReload", "restoredAfterReload"])

    def test_a_reload_that_misses_or_keeps_the_error_fails(self):
        missed = self.observed(changedAfterReload={"diagnostics": {"marker": False}})
        self.assertEqual(geth.header_verdict(missed, self.states)[0], "FAIL")
        kept = self.observed(restoredAfterReload={"diagnostics": {"marker": True}, "answers": {"status": "PASS"}})
        self.assertEqual(geth.header_verdict(kept, self.states)[0], "FAIL")
        refused_attach = self.observed(changedAfterReload={"diagnostics": {"error": "attach refused"}})
        self.assertEqual(geth.header_verdict(refused_attach, self.states)[0], "FAIL")

    def test_an_oracle_that_misses_the_header_blocks(self):
        self.assertEqual(geth.header_verdict(self.observed(), dict(self.states, changed={"marker": False}))[0],
                         "BLOCKED")
        self.assertEqual(geth.header_verdict(self.observed(restoredAfterReload={"diagnostics": {"marker": False}}),
                                             self.states)[0], "BLOCKED")


class MissingCompilerTests(unittest.TestCase):
    def row(self, **probes):
        return {"compilerExists": False, "probes": {name: probes.get(name, refused("workspace_load_failed"))
                                                    for name in geth.MISSING_PROBES}}

    def test_an_explicit_refusal_passes(self):
        self.assertEqual(geth.missing_compiler_verdict(self.row()), ("PASS", None))
        self.assertEqual(geth.missing_compiler_verdict({"compilerExists": False, "stage": "registration",
                                                        "errorCode": "invalid_configuration"}), ("PASS", None))

    def test_any_answer_is_a_partial_analysis(self):
        answered = {"outcome": "ACCEPTED", "errorCode": None, "fallback": False}
        status, reason = geth.missing_compiler_verdict(self.row(**{"block-header": answered}))
        self.assertEqual(status, "FAIL")
        self.assertIn("partial analysis", reason)
        self.assertEqual(geth.missing_compiler_verdict(self.row(**{geth.WRAPPER_QUERY: refused("not_ready")}))[0],
                         "FAIL")
        self.assertEqual(geth.missing_compiler_verdict({"compilerExists": False, "stage": "registration",
                                                        "errorCode": "conflict"})[0], "FAIL")

    def test_an_existing_compiler_or_a_missing_probe_blocks(self):
        self.assertEqual(geth.missing_compiler_verdict(dict(self.row(), compilerExists=True))[0], "BLOCKED")
        row = self.row()
        del row["probes"]["block-header"]
        self.assertEqual(geth.missing_compiler_verdict(row)[0], "BLOCKED")
        self.assertEqual(geth.missing_compiler_verdict(None)[0], "BLOCKED")

    def test_a_refused_control_command_names_its_code(self):
        error = subprocess.CalledProcessError(1, ["goplsd"], output=json.dumps(
            {"version": 1, "error": {"code": "invalid_configuration", "message": "x"}}))
        self.assertEqual(geth.control_code(error), "invalid_configuration")
        self.assertEqual(geth.control_code(subprocess.CalledProcessError(1, ["goplsd"], output="not_ready\n")),
                         "not_ready")


class RegistrationTests(unittest.TestCase):
    def story(self):
        def spec(name):
            cgo = name in geth.CGO_PROFILES
            row = {"target": "linux/amd64", "tags": geth.TAGS[name], "indexTests": True, "cgo": cgo,
                   "moduleMode": "readonly", "directoryFilters": ["-", "+crypto", "+core/types"]}
            if cgo:
                row["compilerEnvironment"] = {"CC": "/usr/bin/gcc", "CGO_CFLAGS": "-O2 -g"}
            return row

        story = geth.Story.__new__(geth.Story)
        story.args, story.repository = SimpleNamespace(go=Path("/sdk/bin/go")), Path("/repo")
        story.bound = {name: SimpleNamespace(spec=spec(name), cache=Path("/cache")) for name in geth.PROFILES}
        return story

    def test_cgo_profiles_carry_their_compiler(self):
        registered = self.story().registration()
        self.assertEqual(registered["defaultProfile"], geth.INDEXED)
        self.assertEqual(registered["profiles"][geth.INDEXED]["cgo"], "0")
        self.assertEqual(registered["profiles"][geth.INDEXED]["env"], {"GOMODCACHE": str(Path("/cache"))})
        self.assertEqual(registered["profiles"][geth.CGO]["cgo"], "1")
        self.assertEqual(registered["profiles"][geth.CGO]["env"]["CC"], "/usr/bin/gcc")
        self.assertEqual(registered["profiles"][geth.CKZG]["tags"], ["ckzg"])
        self.assertEqual({row["gowork"] for row in registered["profiles"].values()}, {"off"})
        self.assertNotIn(geth.MISSING_PROFILE, registered["profiles"])

    def test_the_missing_compiler_profile_changes_only_cc(self):
        registered = self.story().registration(missing=True)["profiles"]
        missing, base = registered[geth.MISSING_PROFILE], registered[geth.CGO]
        self.assertEqual(missing["env"], dict(base["env"], CC=geth.MISSING_CC))
        self.assertEqual({key: value for key, value in missing.items() if key != "env"},
                         {key: value for key, value in base.items() if key != "env"})
        # The cgo lanes run on Linux only, so the missing compiler is a POSIX path.
        self.assertTrue(PurePosixPath(geth.MISSING_CC).is_absolute())

    def test_secondary_frontends_keep_their_own_label(self):
        story = self.story()
        story.trees, story.scopes = {}, {}
        for name, profile in story.bound.items():
            profile.name, profile.files, profile.profile = name, set(), {"target": "linux/amd64"}
            profile.queries, profile.expected = [], {}
            profile.frontend = "hybrid" if name in geth.CGO_PROFILES else "indexed"
            story.scopes[(geth.REPOSITORY, name)] = object()
        primary = story.view(geth.REPOSITORY, geth.INDEXED)
        secondary = story.view(geth.REPOSITORY, geth.INDEXED, frontend="hybrid")
        native = story.view(geth.REPOSITORY, geth.CGO)
        self.assertEqual((primary.label, primary.frontend, primary.primary), ("repository/pure-go", "indexed", True))
        self.assertEqual((secondary.label, secondary.primary), ("repository/pure-go/hybrid", False))
        self.assertEqual((native.label, native.frontend), ("repository/native-cgo", "hybrid"))
        story.contexts = {}
        story.remember(secondary, {"profileKey": "k", "identity": {"contextId": "c"}})
        self.assertEqual(story.contexts, {})


class PerformanceTests(unittest.TestCase):
    def test_every_profile_and_the_wrapper_recovery_are_budgeted(self):
        metrics = {"firstCorrectAnswerMs": 90, "warmDefinitionP95Ms": 5, "warmReferencesP95Ms": 6,
                   "peakSampledMemoryBytes": 900}
        rows = {name: {"metrics": dict(metrics)} for name in geth.PROFILES}
        _, missing = geth.worst_metrics(rows, {})
        self.assertEqual(missing, ["wrapperEdit.recoveryMs"])
        values = geth.calibrated_values({"navigation": rows, "recovery": {"wrapperEdit": {"recoveryMs": 4}}})
        self.assertEqual(set(values), set(geth.BUDGET_METRICS))
        budget = {"format": 1, "candidateSHA256": "c",
                  "frozenAt": (datetime.now(timezone.utc) - timedelta(hours=1)).isoformat(),
                  "max": {key: value * 2 for key, value in values.items()}}
        self.assertEqual(geth.performance_verdict(values, budget, "c", datetime.now(timezone.utc)), ("PASS", None))
        self.assertEqual(geth.performance_verdict(values, None, "c", datetime.now(timezone.utc))[0], "BLOCKED")
        del rows[geth.CKZG]
        with self.assertRaises(geth.Blocked):
            geth.calibrated_values({"navigation": rows, "recovery": {"wrapperEdit": {"recoveryMs": 4}}})


class ReductionTests(unittest.TestCase):
    def test_every_cell_decides_some_criterion_and_no_evidence_blocks(self):
        decided = {cell for cells in geth.CRITERIA.values() for cell in cells}
        self.assertEqual(decided, set(geth.CELLS))
        self.assertEqual(len(geth.CRITERIA), 9)
        self.assertEqual(geth.reduce_cells({})[0], "BLOCKED")
        cells = {name: {"status": "PASS", "evidence": {"x": 1}} for name in geth.CELLS}
        self.assertEqual(geth.reduce_cells(cells)[0], "PASS")
        cells["missingCompiler"] = {"status": "FAIL", "reason": "partial analysis"}
        status, criteria = geth.reduce_cells(cells)
        self.assertEqual(status, "FAIL")
        self.assertEqual(criteria["missingPrerequisites"]["failed"], ["missingCompiler"])
        self.assertEqual(criteria["indexedRefusal"]["status"], "PASS")

    def test_refusals_and_fallbacks_are_counted_across_cells(self):
        answered = {"outcome": "ACCEPTED", "errorCode": None, "fallback": True}
        cells = {"concurrent": {"evidence": {"profiles": {
                     geth.INDEXED: {"probes": {"accepted": 26}, "frontend": "indexed"},
                     geth.CGO: {"probes": {"accepted": 26}, "frontend": "hybrid"}}}},
                 "indexedRefusal": {"evidence": {"profiles": {
                     geth.INDEXED: {"catalog": {}}, geth.CGO: {"indexed": refused(geth.INDEX_PROFILE_CODE)}}}},
                 "nativeCgo": {"evidence": {"profiles": {geth.CGO: {"refusals": {
                     geth.DEPENDENCY_QUERY: refused("permission_denied")}}}}},
                 "wrapperEdit": {"evidence": {"indexedRefusal": refused(geth.INDEX_PROFILE_CODE)}},
                 "missingCompiler": {"evidence": {"observed": {"probes": {"block-header": answered}}}}}
        counted = geth.probe_counts(cells)
        self.assertEqual(counted["acceptedByProfile"], {geth.INDEXED: 26, geth.CGO: 26})
        self.assertEqual(counted["frontendByProfile"][geth.CGO], "hybrid")
        self.assertEqual((counted["refused"], counted["answeredWhereRefusalWasRequired"], counted["fallbacks"]),
                         (3, 1, 1))


class EmbeddedTests(unittest.TestCase):
    def test_only_accepted_native_routes_switch_engine(self):
        for name, recipe in geth.check_catalog().items():
            native = geth.expected_routes(recipe, list(answers(name)))
            engine = geth.expected_routes(recipe, list(answers(name)), engine_arm=True)
            for frontend, probes in native.items():
                want = {key: dict(item, engine="goplsd-engine") if item.get("engine") == "native-gopls" else item
                        for key, item in probes.items()}
                self.assertEqual(engine[frontend], want)
            if name in (geth.CGO, geth.CKZG):
                self.assertEqual(geth.admission_code(engine), geth.INDEX_PROFILE_CODE)
                self.assertEqual(geth.route_engine(engine["hybrid"]), "goplsd-engine")

    def test_cgo_navigation_proves_which_engine_served_it(self):
        profile = dict(cgo=True, hybridIndexAvailable=False, target="linux/amd64", tags=["ckzg"], indexTests=False)
        scope = dict(testScope="native-workspace", savedFiles=True, cgoEnabled=True,
                     goos="linux", goarch="amd64", buildTags=["ckzg"])
        observed = dict(profileKey="profile", identity=dict(contextId="context", backendEpoch=1, generation=2),
                        engine="goplsd-engine", coverage="native-workspace", scope=scope)
        geth.navigation.verify_navigation_context(profile, "hybrid", observed, "goplsd-engine")
        for other in ("native-gopls", "shared-index"):
            with self.assertRaisesRegex(ValueError, "engine or coverage"):
                geth.navigation.verify_navigation_context(profile, "hybrid", dict(observed, engine=other), "goplsd-engine")
        with self.assertRaisesRegex(ValueError, "engine or coverage"):
            geth.navigation.verify_navigation_context(profile, "hybrid", observed)

    def test_restart_rechecks_the_running_binary_and_topology(self):
        story = object.__new__(geth.Story)
        story.args = SimpleNamespace(engine=True, candidate_sha256="c" * 64)
        story.directory, story.env, story.result = Path("runtime"), {}, {}
        story.daemon = SimpleNamespace(pid=77, args=["broker", "serve", "--engine", "--share-packages"])
        build = "embedded:github.com/go-extras/golang-tools/gopls@v0.25.0-goplsd.2:go1.27.5:sha256:" + "c" * 64
        status = {"backend": build, "backendProcesses": {"engine": "embedded"}}
        with patch.object(geth.prometheus.Story, "service"), \
                patch.object(geth.scale_request_path, "control", return_value=status), \
                patch.object(geth.navigation, "process_tree", return_value=[]) as children:
            with story.service(1):
                pass
            with self.assertRaisesRegex(geth.navigation.CandidateFailure, "lifetime 2 finish"):
                with story.service(2):
                    children.return_value = [(23, "gopls")]
            self.assertEqual([(row["lifetime"], row["phase"]) for row in story.result["engineChecks"]],
                             [(1, "start"), (1, "finish"), (2, "start")])
            children.return_value = []
            story.args.candidate_sha256 = "a" * 64
            with self.assertRaisesRegex(geth.navigation.CandidateFailure, "differs from"):
                with story.service(2):
                    self.fail("admitted a different broker")

    def test_archive_and_oracle_are_separate_and_checked_after_work(self):
        import test_release

        fixture = test_release.ReleaseTests()
        self.addCleanup(fixture.doCleanups)
        fixture.setUp()
        archive, _, manifest = fixture.engine_bundle()
        argv = ["--prepared", str(archive.parent), "--scope", "scope.json", "--oracle", "oracle.json",
                "--engine", "--archive", str(archive), "--sha256", geth.scale.digest(archive),
                "--oracle-backend", sys.executable, "--oracle-backend-manifest", __file__,
                "--go", sys.executable, "--log-dir", "logs", "--output", "result.json"]
        args, result = geth.parse_args(argv), {}
        with patch.object(geth.scale, "resolve_go", side_effect=lambda path: path), \
                patch.object(geth.runtime, "observed_system", return_value={"target": "linux/amd64"}):
            with self.assertRaisesRegex(geth.restart.Blocked, "candidateSHA256"):
                with geth.bound_candidate(args, result):
                    self.assertEqual(result["arm"], "shared-engine")
                    self.assertEqual(result["candidateSHA256"], manifest["files"]["bin/goplsd"]["sha256"])
                    self.assertEqual(result["backendSHA256"], geth.scale.digest(Path(sys.executable)))
                    self.assertEqual(list(args.broker.parent.iterdir()), [args.broker])
                    args.broker.write_bytes(b"replaced")
        self.assertFalse(args.broker.exists())
        for extra in (["--backend", sys.executable], ["--output", str(archive)], ["--output", __file__]):
            with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                geth.parse_args([*argv, *extra])


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class PackagedRoutingTests(unittest.TestCase):
    def test_both_lifetimes_serve_the_same_archive_without_gopls(self):
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"]).resolve(strict=True)
        backend = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
        args = geth.parse_args([
            "--prepared", str(archive.parent), "--scope", "scope.json", "--oracle", "oracle.json",
            "--engine", "--archive", str(archive), "--sha256", geth.scale.digest(archive),
            "--oracle-backend", str(backend), "--oracle-backend-manifest", str(backend) + ".manifest.json",
            "--go", os.environ.get("GO", "go"), "--log-dir", "logs", "--output", "result.json",
        ])
        result = {"cells": {}}
        with geth.bound_candidate(args, result) as work, geth.restart.owned_runtime() as runtime:
            args.mode, args.extended, args.log_dir = "wall", True, work / "logs"
            args.log_dir.mkdir()
            story = geth.Story(args, work, work, {}, {}, {}, result)
            story.directory = runtime
            for n in (1, 2):
                with story.service(n):
                    pass
        self.assertEqual(len(result["engineChecks"]), 4)
        for check in result["engineChecks"]:
            self.assertEqual(check["candidateSHA256"], result["candidateSHA256"])
            self.assertEqual(check["backendProcesses"], [])


class ParsingTests(unittest.TestCase):
    def test_a_candidate_run_needs_a_log_directory(self):
        common = ["--prepared", "/prepared", "--scope", "/s.json", "--oracle", "/o.json", "--broker", sys.executable,
                  "--backend", sys.executable, "--backend-manifest", "/m.json", "--output", "/out.json"]
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            geth.parse_args(common)
        self.assertEqual(geth.parse_args([*common, "--log-dir", "/logs"]).log_dir, Path("/logs"))

    def test_calibration_writes_a_separate_budget(self):
        common = ["--prepared", "/prepared", "--scope", "/s.json", "--oracle", "/o.json", "--broker", sys.executable,
                  "--backend", sys.executable, "--backend-manifest", "/m.json", "--output", "/out.json", "--calibrate"]
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            geth.parse_args([*common, "--budget-output", "/out.json"])
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            geth.parse_args([*common, "--budget-output", "/b.json", "--log-dir", "/logs"])
        self.assertEqual(geth.parse_args([*common, "--budget-output", "/b.json"]).budget_output, Path("/b.json"))


if __name__ == "__main__":
    unittest.main()
