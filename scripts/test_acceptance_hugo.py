"""Regressions for the Hugo deployment and embedded-asset driver."""

from contextlib import redirect_stderr
from datetime import datetime, timedelta, timezone
import io
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest

import acceptance_hugo as hugo


def span(path, line, root="checkout"):
    return [root, path, line, 5, line, 21]


def answers(name):
    return {hugo.DEPLOY_QUERY: {"definition": [span(hugo.DEPLOY_FILES[name], 26)],
                                "references": [span("commands/commands.go", 60)]},
            hugo.WASM_QUERY: {"definition": [span(f"{hugo.WARPC_DIR}/warpc.go", 68)]}}


def observed(wrong=None):
    return {name: {"oracle": answers(name), "product": answers("default" if name == wrong else name)}
            for name in hugo.PROFILES}


def counters(**values):
    return dict({"storeHits": 0, "storeMisses": 0, "storeErrors": 0, "typeChecks": 10}, **values)


class CatalogTests(unittest.TestCase):
    def test_the_pinned_catalogs_hold_both_profiles(self):
        found = hugo.check_catalog()
        self.assertEqual(set(found), set(hugo.PROFILES))
        self.assertEqual(found["deploy"]["tags"], ["withdeploy"])
        self.assertEqual(found["default"]["embedFiles"][hugo.WARPC], hugo.EMBEDDED)

    def test_the_control_asset_is_not_embedded(self):
        self.assertNotIn(Path(hugo.CONTROL_ASSET).relative_to(hugo.WARPC_DIR).as_posix(), hugo.EMBEDDED)
        self.assertIn(Path(hugo.ASSET).relative_to(hugo.WARPC_DIR).as_posix(), hugo.EMBEDDED)

    def test_files_that_tests_embed_are_selected(self):
        with tempfile.TemporaryDirectory() as directory:
            package = Path(directory)
            for name in ("wasm/webp.wasm", "wasm/greet.wasm", "js/greet.js", "warpc.go", "gen/go.mod", "gen/x.c"):
                (package / name).parent.mkdir(parents=True, exist_ok=True)
                (package / name).write_text("x")
            self.assertEqual(hugo.unselected_files(package, {"wasm/webp.wasm", "wasm/greet.wasm"}), ["js/greet.js"])


class ImplementationTests(unittest.TestCase):
    def recipes(self):
        return {name: hugo.expected_recipe(name) for name in hugo.PROFILES}

    def test_each_profile_resolves_its_own_deploy_file(self):
        self.assertEqual(hugo.implementations_verdict(observed(), self.recipes()), ("PASS", None))
        self.assertEqual(hugo.implementations_verdict(observed(wrong="deploy"), self.recipes())[0], "FAIL")

    def test_a_wrong_oracle_or_a_missing_profile_blocks(self):
        rows = observed()
        rows["deploy"]["oracle"] = answers("default")
        self.assertEqual(hugo.implementations_verdict(rows, self.recipes())[0], "BLOCKED")
        rows = observed()
        del rows["default"]
        self.assertEqual(hugo.implementations_verdict(rows, self.recipes())[0], "BLOCKED")


class AssetTests(unittest.TestCase):
    def test_a_selected_asset_change_needs_a_rebuild(self):
        self.assertEqual(hugo.rebuild_verdict(counters(), counters(typeChecks=11), required=True), ("PASS", None))
        self.assertEqual(hugo.rebuild_verdict(counters(), counters(), required=True)[0], "FAIL")

    def test_an_unselected_asset_change_rebuilds_nothing(self):
        self.assertEqual(hugo.rebuild_verdict(counters(), counters(), required=False), ("PASS", None))
        self.assertEqual(hugo.rebuild_verdict(counters(), counters(typeChecks=12), required=False)[0], "FAIL")

    def test_only_changed_index_counters_are_recorded(self):
        self.assertEqual(hugo.difference({"a": 1, "b": 2}, {"a": 1, "b": 5, "c": 1}), {"b": 3, "c": 1})

    def test_store_errors_fail_and_missing_counters_block(self):
        self.assertEqual(hugo.rebuild_verdict(counters(), counters(storeErrors=1, typeChecks=11), required=True)[0],
                         "FAIL")
        self.assertEqual(hugo.rebuild_verdict(None, counters(), required=True)[0], "BLOCKED")

    def test_the_changed_byte_is_restorable(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "a.wasm"
            path.write_bytes(b"\x00asm\x01")
            original = hugo.changed_byte(path)
            self.assertEqual(original, b"\x00asm\x01")
            self.assertEqual(path.read_bytes(), b"\x00asm\xfe")
            path.write_bytes(original)
            hugo.changed_byte(path, hugo.BETWEEN_LIFETIMES_BYTE)
            self.assertEqual(path.read_bytes(), b"\x00as\x92\x01")
            path.write_text("")
            with self.assertRaises(hugo.Blocked):
                hugo.changed_byte(path)

    def test_the_moved_asset_comes_back(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            path = root / hugo.ASSET
            path.parent.mkdir(parents=True)
            path.write_bytes(b"webp")
            with self.assertRaises(RuntimeError):
                with hugo.moved_asset(root):
                    self.assertFalse(path.exists())
                    raise RuntimeError("interrupted")
            self.assertEqual(path.read_bytes(), b"webp")

    def test_missing_asset_diagnostics_are_judged_with_their_restore(self):
        states = {"missing": {"marker": True}}
        rows = {"missing": {"marker": True}, "restored": {"marker": False}}
        self.assertEqual(hugo.diagnostics_verdict(rows, states, marker_key="missing", unaffected=()), ("PASS", None))
        self.assertEqual(hugo.diagnostics_verdict(dict(rows, restored={"marker": True}), states, marker_key="missing",
                                                  unaffected=())[0], "FAIL")
        self.assertEqual(hugo.diagnostics_verdict(rows, {"missing": {"marker": False}}, marker_key="missing",
                                                  unaffected=())[0], "BLOCKED")


class NestedModuleTests(unittest.TestCase):
    def test_only_the_contract_refusal_passes(self):
        refused = {"outcome": "REFUSED", "errorCode": "workspace_load_failed", "goFiles": 0}
        self.assertEqual(hugo.nested_verdict(refused), ("PASS", None))
        # The docs module has a go.mod, so it is not a non-Go root (contracts.md, #410).
        self.assertEqual(hugo.nested_verdict(dict(refused, errorCode="unavailable_root"))[0], "FAIL")
        self.assertEqual(hugo.nested_verdict(dict(refused, errorCode="not_ready"))[0], "FAIL")
        self.assertEqual(hugo.nested_verdict(dict(refused, errorCode="internal"))[0], "FAIL")
        self.assertEqual(hugo.nested_verdict({"outcome": "ACCEPTED", "errorCode": None, "goFiles": 0})[0], "FAIL")
        self.assertEqual(hugo.nested_verdict(dict(refused, goFiles=2))[0], "BLOCKED")
        self.assertEqual(hugo.nested_verdict(None)[0], "BLOCKED")


class RegistrationTests(unittest.TestCase):
    def test_both_profiles_turn_the_workspace_off(self):
        def spec(name):
            return {"target": hugo.TARGET, "tags": hugo.TAGS[name], "indexTests": True, "cgo": False,
                    "moduleMode": "readonly", "directoryFilters": ["-", "+commands", "+" + name]}

        story = hugo.Story.__new__(hugo.Story)
        story.args, story.repository = SimpleNamespace(go=Path("/sdk/bin/go")), Path("/repo")
        story.bound = {name: SimpleNamespace(spec=spec(name), cache=Path("/cache")) for name in hugo.PROFILES}
        registered = story.registration()
        self.assertEqual(registered["defaultProfile"], "default")
        self.assertEqual({row["gowork"] for row in registered["profiles"].values()}, {"off"})
        self.assertEqual(registered["profiles"]["deploy"]["tags"], ["withdeploy"])
        self.assertEqual(registered["directoryFilters"], [])
        self.assertEqual(registered["profiles"]["deploy"]["settings"]["directoryFilters"],
                         ["-", "+commands", "+deploy"])

    def test_only_an_anchor_package_selection_is_accepted(self):
        def spec(filters, patterns):
            return {"directoryFilters": filters, "original": {"patterns": patterns}}

        self.assertTrue(hugo.anchored(spec(["-", "+commands", "+deploy"], ["./commands/...", "./deploy/..."])))
        self.assertFalse(hugo.anchored(spec([], ["./..."])))
        self.assertFalse(hugo.anchored(spec(["-", "+commands"], ["./..."])))
        self.assertFalse(hugo.anchored(spec(["-", "+../x"], ["./../x/..."])))


class PerformanceTests(unittest.TestCase):
    def test_both_profiles_and_the_recovery_are_budgeted(self):
        metrics = {"firstCorrectAnswerMs": 90, "warmDefinitionP95Ms": 5, "warmReferencesP95Ms": 6,
                   "peakSampledMemoryBytes": 900}
        rows = {name: {"metrics": dict(metrics)} for name in hugo.PROFILES}
        measured, missing = hugo.worst_metrics(rows, {})
        self.assertEqual(missing, ["intentionalFailure.recoveryMs"])
        values = hugo.calibrated_values({"navigation": rows, "recovery": {"intentionalFailure": {"recoveryMs": 4}}})
        self.assertEqual(set(values), set(hugo.BUDGET_METRICS))
        budget = {"format": 1, "candidateSHA256": "c",
                  "frozenAt": (datetime.now(timezone.utc) - timedelta(hours=1)).isoformat(),
                  "max": {key: value * 2 for key, value in values.items()}}
        self.assertEqual(hugo.performance_verdict(values, budget, "c", datetime.now(timezone.utc)), ("PASS", None))
        self.assertEqual(hugo.performance_verdict(values, None, "c", datetime.now(timezone.utc))[0], "BLOCKED")


class ReductionTests(unittest.TestCase):
    def test_every_cell_decides_some_criterion_and_no_evidence_blocks(self):
        decided = {cell for cells in hugo.CRITERIA.values() for cell in cells}
        self.assertEqual(decided, set(hugo.CELLS))
        self.assertEqual(hugo.reduce_cells({})[0], "BLOCKED")
        cells = {name: {"status": "PASS", "evidence": {"x": 1}} for name in hugo.CELLS}
        self.assertEqual(hugo.reduce_cells(cells)[0], "PASS")
        cells["controlAsset"] = {"status": "FAIL", "reason": "rebuilt"}
        status, criteria = hugo.reduce_cells(cells)
        self.assertEqual(status, "FAIL")
        self.assertEqual(criteria["embeddedFreshness"]["failed"], ["controlAsset"])


class ParsingTests(unittest.TestCase):
    def test_a_candidate_run_needs_a_log_directory(self):
        common = ["--prepared", "/prepared", "--scope", "/s.json", "--oracle", "/o.json", "--broker", sys.executable,
                  "--backend", sys.executable, "--backend-manifest", "/m.json", "--output", "/out.json"]
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            hugo.parse_args(common)
        self.assertEqual(hugo.parse_args([*common, "--log-dir", "/logs"]).log_dir, Path("/logs"))


if __name__ == "__main__":
    unittest.main()
