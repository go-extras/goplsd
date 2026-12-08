"""Regressions for the editor overlay, edit proposal and hybrid fallback scenarios."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
from types import SimpleNamespace
import unittest

import acceptance_overlays as overlays
import scale
import scale_indexed_mcp as indexed_scale


def go_env(directory):
    return dict(os.environ, GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="-mod=readonly", GOPROXY="off",
                CGO_ENABLED="0", GOCACHE=str(Path(directory) / "cache"), GIT_CONFIG_NOSYSTEM="1",
                GIT_CONFIG_GLOBAL=os.devnull)



def frame(message):
    data = json.dumps(dict(message, jsonrpc="2.0")).encode()
    return f"Content-Length: {len(data)}\r\n\r\n".encode() + data


class EditorPeerTests(unittest.TestCase):
    def test_server_requests_are_answered_while_the_caller_waits_elsewhere(self):
        to_peer, from_server = os.pipe()
        from_peer, to_server = os.pipe()
        peer = overlays.EditorPeer(to_peer, to_server, 5)
        server = scale.Peer(from_peer, from_server, 5)
        try:
            server.send(id=7, method="window/workDoneProgress/create", params={"token": "t"})
            server.send(id=8, method="workspace/applyEdit", params={"label": "proposal"})
            server.send(method="window/showMessage", params={"message": "hello"})
            deadline = time.monotonic() + 5
            replies = [server.receive(deadline), server.receive(deadline)]
            self.assertEqual([(reply["id"], "method" in reply) for reply in replies], [(7, False), (8, False)])
            self.assertFalse(replies[1]["result"]["applied"])
            self.assertEqual(peer.callbacks, [{"label": "proposal"}])
            notification = peer.receive(deadline)
            self.assertEqual(notification["method"], "window/showMessage")
            os.close(from_server)
            from_server = None
            with self.assertRaises(EOFError):
                peer.receive(time.monotonic() + 5)
            with self.assertRaises(EOFError):
                peer.receive(time.monotonic() + 5)
            peer.reader_thread.join(5)
            self.assertFalse(peer.reader_thread.is_alive())
        finally:
            for fd in (to_peer, from_peer, to_server, from_server):
                if fd is not None:
                    os.close(fd)

class PositionTests(unittest.TestCase):
    def test_positions_name_the_call_not_a_prefix(self):
        text = overlays.BASE["extract.go"]
        point = overlays.position(text, "useMoved = Moved()", "Moved")
        line = text.splitlines()[point["line"]]
        self.assertEqual(line[point["character"]:point["character"] + 7], "Moved()")
        self.assertTrue(line[:point["character"]].endswith("= "))
        point = overlays.position(overlays.BASE["api.go"], *overlays.USE_READ[1:])
        self.assertEqual(overlays.BASE["api.go"].splitlines()[point["line"]][point["character"]:][:6], "Read()")
        self.assertEqual(overlays.position(overlays.TEXT_B, "func Aaa", "Aaa"), {"line": 8, "character": 5})

    def test_locations_accept_links_and_report_outside_files(self):
        root = Path(tempfile.gettempdir()).resolve() / "fixture"
        link = {"targetUri": (root / "a.go").as_uri(),
                "targetSelectionRange": {"start": {"line": 2, "character": 5}, "end": {"line": 2, "character": 8}},
                "targetRange": {"start": {"line": 2, "character": 0}, "end": {"line": 2, "character": 9}}}
        plain = {"uri": (root / "b.go").as_uri(), "range": {"start": {"line": 1, "character": 0},
                                                           "end": {"line": 1, "character": 1}}}
        self.assertEqual(overlays.locations([plain, link], root), [("a.go", 2, 5), ("b.go", 1, 0)])
        self.assertEqual(overlays.locations(link, root), [("a.go", 2, 5)])
        self.assertEqual(overlays.locations(None, root), [])
        outside = dict(plain, uri=(root.parent / "elsewhere" / "c.go").as_uri())
        self.assertTrue(overlays.locations([outside], root)[0][0].startswith("<outside>"))


class EditTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name).resolve()
        (self.root / "a.go").write_text("package p\n\nfunc Aaa() int { return 1 }\n")
        (self.root / "use.go").write_text("package p\n\nvar useA = Aaa()\n")

    def tearDown(self):
        self.directory.cleanup()

    def rename(self, version=2):
        span = lambda line, start, end: {"start": {"line": line, "character": start}, "end": {"line": line, "character": end}}
        return {"documentChanges": [
            {"textDocument": {"uri": (self.root / "a.go").as_uri(), "version": version},
             "edits": [{"range": span(2, 5, 8), "newText": "Renamed"}]},
            {"textDocument": {"uri": (self.root / "use.go").as_uri(), "version": None},
             "edits": [{"range": span(2, 11, 14), "newText": "Renamed"}]}]}

    def test_a_guarded_proposal_passes_and_applies(self):
        digest = overlays.tree_digest(self.root)
        self.assertIsNone(overlays.proposal_verdict(self.rename(), self.root, {"a.go": 2}, digest, digest))
        self.assertEqual(overlays.apply_edit(self.root, self.rename()), ["a.go", "use.go"])
        self.assertIn("func Renamed()", (self.root / "a.go").read_text())
        self.assertIn("useA = Renamed()", (self.root / "use.go").read_text())
        self.assertNotEqual(overlays.tree_digest(self.root), digest)

    def test_each_unguarded_proposal_fails(self):
        digest = overlays.tree_digest(self.root)
        self.assertIn("version 1", overlays.proposal_verdict(self.rename(1), self.root, {"a.go": 2}, digest, digest))
        closed = self.rename()
        closed["documentChanges"][1]["textDocument"]["version"] = 3
        self.assertIn("closed file", overlays.proposal_verdict(closed, self.root, {"a.go": 2}, digest, digest))
        outside = self.rename()
        outside["documentChanges"][1]["textDocument"]["uri"] = (self.root.parent / "elsewhere" / "use.go").as_uri()
        self.assertIn("outside", overlays.proposal_verdict(outside, self.root, {"a.go": 2}, digest, digest))
        self.assertIn("changed files", overlays.proposal_verdict(self.rename(), self.root, {"a.go": 2}, digest, "x"))
        self.assertIn("empty", overlays.proposal_verdict({}, self.root, {}, digest, digest))
        with self.assertRaises(ValueError):
            overlays.apply_edit(self.root, outside)

    def test_a_resource_operation_must_stay_inside_and_be_expected(self):
        digest = overlays.tree_digest(self.root)
        inside = (self.root / "b.go").as_uri()
        elsewhere = (self.root.parent / "elsewhere" / "b.go").as_uri()
        # A rename into the checkout from outside it names only its new URI as the entry.
        moved_in = self.rename()
        moved_in["documentChanges"].append({"kind": "rename", "oldUri": elsewhere, "newUri": inside})
        self.assertIn("outside", overlays.proposal_verdict(moved_in, self.root, {"a.go": 2}, digest, digest))
        moved_out = self.rename()
        moved_out["documentChanges"].append({"kind": "rename", "oldUri": inside, "newUri": elsewhere})
        self.assertIn("outside", overlays.proposal_verdict(moved_out, self.root, {"a.go": 2}, digest, digest))
        for operation in ({"kind": "rename", "oldUri": (self.root / "use.go").as_uri(), "newUri": inside},
                          {"kind": "delete", "uri": (self.root / "use.go").as_uri()}):
            edit = self.rename()
            edit["documentChanges"].append(operation)
            self.assertIn(f"{operation['kind']} operation", overlays.proposal_verdict(edit, self.root, {"a.go": 2},
                                                                                      digest, digest))
        created = self.rename()
        created["documentChanges"].append({"kind": "create", "uri": elsewhere})
        self.assertIn("outside", overlays.proposal_verdict(created, self.root, {"a.go": 2}, digest, digest))
        created["documentChanges"][-1]["uri"] = inside
        self.assertIsNone(overlays.proposal_verdict(created, self.root, {"a.go": 2}, digest, digest))

    def test_create_then_fill_applies_in_order(self):
        created = (self.root / "moved.go").as_uri()
        edit = {"documentChanges": [
            {"kind": "create", "uri": created, "options": {"ignoreIfExists": True}},
            {"textDocument": {"uri": created, "version": None}, "edits": [
                {"range": {"start": {"line": 0, "character": 0}, "end": {"line": 0, "character": 0}},
                 "newText": "package p\n\nfunc Moved() int { return 2 }\n"}]}]}
        entries = overlays.edit_entries(edit)
        self.assertEqual([entry[0] for entry in entries], ["create", "text"])
        overlays.apply_edit(self.root, edit)
        self.assertEqual((self.root / "moved.go").read_text(), "package p\n\nfunc Moved() int { return 2 }\n")

    def test_stale_outcomes(self):
        uri = (self.root / "a.go").as_uri()
        old, new = SimpleNamespace(version=2, line=2), SimpleNamespace(version=3, line=3)

        def callback(version, line):
            span = {"start": {"line": line, "character": 0}, "end": {"line": line + 1, "character": 0}}
            return {"edit": {"documentChanges": [{"textDocument": {"uri": uri, "version": version},
                                                  "edits": [{"range": span, "newText": ""}]}]}}
        self.assertEqual(overlays.stale_outcome(None, [callback(2, 2)], uri, old, new), "labeled-old")
        self.assertEqual(overlays.stale_outcome(None, [callback(3, 3)], uri, old, new), "fresh")
        self.assertEqual(overlays.stale_outcome(None, [callback(3, 2)], uri, old, new), "mislabeled")
        self.assertEqual(overlays.stale_outcome(None, [callback(7, 2)], uri, old, new), "unknown-version")
        refused = {"error": {"code": -32603, "message": "edits not applied because of edit failed workspace/version validation"}}
        self.assertEqual(overlays.stale_outcome(refused, [], uri, old, new), "refused")
        self.assertEqual(overlays.stale_outcome({"result": None}, [], uri, old, new), "other")
        self.assertEqual(overlays.stale_verdict(["fresh", "labeled-old"])[0], "PASS")
        self.assertEqual(overlays.stale_verdict(["refused"])[0], "PASS")
        self.assertEqual(overlays.stale_verdict(["fresh", "mislabeled"])[0], "FAIL")
        self.assertEqual(overlays.stale_verdict(["fresh", "other"])[0], "BLOCKED")
        self.assertEqual(overlays.race_verdict(["ok", "ok", "not_ready"])[0], "PASS")
        self.assertEqual(overlays.race_verdict(["ok", "ok"])[0], "BLOCKED")
        self.assertEqual(overlays.race_verdict(["ok", "none"])[0], "FAIL")

    def test_a_refused_race_cannot_hide_another_ending(self):
        for outcomes in (["backend_failure", "not_ready"], ["ok", "stale_generation", "not_ready"],
                         ["timeout", "ok"], ["unknown", "not_ready"]):
            status, reason = overlays.race_verdict(outcomes)
            self.assertEqual(status, "FAIL", outcomes)
            self.assertIn("not a proposal or not_ready", reason)


class ToolFailureTests(unittest.TestCase):
    # internal/bridge/bridge.go toolFailure: goplsd's own refusal of a tool call.
    GOPLSD = {"jsonrpc": "2.0", "id": 4, "result": {
        "content": [{"type": "text", "text": "permission denied"}], "isError": True,
        "_meta": {indexed_scale.ERROR_META: {"code": "permission_denied", "message": "permission denied",
                                             "identity": {}, "retryable": False}}}}
    # A native gopls tool error passes through unchanged: the go-sdk encodes a
    # handler error as an isError result with only its text. The real edit-scope
    # run classified this shape as "unknown".
    NATIVE = {"jsonrpc": "2.0", "id": 5, "result": {
        "content": [{"type": "text", "text": "no identifier found"}], "isError": True}}

    def test_goplsd_refusals_are_told_from_native_tool_errors(self):
        self.assertEqual(overlays.tool_failure(self.GOPLSD), ("goplsd", "permission_denied", "permission denied"))
        self.assertEqual(overlays.tool_failure(self.NATIVE), ("native", None, "no identifier found"))
        self.assertTrue(overlays.permission_refused(dict(zip(("source", "code", "text"),
                                                              overlays.tool_failure(self.GOPLSD)))))
        self.assertFalse(overlays.permission_refused(dict(zip(("source", "code", "text"),
                                                               overlays.tool_failure(self.NATIVE)))))
        untyped = {"result": dict(self.GOPLSD["result"], _meta={indexed_scale.ERROR_META: {}})}
        self.assertEqual(overlays.tool_failure(untyped)[0], "native")

    def test_proposals_rpc_errors_and_missing_replies(self):
        proposal = {"result": {"content": [{"type": "text", "text": "--- a/use.go\n+++ b/use.go\n"}]}}
        self.assertEqual(overlays.tool_failure(proposal)[:2], ("proposal", None))
        rpc = {"error": {"code": -32602, "message": "unknown tool", "data": {"code": "invalid_configuration"}}}
        self.assertEqual(overlays.tool_failure(rpc), ("rpc", "invalid_configuration", "unknown tool"))
        self.assertEqual(overlays.tool_failure(None), ("none", None, None))


class AnswerTests(unittest.TestCase):
    def test_hybrid_answers_and_checks(self):
        root = Path(tempfile.gettempdir()).resolve() / "fixture"
        location = {"uri": (root / "a.go").as_uri(), "range": {"start": {"line": 2, "character": 5},
                                                             "end": {"line": 2, "character": 8}}}
        result = {"structuredContent": {"engine": "shared-index", "coverage": "complete", "locations": [location],
                                        "scope": {"testScope": "excluded", "goos": "linux"}},
                  "_meta": {indexed_scale.CONTEXT_META: {"identity": {"generation": 7}}}}
        answer = overlays.hybrid_answer(("ok", None, result), root)
        self.assertEqual((answer["engine"], answer["generation"], answer["locations"]), ("shared-index", 7, [("a.go", 2, 5)]))
        self.assertEqual(overlays.hybrid_answer(("error", "timeout", None), root), {"kind": "error", "code": "timeout"})
        checks = overlays.Checks()
        checks.expect("first", True)
        self.assertEqual(checks.verdict(), ("PASS", None))
        checks.expect("second", False, {"seen": 1})
        self.assertEqual(checks.verdict()[0], "FAIL")
        self.assertEqual(checks.items[-1]["observed"], {"seen": 1})


@unittest.skipIf(shutil.which("go") is None or shutil.which("git") is None, "needs go and git")
class FixtureTests(unittest.TestCase):
    def build(self, root, env, *words):
        result = subprocess.run(["go", *(words or ("vet", "./..."))], cwd=root, env=env, capture_output=True,
                                text=True, timeout=120)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_every_version_builds_and_moves_the_declaration(self):
        with tempfile.TemporaryDirectory() as directory:
            env = go_env(directory)
            root = Path(directory) / "t"
            root.mkdir()
            for relative, text in dict(overlays.BASE, **overlays.TESTS).items():
                (root / relative).write_text(text)
            self.build(root, env)
            lines = set()
            for text in (overlays.BASE["a.go"], overlays.TEXT_A, overlays.TEXT_B, overlays.TEXT_C):
                (root / "a.go").write_text(text)
                self.build(root, env)
                lines.add(overlays.position(text, "func Aaa", "Aaa")["line"])
            self.assertEqual(len(lines), 4)

    def test_the_external_replacement_fixture_builds(self):
        with tempfile.TemporaryDirectory() as directory:
            env = go_env(directory)
            trees = Path(directory) / "trees"
            dependency, root = trees / "dep1", trees / "t1"
            dependency.mkdir(parents=True)
            root.mkdir()
            for relative, text in overlays.DEPENDENCY.items():
                (dependency / relative).write_text(text)
            for relative, text in overlays.BASE.items():
                (root / relative).write_text(text)
            (root / "go.mod").write_text(f"module {overlays.MODULE}\n\ngo 1.21\n\nrequire example.test/dep v0.0.0\n\n"
                                         "replace example.test/dep => ../dep1\n")
            (root / "usedep.go").write_text(overlays.USE_DEPENDENCY)
            self.build(root, env)
            # gopls renames at the declaration of the resolved symbol in the file argument,
            # so the in-checkout control must name a field declared in usedep.go itself.
            self.assertIn("type Wrap struct{ dep.Box }", overlays.USE_DEPENDENCY)
            self.assertIn("type Box struct{}", overlays.DEPENDENCY["thing.go"])


if __name__ == "__main__":
    unittest.main()
