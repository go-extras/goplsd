"""Regressions for the saved-file freshness scenarios."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest import mock

import acceptance_freshness as freshness
import scale_indexed_mcp as indexed_scale


def git_env(directory):
    return dict(os.environ, GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="-mod=readonly", GOPROXY="off",
                GOCACHE=str(Path(directory) / "cache"), GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


class OracleTests(unittest.TestCase):
    def test_answers_follow_the_files(self):
        sources = dict(freshness.BASE)
        self.assertEqual(freshness.declaration(sources, "Aaa"), ("a.go", 2, 5))
        self.assertEqual(freshness.references(sources, "Aaa"), [("a.go", 2, 5), ("use.go", 2, 11)])
        self.assertEqual(freshness.references(sources, "Leaf"), [("sub/sub.go", 2, 5), ("usesub.go", 4, 18)])
        queries = freshness.probes(sources)
        self.assertEqual([query[3] for query in queries], ["Aaa", "Bbb", "Gen1", "Leaf", "Aaa"])
        self.assertEqual(queries[-1][0], "references")
        want = freshness.expected(sources, queries)
        self.assertEqual(want[0], [("a.go", 2, 5)])
        self.assertEqual(want[3], [("sub/sub.go", 2, 5)])

    def test_offsets_point_at_the_name(self):
        text = freshness.BASE["usesub.go"]
        position = freshness.offset(text, "useLeaf = sub.Leaf()", "Leaf")
        # The call, not the Leaf inside the variable name useLeaf.
        self.assertEqual(text.encode()[position - 4:position + 4], b"sub.Leaf")
        for query in freshness.probes(freshness.BASE):
            relative, needle, name = query[1:]
            position = freshness.offset(freshness.BASE[relative], needle, name)
            self.assertEqual(freshness.BASE[relative].encode()[position + len(name):position + len(name) + 2], b"()")
        root = Path(tempfile.gettempdir()).resolve() / "fixture"
        request = freshness.request(root, freshness.BASE, freshness.probes(freshness.BASE), snapshot="s-1")
        self.assertEqual(request["arguments"]["snapshot"], "s-1")
        self.assertEqual(request["arguments"]["queries"][0]["uri"], (root / "use.go").as_uri())

    def test_replies_reduce_to_relative_locations(self):
        root = Path(tempfile.gettempdir()).resolve() / "fixture"
        location = {"uri": (root / "a.go").as_uri(), "range": {"start": {"line": 2, "character": 5},
                                                             "end": {"line": 2, "character": 8}}}
        reply = {"jsonrpc": "2.0", "id": 1, "result": {
            "structuredContent": {"results": [{"locations": [location]}]},
            "_meta": {indexed_scale.CONTEXT_META: {"fresh": True, "identity": {"generation": 4}}}}}
        kind, code, answers, meta = freshness.decode(reply, root)
        self.assertEqual((kind, code, answers, meta["identity"]["generation"]), ("ok", None, [[("a.go", 2, 5)]], 4))
        outside = dict(location, uri=(root.parent / "elsewhere" / "a.go").as_uri())
        reply["result"]["structuredContent"]["results"][0]["locations"] = [outside]
        self.assertTrue(freshness.decode(reply, root)[2][0][0][0].startswith("<outside>"))
        self.assertEqual(freshness.decode(None, root)[:2], ("missing", None))
        self.assertEqual(freshness.decode(None, root, closed=True)[:2], ("closed", None))


class VerdictTests(unittest.TestCase):
    def test_snapshot(self):
        old, new = [[("a.go", 2, 5)]], [[("a.go", 7, 5)]]
        historical = ("ok", None, old, {"fresh": False})
        self.assertEqual(freshness.snapshot_verdict(historical, old, new, 5, 4)[0], "PASS")
        self.assertEqual(freshness.snapshot_verdict(("error", "stale_generation", None, {}), old, new, 5, 4)[0], "PASS")
        self.assertIn("as the latest", freshness.snapshot_verdict(("ok", None, new, {"fresh": False}), old, new, 5, 4)[1])
        self.assertIn("fresh: false", freshness.snapshot_verdict(("ok", None, old, {"fresh": True}), old, new, 5, 4)[1])
        # Only the refusal the manager documents for a retired token passes.
        for ended in (("error", "backend_failure", None, {}), ("error", "timeout", None, {}),
                      ("error", -32603, None, {}), ("missing", None, None, {}), ("closed", None, None, {})):
            status, reason = freshness.snapshot_verdict(ended, old, new, 5, 4)
            self.assertEqual(status, "FAIL", ended)
            self.assertIn("not stale_generation", reason)
        self.assertIn("newer generation", freshness.snapshot_verdict(historical, old, new, 4, 4)[1])

    def test_batches(self):
        first = [[("a.go", 2, 5)], [("a.go", 4, 5)]]
        second = [[("a.go", 7, 5)], [("a.go", 4, 5)]]
        states = [first, second]
        self.assertEqual(freshness.batch_verdict([(2, "ok", first), (1, "ok", second[:1]), (2, "error", "timeout")],
                                                 states)[0], "PASS")
        mixed = [first[0], [("a.go", 9, 5)]]
        self.assertEqual(freshness.batch_verdict([(2, "ok", mixed)], states)[0], "FAIL")
        self.assertEqual(freshness.batch_verdict([(2, "error", "timeout")], states)[0], "BLOCKED")

    def test_a_batch_must_hold_every_requested_result(self):
        first = [[("a.go", 2, 5)], [("a.go", 4, 5)]]
        second = [[("a.go", 7, 5)], [("a.go", 4, 5)]]
        states = [first, second]
        for answers in ([], first[:1]):
            status, reason = freshness.batch_verdict([(2, "ok", first), (2, "ok", answers)], states)
            self.assertEqual(status, "FAIL", answers)
            self.assertIn(f"2-entry batch succeeded with {len(answers)} results", reason)
        self.assertEqual(freshness.batch_verdict([(2, "ok", first), (1, "ok", [])], states)[0], "FAIL")

    def test_one_entry_batches_alone_are_blocked(self):
        first = [[("a.go", 2, 5)], [("a.go", 4, 5)]]
        second = [[("a.go", 7, 5)], [("a.go", 4, 5)]]
        status, reason = freshness.batch_verdict([(1, "ok", first[:1]), (1, "ok", second[:1]),
                                                  (2, "error", "not_ready")], [first, second])
        self.assertEqual(status, "BLOCKED")
        self.assertIn("no 2-entry batch succeeded", reason)

    def test_worktree_reuse(self):
        old, new = [[("a.go", 2, 5)]], [[("a.go", 7, 5)]]
        refused = ("error", "stale_generation", None, {})
        self.assertEqual(freshness.reuse_verdict(refused, old, new, "c1", "c2")[0], "PASS")
        self.assertIn("removed checkout's", freshness.reuse_verdict(("ok", None, old, {}), old, new, "c1", "c2")[1])
        self.assertIn("recreated checkout's", freshness.reuse_verdict(("ok", None, new, {}), old, new, "c1", "c2")[1])
        self.assertIn("did not reach", freshness.reuse_verdict(refused, old, new, "c1", None)[1])
        self.assertIn("identity", freshness.reuse_verdict(refused, old, new, "c1", "c1")[1])
        for ended in (("closed", None, None, {}), ("missing", None, None, {}), ("error", "timeout", None, {})):
            self.assertIn("retired-binding", freshness.reuse_verdict(ended, old, new, "c1", "c2")[1])


@unittest.skipIf(shutil.which("go") is None or shutil.which("git") is None, "needs go and git")
class FixtureTests(unittest.TestCase):
    def build(self, root, env):
        result = subprocess.run(["go", "build", "./..."], cwd=root, env=env, capture_output=True, text=True, timeout=120)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_every_mutation_compiles_and_changes_its_oracle(self):
        with tempfile.TemporaryDirectory() as directory:
            env = git_env(directory)
            tree = freshness.Tree(Path(directory) / "t", env, freshness.BASE)
            self.build(tree.root, env)
            previous = freshness.expected(tree.sources(), freshness.probes(tree.sources()))
            with mock.patch.object(freshness.time, "sleep"):
                for phase, mutate in freshness.MUTATIONS:
                    with self.subTest(phase=phase):
                        mutate(tree)
                        self.build(tree.root, env)
                        sources = tree.sources()
                        current = freshness.expected(sources, freshness.probes(sources))
                        self.assertNotEqual(current, previous)
                        previous = current
            sources = tree.sources()
            self.assertNotIn("b2.go", {entry[0] for entry in freshness.references(sources, "Aaa")})
            self.assertEqual(freshness.declaration(sources, "Leaf"), ("leaf/sub.go", 2, 5))
            self.assertFalse(any(name.startswith(".save-") for name in os.listdir(tree.root)))

    def test_replacement_states_compile_and_move_the_definition(self):
        with tempfile.TemporaryDirectory() as directory:
            env = git_env(directory)
            tree = freshness.Tree(Path(directory) / "t", env, freshness.REPLACED)
            self.build(tree.root, env)
            sources = tree.sources(("dep2/",))
            self.assertEqual(freshness.declaration(sources, "Thing"), ("dep/thing.go", 2, 5))
            tree.write("go.mod", freshness.REPLACED["go.mod"].replace("=> ./dep\n", "=> ./dep2\n"))
            self.build(tree.root, env)
            self.assertEqual(freshness.declaration(tree.sources(("dep/",)), "Thing"), ("dep2/thing.go", 4, 5))

    def test_a_nested_worktree_builds_into_the_parent_unless_excluded(self):
        with tempfile.TemporaryDirectory() as directory:
            env = git_env(directory)
            parent = freshness.Tree(Path(directory) / "t", env, freshness.BASE)
            nested = freshness.nested_worktree(parent)
            self.build(parent.root, env)
            self.assertEqual(sorted(nested.sources()), ["x.go"])
            # Go itself counts nested/x.go; the parent context must not.
            self.assertIn("nested/x.go", {entry[0] for entry in freshness.references(parent.sources(), "Aaa")})
            self.assertNotIn("nested/x.go", {entry[0] for entry in freshness.references(parent.sources(("nested/",)), "Aaa")})
            listed = subprocess.run(["git", "-C", str(parent.root), "worktree", "list", "--porcelain"], env=env,
                                    capture_output=True, text=True, check=True).stdout
            self.assertIn(f"worktree {nested.root.as_posix()}", listed.splitlines())

    def test_same_size_changes_keep_or_restore_their_metadata(self):
        with tempfile.TemporaryDirectory() as directory:
            tree = freshness.Tree(Path(directory) / "t", git_env(directory), freshness.BASE)
            path = tree.root / "a.go"
            before = path.stat()
            freshness.same_size_stable(tree)
            after = path.stat()
            self.assertEqual(after.st_size, before.st_size)
            self.assertLess(after.st_mtime, before.st_mtime - 2 * freshness.YOUNG_SECONDS)
            young = path.stat()
            text = path.read_text()
            freshness.same_size_young(tree, young)
            self.assertNotEqual(path.read_text(), text)
            self.assertEqual((path.stat().st_size, path.stat().st_mtime_ns), (young.st_size, young.st_mtime_ns))

    def test_branch_and_batch_states_compile(self):
        with tempfile.TemporaryDirectory() as directory:
            env = git_env(directory)
            files = dict(freshness.BASE, **{"a.go": freshness.STATE_B, "new.go": "package fresh\n\nfunc New() int { return 8 }\n"})
            for number in range(1, 9):
                files[f"use{number}.go"] = f"package fresh\n\nvar a{number} = Aaa()\n\nvar b{number} = Bbb()\n"
            tree = freshness.Tree(Path(directory) / "t", env, files)
            self.build(tree.root, env)
            queries = [query for query in freshness.probes(tree.sources()) if query[0] == "definition"
                       and query[3] in ("Aaa", "Bbb")]
            self.assertGreaterEqual(len(queries), 16)
            first, second = (freshness.expected(dict(tree.sources(), **{"a.go": text}), queries[:16])
                             for text in (freshness.STATE_A, freshness.STATE_B))
            self.assertNotEqual(first, second)


if __name__ == "__main__":
    unittest.main()
