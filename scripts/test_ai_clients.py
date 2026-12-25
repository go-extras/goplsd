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
        catalog = DOCS.parent / "internal/bridge/native_tools.json"
        cls.engine_tools = {tool["name"]: tool for tool in json.loads(catalog.read_text(encoding="utf-8"))}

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
                if config.get("name") == "go_query":  # a tool of internal/bridge
                    for query in config["arguments"]["queries"]:
                        self.assertLessEqual(set(query), {"symbol", "file", "package", "search", "show", "include_tests"})
                    continue
                if "arguments" in config:
                    schema = self.engine_tools[config["name"]]["inputSchema"]
                    required = set(schema.get("required", ()))
                    if config["name"] == "go_symbol_source" and "file" in config["arguments"]:
                        required.discard("symbols")  # internal/bridge answers this call.
                    self.assertLessEqual(required, set(config["arguments"]))
                    self.assertLessEqual(set(config["arguments"]), set(schema["properties"]))
                    forms.add("tool")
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
        self.assertEqual(forms, {"tool", "mcpServers", "servers", "mcp", "mcp.servers", "context_servers"})

    def test_toml(self):
        examples = [body for lang, body in self.blocks if lang == "toml"]
        self.assertCountEqual([body.splitlines()[0] for body in examples],
                              ["[mcp_servers.gopls]", "[[mcp_servers]]"])
        for block in examples:
            with self.subTest(block=block):
                if sys.version_info >= (3, 11):
                    servers = tomllib.loads(block)["mcp_servers"]
                    if isinstance(servers, list):
                        entry, = servers
                        self.assertEqual((entry["name"], entry["transport"]), ("gopls", "stdio"))
                    else:
                        entry = servers["gopls"]
                else:
                    # Python 3.10 has no tomllib. Both relay fields use JSON syntax.
                    entry = {k: json.loads(v) for k, v in re.findall(r"^(command|args) = (.+)$", block, re.M)}
                self.check_relay(entry)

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
