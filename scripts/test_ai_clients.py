"""Check the migration guide against the argument fixture parsed by the Go CLI."""

import json
from pathlib import Path
import re
import shlex
import sys
import unittest

if sys.version_info >= (3, 11):
    import tomllib


DOCS = Path(__file__).resolve().parents[1] / "docs"


class AIClientGuideTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        guide = (DOCS / "ai-clients.md").read_text(encoding="utf-8")
        cls.blocks = re.findall(r"^```(\w+)\n(.*?)^```$", guide, re.M | re.S)
        fixture = json.loads((DOCS / "examples/clients.json").read_text(encoding="utf-8"))
        cls.automatic = fixture["automatic"]

    def check_relay(self, entry):
        self.assertEqual(entry["command"], self.automatic["command"])
        self.assertEqual(entry["args"], self.automatic["args"])

    def test_json(self):
        forms = set()
        for lang, block in self.blocks:
            if lang != "json":
                continue
            with self.subTest(block=block):
                config = json.loads(block)
                if "contextId" in config:
                    self.assertEqual(config["tool"], "go_workspace")
                    self.assertEqual(config["arguments"], {})
                    forms.add("dispatch")
                    continue
                key, = config
                entry = config[key]
                if key == "mcp":
                    if "servers" in entry:
                        entry = entry["servers"]
                        key = "mcp.servers"
                    server = entry["gopls"]
                    self.assertEqual(server["type"], "local")
                    self.assertEqual(server["command"], [self.automatic["command"], *self.automatic["args"]])
                else:
                    self.check_relay(entry["gopls"])
                forms.add(key)
        self.assertEqual(forms, {"mcpServers", "servers", "mcp", "mcp.servers", "context_servers", "dispatch"})

    def test_codex(self):
        block, = (body for lang, body in self.blocks if lang == "toml")
        if sys.version_info >= (3, 11):
            self.check_relay(tomllib.loads(block)["mcp_servers"]["gopls"])
        else:
            # Python 3.10 has no tomllib. Both relay fields use JSON syntax.
            self.assertTrue(block.startswith("[mcp_servers.gopls]\n"))
            self.check_relay({k: json.loads(v) for k, v in re.findall(r"^(command|args) = (.+)$", block, re.M)})

    def test_cli_examples(self):
        clients = set()
        for lang, block in self.blocks:
            if lang != "sh":
                continue
            for line in block.splitlines():
                if " mcp add " not in line:
                    continue
                command = shlex.split(line)
                i = command.index("--")
                self.assertEqual(command[i - 1], "gopls")
                self.check_relay({"command": command[i + 1], "args": command[i + 2:]})
                clients.add(command[0])
        self.assertEqual(clients, {"claude", "copilot"})
