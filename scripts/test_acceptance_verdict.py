"""Regressions for the acceptance checkout guard and campaign verdict."""

import contextlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest

import acceptance_verdict as verdict


PLAN_TIME = "2026-12-08T00:00:00Z"
CANDIDATE = {"candidate": "a" * 40, "backend": "b" * 64, "sdk": "go1.27.4"}


def cell(scenario="241", corpus="ptah-current", profile="default", mode="indexed", host="linux-amd64", check="navigation"):
    return {"scenario": scenario, "corpus": corpus, "profile": profile, "mode": mode, "host": host, "check": check}


def record(status="PASS", reason=None, probes=None, revisions=None, recorded="2026-12-08T01:00:00Z", **fields):
    value = {"format": 1, "cell": cell(**fields), "status": status, "recordedAt": recorded,
             "revisions": revisions if revisions is not None else dict(CANDIDATE, corpus="c" * 40)}
    if reason is not None:
        value["reason"] = reason
    if probes is not None:
        value["probes"] = probes
    return value


def probes(total=12, accepted=10, refused=2, expected=2, failed=0, fallbacks=1):
    return {"total": total, "accepted": accepted, "refused": refused, "expectedRefused": expected,
            "failed": failed, "fallbacks": fallbacks}


def plan(*cells):
    return {"format": 1, "notBefore": PLAN_TIME, "candidate": dict(CANDIDATE), "cells": list(cells) or [cell()]}


PINS = {"ptah-current": "c" * 40}


class CheckoutGuardTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name) / "checkout"
        for name, text in {"go.mod": "module example.test\n", "main.go": "package main\n",
                           "vendor/dep/dep.go": "package dep\n", "pkg/a.go": "package pkg\n",
                           ".git/HEAD": "ref: refs/heads/main\n"}.items():
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)

    def tearDown(self):
        self.temporary.cleanup()

    def compare(self, before, *allow):
        return verdict.compare_checkouts(before, verdict.snapshot_checkout(self.root), allow)

    def test_an_unchanged_checkout_passes_and_skips_git_metadata(self):
        before = verdict.snapshot_checkout(self.root)
        self.assertNotIn(".git/HEAD", before["entries"])
        (self.root / ".git/HEAD").write_text("ref: refs/heads/other\n")
        result = self.compare(before)
        self.assertEqual(result["status"], "PASS")
        self.assertEqual(result["changes"], [])

    def test_every_unallowed_change_fails(self):
        before = verdict.snapshot_checkout(self.root)
        (self.root / "main.go").write_text("package main\n\nfunc main() {}\n")
        (self.root / "pkg/a.go").unlink()
        (self.root / "new.go").write_text("package main\n")
        result = self.compare(before)
        self.assertEqual(result["status"], "FAIL")
        self.assertEqual({(change["path"], change["change"]) for change in result["changes"]},
                         {("main.go", "changed"), ("pkg/a.go", "removed"), ("new.go", "added")})
        self.assertEqual(result["violations"], 3)

    def test_named_harness_mutations_are_allowed(self):
        before = verdict.snapshot_checkout(self.root)
        (self.root / "main.go").write_text("package main // harness edit\n")
        (self.root / "pkg/b.go").write_text("package pkg\n")
        result = self.compare(before, "main.go", "pkg/")
        self.assertEqual(result["status"], "PASS")
        self.assertTrue(all(change["allowed"] for change in result["changes"]))

    def test_protected_files_need_an_exact_allowance(self):
        before = verdict.snapshot_checkout(self.root)
        (self.root / "go.mod").write_text("module example.test\n\ngo 1.27\n")
        (self.root / "vendor/dep/dep.go").write_text("package dep // changed\n")
        result = self.compare(before, "./", "vendor/")
        self.assertEqual(result["status"], "FAIL")
        self.assertTrue(all(change["protected"] and not change["allowed"] for change in result["changes"]))
        self.assertEqual(self.compare(before, "go.mod", "vendor/dep/dep.go")["status"], "PASS")

    def test_mode_and_type_changes_are_changes(self):
        before = verdict.snapshot_checkout(self.root)
        os.chmod(self.root / "main.go", 0o755)
        self.assertEqual(self.compare(before)["changes"], [
            {"path": "main.go", "change": "changed", "protected": False, "allowed": False}])

    @unittest.skipIf(sys.platform == "win32", "symlinks need privileges on Windows")
    def test_symlinks_are_recorded_by_target_and_not_followed(self):
        outside = Path(self.temporary.name) / "outside"
        outside.mkdir()
        (outside / "secret.go").write_text("package outside\n")
        os.symlink(outside, self.root / "linked")
        os.symlink("main.go", self.root / "alias.go")
        before = verdict.snapshot_checkout(self.root)
        self.assertEqual(before["entries"]["linked"], {"type": "symlink", "target": str(outside)})
        self.assertEqual(before["entries"]["alias.go"], {"type": "symlink", "target": "main.go"})
        self.assertFalse(any(path.startswith("linked/") for path in before["entries"]))
        (outside / "secret.go").write_text("package outside // changed\n")
        self.assertEqual(self.compare(before)["status"], "PASS")
        os.remove(self.root / "alias.go")
        os.symlink("pkg/a.go", self.root / "alias.go")
        self.assertEqual(self.compare(before)["status"], "FAIL")

    def test_manifests_do_not_record_the_absolute_checkout_path(self):
        manifest = verdict.snapshot_checkout(self.root)
        self.assertNotIn(str(self.root), json.dumps(manifest))

    def test_allowances_must_stay_inside_the_checkout(self):
        before = verdict.snapshot_checkout(self.root)
        for allowance in ("/etc/passwd", "../other", ""):
            with self.subTest(allowance=allowance), self.assertRaises(verdict.EvidenceError):
                verdict.compare_checkouts(before, before, [allowance])


class CampaignVerdictTests(unittest.TestCase):
    def run_verdict(self, cells, *records, pins=PINS):
        return verdict.campaign_verdict(plan(*cells), [(f"cell-{index}.json", value) for index, value in enumerate(records)], pins)

    def test_all_required_cells_passing_passes_and_reports_probe_totals(self):
        result = self.run_verdict([cell(), cell(mode="hybrid")], record(probes=probes()),
                                  record(probes=probes(fallbacks=3), mode="hybrid"))
        self.assertEqual(result["verdict"], "PASS")
        self.assertEqual(result["probes"]["ptah-current/default"], {
            "total": 24, "accepted": 20, "refused": 4, "expectedRefused": 4, "failed": 0,
            "fallbacks": 4, "fallbackRate": round(4 / 24, 4)})

    def test_not_applicable_counts_as_covered_with_a_reason(self):
        result = self.run_verdict([cell(), cell(host="windows-amd64")], record(),
                                  record("NOT_APPLICABLE", "cgo profile exists only on Linux", host="windows-amd64"))
        self.assertEqual(result["verdict"], "PASS")

    def test_a_failed_required_cell_fails_the_campaign(self):
        result = self.run_verdict([cell(), cell(mode="native")], record(), record("FAIL", "wrong range", mode="native"))
        self.assertEqual(result["verdict"], "FAIL")

    def test_missing_and_blocked_required_cells_block(self):
        missing = self.run_verdict([cell(), cell(mode="native")], record())
        self.assertEqual(missing["verdict"], "BLOCKED")
        self.assertEqual(missing["cells"][1]["status"], "MISSING")
        blocked = self.run_verdict([cell()], record("BLOCKED", "native oracle preparation failed"))
        self.assertEqual(blocked["verdict"], "BLOCKED")

    def test_failure_outranks_missing_evidence(self):
        result = self.run_verdict([cell(), cell(mode="native")], record("FAIL", "stale answer"))
        self.assertEqual(result["verdict"], "FAIL")

    def test_optional_cells_do_not_decide_the_verdict(self):
        optional = dict(cell(mode="native"), required=False)
        result = self.run_verdict([cell(), optional], record(), record("FAIL", "flaky host", mode="native"))
        self.assertEqual(result["verdict"], "PASS")
        self.assertEqual(result["cells"][1]["status"], "FAIL")

    def test_evidence_for_another_candidate_or_pin_is_stale(self):
        for revisions in (dict(CANDIDATE, candidate="d" * 40, corpus="c" * 40),
                          dict(CANDIDATE, corpus="e" * 40),
                          {key: value for key, value in CANDIDATE.items() if key != "backend"} | {"corpus": "c" * 40}):
            with self.subTest(revisions=revisions):
                result = self.run_verdict([cell()], record(revisions=revisions, probes=probes()))
                self.assertEqual(result["cells"][0]["status"], "STALE")
                self.assertEqual(result["verdict"], "BLOCKED")
                self.assertEqual(result["probes"], {})

    def test_fixture_hashes_in_the_plan_must_match(self):
        current = plan(cell())
        current["fixtures"] = {"ptah-current": {"manifest": "f" * 64}}
        stale = verdict.campaign_verdict(current, [("cell.json", record())], PINS)
        self.assertEqual(stale["cells"][0]["status"], "STALE")
        matching = record(revisions=dict(CANDIDATE, corpus="c" * 40, manifest="f" * 64))
        self.assertEqual(verdict.campaign_verdict(current, [("cell.json", matching)], PINS)["verdict"], "PASS")

    def test_evidence_recorded_before_the_plan_is_stale(self):
        result = self.run_verdict([cell()], record(recorded="2026-12-07T23:59:59Z"))
        self.assertEqual(result["cells"][0]["status"], "STALE")

    def test_a_pass_cannot_hide_failed_probes_or_unexpected_refusals(self):
        for counts, reason in ((probes(accepted=9, failed=1), "failed probes"),
                               (probes(accepted=9, refused=3), "unexpected refusals"),
                               (probes(total=2, accepted=0, refused=2, fallbacks=0), "no accepted probe")):
            with self.subTest(reason=reason):
                result = self.run_verdict([cell()], record(probes=counts))
                self.assertEqual(result["verdict"], "FAIL")
                self.assertIn(reason, result["cells"][0]["reasons"][0])

    def test_unplanned_evidence_is_reported_but_not_counted(self):
        result = self.run_verdict([cell()], record(), record("FAIL", "other scenario", scenario="999"))
        self.assertEqual(result["verdict"], "PASS")
        self.assertEqual(result["unplanned"], ["999/ptah-current/default/indexed/linux-amd64/navigation"])

    def test_invalid_evidence_is_rejected(self):
        cases = {
            "unknown status": record("SKIPPED", "not run"),
            "missing reason": record("BLOCKED"),
            "blank reason": record("NOT_APPLICABLE", "  "),
            "probe sum": record(probes=probes(total=13)),
            "negative probe": record(probes=probes(accepted=-1, total=1)),
            "fallbacks beyond accepted": record(probes=probes(fallbacks=11)),
            "unknown cell field": dict(record(), cell=dict(cell(), extra="x")),
            "no time zone": record(recorded="2026-12-08T01:00:00"),
        }
        for name, value in cases.items():
            with self.subTest(name), self.assertRaises(verdict.EvidenceError):
                self.run_verdict([cell()], value)

    def test_two_records_for_one_cell_are_rejected(self):
        with self.assertRaisesRegex(verdict.EvidenceError, "cell-0.json and cell-1.json"):
            self.run_verdict([cell()], record(), record())

    def test_plan_must_list_each_cell_once(self):
        with self.assertRaises(verdict.EvidenceError):
            verdict.campaign_verdict(plan(cell(), cell()), [], PINS)


class CatalogTests(unittest.TestCase):
    def setUp(self):
        self.catalog = verdict.native_catalog()

    def listed(self, *names, change=None):
        tools = []
        for name in names:
            tool = json.loads(json.dumps(self.catalog.get(name, {"name": name, "inputSchema": {"type": "object"}})))
            if name == change:
                tool["inputSchema"] = dict(tool.get("inputSchema", {}), additionalProperties=True)
            tools.append(tool)
        return {"tools": tools}

    def hybrid(self, index_available=False, settings=None):
        return sorted(verdict.expected_tools("hybrid", self.catalog, settings, index_available))

    def test_hybrid_defaults_come_from_the_go_source_and_the_captured_catalog(self):
        defaults = verdict.default_hybrid_tools()
        self.assertTrue(defaults)
        self.assertLessEqual(set(defaults), set(self.catalog))
        result = verdict.check_catalog(self.listed(*self.hybrid(True)), "hybrid", self.catalog, index_available=True)
        self.assertEqual(result["status"], "PASS")
        self.assertIn("goplsd_index_batch", result["tools"])

    def test_profile_settings_select_native_tools(self):
        settings = {"go_context": True, "go_search": False}
        names = self.hybrid(settings=settings)
        self.assertIn("go_context", names)
        self.assertNotIn("go_search", names)
        self.assertEqual(verdict.check_catalog(self.listed(*names), "hybrid", self.catalog, settings)["status"], "PASS")
        with self.assertRaises(verdict.EvidenceError):
            verdict.expected_tools("hybrid", self.catalog, {"go_unaudited": True})

    def test_missing_unexpected_and_drifted_tools_fail(self):
        names = self.hybrid()
        cases = {
            "missing": self.listed(*names[1:]),
            "unexpected": self.listed(*names, "go_context"),
            "schema differs from the captured catalog": self.listed(*names, change="go_search"),
            "duplicate": self.listed(*names, names[0]),
        }
        for problem, observed in cases.items():
            with self.subTest(problem=problem):
                result = verdict.check_catalog(observed, "hybrid", self.catalog)
                self.assertEqual(result["status"], "FAIL")
                self.assertIn(problem, [entry["problem"] for entry in result["problems"]])

    def test_indexed_mode_lists_exactly_the_index_tools(self):
        self.assertEqual(verdict.check_catalog(self.listed(*verdict.INDEXED_TOOLS), "indexed", self.catalog)["status"], "PASS")
        self.assertEqual(verdict.check_catalog(self.listed("goplsd_index_definition"), "indexed", self.catalog)["status"], "FAIL")

    def test_native_mode_keeps_captured_names_and_schemas(self):
        self.assertEqual(verdict.check_catalog(self.listed("go_workspace", "go_search"), "native", self.catalog)["status"], "PASS")
        for observed, problem in ((self.listed("go_workspace", "goplsd_definition"), "goplsd tool in the native catalog"),
                                  (self.listed("go_workspace", "go_unaudited"), "outside the captured catalog"),
                                  (self.listed("go_workspace", change="go_workspace"), "schema differs from the captured catalog"),
                                  ({"tools": []}, "empty catalog")):
            with self.subTest(problem=problem):
                result = verdict.check_catalog(observed, "native", self.catalog)
                self.assertIn(problem, [entry["problem"] for entry in result["problems"]])
        exact = verdict.check_catalog(self.listed("go_workspace"), "native", self.catalog, expected_names=["go_workspace", "go_search"])
        self.assertEqual(exact["problems"], [{"problem": "missing", "tools": ["go_search"]}])

    def test_malformed_catalogs_are_invalid(self):
        for observed in ({}, {"tools": [{"inputSchema": {}}]}, []):
            with self.subTest(observed=observed), self.assertRaises(verdict.EvidenceError):
                verdict.check_catalog(observed, "native", self.catalog)


ANCHOR_DIRECTORY = Path(__file__).resolve().parent.parent / "research/qualification/acceptance-anchors"


class AnchorTests(unittest.TestCase):
    def anchors(self, name):
        return json.loads((ANCHOR_DIRECTORY / f"{name}.json").read_text())

    def test_frozen_anchor_sets_are_well_formed(self):
        files = sorted(ANCHOR_DIRECTORY.glob("*.json"))
        self.assertTrue(files)
        for path in files:
            with self.subTest(path.name):
                anchors = json.loads(path.read_text())
                self.assertEqual(anchors["corpus"], path.stem)
                result = verdict.check_anchors(anchors)
                self.assertEqual(result["problems"], [])

    def test_anchor_sets_resolve_in_prepared_sources(self):
        # Prepared trees are large and live outside the repository. Point
        # GOPLSD_ACCEPTANCE_SOURCES at a directory of <corpus>/repository.
        prepared = os.environ.get("GOPLSD_ACCEPTANCE_SOURCES")
        if not prepared:
            self.skipTest("GOPLSD_ACCEPTANCE_SOURCES is not set")
        for path in sorted(ANCHOR_DIRECTORY.glob("*.json")):
            source = Path(prepared) / path.stem / "repository"
            if not source.is_dir():
                continue
            with self.subTest(path.name):
                self.assertEqual(verdict.check_anchors(json.loads(path.read_text()), source)["problems"], [])

    def test_weak_anchor_sets_are_rejected(self):
        anchors = self.anchors("ptah-current")
        cases = {
            "positive anchors": dict(anchors, queries=anchors["queries"][:11]),
            "packages": dict(anchors, queries=[dict(query, file="core/annotation/encode.go") for query in anchors["queries"]]),
            "unique id": dict(anchors, queries=anchors["queries"] + anchors["queries"][:1]),
            "token must occur once": dict(anchors, queries=[dict(anchors["queries"][0], token="e")] + anchors["queries"][1:]),
            "relative file": dict(anchors, queries=[dict(anchors["queries"][0], file="../escape.go")] + anchors["queries"][1:]),
            "operations": dict(anchors, queries=[dict(anchors["queries"][0], operations=["hover"])] + anchors["queries"][1:]),
            "boundary probe": dict(anchors, boundaryProbes=[dict(anchors["boundaryProbes"][0], expect="answered")]),
        }
        for problem, value in cases.items():
            with self.subTest(problem):
                result = verdict.check_anchors(value)
                self.assertEqual(result["status"], "FAIL")
                self.assertTrue(any(problem in entry for entry in result["problems"]), result["problems"])
        for broken in (dict(anchors, revision="main"), dict(anchors, format=2)):
            with self.assertRaises(verdict.EvidenceError):
                verdict.check_anchors(broken)

    def test_source_resolution_checks_revision_and_uniqueness(self):
        with tempfile.TemporaryDirectory() as temporary:
            source = Path(temporary)
            env = dict(os.environ, GIT_AUTHOR_NAME="test", GIT_AUTHOR_EMAIL="test@example.test",
                       GIT_COMMITTER_NAME="test", GIT_COMMITTER_EMAIL="test@example.test")
            (source / "pkg").mkdir()
            (source / "pkg/a.go").write_text("package pkg\n\nfunc Value() int { return 1 }\nfunc Value2() int { return Value() }\n")
            for command in (["init", "-q"], ["add", "."], ["commit", "-q", "-m", "fixture"]):
                verdict.subprocess.run(["git", "-C", str(source), *command], check=True, env=env)
            head = verdict.subprocess.run(["git", "-C", str(source), "rev-parse", "HEAD"], check=True,
                                          capture_output=True, text=True).stdout.strip()
            query = {"file": "pkg/a.go", "token": "Value", "operations": ["definition"], "includeDeclaration": True}
            anchors = {"format": 1, "corpus": "fixture", "revision": head, "queries": [
                dict(query, id="unique", anchor="return Value()"),
                dict(query, id="repeated", anchor="func Value"),
                dict(query, id="missing", anchor="return Value()", file="pkg/missing.go")]}
            problems = verdict.check_anchors(anchors, source)["problems"]
            self.assertIn("repeated: anchor occurs 2 times", problems)
            self.assertIn("missing: file is missing in the source tree", problems)
            self.assertFalse(any(problem.startswith("unique:") for problem in problems))
            self.assertNotIn("source tree is not at the anchored revision", problems)
            self.assertIn("source tree is not at the anchored revision",
                          verdict.check_anchors(dict(anchors, revision="0" * 40), source)["problems"])


class CommandTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.directory = Path(self.temporary.name)

    def tearDown(self):
        self.temporary.cleanup()

    def write(self, name, value):
        path = self.directory / name
        path.write_text(json.dumps(value))
        return str(path)

    def main(self, *args):
        output, errors = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
            code = verdict.main(list(args))
        return code, output.getvalue(), errors.getvalue()

    def test_verdict_exit_codes_follow_the_campaign_result(self):
        sources = self.write("sources.json", {"format": 1, "corpora": [{"id": "ptah-current", "revision": "c" * 40}]})
        plan_path = self.write("plan.json", plan(cell(), cell(mode="native")))
        passing = self.write("pass.json", record())
        native = self.write("native.json", record(mode="native"))
        failing = self.write("fail.json", record("FAIL", "wrong range", mode="native"))
        cases = (([passing, native], verdict.EXIT_PASS, "PASS"), ([passing, failing], verdict.EXIT_FAIL, "FAIL"),
                 ([passing], verdict.EXIT_BLOCKED, "BLOCKED"))
        for evidence, code, expected in cases:
            with self.subTest(expected=expected):
                result = self.main("verdict", "--plan", plan_path, "--sources", sources, *evidence)
                self.assertEqual(result[0], code)
                self.assertEqual(json.loads(result[1])["verdict"], expected)

    def test_invalid_input_exits_with_a_distinct_code(self):
        plan_path = self.write("plan.json", plan())
        broken = self.write("broken.json", record("PASSED"))
        code, _, errors = self.main("verdict", "--plan", plan_path, broken)
        self.assertEqual(code, verdict.EXIT_INVALID)
        self.assertIn("broken.json", errors)

    def test_catalog_check_reads_profile_settings(self):
        catalog = verdict.native_catalog()
        names = sorted(verdict.expected_tools("hybrid", catalog, {"go_context": True}))
        observed = self.write("tools.json", {"tools": [catalog.get(name, {"name": name}) for name in names]})
        settings = self.write("settings.json", {"go_context": True})
        self.assertEqual(self.main("catalog-check", observed, "--mode", "hybrid", "--mcp-tools", settings)[0], verdict.EXIT_PASS)
        self.assertEqual(self.main("catalog-check", observed, "--mode", "hybrid")[0], verdict.EXIT_FAIL)
        invalid = self.write("invalid.json", {"go_context": "yes"})
        self.assertEqual(self.main("catalog-check", observed, "--mode", "hybrid", "--mcp-tools", invalid)[0], verdict.EXIT_INVALID)

    def test_checkout_commands_round_trip(self):
        checkout = self.directory / "checkout"
        checkout.mkdir()
        (checkout / "main.go").write_text("package main\n")
        before = str(self.directory / "before.json")
        self.assertEqual(self.main("checkout-snapshot", str(checkout), "--output", before)[0], verdict.EXIT_PASS)
        (checkout / "main.go").write_text("package main // edit\n")
        after = str(self.directory / "after.json")
        self.main("checkout-snapshot", str(checkout), "--output", after)
        self.assertEqual(self.main("checkout-compare", before, after)[0], verdict.EXIT_FAIL)
        self.assertEqual(self.main("checkout-compare", before, after, "--allow", "main.go")[0], verdict.EXIT_PASS)


if __name__ == "__main__":
    unittest.main()
