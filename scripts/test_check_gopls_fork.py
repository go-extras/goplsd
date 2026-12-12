import copy
from pathlib import Path
import tempfile
import unittest

import check_gopls_fork as fork

TOOLS_PIN = "v0.51.1-0.20261014163302-24a65270771e"


class CheckTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.gomod = Path(self.directory.name) / "go.mod"
        self.gomod.write_text(f"module golang.org/x/tools/gopls\n\nrequire (\n\tgolang.org/x/tools {TOOLS_PIN}\n)\n", encoding="utf-8")
        self.module = {
            "Require": [{"Path": "golang.org/x/tools/gopls", "Version": "v0.24.0"}],
            "Replace": [
                {"Old": {"Path": "golang.org/x/tools/gopls"}, "New": {"Path": fork.FORK, "Version": "v0.24.0-goplsd.5"}},
                {"Old": {"Path": "golang.org/x/tools"}, "New": {"Path": "golang.org/x/tools", "Version": TOOLS_PIN}},
            ],
        }
        self.origin = {"URL": fork.FORK_URL, "Subdir": "gopls", "Ref": "refs/tags/gopls/v0.24.0-goplsd.5"}

    def download(self, target):
        self.assertEqual(target, f"{fork.FORK}@v0.24.0-goplsd.5")
        return {"GoMod": str(self.gomod), "Origin": self.origin}

    def test_accepts_the_fork_tag_and_its_tools_requirement(self):
        self.assertEqual(fork.check(self.module, self.download), [])

    def test_refuses_wrong_pins_and_sources(self):
        def replace(index, new):
            module = copy.deepcopy(self.module)
            module["Replace"][index]["New"] = new
            return module

        cases = {
            "local fork directory": replace(0, {"Path": "../golang-tools/gopls"}),
            "untagged fork version": replace(0, {"Path": fork.FORK, "Version": "v0.24.1-0.20261212000000-8f9b7ef84fa1"}),
            "another tools version": replace(1, {"Path": "golang.org/x/tools", "Version": "v0.54.0"}),
            "extra replacement": dict(self.module, Replace=self.module["Replace"] + [{"Old": {"Path": "example.com/m"}, "New": {"Path": "../m"}}]),
            "no gopls requirement": dict(self.module, Require=[]),
        }
        for name, module in cases.items():
            with self.subTest(name):
                self.assertNotEqual(fork.check(module, self.download), [])

    def test_refuses_a_module_from_elsewhere(self):
        self.origin = dict(self.origin, URL="https://github.com/someone/tools")
        self.assertNotEqual(fork.check(self.module, self.download), [])

    def test_refuses_a_fork_that_requires_other_tools(self):
        self.gomod.write_text("module golang.org/x/tools/gopls\n\nrequire golang.org/x/tools v0.52.0\n", encoding="utf-8")
        self.assertEqual(fork.check(self.module, self.download), [
            f"the fork requires golang.org/x/tools v0.52.0, but go.mod pins {TOOLS_PIN}",
        ])


if __name__ == "__main__":
    unittest.main()
