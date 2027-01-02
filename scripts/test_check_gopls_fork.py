import copy
import json
from pathlib import Path
import tempfile
import unittest

import check_gopls_fork as fork

TOOLS_REQUIREMENT = "v0.53.1-0.20261204192905-8cc1ff0a71e0"
GOPLS_TAG = "v0.25.0-goplsd.1"
TOOLS_TAG = "v0.53.1-goplsd.1"
COMMIT = "75f4e2f9ac3cc80268ea073b17973cea9259caf2"


class RenovateTests(unittest.TestCase):
    def test_requirements_and_replacements_stay_together(self):
        config = json.loads((fork.ROOT / "renovate.json").read_text(encoding="utf-8"))
        # Renovate extracts a separate dependency for the right side of each replace.
        pair = {fork.TOOLS, fork.UPSTREAM, fork.FORK_ROOT, fork.FORK}
        rules = [rule for rule in config["packageRules"]
                 if fork.FORK_ROOT in rule.get("matchPackageNames", [])]
        self.assertEqual(len(rules), 1)
        rule = rules[0]
        self.assertEqual(rule["matchManagers"], ["gomod"])
        self.assertNotIn("matchDepTypes", rule)
        self.assertIs(rule["enabled"], False)
        self.assertEqual(set(rule["matchPackageNames"]), pair)


class CheckTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.gopls_mod = Path(self.directory.name) / "gopls.mod"
        self.gopls_mod.write_text(f"module golang.org/x/tools/gopls\n\nrequire (\n\tgolang.org/x/tools {TOOLS_REQUIREMENT}\n)\n", encoding="utf-8")
        self.root_mod = Path(self.directory.name) / "tools.mod"
        self.root_mod.write_text("module golang.org/x/tools\n", encoding="utf-8")
        self.module = {
            "Require": [{"Path": fork.UPSTREAM, "Version": "v0.25.0"}, {"Path": fork.TOOLS, "Version": TOOLS_REQUIREMENT}],
            "Replace": [
                {"Old": {"Path": "golang.org/x/tools/gopls"}, "New": {"Path": fork.FORK, "Version": GOPLS_TAG}},
                {"Old": {"Path": "golang.org/x/tools"}, "New": {"Path": fork.FORK_ROOT, "Version": TOOLS_TAG}},
            ],
        }
        self.downloads = {
            f"{fork.FORK}@{GOPLS_TAG}": {"GoMod": str(self.gopls_mod),
                                         "Origin": {"URL": fork.FORK_URL, "Subdir": "gopls", "Ref": "refs/tags/gopls/" + GOPLS_TAG, "Hash": COMMIT}},
            f"{fork.FORK_ROOT}@{TOOLS_TAG}": {"GoMod": str(self.root_mod), "GoModSum": "h1:tools",
                                              "Origin": {"URL": fork.FORK_URL, "Ref": "refs/tags/" + TOOLS_TAG, "Hash": COMMIT}},
            f"golang.org/x/tools@{TOOLS_REQUIREMENT}": {"GoModSum": "h1:tools"},
        }

    def download(self, target):
        self.assertIn(target, self.downloads)
        return self.downloads[target]

    def test_accepts_fork_tags_of_one_commit(self):
        self.assertEqual(fork.check(self.module, self.download), [])

    def test_cannot_shadow_or_skip_either_replacement(self):
        for index in range(2):
            scoped = copy.deepcopy(self.module)
            scoped["Replace"][index]["Old"]["Version"] = "v0.1.0"
            shadow = copy.deepcopy(scoped["Replace"][index])
            shadow["Old"]["Version"] = self.module["Require"][index]["Version"]
            shadow["New"] = {"Path": "../other"}
            for rows in (scoped["Replace"], [shadow, *self.module["Replace"]],
                         [*self.module["Replace"], shadow], self.module["Replace"] * 2):
                with self.subTest(index=index, rows=rows):
                    self.assertTrue(fork.check(dict(self.module, Replace=rows), self.download))

    def test_refuses_wrong_pins_and_sources(self):
        def replace(index, new):
            module = copy.deepcopy(self.module)
            module["Replace"][index]["New"] = new
            return module

        cases = {
            "local fork directory": replace(0, {"Path": "../golang-tools/gopls"}),
            "untagged fork version": replace(0, {"Path": fork.FORK, "Version": "v0.25.1-0.20261212000000-8f9b7ef84fa1"}),
            "upstream tools": replace(1, {"Path": "golang.org/x/tools", "Version": TOOLS_REQUIREMENT}),
            "local tools directory": replace(1, {"Path": "../golang-tools"}),
            "extra replacement": dict(self.module, Replace=self.module["Replace"] + [{"Old": {"Path": "example.com/m"}, "New": {"Path": "../m"}}]),
            "old gopls requirement": dict(self.module, Require=[{"Path": fork.UPSTREAM, "Version": "v0.24.0"},
                                                                self.module["Require"][1]]),
            "earlier tools release": dict(self.module, Require=[self.module["Require"][0],
                                                                {"Path": fork.TOOLS, "Version": "v0.53.0"}]),
            "mismatched release numbers": replace(1, {"Path": fork.FORK_ROOT, "Version": "v0.53.1-goplsd.2"}),
            "no gopls requirement": dict(self.module, Require=[]),
        }
        for name, module in cases.items():
            with self.subTest(name):
                self.assertNotEqual(fork.check(module, self.download), [])

    def test_missing_origin_or_module_hash_cannot_prove_equality(self):
        for key in ("Hash", "GoModSum"):
            with self.subTest(key=key):
                downloads = copy.deepcopy(self.downloads)
                for info in downloads.values():
                    info.get("Origin", {}).pop(key, None)
                    info.pop(key, None)
                self.assertNotEqual(fork.check(self.module, downloads.__getitem__), [])

    def test_refuses_a_module_from_elsewhere(self):
        for target, info in self.downloads.items():
            if "Origin" not in info:
                continue
            with self.subTest(target):
                saved = copy.deepcopy(info)
                info["Origin"]["URL"] = "https://github.com/someone/tools"
                self.assertNotEqual(fork.check(self.module, self.download), [])
                self.downloads[target] = saved

    def test_refuses_tags_of_different_commits(self):
        self.downloads[f"{fork.FORK_ROOT}@{TOOLS_TAG}"]["Origin"]["Hash"] = "0" * 40
        self.assertEqual(fork.check(self.module, self.download), [
            f"{fork.FORK_ROOT}@{TOOLS_TAG} and {fork.FORK}@{GOPLS_TAG} are tags of different commits",
        ])

    def test_refuses_tools_whose_requirements_differ_from_the_gopls_requirement(self):
        self.downloads[f"golang.org/x/tools@{TOOLS_REQUIREMENT}"]["GoModSum"] = "h1:other"
        self.assertEqual(fork.check(self.module, self.download), [
            f"the fork's root go.mod differs from that of golang.org/x/tools {TOOLS_REQUIREMENT}, which the gopls module requires",
        ])


if __name__ == "__main__":
    unittest.main()
