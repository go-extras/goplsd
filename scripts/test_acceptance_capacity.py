"""Regressions for the capacity, cancellation and frame-limit scenarios."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import unittest
from types import SimpleNamespace

import acceptance_capacity as capacity
import scale
import scale_indexed_mcp as indexed_scale


def location(path, line, character):
    return {"uri": path.as_uri(), "range": {"start": {"line": line, "character": character},
                                             "end": {"line": line, "character": character + 1}}}


def result(locations, context="c-1"):
    return {"structuredContent": {"results": [{"locations": locations}]},
            "_meta": {indexed_scale.CONTEXT_META: {"identity": {"contextId": context}}}}


class ClassifyTests(unittest.TestCase):
    def test_each_reply_shape_keeps_its_typed_code(self):
        self.assertEqual(capacity.classify({"error": {"code": -32000, "data": {"code": "overloaded"}}})[:2],
                         ("error", "overloaded"))
        self.assertEqual(capacity.classify({"error": {"code": -32700}})[:2], ("error", -32700))
        refused = {"result": {"isError": True, "_meta": {indexed_scale.ERROR_META: {"code": "resource_exhausted"}}}}
        self.assertEqual(capacity.classify(refused)[:2], ("error", "resource_exhausted"))
        self.assertEqual(capacity.classify({"result": {"structuredContent": {}}})[0], "ok")

    def test_refusal_codes_come_from_the_frontend_message(self):
        self.assertEqual(capacity.refusal_code("goplsd: overloaded: bounded admission capacity exhausted\n"), "overloaded")
        self.assertIsNone(capacity.refusal_code("goplsd: connection refused"))


class AnswerTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        # Fixtures are siblings with the same module path, never nested.
        self.root = Path(self.temporary.name).resolve() / "f1"
        self.other = self.root.parent / "f2"
        for root in (self.root, self.other):
            root.mkdir()
            (root / "a.go").write_text(capacity.FIXTURE_SOURCE)

    def tearDown(self):
        self.temporary.cleanup()

    def test_a_definition_must_stay_in_its_own_fixture(self):
        line, character = capacity.DEFINITION
        self.assertTrue(capacity.definition_outcome(result([location(self.root / "a.go", line, character)]), self.root)["correct"])
        moved = capacity.definition_outcome(result([location(self.other / "a.go", line, character)]), self.root)
        self.assertFalse(moved["correct"])
        self.assertFalse(capacity.definition_outcome(result([location(self.root / "a.go", 0, 0)]), self.root)["correct"])
        refused = {"isError": True, "_meta": {indexed_scale.ERROR_META: {"code": "overloaded"}}}
        self.assertIn("overloaded", capacity.definition_outcome(refused, self.root)["reason"])

    def test_references_need_every_location_inside_the_fixture(self):
        inside = [location(self.root / "a.go", 5, 12)] * (capacity.REFERENCES + 1)
        self.assertTrue(capacity.references_outcome(result(inside), self.root))
        self.assertFalse(capacity.references_outcome(result(inside[1:]), self.root))
        self.assertFalse(capacity.references_outcome(result(inside[1:] + [location(self.other / "a.go", 5, 12)]), self.root))


class VerdictTests(unittest.TestCase):
    def test_pending(self):
        self.assertEqual(capacity.pending_verdict([("ok", None, True), ("error", "overloaded", False)])[0], "PASS")
        self.assertEqual(capacity.pending_verdict([("ok", None, True)] * 3)[0], "BLOCKED")
        self.assertEqual(capacity.pending_verdict([("ok", None, False), ("error", "overloaded", False)])[0], "FAIL")
        self.assertEqual(capacity.pending_verdict([("error", "timeout", False)])[0], "FAIL")

    def test_cancel(self):
        suppressed, delivered = {"outcome": "suppressed"}, {"outcome": "ok", "correct": True}
        self.assertEqual(capacity.cancel_verdict([suppressed, delivered])[0], "PASS")
        self.assertEqual(capacity.cancel_verdict([delivered])[0], "BLOCKED")
        self.assertEqual(capacity.cancel_verdict([suppressed, {"outcome": "error", "code": "cancelled"}])[0], "FAIL")
        self.assertEqual(capacity.cancel_verdict([suppressed, {"outcome": "ok", "correct": False}])[0], "FAIL")

    def test_slow_client(self):
        self.assertEqual(capacity.slow_verdict([10.0, 12.0], True, 2, 8, True)[0], "PASS")
        self.assertEqual(capacity.slow_verdict([10.0, None], True, 2, 8, True)[0], "FAIL")
        self.assertEqual(capacity.slow_verdict([], True, 2, 8, True)[0], "FAIL")
        self.assertEqual(capacity.slow_verdict([10.0], False, 2, 8, True)[0], "FAIL")
        self.assertEqual(capacity.slow_verdict([10.0], True, 8, 8, False)[0], "BLOCKED")

    def test_frames(self):
        parse = {"jsonrpc": "2.0", "id": None, "error": {"code": capacity.PARSE_ERROR}}
        self.assertEqual(capacity.malformed_verdict(parse, True)[0], "PASS")
        self.assertEqual(capacity.malformed_verdict(None, False)[0], "FAIL")
        self.assertEqual(capacity.malformed_verdict({"error": {"code": -32600}}, True)[0], "FAIL")
        self.assertEqual(capacity.malformed_verdict(parse, False)[0], "FAIL")
        self.assertEqual(capacity.oversized_verdict(None, True)[0], "PASS")
        self.assertEqual(capacity.oversized_verdict({"error": {"code": -32600}}, True)[0], "PASS")
        self.assertEqual(capacity.oversized_verdict({"result": {"structuredContent": {}}}, True)[0], "FAIL")
        self.assertEqual(capacity.oversized_verdict(None, False)[0], "FAIL")


class FrameTests(unittest.TestCase):
    def test_the_oversized_frame_is_one_valid_request_above_the_limit(self):
        request = {"name": "goplsd_index_batch", "arguments": {"queries": [
            {"operation": "definition", "uri": "file:///tmp/f1/a.go", "byteOffset": 42}]}}
        frame = capacity.oversized_frame(request)
        self.assertGreater(len(frame), capacity.MAX_FRAME)
        self.assertEqual(frame.count(b"\n"), 1)
        self.assertEqual(json.loads(frame)["params"], request)


class FixtureTests(unittest.TestCase):
    def test_fixtures_share_a_module_path_in_separate_repositories(self):
        with tempfile.TemporaryDirectory() as directory:
            env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
            first = capacity.make_fixture(Path(directory) / "one", env)
            second = capacity.make_fixture(Path(directory) / "two", env, references=3)
            for root in (first, second):
                self.assertIn(f"module {capacity.FIXTURE_MODULE}\n", (root / "go.mod").read_text())
                tracked = subprocess.run(["git", "-C", str(root), "ls-files"], capture_output=True, text=True, check=True).stdout
                self.assertIn("a.go", tracked)
            self.assertEqual((second / "refs.go").read_text().count("var _ = F()"), 3)
            source = (first / "a.go").read_bytes()
            offset = capacity.references_request(first)["arguments"]["queries"][0]["byteOffset"]
            self.assertEqual(source[offset:offset + 1], b"F")
            offset = capacity.definition_request(first)["arguments"]["queries"][0]["byteOffset"]
            self.assertEqual(source[offset:offset + 3], b"F()")


class ClientTests(unittest.TestCase):
    def test_a_refused_attach_reports_its_code(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            broker = root / "broker"
            broker.write_text(textwrap.dedent(f"""\
                #!{sys.executable}
                import sys
                sys.stderr.write("goplsd: overloaded: bounded admission capacity exhausted\\n")
                sys.exit(1)
                """))
            broker.chmod(0o755)
            client = capacity.Client(SimpleNamespace(broker=broker, timeout=5), root, dict(os.environ), root)
            try:
                self.assertEqual(client.open(), "overloaded")
            finally:
                client.close()

    def test_replies_survive_a_closed_stream(self):
        read, write = os.pipe()
        peer = scale.Peer(read, write, 5, lsp=False)
        try:
            os.write(write, b'{"jsonrpc":"2.0","id":1,"result":{}}\n')
            os.close(write)
            replies, closed = capacity.await_replies(peer, [1, 2], 2)
        finally:
            os.close(read)
        self.assertEqual((sorted(replies), closed), ([1], True))


if __name__ == "__main__":
    unittest.main()
