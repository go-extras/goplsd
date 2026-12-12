"""Regressions for the nested x/tools, test-variant and exact-position acceptance driver."""

from contextlib import ExitStack, contextmanager
from copy import deepcopy
from datetime import timedelta
import json
import math
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from types import SimpleNamespace
from unittest import mock

import acceptance_navigation as navigation
import acceptance_x_tools as xtools
import oracle_test_scope
import shared_index_oracle as oracle


FIXTURE = xtools.load_fixture()
GO = shutil.which("go")
GIT_ENV = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
               GIT_AUTHOR_NAME="Fixture", GIT_AUTHOR_EMAIL="fixture@example.invalid",
               GIT_COMMITTER_NAME="Fixture", GIT_COMMITTER_EMAIL="fixture@example.invalid")

# A small nested-module tree with same-package and external tests, a field,
# a method, an interface method, a generic function and non-ASCII text.
ANALYSIS = """package analysis

// Pass carries one analysis run. Ünïcode before the type keeps columns honest.
type Pass struct {
\tName string
}

func (pass *Pass) Reportf(format string) string { return format }

func Use(pass *Pass) string { return pass.Reportf("x") }
"""
ANALYSIS_TEST = """package analysis

import "testing"

func TestReport(t *testing.T) { _ = (&Pass{}).Reportf("t") }
"""
ANALYSIS_XTEST = """package analysis_test

import (
\t"testing"

\t"example.test/xtools/go/analysis"
)

func TestExternal(t *testing.T) { _ = (&analysis.Pass{}).Reportf("e") }
"""
SSA = """package ssa

type Member interface {
\tToken() token
}

type token int

type Program struct{ members []Member }

func (p *Program) Count() int { return len(p.members) }
"""
LRU = """package lru

type Cache[K comparable, V any] struct{ values map[K]V }

func New[K comparable, V any](capacity int) *Cache[K, V] {
\treturn &Cache[K, V]{values: make(map[K]V, capacity)}
}

var _ = New[string, int](1)
"""


def write_tree(root, files):
    for name, text in files.items():
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8", newline="\n")


def nested_tree(root):
    write_tree(root, {
        "go.mod": "module example.test/xtools\n\ngo 1.26\n",
        "go/analysis/analysis.go": ANALYSIS,
        "go/analysis/analysis_test.go": ANALYSIS_TEST,
        "go/analysis/external_test.go": ANALYSIS_XTEST,
        "go/ssa/ssa.go": SSA,
        "gopls/go.mod": ("module example.test/xtools/gopls\n\ngo 1.26\n\nrequire example.test/xtools v0.0.0\n\n"
                         "replace example.test/xtools => ../\n"),
        "gopls/internal/util/lru/lru.go": LRU,
    })


def fixture_copy(**changes):
    fixture = deepcopy(FIXTURE)
    for path, value in changes.items():
        target = fixture
        keys = path.split(".")
        for key in keys[:-1]:
            target = target[int(key)] if isinstance(target, list) else target[key]
        target[keys[-1]] = value
    return fixture


def span(path, line, start, end, identity="checkout"):
    return [identity, path, line, start, line, end]


def ok(answers, generation=2, modules=1, context="ctx"):
    return {"kind": "ok", "answers": answers, "mainModules": modules,
            "identity": {"contextId": context, "backendEpoch": 1, "generation": generation}}


def error(code):
    return {"kind": "error", "code": code, "error": code}


def probe(rows):
    rows = list(rows)
    return lambda: rows.pop(0) if len(rows) > 1 else rows[0]


@contextmanager
def slow_clock(seconds):
    """Let time pass only inside the replies of the wrapped function, seconds for each."""
    now = [1000.0]

    def slow(function):
        def reply(*arguments, **keywords):
            now[0] += seconds
            return function(*arguments, **keywords)
        return reply

    with mock.patch.object(xtools.time, "monotonic", lambda: now[0]), mock.patch.object(xtools.time, "sleep"):
        yield slow


def passing_result():
    cells = {}
    for name, needed in xtools.CRITERIA.items():
        for cell, check in needed:
            cells.setdefault(cell, {"checks": {}})["checks"][check] = ["PASS", None]
    for name in xtools.CELLS:
        cells.setdefault(name, {"checks": {"oracle": ["PASS", None]}})
    for cell in cells.values():
        xtools.finish(cell)
    cells["root"]["metrics"] = {"firstCorrectAnswerMs": 10, "warmDefinitionP95Ms": 2, "warmReferencesP95Ms": 3,
                                "peakSampledMemoryBytes": 100}
    cells["restart"]["metrics"] = {"firstCorrectAnswerMs": 20}
    cells["parentEdits"]["metrics"] = {"recoveryMs": 30}
    identity = {name: "x" for name in xtools.IDENTITY}
    identity["candidateSHA256"] = "c" * 64
    return {"startedAt": "2026-12-09T10:00:00+00:00", "identity": identity, "cells": cells,
            "checkouts": {"repository": {"beforeSHA256": "a", "afterSHA256": "a"}}}


def budget(**limits):
    maxima = dict({name: 1000 for name in xtools.BUDGET_METRICS}, **limits)
    return {"format": 1, "corpus": "x-tools-current", "candidateSHA256": "c" * 64, "baselineSHA256": "b" * 64,
            "frozenAt": "2026-12-08T10:00:00+00:00", "max": maxima}


class FixtureTests(unittest.TestCase):
    def test_frozen_fixture_and_method_corpus_load(self):
        self.assertEqual(set(FIXTURE["probes"]), {"root", "nested"})
        _, supported, refused = xtools.method_corpus(FIXTURE)
        self.assertEqual(len(supported), 11)
        self.assertEqual({query["id"] for query in refused}, {"m-constraint-interface", "m-function-local-named-argument",
                                                              "m-alias-concrete-asymmetry"})
        self.assertTrue(all(query["includeDeclaration"] for query in supported + refused))

    def test_invalid_fixtures_are_rejected(self):
        cases = {
            "token twice in its anchor": {"probes.root.0.anchor": "\tMode LoadMode"},
            "nested probe outside gopls": {"probes.nested.1.file": "go/maps.go"},
            "root probe inside gopls": {"probes.root.0.file": "gopls/x.go"},
            "ASCII before the token": {"positions.after": "var passé𝔸 = 0\n\ntype /* e */ Pass struct"},
            "multi-byte text after the token": {"positions.after": "var passé𝔸 = 0\n\ntype Pass /* é𝔸 */ struct"},
            "single-byte code point": {"positions.codePoint.inside": "s"},
            "code point probe outside the patch": {"positions.codePoint.anchor": "var passé𝔸 = 1"},
            "code point token is not an identifier": {"positions.codePoint.token": "passé𝔸 ="},
            "code point anchor spans lines": {"positions.codePoint.anchor": "var passé𝔸 = 0\n"},
            "test-excluded profile without a native preflight": {"nativePreflight": ["gopls-source", "tools"]},
            "directive after its anchor": {"positions.lineDirective.after": "type Program struct\n//line x.go:1"},
            "invalid API inside gopls": {"parentEdits.invalidAPI.file": "gopls/internal/cache/load.go"},
            "transient preregistered code": {"parentEdits.invalidAPI.errorCodes": ["not_ready"]},
            "unknown refused batch query": {"mixedBatch.refused": "packages-loader"},
            "protected edit target": {"parentEdits.body.file": "go.mod"},
            "nested parent outside the repository root": {"nestedParent.definition": ["checkout", "go/packages/packages.go"]},
            "other workspace modules": {"workspace.modules": ["."]},
            "wrong revision": {"revision": "0" * 39},
        }
        with tempfile.TemporaryDirectory() as directory:
            for name, changes in cases.items():
                with self.subTest(case=name):
                    path = Path(directory) / "fixture.json"
                    path.write_text(json.dumps(fixture_copy(**changes)), encoding="utf-8")
                    with self.assertRaises(ValueError):
                        xtools.load_fixture(path)


class EditTests(unittest.TestCase):
    def test_replace_and_insert_after_anchor(self):
        data = b"func Load(cfg *Config) {\n\treturn\n}\n"
        replaced = xtools.apply_edit(data, {"file": "a.go", "before": "func Load", "after": "func Renamed"})
        self.assertEqual(replaced, b"func Renamed(cfg *Config) {\n\treturn\n}\n")
        inserted = xtools.apply_edit(data, {"file": "a.go", "anchor": "func Load(", "insertAfter": " {\n", "insert": "\t_ = 0\n"})
        self.assertEqual(inserted, b"func Load(cfg *Config) {\n\t_ = 0\n\treturn\n}\n")
        for edit in ({"file": "a.go", "before": "return\n", "after": "x"} | {"before": "missing"},
                     {"file": "a.go", "anchor": "func Load(", "insertAfter": "never", "insert": "x"}):
            with self.subTest(edit=edit), self.assertRaises(xtools.Blocked):
                xtools.apply_edit(data, edit)

    def test_inside_offset_must_split_a_character(self):
        fixture = fixture_copy(**{"positions.codePoint.token": "pass𝔸", "positions.codePoint.inside": "𝔸"})
        data = "var pass𝔸 = 0".encode()
        self.assertEqual(xtools.inside_offset(data, 4, fixture), 9)
        with self.assertRaises(xtools.Blocked):
            xtools.inside_offset(b"var passxxxx = 0", 4, fixture)

    def test_write_files_replaces_and_creates(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "a.go").write_bytes(b"old")
            (root / "a.go").chmod(0o755)
            xtools.write_files(root, {"a.go": b"new", "go.work": b"go 1.27\n"})
            self.assertEqual((root / "a.go").read_bytes(), b"new")
            self.assertEqual((root / "go.work").read_bytes(), b"go 1.27\n")
            if os.name != "nt":  # Windows keeps only the read-only bit.
                self.assertEqual((root / "a.go").stat().st_mode & 0o777, 0o755)
            self.assertEqual(sorted(path.name for path in root.iterdir()), ["a.go", "go.work"])

    def test_crlf_conversion_rejects_existing_carriage_returns(self):
        self.assertEqual(xtools.to_crlf(b"a\nb\n"), b"a\r\nb\r\n")
        with self.assertRaises(xtools.Blocked):
            xtools.to_crlf(b"a\r\nb\n")

    def test_positions_patch_separates_byte_and_utf16_columns(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            nested_tree(root)
            original, patched = xtools.positions_contents(root, FIXTURE)
            self.assertEqual(set(original), {"go/analysis/analysis.go", "go/ssa/ssa.go"})
            data = patched["go/analysis/analysis.go"]
            self.assertNotIn(b"\n", data.replace(b"\r\n", b""))
            self.assertIn(b"//line /goplsd-acceptance/outside.go:1000:5\ntype Program struct", patched["go/ssa/ssa.go"])
            xtools.write_files(root, patched)
            probes = xtools.positions_probes(FIXTURE)
            self.assertTrue(all("\n" not in probe["anchor"] for probe in probes), "a CRLF file cannot match a multi-line anchor")
            offset, position = oracle.query_point(root, probes[0])
            self.assertEqual(position["line"], 5)
            self.assertEqual(xtools.byte_column(data, offset), 18)
            self.assertEqual(position["character"], 15)
            self.assertEqual(oracle.query_point(root, probes[2])[1]["line"], 9)
            start, point = oracle.query_point(root, probes[3])
            self.assertEqual(point, {"line": 3, "character": 4})
            inside = xtools.inside_offset(data, start, FIXTURE)
            self.assertEqual(inside, start + len("passé".encode()) + 1)
            self.assertEqual(data[inside] & 0xC0, 0x80, "the rejected offset must not start a UTF-8 character")
            self.assertEqual(data[start:inside + 3].decode(), "passé𝔸")
            xtools.write_files(root, original)
            self.assertEqual((root / "go/analysis/analysis.go").read_text(encoding="utf-8"), ANALYSIS)


class VerdictTests(unittest.TestCase):
    identity = ("checkout", "go/analysis/analysis.go")

    def test_utf16_verdict_needs_the_utf16_start_and_a_later_reference(self):
        data = "type /* é𝔸 */ Pass struct\r\n".encode()
        offset, position = data.index(b"Pass"), {"line": 0, "character": 15}
        definition = [span(self.identity[1], 0, 15, 19)]
        later = span(self.identity[1], 4, 10, 14)
        verdict = xtools.utf16_verdict
        self.assertEqual(verdict(data, offset, position, {"definition": definition, "references": [later]}, self.identity)[0], "PASS")
        byte_columns = {"definition": [span(self.identity[1], 0, 18, 22)], "references": [later]}
        self.assertEqual(verdict(data, offset, position, byte_columns, self.identity)[0], "FAIL")
        self.assertEqual(verdict(data, offset, position, {"definition": definition, "references": definition}, self.identity)[0], "BLOCKED")
        ascii_data = b"type Pass struct\n"
        self.assertEqual(verdict(ascii_data, 5, {"line": 0, "character": 5}, {"definition": definition}, self.identity)[0], "BLOCKED")

    def test_declaration_flags_differ_by_exactly_the_declaration(self):
        declaration, use = span("a.go", 1, 5, 9), span("a.go", 7, 1, 5)
        self.assertEqual(xtools.declaration_verdict([declaration, use], [use], [declaration])[0], "PASS")
        self.assertEqual(xtools.declaration_verdict([declaration, use], [declaration, use], [declaration])[0], "FAIL")
        self.assertEqual(xtools.declaration_verdict([declaration], [use], [declaration])[0], "FAIL")
        self.assertEqual(xtools.declaration_verdict([], [], [declaration])[0], "BLOCKED")

    def test_line_directive_keeps_the_physical_location(self):
        physical = ("checkout", "go/ssa/ssa.go")
        self.assertEqual(xtools.directive_verdict([span("go/ssa/ssa.go", 9, 5, 12)], physical, 9)[0], "PASS")
        self.assertEqual(xtools.directive_verdict([span("go/ssa/ssa.go", 999, 4, 11)], physical, 9)[0], "FAIL")
        self.assertEqual(xtools.directive_verdict([], physical, 9)[0], "FAIL")

    def test_refusals_must_be_typed_without_fallback(self):
        refused = {"outcome": "REFUSED", "errorCode": "unsupported_index_query", "fallback": False}
        codes = {"unsupported_index_query"}
        self.assertEqual(xtools.refusal_verdict({"a": refused}, codes, "probe")[0], "PASS")
        self.assertEqual(xtools.refusal_verdict({"a": dict(refused, fallback=True)}, codes, "probe")[0], "FAIL")
        self.assertEqual(xtools.refusal_verdict({"a": dict(refused, errorCode="not_ready")}, codes, "probe")[0], "FAIL")
        self.assertEqual(xtools.refusal_verdict({"a": dict(refused, outcome="ACCEPTED")}, None, "probe")[0], "FAIL")
        self.assertEqual(xtools.refusal_verdict({"a": dict(refused, errorCode=None)}, None, "probe")[0], "FAIL")
        self.assertEqual(xtools.refusal_verdict({}, codes, "probe")[0], "BLOCKED")

    def test_mixed_batch_must_fail_as_a_whole(self):
        whole = {"kind": "error", "errorCode": "unsupported_index_query", "results": 0, "locations": 0, "fallback": False}
        self.assertEqual(xtools.batch_verdict({"indexed": whole, "hybrid": whole})[0], "PASS")
        self.assertEqual(xtools.batch_verdict({"indexed": dict(whole, results=1)})[0], "FAIL")
        self.assertEqual(xtools.batch_verdict({"indexed": dict(whole, kind="ok", errorCode=None)})[0], "FAIL")
        self.assertEqual(xtools.batch_verdict({"indexed": dict(whole, fallback=True)})[0], "FAIL")
        # A client that is only not ready has not judged the batch.
        self.assertEqual(xtools.batch_verdict({"indexed": dict(whole, errorCode="not_ready")})[0], "FAIL")
        self.assertEqual(xtools.batch_verdict({})[0], "BLOCKED")

    def test_test_files_are_classified_by_package_clause(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            nested_tree(root)
            answers = {"q": {"references": [span("go/analysis/analysis.go", 7, 1, 5),
                                            span("go/analysis/analysis_test.go", 4, 1, 5),
                                            span("go/analysis/external_test.go", 8, 1, 5)]}}
            kinds = xtools.test_kinds(answers, lambda key: (root / key[1]).read_bytes())
            self.assertEqual(sorted(kinds.values()), ["external", "internal"])
            self.assertEqual(xtools.test_variant_verdict(kinds)[0], "PASS")
            internal_only = {key: kind for key, kind in kinds.items() if kind == "internal"}
            self.assertEqual(xtools.test_variant_verdict(internal_only)[0], "BLOCKED")
            self.assertEqual(xtools.test_locations(answers), ["go/analysis/analysis_test.go", "go/analysis/external_test.go"])

    def test_nested_parent_matches_the_root_declaration(self):
        nested = {"x-gopls-load-parent": {"definition": [span("go/packages/packages.go", 9, 5, 9, "repository")]}}
        root = {"packages-loader": {"definition": [span("go/packages/packages.go", 9, 5, 9)]}}
        self.assertEqual(xtools.nested_parent_verdict(nested, root, FIXTURE)[0], "PASS")
        # Both inputs are oracles: a disagreement with the fixture blocks, it never fails the product.
        moved = {"packages-loader": {"definition": [span("go/packages/packages.go", 10, 5, 9)]}}
        self.assertEqual(xtools.nested_parent_verdict(nested, moved, FIXTURE)[0], "BLOCKED")
        local = {"x-gopls-load-parent": {"definition": [span("go/packages/packages.go", 9, 5, 9)]}}
        self.assertEqual(xtools.nested_parent_verdict(local, root, FIXTURE)[0], "BLOCKED")

    def test_start_verdict_needs_the_exact_utf16_start(self):
        identity = ("checkout", "a.go")
        self.assertEqual(xtools.start_verdict([span("a.go", 3, 4, 11)], identity, {"line": 3, "character": 4}, "t")[0], "PASS")
        self.assertEqual(xtools.start_verdict([span("a.go", 3, 5, 11)], identity, {"line": 3, "character": 4}, "t")[0], "FAIL")
        self.assertEqual(xtools.start_verdict([], identity, {"line": 3, "character": 4}, "t")[0], "FAIL")

    def test_code_point_refusal_needs_an_answered_boundary(self):
        answered = {"kind": "ok", "outcome": "ACCEPTED", "errorCode": None, "fallback": False, "locations": 1}
        refused = {"kind": "error", "outcome": "REFUSED", "errorCode": "invalid_configuration", "fallback": False,
                   "locations": 0}
        verdict = xtools.code_point_verdict
        self.assertEqual(verdict({"indexed": {"boundary": answered, "inside": refused},
                                  "hybrid": {"boundary": answered, "inside": refused}})[0], "PASS")
        # An index that looks the offset up by containment returns the identifier: that is not a refusal.
        self.assertEqual(verdict({"indexed": {"boundary": answered, "inside": answered}})[0], "FAIL")
        # A refusal is only attributable to the offset when the same identifier answers at its first byte.
        self.assertEqual(verdict({"indexed": {"boundary": refused, "inside": refused}})[0], "FAIL")
        self.assertEqual(verdict({"indexed": {"boundary": answered, "inside": dict(refused, errorCode=None)}})[0], "FAIL")
        self.assertEqual(verdict({"indexed": {"boundary": answered, "inside": dict(refused, fallback=True)}})[0], "FAIL")
        self.assertEqual(verdict({"indexed": {"boundary": answered, "inside": dict(refused, errorCode="timeout")}})[0], "FAIL")
        self.assertEqual(verdict({})[0], "BLOCKED")

    def test_preregistered_refusals_use_each_declared_code(self):
        profile = {"indexedRefusals": {"t": "unsupported_index_query"}, "hybridRefusals": {"t": "unsupported_index_query"}}
        refused = {"outcome": "REFUSED", "errorCode": "unsupported_index_query", "fallback": False}
        verdict = xtools.preregistered_verdict
        self.assertEqual(verdict({"indexed": {"t": refused}, "hybrid": {"t": refused}}, profile)[0], "PASS")
        self.assertEqual(verdict({"indexed": {"t": refused}, "hybrid": {"t": dict(refused, errorCode="permission_denied")}},
                                 profile)[0], "FAIL")
        self.assertEqual(verdict({"indexed": {"t": dict(refused, fallback=True)}}, profile)[0], "FAIL")
        self.assertEqual(verdict({"indexed": {}}, profile)[0], "BLOCKED")
        self.assertEqual(verdict({}, profile)[0], "BLOCKED")

    def test_unresolved_fixture_probe_blocks(self):
        answers = {row["id"]: {} for row in FIXTURE["probes"]["nested"]}
        self.assertEqual(xtools.fixture_probe_verdict({}, answers, "nested", FIXTURE)[0], "PASS")
        excluded = {"x-gopls-lru-new-generic": "outside the selected sources"}
        self.assertEqual(xtools.fixture_probe_verdict(excluded, answers, "nested", FIXTURE)[0], "BLOCKED")
        self.assertEqual(xtools.fixture_probe_verdict({}, {}, "nested", FIXTURE)[0], "BLOCKED")

    def test_batch_sizes_need_a_full_batch(self):
        passing = {"operations": 22, "1": {"matches": True}, "16": {"matches": True}}
        self.assertEqual(xtools.batch_sizes_verdict(passing)[0], "PASS")
        self.assertEqual(xtools.batch_sizes_verdict(dict(passing, operations=15))[0], "BLOCKED")
        self.assertEqual(xtools.batch_sizes_verdict(dict(passing, **{"16": {"matches": False}}))[0], "FAIL")
        # A wrong answer is not excused by a lane that is too small for a full batch.
        self.assertEqual(xtools.batch_sizes_verdict(dict(passing, operations=15, **{"1": {"matches": False}}))[0], "FAIL")

    def test_steady_memory_uses_warm_samples(self):
        record = {"memoryKind": "pssBytes",
                  "operations": [{"round": 0, "startMs": 0}, {"round": 1, "startMs": 50}],
                  "ownedProcessSamples": [{"startMs": 10, "pssBytes": 900}, {"startMs": 60, "pssBytes": 100},
                                          {"startMs": 70, "pssBytes": 300}]}
        self.assertEqual(xtools.steady_memory(record), 200)
        self.assertIsNone(xtools.steady_memory(dict(record, operations=[{"round": 0, "startMs": 0}])))


class ReducerTests(unittest.TestCase):
    def test_missing_evidence_is_never_pass(self):
        reduced = xtools.reduce_result({"cells": {}})
        self.assertEqual(reduced["status"], "BLOCKED")
        self.assertTrue(all(row["status"] == "BLOCKED" for row in reduced["criteria"].values()))

    def test_complete_evidence_and_budget_pass(self):
        reduced = xtools.reduce_result(passing_result(), budget())
        self.assertEqual(reduced["status"], "PASS", reduced["reason"])

    def test_missing_budget_blocks_only_performance(self):
        reduced = xtools.reduce_result(passing_result())
        self.assertEqual(reduced["status"], "BLOCKED")
        self.assertEqual([name for name, row in reduced["criteria"].items() if row["status"] != "PASS"], ["performance"])

    def test_budget_must_be_frozen_for_this_candidate_before_the_run(self):
        for frozen in (dict(budget(), frozenAt="2026-12-10T00:00:00+00:00"), dict(budget(), candidateSHA256="d" * 64),
                       dict(budget(), baselineSHA256="none"), dict(budget(), max={})):
            with self.subTest(budget=frozen):
                self.assertEqual(xtools.reduce_result(passing_result(), frozen)["criteria"]["performance"]["status"], "BLOCKED")
        exceeded = xtools.reduce_result(passing_result(), budget(recoveryMs=1))
        self.assertEqual(exceeded["status"], "FAIL")
        self.assertIn("recoveryMs", exceeded["criteria"]["performance"]["reason"])

    def test_failed_check_and_failed_cell_fail_their_criteria(self):
        result = passing_result()
        result["cells"]["rootPositions"]["checks"]["utf16"] = ["FAIL", "moved"]
        self.assertEqual(xtools.reduce_result(result, budget())["criteria"]["exactPositions"]["status"], "FAIL")
        result = passing_result()
        result["cells"]["workspace"] = xtools.finish({"checks": {}, "error": ["FAIL", "wrong answer"]})
        reduced = xtools.reduce_result(result, budget())
        self.assertEqual(reduced["criteria"]["pathScope"]["status"], "FAIL")
        self.assertEqual(reduced["status"], "FAIL")
        result["cells"]["workspace"] = xtools.blocked_cell("no oracle")
        self.assertEqual(xtools.reduce_result(result, budget())["criteria"]["pathScope"]["status"], "BLOCKED")

    def test_a_measured_breach_fails_when_other_metrics_or_limits_are_missing(self):
        result = passing_result()
        del result["cells"]["parentEdits"]["metrics"]
        self.assertEqual(xtools.performance_verdict(result, budget())[0], "BLOCKED")
        status, reason, _ = xtools.performance_verdict(result, budget(warmDefinitionP95Ms=1))
        self.assertEqual((status, reason), ("FAIL", "exceeded frozen limits: warmDefinitionP95Ms"))
        self.assertEqual(xtools.performance_verdict(passing_result(), budget(recoveryMs=None))[0], "BLOCKED")
        self.assertEqual(xtools.performance_verdict(passing_result(), budget(recoveryMs=None, warmDefinitionP95Ms=1))[0],
                         "FAIL")

    def test_an_error_after_the_last_check_of_a_cell_counts(self):
        for cell, criterion in (("rootPositions", "exactPositions"), ("restart", "lifecycle"), ("nested", "pathScope")):
            for status in ("FAIL", "BLOCKED"):
                with self.subTest(cell=cell, status=status):
                    result = passing_result()
                    result["cells"][cell]["error"] = [status, "the clone differs after the restore"]
                    xtools.finish(result["cells"][cell])
                    reduced = xtools.reduce_result(result, budget())
                    self.assertEqual((reduced["status"], reduced["criteria"][criterion]["status"]), (status, status))
                    self.assertIn(f"{cell}: the clone differs", reduced["criteria"][criterion]["reason"])

    def test_evidence_requires_identity_and_guarded_checkout(self):
        result = passing_result()
        result["checkouts"]["repository"]["afterSHA256"] = "changed"
        self.assertEqual(xtools.reduce_result(result, budget())["criteria"]["evidence"]["status"], "BLOCKED")
        result = passing_result()
        del result["identity"]["sdkSHA256"]
        self.assertEqual(xtools.reduce_result(result, budget())["criteria"]["evidence"]["status"], "BLOCKED")

    def test_cleanup_problems_block_the_evidence(self):
        result = passing_result()
        result["cleanup"] = ["git worktree remove a failed: denied"]
        reduced = xtools.reduce_result(result, budget())
        self.assertEqual(reduced["criteria"]["evidence"]["status"], "BLOCKED")
        self.assertIn("worktree remove", reduced["criteria"]["evidence"]["reason"])

    def test_a_changed_prepared_module_cache_blocks_the_evidence(self):
        digest = {"files": 1, "bytes": 2, "sha256": "a"}
        result = passing_result()
        result["preparedModuleCaches"] = {"tools": {"before": digest, "after": digest}}
        self.assertEqual(xtools.reduce_result(result, budget())["status"], "PASS")
        for after in (dict(digest, sha256="b"), {"error": "Permission denied"}, None):
            with self.subTest(after=after):
                result["preparedModuleCaches"]["gopls-source"] = {"before": digest, "after": after}
                reduced = xtools.reduce_result(result, budget())
                self.assertEqual(reduced["criteria"]["evidence"]["status"], "BLOCKED")
                self.assertIn("gopls-source", reduced["criteria"]["evidence"]["reason"])

    def test_the_oracle_record_keeps_a_partial_workspace_cache(self):
        ctx = SimpleNamespace(blocked={"workspace": "fill failed"}, oracles={}, oracleTraces={}, lanes={},
                              mirrorProof=None, testKinds={}, positions=None, edits=None, workspace=None, method=None,
                              workspaceCache={"union": {"linked": 3}})
        self.assertEqual(xtools.oracle_record(ctx)["workspaceCache"], {"union": {"linked": 3}})

    def test_finish_reports_a_cell_without_evidence(self):
        cell = xtools.finish({})
        self.assertEqual(cell["status"], "BLOCKED")
        self.assertEqual(cell["reason"], "no evidence was recorded")


ORACLE = {"firstCorrectAnswerMs": 1234.2, "warmDefinitionP95Ms": 0.4, "warmReferencesP95Ms": 10,
          "peakSampledMemoryBytes": 1000001, "restartFirstCorrectAnswerMs": 50.25, "recoveryMs": 7.5}
PARENT = "package packages\n\nfunc Load(cfg *Config, patterns ...string) {\n}\n\ntype Config struct{}\n"


class FakeTrace(xtools.runtime.Trace):
    """A trace without the process sampler; the fake gopls adds its own memory sample."""

    def __enter__(self):
        self.memory_kind = "pssBytes"
        self.started = time.monotonic_ns()
        return self

    def __exit__(self, *exc):
        return None


class FakeGopls:
    """Stands in for private gopls; every query fails while the parent API is renamed."""

    def __init__(self, memory=True):
        self.memory, self.launches, self.notifications = memory, [], []

    @contextmanager
    def session(self, args, lane, trace):
        self.launches.append(lane.name)
        if self.memory:
            trace.resources.append({"startMs": trace.millis(time.monotonic_ns()), "cpuSeconds": .5, "pssBytes": 1000})
        yield SimpleNamespace(send=lambda **message: self.notifications.append(message))

    def answer(self, peer, lane, trace, queries=None):
        parent = lane.roots.get("repository", lane.root) / "go/packages/packages.go"
        renamed = parent.is_file() and b"LoadAcceptanceRenamed" in parent.read_bytes()

        def locate(query):
            if renamed:
                raise ValueError("missing required native navigation answer")
            return [["checkout", query["file"], 2, 5, 2, 9]]

        return {query["id"]: {operation: trace.call(operation, locate, query, probe=query["id"])
                              for operation in query["operations"]} for query in lane.queries}


def calibration_lane(name, roots):
    # scale.stats reports a p95 from 20 samples: four probes in each of the five warm rounds.
    queries = [{"id": f"x-load-{number}", "file": "go/packages/packages.go", "operations": ["definition", "references"]}
               for number in range(4)]
    return SimpleNamespace(name=name, root=roots["checkout"], roots=roots, queries=queries, patterns=["./..."],
                           tests=True, gowork="off", filters=[], profile={"tags": []}, excluded={})


class CalibrationTests(unittest.TestCase):
    def test_rule_doubles_times_and_recovery_and_adds_half_to_memory(self):
        frozen = xtools.freeze_budget(ORACLE, "b" * 64, "c" * 64, "2026-12-08T10:00:00+00:00")
        self.assertEqual(frozen["rule"], {"timeFactor": 2.0, "memoryFactor": 1.5, "recoveryFactor": 2.0})
        self.assertEqual(frozen["max"], {"firstCorrectAnswerMs": 2469, "warmDefinitionP95Ms": 1,
                                         "warmReferencesP95Ms": 20, "peakSampledMemoryBytes": 1500002,
                                         "restartFirstCorrectAnswerMs": 101, "recoveryMs": 15})
        self.assertTrue(all(type(limit) is int for limit in frozen["max"].values()))
        self.assertEqual(frozen["oracle"], ORACLE)
        self.assertEqual({key: frozen[key] for key in ("format", "corpus", "candidateSHA256", "baselineSHA256")},
                         {"format": 1, "corpus": "x-tools-current", "candidateSHA256": "c" * 64,
                          "baselineSHA256": "b" * 64})
        # An exact product stays as it is.
        exact = xtools.freeze_budget(dict(ORACLE, peakSampledMemoryBytes=100, recoveryMs=2.5), "b" * 64, "c" * 64,
                                     "2026-12-08T10:00:00+00:00")
        self.assertEqual((exact["max"]["peakSampledMemoryBytes"], exact["max"]["recoveryMs"]), (150, 5))

    def test_a_missing_or_unusable_metric_freezes_nothing(self):
        for name in xtools.BUDGET_METRICS:
            for value in (None, 0, -1.0, float("nan"), float("inf"), True, "12"):
                observed = dict(ORACLE, **{name: value})
                if value is None:
                    del observed[name]
                with self.subTest(metric=name, value=value), self.assertRaisesRegex(xtools.Blocked, name):
                    xtools.freeze_budget(observed, "b" * 64, "c" * 64, "2026-12-08T10:00:00+00:00")
        with self.assertRaises(ValueError):
            xtools.freeze_budget(ORACLE, "not a digest", "c" * 64, "2026-12-08T10:00:00+00:00")

    def test_private_gopls_starts_the_backend_with_the_lane_settings(self):
        launched = []

        @contextmanager
        def lsp(args, env, root, mode, runtime, sampler, stderr_path=None, profile_env=None):
            launched.append(mode)
            yield SimpleNamespace(initialize=lambda root, options: launched.append(options))

        trace = SimpleNamespace(tree=None, call=lambda kind, function, *arguments, **options: function(*arguments, **options))
        lane = SimpleNamespace(env={}, root=Path("/x"), profile={"tags": ["integration"]}, filters=["-", "+go"])
        with mock.patch.object(xtools.scale, "lsp", lsp), xtools.private_gopls(SimpleNamespace(), lane, trace):
            pass
        # Mode "independent" runs the backend's "serve"; mode "broker" would run goplsd.
        self.assertEqual(launched, ["independent", {"buildFlags": ["-tags=integration"], "directoryFilters": ["-", "+go"]}])

    def arguments(self, root, *extra):
        for name in ("goplsd", "gopls", "go"):
            # The broker leaves a mark if anything runs it.
            (root / name).write_text('#!/bin/sh\ntouch "$0.ran"\nexit 1\n')
            (root / name).chmod(0o755)
        (root / "manifest.json").write_text("{}")
        return ["--calibrate", "--prepared", str(root / "prepared"), "--scope", f"tools={root}/scope.json",
                "--broker", str(root / "goplsd"), "--backend", str(root / "gopls"),
                "--backend-manifest", str(root / "manifest.json"), "--go", str(root / "go"),
                "--output", str(root / "calibration.json"), *extra]

    @contextmanager
    def fakes(self, root, gopls):
        repository, clone = root / "repository", root / "clone"
        for tree in (repository, clone):
            write_tree(tree, {"go/packages/packages.go": PARENT, "gopls/go.mod": "module example.test/gopls\n"})
        identity = {name: "0" * 64 for name in xtools.IDENTITY}
        identity["candidateSHA256"] = xtools.scale.digest(root / "goplsd")
        inputs = SimpleNamespace(repository=repository, specs={"root": {}, "nested": {}}, identity=identity)
        lanes = {"tools": calibration_lane("tools", {"checkout": repository}),
                 "gopls-source": calibration_lane("gopls-source", {"checkout": repository / "gopls",
                                                                   "repository": repository})}

        @contextmanager
        def clones(repository, revision, work, names, problems):
            self.assertEqual(names, ("b",))
            yield {"b": clone}

        replacements = (
            (xtools, "preflight", lambda args, fixture: inputs),
            (xtools, "lane_inputs", lambda fixture, inputs, key: ({}, [])),
            (xtools, "profile_lane", lambda args, spec, work, roots, queries, name: lanes[name]),
            (xtools, "edits_lane", lambda args, nested, tree, work: calibration_lane(
                "edits", {"checkout": tree / "gopls", "repository": tree})),
            (xtools, "clones", clones),
            (xtools, "private_gopls", gopls.session),
            (xtools, "native_pass", gopls.answer),
            (xtools, "run", mock.Mock(side_effect=AssertionError("the candidate run started"))),
            (xtools.scale_request_path, "serve", mock.Mock(side_effect=AssertionError("goplsd started"))),
            (xtools.scale, "resolve_go", lambda go: go),
            (xtools.runtime, "Trace", FakeTrace),
            (xtools.time, "sleep", lambda seconds: None),
        )
        with ExitStack() as stack:
            for target, name, value in replacements:
                stack.enter_context(mock.patch.object(target, name, value))
            yield

    @unittest.skipIf(os.name == "nt", "the fake broker is a POSIX shell script")
    def test_calibration_freezes_a_budget_without_starting_goplsd(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            argv = self.arguments(root, "--budget", str(root / "budget.json"))
            gopls = FakeGopls()
            with self.fakes(root, gopls):
                code = xtools.main(argv)
            raw = json.loads((root / "calibration.json").read_text(encoding="utf-8"))
            self.assertEqual((code, raw["status"]), (0, "PASS"), raw.get("reason"))
            self.assertFalse((root / "goplsd.ran").exists(), "the calibration ran the broker")
            self.assertEqual(gopls.launches, ["tools", "tools", "edits"])
            self.assertEqual([message["method"] for message in gopls.notifications],
                             ["workspace/didChangeWatchedFiles"] * 2)
            self.assertEqual((root / "clone/go/packages/packages.go").read_text(encoding="utf-8"), PARENT)
            self.assertEqual(raw["cells"]["root"]["metrics"]["peakSampledMemoryBytes"], 1000)
            self.assertIn("no artifact store", raw["cells"]["restart"]["note"])
            self.assertEqual(raw["cells"]["parentEdits"]["invalidState"]["attempts"], {})
            self.assertEqual(raw["tool"]["mode"], "calibrate")

            frozen = json.loads((root / "budget.json").read_text(encoding="utf-8"))
            self.assertEqual(frozen["baselineSHA256"], xtools.scale.digest(root / "calibration.json"))
            self.assertEqual(frozen["candidateSHA256"], xtools.scale.digest(root / "goplsd"))
            self.assertEqual(frozen["oracle"], raw["metrics"])
            self.assertEqual(frozen["max"], {name: math.ceil(value * (1.5 if name == "peakSampledMemoryBytes" else 2))
                                             for name, value in raw["metrics"].items()})

            # The produced budget gates a run of that candidate which starts after it was frozen.
            frozen_at = xtools.acceptance_verdict.parse_timestamp(frozen["frozenAt"])
            result = passing_result()
            result.update(startedAt=(frozen_at + timedelta(seconds=1)).isoformat())
            result["identity"]["candidateSHA256"] = frozen["candidateSHA256"]
            for name, (cell, key) in xtools.BUDGET_METRICS.items():
                result["cells"][cell]["metrics"][key] = frozen["max"][name]
            self.assertEqual(xtools.performance_verdict(result, frozen)[:2], ("PASS", None))
            self.assertEqual(xtools.reduce_result(result, frozen)["status"], "PASS")
            other = deepcopy(result)
            other["identity"]["candidateSHA256"] = "d" * 64
            self.assertEqual(xtools.performance_verdict(other, frozen)[0], "BLOCKED")
            for started in (frozen_at, frozen_at - timedelta(seconds=1)):
                self.assertEqual(xtools.performance_verdict(dict(result, startedAt=started.isoformat()), frozen)[0],
                                 "BLOCKED")
            slower = deepcopy(result)
            slower["cells"]["parentEdits"]["metrics"]["recoveryMs"] = frozen["max"]["recoveryMs"] + 1
            self.assertEqual(xtools.performance_verdict(slower, frozen)[0], "FAIL")

    @unittest.skipIf(os.name == "nt", "the fake broker is a POSIX shell script")
    def test_a_metric_that_cannot_be_measured_writes_no_budget(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            argv = self.arguments(root, "--budget", str(root / "budget.json"))
            with self.fakes(root, FakeGopls(memory=False)):
                self.assertEqual(xtools.main(argv), 1)
            raw = json.loads((root / "calibration.json").read_text(encoding="utf-8"))
            self.assertEqual(raw["status"], "BLOCKED")
            self.assertIn("peakSampledMemoryBytes", raw["reason"])
            self.assertIn("recoveryMs", raw["cells"]["parentEdits"]["metrics"])
            self.assertFalse((root / "budget.json").exists())
            self.assertFalse((root / "goplsd.ran").exists())

    def test_calibration_writes_only_new_files_and_needs_no_log_directory(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch("sys.stderr"):
            root = Path(directory)
            argv = self.arguments(root)
            parsed = xtools.parse_args(argv + ["--budget", str(root / "budget.json")])
            self.assertTrue(parsed.calibrate)
            self.assertIsNone(parsed.log_dir)
            (root / "budget.json").write_text("{}")
            cases = {"no budget": argv, "an existing budget": argv + ["--budget", str(root / "budget.json")],
                     "the budget as output": argv + ["--budget", str(root / "calibration.json")],
                     "a candidate run without a log directory": argv[1:]}
            for name, words in cases.items():
                with self.subTest(case=name), self.assertRaises(SystemExit):
                    xtools.parse_args(words)
            (root / "calibration.json").write_text("{}")
            with self.assertRaises(SystemExit):
                xtools.parse_args(argv + ["--budget", str(root / "new-budget.json")])


class ConvergenceTests(unittest.TestCase):
    expected = {"q": {"definition": [span("a.go", 1, 0, 1)]}}

    def deadline(self, seconds=5):
        return time.monotonic() + seconds

    def test_transient_and_earlier_binding_answers_are_retried(self):
        rows = [error("not_ready"), ok({"q": {}}, modules=1), ok(self.expected, modules=2)]
        with mock.patch.object(xtools.time, "sleep"):
            result = xtools.converge(probe(rows), self.expected, self.deadline(), label="t", modules=2)
        self.assertEqual(result["retries"], {"not_ready": 1, "earlier-state": 1})

    def test_successor_generation_is_required(self):
        previous = {"contextId": "ctx", "generation": 3}
        rows = [ok(self.expected, generation=3), ok(self.expected, generation=4)]
        with mock.patch.object(xtools.time, "sleep"):
            result = xtools.converge(probe(rows), self.expected, self.deadline(), label="t", successor=previous)
        self.assertEqual(result["identity"]["generation"], 4)

    def test_wrong_answer_untyped_failure_and_deadline_fail(self):
        cases = ([ok({"q": {}})], [error("workspace_load_failed")], [error(None)])
        for rows in cases:
            with self.subTest(rows=rows), self.assertRaises(navigation.CandidateFailure):
                xtools.converge(probe(rows), self.expected, self.deadline(), label="t")
        with mock.patch.object(xtools.time, "sleep"), self.assertRaises(navigation.CandidateFailure):
            xtools.converge(probe([error("not_ready")]), self.expected, time.monotonic() - 1, label="t")

    def test_a_state_reached_only_after_the_deadline_fails(self):
        refused = {"outcome": "REFUSED", "errorCode": "workspace_load_failed", "fallback": False}
        codes = {"workspace_load_failed"}
        for seconds, status in ((4, "PASS"), (11, "FAIL")):
            with self.subTest(seconds=seconds), slow_clock(seconds) as slow:
                deadline = time.monotonic() + 10
                current = slow(probe([ok(self.expected)]))
                if status == "PASS":
                    self.assertEqual(xtools.converge(current, self.expected, deadline, label="t")["elapsedMs"], 4000)
                else:
                    with self.assertRaisesRegex(navigation.CandidateFailure, "only after the deadline"):
                        xtools.converge(current, self.expected, deadline, label="t")
                row = xtools.refused_state(slow(probe([refused])), time.monotonic() + 10)
                self.assertEqual(xtools.refusal_verdict({"resident": row}, codes, "t")[0], status)
                for first in (xtools.connection_outcome(ok(self.expected), self.expected, 1), error("stale_generation")):
                    outcomes = xtools.existing_connection(slow(probe([first])), time.monotonic() + 10)
                    self.assertEqual(xtools.retired_verdict(outcomes)[0], status, outcomes)

    def test_a_reply_after_the_cut_deadline_of_a_retired_connection_is_not_late(self):
        # The watch after a retired code ends early on purpose; the reply that closes it still counts.
        with slow_clock(4) as slow:
            outcomes = xtools.existing_connection(slow(probe([error("stale_generation")])), time.monotonic() + 6, watch=1)
        self.assertEqual((len(outcomes), xtools.retired_verdict(outcomes)[0]), (2, "PASS"))

    def test_existing_connection_watches_after_a_retired_code(self):
        expected, current = self.expected, ok(self.expected, modules=2)
        old = ok(self.expected, modules=1)

        def watched(rows, deadline=None, **options):
            with mock.patch.object(xtools.time, "sleep"):
                outcomes = xtools.existing_connection(
                    probe([xtools.connection_outcome(row, expected, 2) for row in rows]),
                    self.deadline() if deadline is None else deadline, watch=0, **options)
            return outcomes, xtools.retired_verdict(outcomes, **options)

        outcomes, verdict = watched([error("stale_generation"), error("stale_generation")])
        self.assertEqual((len(outcomes), verdict[0]), (2, "PASS"))
        # One retired code is not proof: the old binding answering afterwards fails.
        outcomes, verdict = watched([error("stale_generation"), old])
        self.assertEqual((len(outcomes), verdict[0]), (2, "FAIL"))
        self.assertIn("previous binding", verdict[1])
        self.assertEqual(watched([error("unknown_context"), current])[1][0], "PASS")
        self.assertEqual(watched([error("not_ready"), current])[1][0], "PASS")
        self.assertEqual(watched([current])[1][0], "PASS")
        self.assertEqual(watched([old])[1][0], "FAIL")
        self.assertEqual(watched([error("stale_generation"), error("not_ready")])[1][0], "FAIL")
        self.assertEqual(watched([error("backend_failure")])[1][0], "FAIL")
        self.assertEqual(watched([error(None)])[1][0], "FAIL")
        self.assertEqual(watched([error("not_ready")], deadline=time.monotonic() - 1)[1][0], "FAIL")
        # A load failure is a waiting code only where the caller says so.
        waiting = (*xtools.WAITING, "workspace_load_failed")
        self.assertEqual(watched([error("workspace_load_failed"), current], waiting=waiting)[1][0], "PASS")
        self.assertEqual(watched([error("workspace_load_failed"), current])[1][0], "FAIL")

    def test_retired_verdict_needs_a_later_reply(self):
        retired = {"kind": "error", "code": "stale_generation"}
        self.assertEqual(xtools.retired_verdict([retired])[0], "FAIL")
        self.assertEqual(xtools.retired_verdict([retired, retired])[0], "PASS")
        self.assertEqual(xtools.retired_verdict([])[0], "FAIL")

    def test_refused_state_waits_past_earlier_answers(self):
        rows = [{"outcome": "ACCEPTED", "errorCode": None}, {"outcome": "REFUSED", "errorCode": "not_ready"},
                {"outcome": "REFUSED", "errorCode": "workspace_load_failed", "fallback": False}]
        with mock.patch.object(xtools.time, "sleep"):
            row = xtools.refused_state(probe(rows), self.deadline())
        self.assertEqual(row["errorCode"], "workspace_load_failed")
        self.assertEqual(row["attempts"], {"ACCEPTED": 1, "not_ready": 1})

    def test_failure_codes(self):
        self.assertEqual(xtools.failure_code(ValueError("indexed query failed: not_ready")), "not_ready")
        # IndexedMCP.decode_call reports a generation change inside one pass before navigation_context does.
        self.assertEqual(xtools.failure_code(ValueError("unchanged workload changed index generation")), "not_ready")
        self.assertEqual(xtools.failure_code(ValueError("indexed profile or generation changed between saved-file batches")),
                         "not_ready")
        self.assertEqual(xtools.failure_code(ValueError("indexed profile or generation changed during the saved-file replay")),
                         "not_ready")
        self.assertIsNone(xtools.failure_code(ValueError("native location outside selected source files")))


class AttachTests(unittest.TestCase):
    def opener(self, codes):
        attempts = []

        @contextmanager
        def opening():
            attempts.append(None)
            if len(attempts) <= len(codes):
                raise xtools.scale.RPCError("initialize", -32803, {"code": codes[len(attempts) - 1]})
            yield "peer"

        return opening, attempts

    def test_attach_retries_a_transient_code_through_a_new_process(self):
        opening, attempts = self.opener(["timeout", "not_ready"])
        retries = []
        with mock.patch.object(xtools.time, "sleep"), xtools.attached_peer(opening, 5, retries) as peer:
            self.assertEqual(peer, "peer")
        self.assertEqual((retries, len(attempts)), (["timeout", "not_ready"], 3))

    def test_attach_stops_on_a_final_code_and_at_the_deadline(self):
        opening, attempts = self.opener(["permission_denied"])
        with self.assertRaises(xtools.scale.RPCError), xtools.attached_peer(opening, 5):
            pass
        self.assertEqual(len(attempts), 1)
        opening, attempts = self.opener(["timeout"] * 3)
        with mock.patch.object(xtools.time, "sleep"), self.assertRaises(xtools.scale.RPCError), \
                xtools.attached_peer(opening, 0):
            pass
        self.assertEqual(len(attempts), 1)

    def test_a_client_that_attaches_or_first_reads_after_the_deadline_fails(self):
        opening, _ = self.opener([])
        trace = SimpleNamespace(operations=[])
        for seconds in (4, 11):
            with self.subTest(seconds=seconds), slow_clock(seconds) as slow, \
                    mock.patch.object(xtools, "read", slow(lambda *arguments: ({"q": {}}, {}))):
                deadline = time.monotonic() + 10
                if seconds < 10:
                    self.assertEqual(xtools.ready_read(None, None, trace, deadline), ({"q": {}}, {}, []))
                    with xtools.attached_peer(slow(opening), 10) as peer:
                        self.assertEqual(peer, "peer")
                    continue
                with self.assertRaisesRegex(navigation.CandidateFailure, "first read ended after its deadline"):
                    xtools.ready_read(None, None, trace, deadline)
                with self.assertRaisesRegex(navigation.CandidateFailure, "attached only after the deadline"), \
                        xtools.attached_peer(slow(opening), 10):
                    self.fail("the late client was used")

    def test_ready_read_drops_the_timings_of_a_refused_pass(self):
        trace = SimpleNamespace(operations=[{"round": 0, "status": "returned", "operation": "initialize"}])
        failures = [ValueError("indexed query failed: not_ready"), xtools.scale.RPCError("tools/call", -32803,
                                                                                         {"code": "timeout"})]

        def read(peer, lane, observed, queries=None, frontend="indexed"):
            observed.operations.append({"round": 0, "status": "failed" if failures else "returned"})
            if failures:
                raise failures.pop(0)
            return {"q": {}}, {"identity": {"generation": 1}}

        with mock.patch.object(xtools, "read", read), mock.patch.object(xtools.time, "sleep"):
            answers, context, retries = xtools.ready_read(None, None, trace, time.monotonic() + 5)
        self.assertEqual(answers, {"q": {}})
        self.assertEqual([row["status"] for row in trace.operations], ["returned", "returned"])
        self.assertEqual([(row["code"], len(row["operations"])) for row in retries], [("not_ready", 1), ("timeout", 1)])

    def test_ready_read_raises_a_final_failure(self):
        def read(peer, lane, observed, queries=None, frontend="indexed"):
            raise ValueError("indexed query failed: backend_failure")

        with mock.patch.object(xtools, "read", read), self.assertRaisesRegex(ValueError, "backend_failure"):
            xtools.ready_read(None, None, SimpleNamespace(operations=[]), time.monotonic() + 5)

    def test_tool_outcome_types_only_a_code_the_broker_sent(self):
        class Peer:
            def __init__(self, reply):
                self.reply = reply

            def call(self, method, params):
                if isinstance(self.reply, Exception):
                    raise self.reply
                return self.reply

        def outcome(reply):
            return xtools.tool_outcome(Peer(reply), "goplsd_index_definition", {})

        untyped = outcome({"isError": True, "content": [{"type": "text", "text": "boom"}]})
        self.assertEqual((untyped["outcome"], untyped["errorCode"]), ("REFUSED", None))
        self.assertFalse(xtools.refused(untyped))
        typed = outcome({"isError": True, "_meta": {xtools.scale_indexed_mcp.ERROR_META: {"code": "invalid_position"}}})
        self.assertTrue(xtools.refused(typed, {"invalid_position"}))
        answered = outcome({"structuredContent": {"locations": [{}], "engine": "native-gopls"}})
        self.assertEqual((answered["outcome"], answered["errorCode"], answered["fallback"], answered["locations"]),
                         ("ACCEPTED", None, True, 1))
        rpc = outcome(xtools.scale.RPCError("tools/call", -32602, {"code": "invalid_position"}))
        self.assertTrue(xtools.refused(rpc, {"invalid_position"}))


class PathTests(unittest.TestCase):
    def test_queries_rebase_onto_the_module_root(self):
        queries = [{"id": "a", "file": "gopls/internal/a.go"}, {"id": "b", "file": "go/b.go"}]
        self.assertEqual(xtools.relative_queries(queries, Path("gopls")), [{"id": "a", "file": "internal/a.go"}])
        self.assertEqual(xtools.relative_queries(queries, Path(".")), queries)

    def test_workspace_patterns_and_filters(self):
        self.assertEqual(xtools.workspace_patterns(["./go/..."], ["./internal/...", "./..."]),
                         ["./go/...", "./gopls/internal/...", "./gopls/..."])
        self.assertEqual(xtools.workspace_filters(["-", "+go/packages"], ["-", "+internal/cache"]),
                         ["-", "+go/packages", "+gopls/internal/cache"])
        self.assertEqual(xtools.workspace_filters([], ["-", "+internal"]), [])
        # A nested profile without filters keeps the whole gopls module under the root's filters.
        self.assertEqual(xtools.workspace_filters(["-", "+go/packages"], []), ["-", "+go/packages", "+gopls"])

    def test_the_last_matching_filter_decides(self):
        filters = ["-", "+go/packages", "-go/packages/internal"]
        for directory, expected in (("go/packages", True), ("go/packages/sub", True), ("go/packagestest", False),
                                    ("go/packages/internal/x", False), ("imports", False)):
            with self.subTest(directory):
                self.assertEqual(xtools.admitted(directory, filters), expected)
        self.assertTrue(xtools.admitted("imports", []))

    @unittest.skipIf(GO is None, "go is not installed")
    def test_the_workspace_selection_is_closed_under_imports(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve() / "tree"
            write_tree(root, {
                "go.mod": "module example.test/tools\n\ngo 1.26\n",
                "go/packages/p.go": "package packages\n",
                "imports/i.go": "package imports\n\nimport _ \"example.test/tools/internal/gopathwalk\"\n",
                "internal/gopathwalk/w.go": "package gopathwalk\n",
                "internal/proxy/p.go": "package proxy\n",
                "unused/u.go": "package unused\n",
                "gopls/go.mod": "module example.test/tools/gopls\n\ngo 1.26\n",
                "gopls/cache/c.go": "package cache\n\nimport _ \"example.test/tools/imports\"\n",
                "gopls/cache/c_test.go": "package cache\n\nimport _ \"example.test/tools/internal/proxy\"\n",
                "go.work": "go 1.26\n\nuse (\n\t.\n\t./gopls\n)\n"})
            # A version manager's launcher fails in the fixture environment, so resolve the SDK binary first.
            go = xtools.scale.resolve_go(GO)
            env = xtools.scale.environment(Path(directory), go, offline=True)
            env.update(GOWORK=str(root / "go.work"), GOFLAGS="-mod=readonly", GOCACHE=str(Path(directory) / "build"))
            patterns, filters, added = xtools.admit_imports(
                go, root, env, [], ["./go/packages/...", "./gopls/cache/..."], ["-", "+go/packages", "+gopls/cache"], 120)
            self.assertEqual(added, ["imports", "internal/gopathwalk", "internal/proxy"])
            self.assertEqual(filters, ["-", "+go/packages", "+gopls/cache", "+imports", "+internal/gopathwalk",
                                       "+internal/proxy"])
            self.assertEqual(patterns, ["./go/packages/...", "./gopls/cache/...", "./imports/...",
                                        "./internal/gopathwalk/...", "./internal/proxy/..."])
            # A selection without filters already holds every package.
            self.assertEqual(xtools.admit_imports(None, root, env, [], ["./..."], [], 120), (["./..."], [], []))

    def test_eligible_queries_name_each_exclusion(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "tree"
            nested_tree(root)
            fixed = Path(directory) / "sdk"
            fixed.mkdir()
            scope = oracle_test_scope.Scope({"checkout": root}, {"sdk": fixed})
            files = {("checkout", "go/analysis/analysis.go")}
            queries = [{"id": "ok", "file": "go/analysis/analysis.go", "anchor": "type Pass", "token": "Pass"},
                       {"id": "twice", "file": "go/analysis/analysis.go", "anchor": "Pass", "token": "Pass"},
                       {"id": "missing", "file": "go/none.go", "anchor": "x", "token": "x"},
                       {"id": "unselected", "file": "go/ssa/ssa.go", "anchor": "type Program", "token": "Program"}]
            eligible, excluded = xtools.eligible_queries(root, scope, files, queries)
            self.assertEqual([query["id"] for query in eligible], ["ok"])
            self.assertEqual(excluded, {"twice": "anchor is not unique", "missing": "missing file",
                                        "unselected": "outside the selected sources"})


class PreflightTests(unittest.TestCase):
    def arguments(self, directory, scopes=None):
        return SimpleNamespace(prepared=directory / "prepared", go=Path("/usr/bin/go"), backend=directory / "gopls",
                               manifest=directory / "manifest.json", broker=directory / "goplsd", scope=scopes or {})

    def prepared(self, directory):
        repository = directory / "prepared" / "repository"
        repository.mkdir(parents=True)
        source = {"corpus": "x-tools-current", "revision": FIXTURE["revision"], "sourceManifestSHA256": "s",
                  "queryCatalogSHA256": "q"}
        (directory / "prepared" / "source.json").write_text(json.dumps(source), encoding="utf-8")
        return repository

    def test_missing_source_names_prepare_source(self):
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(xtools.Blocked, "prepare-source x-tools-current"):
                xtools.preflight(self.arguments(Path(directory)), FIXTURE)

    def test_missing_or_stale_profiles_name_prepare_profile(self):
        tools = {"sdkSHA256": "sdk", "backendSHA256": "b", "backendManifestSHA256": "m", "goVersion": "go"}
        with tempfile.TemporaryDirectory() as directory, \
                mock.patch.object(oracle, "read_campaign_queries"), mock.patch.object(oracle, "verify_prepared_checkout"), \
                mock.patch.object(navigation, "native_tools", return_value=tools):
            root = Path(directory)
            repository = self.prepared(root)
            with self.assertRaisesRegex(xtools.Blocked, "prepare-profile .*--profile tools "):
                xtools.preflight(self.arguments(root), FIXTURE)
            profile = root / "tools"
            profile.mkdir()
            spec = {"profileID": "tools", "original": {"roots": {"checkout": str(repository)}}, "moduleCache": str(root)}
            (profile / "scope.json").write_text(json.dumps(spec), encoding="utf-8")
            (profile / "preparation.json").write_text(json.dumps({"status": "PASS", "profile": "tools",
                                                                  "scopeSHA256": "stale"}), encoding="utf-8")
            with self.assertRaisesRegex(xtools.Blocked, "tools profile was prepared for other inputs"):
                xtools.preflight(self.arguments(root, {"tools": profile / "scope.json"}), FIXTURE)

    def test_main_blocks_before_any_service_starts(self):
        with tempfile.TemporaryDirectory() as directory, \
                mock.patch.object(xtools.scale_request_path, "serve", side_effect=AssertionError("service started")), \
                mock.patch.object(xtools.scale, "resolve_go", side_effect=lambda go: go):
            root = Path(directory)
            for name in ("goplsd", "gopls", "go"):
                (root / name).write_text("#!/bin/sh\nexit 1\n")
                (root / name).chmod(0o755)
            (root / "manifest.json").write_text("{}")
            output = root / "result.json"
            argv = ["--prepared", str(root / "missing"), "--scope", f"tools={root}/scope.json",
                    "--broker", str(root / "goplsd"), "--backend", str(root / "gopls"),
                    "--backend-manifest", str(root / "manifest.json"), "--go", str(root / "go"),
                    "--output", str(output), "--log-dir", str(root / "logs")]
            self.assertEqual(xtools.main(argv), 1)
            result = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(result["status"], "BLOCKED")
            self.assertEqual(result["stage"], "preflight")
            self.assertIn("prepare-source", result["reason"])
            self.assertEqual(list((root / "logs").iterdir()), [])


    def main_arguments(self, root):
        for name in ("goplsd", "gopls", "go"):
            (root / name).write_text("#!/bin/sh\nexit 1\n")
            (root / name).chmod(0o755)
        (root / "manifest.json").write_text("{}")
        return ["--prepared", str(root / "prepared"), "--scope", f"tools={root}/scope.json",
                "--broker", str(root / "goplsd"), "--backend", str(root / "gopls"),
                "--backend-manifest", str(root / "manifest.json"), "--go", str(root / "go"),
                "--output", str(root / "result.json"), "--log-dir", str(root / "logs")]

    def test_main_maps_an_unexpected_error_by_phase_and_writes_the_result(self):
        for phase, status in ((None, "BLOCKED"), ("oracles", "BLOCKED"), ("product", "FAIL")):
            def run(args, work, result, phase=phase):
                if phase:
                    result["phase"] = phase
                raise IndexError("list index out of range")

            with self.subTest(phase=phase), tempfile.TemporaryDirectory() as directory, \
                    mock.patch.object(xtools, "run", run), \
                    mock.patch.object(xtools.scale, "resolve_go", side_effect=lambda go: go):
                root = Path(directory)
                self.assertEqual(xtools.main(self.main_arguments(root)), 1)
                result = json.loads((root / "result.json").read_text(encoding="utf-8"))
                self.assertEqual(result["status"], status)
                self.assertIn("IndexError", result["reason"])
                self.assertEqual(result["identity"]["candidateSHA256"], xtools.scale.digest(root / "goplsd"))
                self.assertEqual(result["identity"]["fixtureSHA256"], xtools.scale.digest(xtools.FIXTURE))
                self.assertIsNone(result["identity"]["goVersion"])
                self.assertIn("platform", result["system"])
                self.assertIn("error", result["system"])

    def test_a_confirmed_failure_survives_a_later_host_error(self):
        for failed, status in ((True, "FAIL"), (False, "BLOCKED")):
            def run(args, work, result, failed=failed):
                result.update(passing_result(), phase="product")
                if failed:
                    result["cells"]["nested"]["checks"]["oracle"] = ["FAIL", "wrong answer"]
                raise OSError("input/output error")

            with self.subTest(status=status), tempfile.TemporaryDirectory() as directory, \
                    mock.patch.object(xtools, "run", run), \
                    mock.patch.object(xtools.scale, "resolve_go", side_effect=lambda go: go):
                root = Path(directory)
                self.assertEqual(xtools.main(self.main_arguments(root)), 1)
                result = json.loads((root / "result.json").read_text(encoding="utf-8"))
                self.assertEqual(result["status"], status)
                self.assertIn("input/output error", result["reason"])
                self.assertEqual("nested.oracle: wrong answer" in result["reason"], failed)

    def test_guard_errors_block_before_the_product_phase(self):
        error = xtools.guard.EvidenceError("checkout changed")
        self.assertIsInstance(xtools.evidence_failure(error, {"phase": "oracles"}), xtools.Blocked)
        self.assertIsInstance(xtools.evidence_failure(error, {}), xtools.Blocked)
        failure = xtools.evidence_failure(error, {"phase": "product"})
        self.assertIsInstance(failure, navigation.CandidateFailure)
        self.assertNotIsInstance(failure, xtools.Blocked)
        self.assertEqual(xtools.unexpected_status({"phase": "oracles"}), "BLOCKED")
        self.assertEqual(xtools.unexpected_status({"phase": "product"}), "FAIL")

    def test_output_directory_must_exist(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch("sys.stderr"), self.assertRaises(SystemExit):
            arguments = self.main_arguments(Path(directory))
            arguments[arguments.index("--output") + 1] = str(Path(directory) / "missing" / "result.json")
            xtools.parse_args(arguments)

    def test_results_and_logs_stay_outside_the_prepared_checkout(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch("sys.stderr") as stderr:
            root = Path(directory)
            inside = root / "prepared" / "repository"
            inside.mkdir(parents=True)
            (root / "link").symlink_to(inside, target_is_directory=True)
            arguments = self.main_arguments(root)

            def replaced(option, path, words=arguments):
                words = list(words)
                words[words.index(option) + 1] = str(path)
                return words

            xtools.parse_args(replaced("--output", root / "prepared" / "result.json"))
            # A candidate run only reads the budget.
            xtools.parse_args([*arguments, "--budget", str(inside / "budget.json")])
            calibration = ["--calibrate", *arguments, "--budget", str(root / "budget.json")]
            xtools.parse_args(calibration)
            for option, words in (("--output", replaced("--output", inside / "result.json")),
                                  ("--output", replaced("--output", root / "link" / "result.json")),
                                  ("--log-dir", replaced("--log-dir", inside / "logs")),
                                  ("--budget", replaced("--budget", inside / "budget.json", calibration))):
                with self.subTest(option=option):
                    stderr.reset_mock()
                    with self.assertRaises(SystemExit):
                        xtools.parse_args(words)
                    self.assertIn(f"{option} must be outside the prepared checkout", str(stderr.mock_calls))

    def test_a_failed_write_keeps_the_earlier_result(self):
        def full(descriptor, *_args, **_kwargs):
            os.close(descriptor)
            raise OSError("no space left on device")

        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "result.json"
            output.write_text("earlier", encoding="utf-8")
            with mock.patch("acceptance_ptah.os.fdopen", full), self.assertRaises(OSError):
                xtools.write_result(output, {"status": "PASS"})
            self.assertEqual([path.name for path in Path(directory).iterdir()], ["result.json"])
            self.assertEqual(output.read_text(encoding="utf-8"), "earlier")
            # The old bytes also survive under another name, since the result is a new file.
            os.link(output, Path(directory) / "other.json")
            xtools.write_result(output, {"status": "PASS"})
            self.assertEqual((Path(directory) / "other.json").read_text(encoding="utf-8"), "earlier")

    def test_result_survives_a_value_json_cannot_encode(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "result.json"
            xtools.write_result(output, {"status": "FAIL", "path": Path("/x"), "raw": b"\xff"})
            self.assertEqual(json.loads(output.read_text(encoding="utf-8"))["path"], str(Path("/x")))


class CellTests(unittest.TestCase):
    def test_run_cell_maps_product_errors_and_blocked_inputs(self):
        result = {"cells": {}}

        def fails(cell):
            raise OSError("broken pipe")

        def blocks(cell):
            raise xtools.Blocked("anchor did not resolve")

        def passes(cell):
            cell["checks"]["oracle"] = ["PASS", None]

        def malformed(cell):
            return [][0]  # A reply without the expected item.

        for name, function in (("a", fails), ("b", blocks), ("c", passes), ("d", malformed)):
            xtools.run_cell(result, name, function)
        self.assertEqual({name: cell["status"] for name, cell in result["cells"].items()},
                         {"a": "FAIL", "b": "BLOCKED", "c": "PASS", "d": "FAIL"})
        self.assertIn("IndexError", result["cells"]["d"]["error"][1])

    def test_an_oracle_step_error_blocks_only_its_cells(self):
        ctx = SimpleNamespace(blocked={})

        def broken():
            raise AttributeError("'NoneType' object has no attribute 'get'")

        self.assertIsNone(xtools.oracle_step(ctx, ["workspace"], "workspace oracles", broken))
        self.assertEqual(list(ctx.blocked), ["workspace"])
        self.assertIn("AttributeError", ctx.blocked["workspace"])
        self.assertEqual(xtools.oracle_step(ctx, ["nested"], "nested", lambda: 7), 7)
        self.assertEqual(xtools.oracle_step(ctx, ["nested"], "nested", lambda a, *, b: a + b, 2, b=5), 7)

    @unittest.skipIf(os.name == "nt", "the fake broker is a POSIX script")
    def test_multi_folder_reads_a_refusal_before_the_close(self):
        broker = f"""#!{sys.executable}
import json, os, sys
header = b""
while not header.endswith(b"\\r\\n\\r\\n"):
    header += sys.stdin.buffer.read(1)
request = json.loads(sys.stdin.buffer.read(int(header.split(b":")[1].strip())))
assert len(request["params"]["workspaceFolders"]) == 2
if os.environ["FAKE_MODE"] == "refuse":
    body = json.dumps({{"jsonrpc": "2.0", "id": request["id"], "error": {{
        "code": -32602, "message": "context selection is ambiguous", "data": {{"code": "ambiguous_context"}}}}}})
    sys.stdout.buffer.write(b"Content-Length: %d\\r\\n\\r\\n%s" % (len(body), body.encode()))
"""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            (root / "gopls").mkdir()
            (root / "goplsd").write_text(broker, encoding="utf-8")
            (root / "goplsd").chmod(0o755)
            args = SimpleNamespace(broker=root / "goplsd", timeout=30)
            outcomes = {mode: xtools.multi_folder(args, root / "runtime", dict(os.environ, FAKE_MODE=mode),
                                                  root / "gopls", root)
                        for mode in ("refuse", "close")}
        # A typed refusal followed by the close is the refusal; a close without one is not.
        self.assertEqual(outcomes, {"refuse": {"kind": "error", "code": "ambiguous_context"},
                                    "close": {"kind": "closed", "code": None, "error": "protocol stream closed"}})

    def test_cells_without_an_oracle_stay_blocked(self):
        blocked = {name: f"{name} oracle failed" for name in ("root", "withoutTests", "nested", "parentEdits",
                                                              "workspace", "methodBoundary")}
        result = {"cells": {}}
        xtools.product_cells(None, SimpleNamespace(blocked=blocked), result)
        self.assertEqual(set(result["cells"]), set(xtools.CELLS))
        self.assertTrue(all(cell["status"] == "BLOCKED" for cell in result["cells"].values()))
        self.assertEqual(result["cells"]["restart"]["reason"], "the root lane failed before this cell")


@unittest.skipIf(os.name == "nt", "the fake backend is a POSIX shell script")
class DiagnosticTests(unittest.TestCase):
    def test_clean_and_frozen_consumer_diagnostics(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            backend = root / "gopls"
            backend.write_text('#!/bin/sh\nif [ -f broken ]; then echo "$3:1:1-5: undefined: packages.Load"; fi\n')
            backend.chmod(0o755)
            args = SimpleNamespace(backend=backend, timeout=30)
            lane = SimpleNamespace(root=root, env=dict(os.environ))
            self.assertEqual(xtools.clean_check(args, lane, "load.go")["errorDiagnostics"], 0)
            with self.assertRaises(xtools.Blocked):
                xtools.frozen_diagnostic(args, lane, "load.go", "undefined: packages.Load")
            (root / "broken").touch()
            observed = xtools.frozen_diagnostic(args, lane, "load.go", "undefined: packages.Load")
            self.assertEqual(observed["file"], "load.go")
            with self.assertRaises(xtools.Blocked):
                xtools.clean_check(args, lane, "load.go")

    def fake_go(self, root, deps_output, deps_exit=0):
        go = root / "go"
        (root / "deps.json").write_text(deps_output, encoding="utf-8")
        go.write_text(f"""#!/bin/sh
echo "$GOPROXY $*" >> "{root}/calls"
case "$*" in
  "list -m -json all") echo '{{"Path": "example.test/xtools", "Main": true}}' ;;
  list\\ -deps*) cat "{root}/deps.json"; exit {deps_exit} ;;
  *) exit 2 ;;
esac
""")
        go.chmod(0o755)
        return go

    def test_workspace_module_check_runs_offline_and_names_the_command(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            clean = '{"ImportPath": "a"}\n{"ImportPath": "b"}\n'
            go = self.fake_go(root, clean)
            labels = xtools.check_workspace_modules(go, root, {"PATH": os.defpath}, ["./...", "./gopls/..."],
                                                    "-tags=", 30)
            self.assertEqual(labels, ["go list -m -json all", "go list -deps -test -e ./... ./gopls/..."])
            calls = (root / "calls").read_text(encoding="utf-8").splitlines()
            self.assertTrue(all(call.startswith("off ") for call in calls), calls)
            broken = ('{"ImportPath": "a", "DepsErrors": [{"Err": "missing go.sum entry for module providing package x"}]}'
                      '\n{"ImportPath": "b", "Error": {"Err": "no required module provides package y"}}')
            go = self.fake_go(root, broken)
            with self.assertRaisesRegex(xtools.Blocked, "'go list -deps -test -e ./...' reported package errors.*"
                                                        "a: missing go.sum.*b: no required module"):
                xtools.check_workspace_modules(go, root, {"PATH": os.defpath}, ["./..."], "-tags=", 30)
            go = self.fake_go(root, clean, deps_exit=1)
            with self.assertRaisesRegex(xtools.Blocked, "offline 'go list -deps -test -e ./...' failed"):
                xtools.check_workspace_modules(go, root, {"PATH": os.defpath}, ["./..."], "-tags=", 30)


def module_cache(root, modules, zip_text="zip"):
    """Write a small prepared module cache with extracted files, download metadata and checksum state."""
    for path, version in modules:
        download = f"cache/download/{path}/@v/{version}"
        write_tree(root, {f"{path}@{version}/go.mod": f"module {path}\n", f"{download}.mod": f"module {path}\n",
                          f"{download}.info": f'{{"Version": "{version}"}}', f"{download}.zip": f"{zip_text} {path}",
                          f"{download}.ziphash": f"h1:{path}"})
        with (root / f"cache/download/{path}/@v/list").open("a", encoding="utf-8") as listed:
            listed.write(version + "\n")
    write_tree(root, {"cache/download/sumdb/sum.golang.org/latest": "tree", "cache/vcs/0123/HEAD": "ref"})
    return root


# A stand-in for go in the workspace preparation. Online it "downloads"
# example.test/New v1.2.0 into GOMODCACHE and records its checksum in
# go.work.sum; offline it fails unless that module is already there.
FILL_GO = """#!/bin/sh
echo "$GOPROXY|$GOSUMDB|$GOFLAGS|$GOTOOLCHAIN|$GOMODCACHE|$GOWORK|$*" >> "{calls}"
new="$GOMODCACHE/cache/download/example.test/!new/@v"
case "$1" in
  env) printf '{{"GOPROXY": "%s", "GOSUMDB": "%s", "GOFLAGS": "%s", "GOTOOLCHAIN": "%s"}}' \\
         "$GOPROXY" "$GOSUMDB" "$GOFLAGS" "$GOTOOLCHAIN" ;;
  work) printf 'go 1.27\\n\\nuse (\\n\\t.\\n\\t./gopls\\n)\\n' > go.work ;;
  list)
    {extra}
    if [ "$GOPROXY" = off ]; then
      [ -f "$new/v1.2.0.mod" ] || {{ echo "go: example.test/New@v1.2.0: module lookup disabled" >&2; exit 1; }}
    else
      mkdir -p "$new" && printf 'module example.test/New\\n' > "$new/v1.2.0.mod" && printf 'zip' > "$new/v1.2.0.zip"
      printf 'example.test/New v1.2.0/go.mod h1:new\\n' > go.work.sum
    fi
    case "$2" in
      -m) echo '{{"Path": "example.test/xtools", "Main": true}}' ;;
      *) echo '{deps}' ;;
    esac ;;
  *) exit 2 ;;
esac
"""


@unittest.skipIf(os.name == "nt", "the fake go is a POSIX shell script")
class WorkspaceCacheTests(unittest.TestCase):
    def fake_go(self, root, extra=":", deps='{"ImportPath": "a"}'):
        go = root / "go"
        go.write_text(FILL_GO.format(calls=root / "calls", extra=extra, deps=deps), encoding="utf-8")
        go.chmod(0o755)
        return go

    def calls(self, root):
        return [line.split("|") for line in (root / "calls").read_text(encoding="utf-8").splitlines()]

    def test_union_links_module_files_and_copies_download_metadata(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            first = module_cache(root / "tools", [("example.test/shared", "v1.0.0"), ("example.test/a", "v1.0.0")])
            second = module_cache(root / "gopls", [("example.test/shared", "v1.0.0"), ("example.test/shared", "v1.1.0"),
                                                   ("example.test/b", "v1.0.0")])
            before = {cache: xtools.cache_inventory(cache) for cache in (first, second)}
            union = root / "union"
            counts = xtools.union_module_cache([first, second], union)
            download = Path("cache/download/example.test/a/@v")
            for relative in ("example.test/a@v1.0.0/go.mod", download / "v1.0.0.zip"):
                self.assertTrue(os.path.samefile(union / relative, first / relative), relative)
            for name in ("v1.0.0.mod", "v1.0.0.info", "v1.0.0.ziphash"):
                self.assertFalse(os.path.samefile(union / download / name, first / download / name), name)
                self.assertEqual((union / download / name).read_bytes(), (first / download / name).read_bytes())
            self.assertEqual((union / "cache/download/example.test/shared/@v/list").read_text(encoding="utf-8"),
                             "v1.0.0\nv1.1.0\n")
            self.assertFalse((union / "cache/download/sumdb").exists())
            self.assertFalse((union / "cache/vcs").exists())
            self.assertEqual((counts["versionLists"], counts["shared"]), (3, 5))
            # Go rewrites a zip hash in place; only the union's copy may change.
            (union / download / "v1.0.0.ziphash").write_text("h1:rewritten", encoding="utf-8")
            self.assertEqual({cache: xtools.cache_inventory(cache) for cache in (first, second)}, before)

    def test_union_refuses_different_bytes_links_and_interrupted_extractions(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            first = module_cache(root / "tools", [("example.test/a", "v1.0.0")])
            other = module_cache(root / "other", [("example.test/a", "v1.0.0")], zip_text="different")
            with self.assertRaisesRegex(xtools.Blocked, "different bytes for cache/download/example.test/a/@v/v1.0.0.zip"):
                xtools.union_module_cache([first, other], root / "conflict")
            linked = module_cache(root / "linked", [("example.test/b", "v1.0.0")])
            (linked / "example.test/b@v1.0.0/alias.go").symlink_to(linked / "example.test/b@v1.0.0/go.mod")
            with self.assertRaisesRegex(xtools.Blocked, "linked or interrupted entry: example.test/b@v1.0.0/alias.go"):
                xtools.union_module_cache([linked], root / "symlink")
            partial = module_cache(root / "partial", [("example.test/c", "v1.0.0")])
            (partial / "example.test/c@v1.0.0.partial").write_text("", encoding="utf-8")
            with self.assertRaisesRegex(xtools.Blocked, "interrupted entry"):
                xtools.union_module_cache([partial], root / "interrupted")

    def test_fill_runs_the_gate_commands_online_into_the_union_only(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            prepared = module_cache(root / "tools", [("example.test/a", "v1.0.0")])
            before = xtools.cache_inventory(prepared)
            union = root / "union"
            xtools.union_module_cache([prepared], union)
            go = self.fake_go(root)
            env = {"PATH": os.defpath, "GOMODCACHE": str(union), "GOPROXY": "off", "GOSUMDB": "off",
                   "GOFLAGS": "-mod=mod", "GOTOOLCHAIN": "auto", "GOWORK": str(root / "go.work")}
            steps = xtools.workspace_steps(["./...", "./gopls/..."], "-tags=")
            fill = xtools.fill_workspace_cache(go, root, env, steps, 30)
            self.assertEqual(fill["commands"], [
                {"command": "go env -json GOPROXY GOSUMDB GOFLAGS GOTOOLCHAIN GONOSUMDB GOPRIVATE", "exitCode": 0},
                {"command": "go list -m -json all", "exitCode": 0},
                {"command": "go list -deps -test -e -pgo=off -json=ImportPath,Error,DepsErrors -tags= ./... ./gopls/...",
                 "exitCode": 0}])
            self.assertEqual(fill["environment"], xtools.ONLINE_FILL)
            self.assertEqual({tuple(call[:5]) for call in self.calls(root)},
                             {("https://proxy.golang.org", "sum.golang.org", "-mod=readonly", "local", str(union))})
            self.assertEqual(fill["added"], {"modules": {"example.test/New@v1.2.0": {"mod": 24, "zip": 3}},
                                             "files": 2, "bytes": 27})
            self.assertEqual(fill["inventory"], xtools.cache_inventory(union))
            self.assertEqual(xtools.cache_inventory(prepared), before)
            # The strict gate then finds every module offline.
            self.assertEqual(xtools.check_workspace_modules(go, root, env, ["./...", "./gopls/..."], "-tags=", 30),
                             [label for label, _ in steps])
            self.assertEqual([call[0] for call in self.calls(root)][-2:], ["off", "off"])

    def test_fill_failures_and_package_errors_are_blocked(self):
        cases = {"exit": ('[ "$2" = -m ] && { echo "go: proxy.golang.org: dial tcp: refused" >&2; exit 1; }',
                          '{"ImportPath": "a"}', "'go list -m -json all' exited 1: go: proxy.golang.org"),
                 "package error": (":", '{"ImportPath": "a", "Error": {"Err": "no required module provides x"}}',
                                   "reported package errors for 'go list -deps -test -e ./...': a: no required")}
        for name, (extra, deps, message) in cases.items():
            with self.subTest(case=name), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "union").mkdir()
                go = self.fake_go(root, extra=extra, deps=deps)
                env = {"PATH": os.defpath, "GOMODCACHE": str(root / "union")}
                with self.assertRaisesRegex(xtools.Blocked, message):
                    xtools.fill_workspace_cache(go, root, env, xtools.workspace_steps(["./..."], "-tags="), 30)

    def test_fill_that_rewrites_a_linked_file_is_blocked(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            prepared = module_cache(root / "tools", [("example.test/a", "v1.0.0")])
            union = root / "union"
            xtools.union_module_cache([prepared], union)
            go = self.fake_go(root, extra='printf x >> "$GOMODCACHE/example.test/a@v1.0.0/go.mod"')
            env = {"PATH": os.defpath, "GOMODCACHE": str(union)}
            with self.assertRaisesRegex(xtools.Blocked, "rewrote a file linked to a prepared cache: "
                                                        "example.test/a@v1.0.0/go.mod"):
                xtools.fill_workspace_cache(go, root, env, xtools.workspace_steps(["./..."], "-tags="), 30)

    def test_prepared_cache_record_reports_a_change_and_a_missing_cache(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            caches = {name: module_cache(root / name, [("example.test/a", "v1.0.0")]) for name in ("tools", "gopls")}
            prepared = {name: {"path": cache, "before": xtools.cache_inventory(cache)} for name, cache in caches.items()}
            record = xtools.prepared_cache_record(prepared)
            self.assertTrue(all(row["before"] == row["after"] for row in record.values()))
            (caches["tools"] / "example.test/a@v1.0.0/go.mod").write_text("module changed\n", encoding="utf-8")
            shutil.rmtree(caches["gopls"])
            record = xtools.prepared_cache_record(prepared)
            self.assertNotEqual(record["tools"]["after"], record["tools"]["before"])
            self.assertEqual(record["gopls"]["after"], {"files": 0, "bytes": 0, "sha256": xtools.hashlib.sha256().hexdigest()})

    def test_prepare_workspace_reads_only_the_union(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            clone = root / "clone"
            write_tree(clone, {"go.mod": "module example.test/xtools\n", "a.go": "package a\n",
                               "gopls/go.mod": "module example.test/xtools/gopls\n", "gopls/internal/b.go": "package b\n"})
            tools = module_cache(root / "tools", [("example.test/a", "v1.0.0")])
            gopls = module_cache(root / "gopls", [("example.test/b", "v1.0.0")])
            env = {"GOOS": "linux", "GOARCH": "amd64", "GOFLAGS": "-mod=readonly", "CGO_ENABLED": "0"}
            root_lane = SimpleNamespace(spec={"moduleCache": str(tools)}, env=env, filters=[], patterns=["./..."],
                                        profile={"tags": []}, queries=[{"id": "r", "file": "a.go"}])
            nested_lane = SimpleNamespace(spec={"moduleCache": str(gopls)}, env=env, filters=["-", "+internal"],
                                          patterns=["./internal/..."], profile={"tags": []},
                                          queries=[{"id": "n", "file": "internal/b.go"}])
            built, seen = [], []

            def build_lane(args, spec, work, roots, *, gowork, patterns, tests, filters, queries, name,
                           module_cache=None):
                built.append({"gowork": gowork, "patterns": patterns, "name": name, "moduleCache": module_cache})
                return SimpleNamespace(name=name, queries=queries, env={"GOMODCACHE": str(module_cache)})

            def captured(args, lane, queries=None):
                seen.append((lane.name, sorted(path.name for path in clone.iterdir())))
                return {query["id"]: {} for query in lane.queries}, {"operations": []}

            def main_modules(go, tree, repository, environment, expected, timeout):
                return [{"directory": directory} for directory in expected]

            prepared = {cache: xtools.cache_inventory(cache) for cache in (tools, gopls)}
            ctx = SimpleNamespace(work=root / "work", workspaceCache=None)
            ctx.work.mkdir()
            args = SimpleNamespace(go=self.fake_go(root), timeout=30)
            with mock.patch.object(xtools, "build_lane", build_lane), mock.patch.object(xtools, "captured", captured), \
                    mock.patch.object(xtools.profiles, "main_modules", main_modules):
                ws = xtools.prepare_workspace(args, FIXTURE, root_lane, nested_lane, clone, ctx)
            union = ctx.work / "workspace" / "modcache"
            self.assertEqual([(row["name"], row["moduleCache"], row["gowork"]) for row in built],
                             [("workspace", union, str(clone / "go.work")), ("workspace-restored", union, "off")])
            self.assertEqual(built[0]["patterns"], ["./...", "./gopls/internal/..."])
            # The oracle read go.work and its sums; afterwards clone C is back to its baseline.
            self.assertEqual(seen, [("workspace", ["a.go", "go.mod", "go.work", "go.work.sum", "gopls"]),
                                    ("workspace-restored", ["a.go", "go.mod", "gopls"])])
            self.assertEqual(ws.generated, ["go.work", "go.work.sum"])
            self.assertEqual(ws.moduleChecks, ["go list -m -json all", "go list -deps -test -e ./... ./gopls/..."])
            self.assertEqual(sorted(ws.answers), ["n", "r"])
            # go work init and the gate run offline around the online fill, all over the union.
            calls = self.calls(root)
            self.assertEqual([call[0] for call in calls], ["off", *["https://proxy.golang.org"] * 3, "off", "off"])
            self.assertEqual({call[4] for call in calls}, {str(union)})
            self.assertEqual({call[5] for call in calls[1:]}, {str(clone / "go.work")})
            cache = ctx.workspaceCache
            self.assertEqual(list(cache["fill"]["added"]["modules"]), ["example.test/New@v1.2.0"])
            self.assertGreater(cache["union"]["linked"], 0)
            self.assertEqual({cache: xtools.cache_inventory(cache) for cache in prepared}, prepared)

    def test_a_run_compares_the_module_cache_of_every_profile(self):
        def overwrite(path):
            before = path.stat()
            path.write_bytes(path.read_bytes().replace(b"module", b"broken"))
            os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))

        @contextmanager
        def clones(repository, revision, work, names, problems):
            yield dict.fromkeys(names, repository)

        for changed in (None, *FIXTURE["profiles"].values()):
            with self.subTest(changed=changed), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                for tree in ("repository", "mirror"):
                    write_tree(root / tree, {"a.go": "package a\n"})
                caches = {name: module_cache(root / name, [("example.test/a", "v1.0.0")])
                          for name in FIXTURE["profiles"].values()}
                specs = {key: {"moduleCache": str(caches[name]), "mirror": {"roots": {"checkout": str(root / "mirror")}}}
                         for key, name in FIXTURE["profiles"].items()}
                inputs = SimpleNamespace(repository=root / "repository", specs=specs, identity={})

                def product_cells(args, ctx, result, changed=changed):
                    result.update(passing_result(), phase="product")
                    if changed:
                        overwrite(caches[changed] / "example.test/a@v1.0.0/go.mod")

                result = {"cells": {}}
                with mock.patch.object(xtools, "preflight", lambda args, fixture: inputs), \
                        mock.patch.object(xtools, "clones", clones), mock.patch.object(xtools, "prepared_lanes"), \
                        mock.patch.object(xtools, "prepare_method", return_value=None), \
                        mock.patch.object(xtools, "product_cells", product_cells):
                    xtools.run(None, root / "work", result)
                self.assertEqual(sorted(result["preparedModuleCaches"]), sorted(caches))
                evidence = xtools.evidence_verdict(result)
                self.assertEqual(evidence, ("BLOCKED", f"a prepared module cache changed during the run: {changed}")
                                 if changed else ("PASS", None))

    def test_a_vendor_profile_cannot_be_filled(self):
        lane = SimpleNamespace(env={"GOFLAGS": "-mod=vendor"})
        with tempfile.TemporaryDirectory() as directory:
            ctx = SimpleNamespace(work=Path(directory), workspaceCache=None)
            with self.assertRaisesRegex(xtools.Blocked, "readonly module-mode profile"):
                xtools.prepare_workspace(SimpleNamespace(), FIXTURE, lane, lane, Path(directory), ctx)


class WithoutTestsTests(unittest.TestCase):
    def lane(self, root, files=()):
        scope = SimpleNamespace(identify=lambda source: ("checkout", source.relative_to(root).as_posix()))
        supported = {"id": "pass-type", "file": "go/analysis/analysis.go", "anchor": "type Pass struct",
                     "token": "Pass", "operations": ["definition"]}
        profile = {"indexedRefusals": {"report-test": "unsupported_index_query"},
                   "hybridRefusals": {"report-test": "unsupported_index_query"}}
        return SimpleNamespace(root=root, profile=profile, scope=scope, files=set(files), queries=[supported])

    def prepare(self, root, lane, query):
        fixture = fixture_copy(**{"mixedBatch.supported": "pass-type", "mixedBatch.refused": "report-test",
                                  "mixedBatch.operation": "definition"})
        with mock.patch.object(oracle, "read_campaign_queries", return_value=(None, [query])):
            return xtools.prepare_without_tests(root, root, fixture, lane)

    def test_refusal_probes_resolve_to_test_files_outside_the_selection(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            nested_tree(root)
            query = {"id": "report-test", "file": "go/analysis/analysis_test.go", "anchor": "func TestReport",
                     "token": "TestReport", "operations": ["definition"]}
            prepared = self.prepare(root, self.lane(root), query)
            self.assertEqual([entry["operation"] for entry in prepared.entries], ["definition", "definition"])
            self.assertEqual(prepared.refusals[0]["id"], "report-test")
            with self.assertRaisesRegex(xtools.Blocked, "inside the test-excluded selection"):
                self.prepare(root, self.lane(root, [("checkout", "go/analysis/analysis_test.go")]), query)
            with self.assertRaisesRegex(xtools.Blocked, "does not name a test file"):
                self.prepare(root, self.lane(root), dict(query, file="go/analysis/analysis.go", anchor="func Use",
                                                         token="Use"))
            lane = self.lane(root)
            lane.profile["hybridRefusals"] = {}
            with self.assertRaisesRegex(xtools.Blocked, "same indexed and hybrid refusals"):
                self.prepare(root, lane, query)


@unittest.skipIf(shutil.which("git") is None, "git is required")
class CloneTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.base = Path(directory.name).resolve()
        self.repository, self.work, self.problems = self.base / "repository", self.base / "clones", []
        nested_tree(self.repository)
        for words in (["init", "-q"], ["add", "."], ["commit", "-qm", "fixture"]):
            self.git(*words)
        self.revision = self.git("rev-parse", "HEAD").strip()

    def git(self, *words):
        return subprocess.run(["git", "-C", str(self.repository), *words], env=GIT_ENV, check=True,
                              capture_output=True, text=True).stdout

    def clones(self, *names):
        return xtools.clones(self.repository, self.revision, self.work, names, self.problems)

    def registered(self):
        return [Path(line.removeprefix("worktree ")) for line in self.git("worktree", "list", "--porcelain").splitlines()
                if line.startswith("worktree ")]

    def test_clones_match_the_checkout_and_are_removed(self):
        with self.clones("a", "b") as trees:
            expected = xtools.guard.snapshot_checkout(self.repository)["sha256"]
            self.assertEqual({xtools.guard.snapshot_checkout(tree)["sha256"] for tree in trees.values()}, {expected})
        self.assertFalse((self.work / "a").exists())
        self.assertEqual(self.problems, [])
        self.assertEqual(self.registered(), [self.repository])

    def failing_git(self, force):
        """Fail every worktree remove that has at most force --force options."""
        real = xtools.scale.git

        def git(root, *words, env):
            if words[:2] == ("worktree", "remove") and words.count("--force") <= force:
                raise subprocess.CalledProcessError(1, ["git", *words])
            return real(root, *words, env=env)

        return mock.patch.object(xtools.scale, "git", git)

    def test_a_failed_worktree_removal_is_reported_and_its_entry_removed(self):
        with self.failing_git(1), self.clones("a"):
            pass
        self.assertEqual(len(self.problems), 1)
        self.assertIn("git worktree remove a failed", self.problems[0])
        self.assertFalse((self.work / "a").exists())
        self.assertEqual(self.registered(), [self.repository])

    def test_an_entry_that_stays_is_reported(self):
        with self.failing_git(2), self.clones("a"):
            pass
        self.assertEqual(len(self.problems), 2)
        self.assertIn("the entry of worktree a remains", self.problems[1])
        self.assertEqual(len(self.registered()), 2)

    def test_cleanup_removes_its_own_broken_entries_and_keeps_foreign_ones(self):
        foreign = self.base / "foreign"
        self.git("worktree", "add", "--quiet", "--detach", str(foreign), self.revision)
        # Its directory is missing now, as on an unmounted volume.
        foreign.rename(self.base / "unmounted")
        with self.clones("a", "b") as trees:
            self.git("worktree", "lock", str(trees["a"]))
            shutil.rmtree(trees["b"])
        self.assertEqual(self.registered(), [self.repository, foreign])
        self.assertEqual(len(self.problems), 1)
        self.assertIn("git worktree remove a failed", self.problems[0])


@unittest.skipIf(shutil.which("go") is None, "go is required")
class LaneTests(unittest.TestCase):
    def test_lane_selects_both_test_variants_and_excludes_unselected_probes(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            root = (work / "tree").resolve()
            nested_tree(root)
            cache = work / "modcache"
            cache.mkdir()
            spec = {"target": "linux/amd64", "moduleMode": "readonly", "cgo": False, "tags": [], "moduleCache": str(cache)}
            args = SimpleNamespace(go=xtools.scale.resolve_go(xtools.scale.absolute_program("go")), timeout=120)
            queries = [{"id": "x-pass", "file": "go/analysis/analysis.go", "anchor": "type Pass", "token": "Pass",
                        "operations": ["references"], "includeDeclaration": True},
                       {"id": "x-program", "file": "go/ssa/ssa.go", "anchor": "type Program", "token": "Program",
                        "operations": ["definition"], "includeDeclaration": True}]
            lane = xtools.build_lane(args, spec, work / "lane", {"checkout": root}, gowork="off",
                                     patterns=["./go/analysis/..."], tests=True, filters=[], queries=queries, name="t")
            self.assertEqual([query["id"] for query in lane.queries], ["x-pass"])
            self.assertEqual(lane.excluded, {"x-program": "outside the selected sources"})
            self.assertIn(("checkout", "go/analysis/external_test.go"), lane.files)
            self.assertIn(("checkout", "go/analysis/analysis_test.go"), lane.files)
            self.assertEqual(lane.env["GOWORK"], "off")
            production = xtools.build_lane(args, spec, work / "production", {"checkout": root}, gowork="off",
                                           patterns=["./go/analysis/..."], tests=False, filters=[], queries=queries, name="p")
            self.assertEqual(production.files, {("checkout", "go/analysis/analysis.go")})
            self.assertFalse(production.profile["indexTests"])


if __name__ == "__main__":
    unittest.main()
