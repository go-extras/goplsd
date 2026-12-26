"""Check the plugin against the rules of the plugin directory of Claude.

https://claude.com/docs/plugins/pre-submission-checklist has all of them. The
tests cover those that a change here can break without another sign.
"""

import json
import os
from pathlib import Path
import re
import subprocess
import unittest


ROOT = Path(__file__).resolve().parents[1]
PLUGIN = ROOT / "integrations/claude-code/goplsd"


class PluginTests(unittest.TestCase):
    def entries(self):
        return [Path(directory, name) for directory, below, names in os.walk(PLUGIN) for name in below + names]

    def test_manifest(self):
        manifest = json.loads((PLUGIN / ".claude-plugin/plugin.json").read_text(encoding="utf-8"))
        self.assertRegex(manifest["name"], r"\A[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?\Z")
        self.assertRegex(manifest["version"], r"\A[0-9]+\.[0-9]+\.[0-9]+\Z")
        for key in ("description", "author", "license"):
            self.assertTrue(manifest[key])
        self.assertNotIn("hooks", manifest)  # Claude Code loads the file itself.
        offered, = json.loads((ROOT / ".claude-plugin/marketplace.json").read_text(encoding="utf-8"))["plugins"]
        self.assertEqual(offered["name"], manifest["name"])
        self.assertEqual((ROOT / offered["source"]).resolve(), PLUGIN.resolve())

    def test_readme(self):
        text = (PLUGIN / "README.md").read_text(encoding="utf-8")
        words = re.sub(r"```.*?```", "", text, flags=re.S).split()
        self.assertGreaterEqual(len(words), 40)
        for target in re.findall(r"\]\(([^)]+)\)", text):
            # Users get only the folder of the plugin.
            self.assertTrue(target.startswith("https://"), target)
            page = re.match(r"https://github\.com/go-extras/goplsd/blob/master/([^#]+)", target)
            if page:
                self.assertTrue((ROOT / page[1]).is_file(), target)

    def test_files(self):
        entries = self.entries()
        self.assertLessEqual(sum(not path.is_dir() for path in entries), 512)
        for path in entries:
            with self.subTest(path=path):
                self.assertFalse(path.is_symlink())
                if path.is_dir():
                    continue
                self.assertNotIn(path.name, (".DS_Store", "Thumbs.db", "desktop.ini"))
                self.assertLess(path.stat().st_size, 256 << 10)
                path.read_text(encoding="utf-8")

    def test_commands_run_goplsd_only(self):
        commands = []
        for name, key in ((".mcp.json", "mcpServers"), (".lsp.json", None)):
            entries = json.loads((PLUGIN / name).read_text(encoding="utf-8"))
            commands += [entry["command"] for entry in (entries[key] if key else entries).values()]
        for groups in json.loads((PLUGIN / "hooks/hooks.json").read_text(encoding="utf-8"))["hooks"].values():
            commands += [hook["command"] for group in groups for hook in group["hooks"]]
        for command in commands:
            self.assertIn(command, ("goplsd", "goplsd remind 2>/dev/null || true"))

    def test_repository_fits(self):
        attributes = (ROOT / ".gitattributes").read_text(encoding="utf-8")
        self.assertNotRegex(attributes, r"\b(export-ignore|export-subst|filter)\b")
        listed = subprocess.run(["git", "-C", ROOT, "ls-files", "-z"], capture_output=True)
        if listed.returncode:
            self.skipTest("needs a Git checkout")
        files = [ROOT / name.decode() for name in listed.stdout.split(b"\0") if name]
        folders = {folder for path in files for folder in path.parents if folder.is_relative_to(ROOT)}
        self.assertLess(len(files) + len(folders), 10_000)
        self.assertLess(sum(path.lstat().st_size for path in files if path.exists()), 230 << 20)  # of 256 MiB


if __name__ == "__main__":
    unittest.main()
