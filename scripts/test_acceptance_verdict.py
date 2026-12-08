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
