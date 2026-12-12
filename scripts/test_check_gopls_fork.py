import copy
from pathlib import Path
import tempfile
import unittest

import check_gopls_fork as fork

TOOLS_REQUIREMENT = "v0.51.1-0.20261014163302-24a65270771e"
GOPLS_TAG = "v0.24.0-goplsd.5"
TOOLS_TAG = "v0.51.1-goplsd.5"
COMMIT = "75f4e2f9ac3cc80268ea073b17973cea9259caf2"


class CheckTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.gopls_mod = Path(self.directory.name) / "gopls.mod"
        self.gopls_mod.write_text(f"module golang.org/x/tools/gopls\n\nrequire (\n\tgolang.org/x/tools {TOOLS_REQUIREMENT}\n)\n", encoding="utf-8")
        self.root_mod = Path(self.directory.name) / "tools.mod"
        self.root_mod.write_text("module golang.org/x/tools\n", encoding="utf-8")
        self.module = {
            "Require": [{"Path": "golang.org/x/tools/gopls", "Version": "v0.24.0"}],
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

    def test_refuses_wrong_pins_and_sources(self):
        def replace(index, new):
            module = copy.deepcopy(self.module)
            module["Replace"][index]["New"] = new
            return module

        cases = {
            "local fork directory": replace(0, {"Path": "../golang-tools/gopls"}),
            "untagged fork version": replace(0, {"Path": fork.FORK, "Version": "v0.24.1-0.20261212000000-8f9b7ef84fa1"}),
            "upstream tools": replace(1, {"Path": "golang.org/x/tools", "Version": TOOLS_REQUIREMENT}),
            "local tools directory": replace(1, {"Path": "../golang-tools"}),
            "extra replacement": dict(self.module, Replace=self.module["Replace"] + [{"Old": {"Path": "example.com/m"}, "New": {"Path": "../m"}}]),
            "no gopls requirement": dict(self.module, Require=[]),
        }
        for name, module in cases.items():
            with self.subTest(name):
                self.assertNotEqual(fork.check(module, self.download), [])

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
