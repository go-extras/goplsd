"""Discriminating checks for the saved-edit schedule and its paired verdict."""

import copy
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

import scale
import scale_steady_mix as mix
import scale_steady_mix_report as report
import steady_edits as edits
from test_scale_steady_mix_report import REVISION, observation, prepare


def answers(plan):
    result = {}
    for state in edits.STATES:
        values = {key: edits.digest("clean") for key in edits.probes(plan, state)}
        if "selectionRange" in values:
            values["selectionRange"] = edits.digest(state)
        if "hover" in values:
            values["hover"] = edits.digest("before" if state in ("base", "body") else "after")
        if state == "syntax":
            values["diagnostic:" + plan["file"]] = edits.digest("syntax")
        result[state] = values
    return result


def samples(plan, expected, count):
    result = []
    for state in edits.STATES:
        names = edits.probes(plan, state)
        result.append(dict(state=state, sourceSHA256=plan["sha256"]["api" if state == "repair" else state],
                           probes=names, answers=dict(expected[state]), siblingHovers=[expected["base"]["hover"]] * (count - 1),
                           receivedMs=list(range(1, len(names) + 1)), firstCorrectMs=len(names)))
    return result


class EditTests(unittest.TestCase):
    def test_pins_match_the_existing_patch_recipes(self):
        for corpus, size in (("small", 2), ("ptah", 8), ("x-tools", 35)):
            plan = edits.recipe(corpus)
            fixture = mix.qualification_manifest(corpus).get("corpus") or scale.read_manifest(
                mix.oracle.BASE_MANIFEST)["corpora"][corpus]
            self.assertEqual(len(edits.diagnostic_files(plan, "api")), size)
            self.assertEqual(edits.diagnostic_files(plan, "body"), [plan["file"]])
            self.assertEqual(plan["reverseDependents"], sorted(set(plan["reverseDependents"])))
            for state in ("body", "api"):
                self.assertEqual({m["file"] for m in fixture["variants"][state]}, {plan["file"]})
            self.assertEqual(len(set(plan["sha256"].values())), 4)
            self.assertIn(plan["caller"]["file"], plan["reverseDependents"])

    def test_apply_each_patch_to_the_original_and_repair_to_the_api(self):
        plan = edits.recipe("small")
        with tempfile.TemporaryDirectory() as tmp, patch.object(mix.oracle, "MANIFEST", mix.oracle.BASE_MANIFEST):
            root = Path(tmp).resolve()
            original = mix.oracle.query_fixture("small")["files"][plan["file"]]
            file = root / plan["file"]
            file.parent.mkdir()
            file.write_bytes(original.encode())
            data = edits.variants(root, "small", plan)
            self.assertIn(b"Value() + 1", data["body"])
            self.assertNotIn(b"Value() + 1", data["api"])
            self.assertIn(b"int64(", data["api"])
            self.assertNotEqual(data["syntax"], data["api"])
            self.assertEqual(data["repair"], data["api"])
            self.assertEqual(file.read_bytes(), data["base"])
            for raw in (data["base"] + b"\n", data["body"], data["base"] * 2):
                file.write_bytes(raw)
                with self.assertRaises(ValueError):
                    edits.variants(root, "small", plan)

    def test_require_the_whole_reverse_closure_and_an_active_file_per_package(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            plan = edits.recipe("small")
            module = plan["module"]

            def package(folder, filename, *imports):
                return {"Dir": str(root / folder), "GoFiles": [filename], "Imports": list(imports),
                        "Module": {"Path": module}}

            packages = {module + "/api": package("api", "lookup.go", "outside"),
                        module + "/client": package("client", "client.go", module + "/api"),
                        module + "/other": package("other", "lookup.go", "outside"),
                        "outside": {"DepOnly": True}}
            edits.check_closure(plan, root, packages)
            packages[module + "/top"] = package("top", "main.go", module + "/client")
            with self.assertRaisesRegex(ValueError, "exact reverse"):
                edits.check_closure(plan, root, packages)
            plan["reverseDependents"].append("top/main.go")
            edits.check_closure(plan, root, packages)
            for extra in ("client/client.go", "other/lookup.go"):
                with self.assertRaisesRegex(ValueError, "exact reverse"):
                    edits.check_closure(dict(plan, reverseDependents=plan["reverseDependents"] + [extra]), root, packages)
            packages[module + "/top"]["GoFiles"] = ["different.go"]
            with self.assertRaisesRegex(ValueError, "not selected"):
                edits.check_closure(plan, root, packages)

    def test_the_oracle_must_distinguish_the_transitions(self):
        plan = edits.recipe("small")
        expected = answers(plan)
        edits.check_answers(plan, expected)
        bad = "diagnostic:" + plan["file"]
        for state, previous, key in (("body", "base", "selectionRange"), ("body", "api", "hover"),
                                     ("api", "base", "hover"), ("syntax", "api", bad), ("repair", "syntax", bad)):
            changed = copy.deepcopy(expected)
            changed[state][key] = expected[previous][key]
            with self.subTest(state=state), self.assertRaises(ValueError):
                edits.check_answers(plan, changed)

    def test_missing_diagnostic_data_or_an_unrelated_error_cannot_prove_syntax_failure(self):
        session = Mock()
        for result in (None, {}, {"kind": "unchanged", "items": []},
                       {"kind": "full", "items": [{"source": "compiler", "severity": 1}]}):
            session.peer.call.return_value = result
            with self.assertRaises(ValueError):
                edits.collect(session, {"diagnostic:api/lookup.go": ("diagnostic", {})}, "syntax", 0)

    def test_a_missing_probe_stale_reply_or_cross_worktree_change_blocks_comparison(self):
        plan = edits.recipe("ptah")
        expected = answers(plan)
        rows = samples(plan, expected, 10)
        edits.check_samples(plan, expected, rows, 10)
        for key, value in (("probes", rows[2]["probes"][::-1]), ("answers", expected["body"]),
                           ("sourceSHA256", plan["sha256"]["base"]), ("receivedMs", [1]),
                           ("firstCorrectMs", 2), ("siblingHovers", rows[2]["siblingHovers"][1:]),
                           ("siblingHovers", [expected["api"]["hover"]] * 9),
                           ("receivedMs", [float("nan")] * len(rows[2]["probes"]))):
            changed = copy.deepcopy(rows)
            changed[2][key] = value
            with self.subTest(key=key), self.assertRaises(ValueError):
                edits.check_samples(plan, expected, changed, 10)
        with self.assertRaisesRegex(ValueError, "sequence"):
            edits.check_samples(plan, expected, rows[:-1], 10)

    def test_compare_diagnostics_and_closure_results_at_separate_budgets(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            frozen, _ = prepare(directory)
            path = directory / "expectations.json"
            expected = scale.read_manifest(path)
            plan = edits.recipe("ptah")
            expected["editAnswers"] = answers(plan)
            scale.dump(path, expected)
            templates = {arm: observation(arm, frozen, scale.digest(path), 0) for arm in mix.ARMS}
            paths = [directory / f"{index}.json" for index in range(10)]
            for data in templates.values():
                for key in ("ledger", "mix", "mixWallMs", "mixCPUSeconds", "loadAtMix", "loadAfterMix", "steadyMemoryBytes"):
                    del data[key]
                data["sampledResources"].pop("memorySamplesBytes")
            for index, arm in enumerate((mix.ARMS + mix.ARMS[::-1]) * 2 + mix.ARMS):
                states = samples(plan, expected["editAnswers"], 10)
                if arm == mix.ENGINE:
                    states[3]["receivedMs"][0] = 1.2
                    states[2]["firstCorrectMs"] = states[2]["receivedMs"][-1] = 11
                row = dict(templates[arm], loadAtEdits=[1, 2, 3], loadAfterEdits=[4, 5, 6], editCPUSeconds=2,
                           startedAt=f"2026-01-01T{index+1:02}:00:00Z", finishedAt=f"2026-01-01T{index+1:02}:01:00Z",
                           edits=states)
                scale.dump(paths[index], row)
            with self.assertRaisesRegex(ValueError, "edit scenario"):
                report.compare(directory, paths, REVISION)
            verdict = report.compare(directory, paths, REVISION, edits=True)
            self.assertEqual(len(verdict["gates"]), 7)
            self.assertEqual(verdict["observations"][1]["engineWorkDelta"]["SharedBinds"], 17)
            self.assertEqual({k for k, v in verdict["gates"].items() if v["status"] == "FAIL"},
                             {"syntax.diagnosticsMs", "api.firstCorrectMs"})
            self.assertEqual(verdict["status"], "FAIL")
            row["edits"][3]["answers"].pop("diagnostic:" + plan["reverseDependents"][-1])
            scale.dump(paths[-1], row)
            with self.assertRaisesRegex(ValueError, "wrong edit answers"):
                report.compare(directory, paths, REVISION, edits=True)
