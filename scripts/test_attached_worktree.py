"""Exercise real disposable worktrees and the two sides of an editor save."""

from contextlib import ExitStack, nullcontext
import hashlib
import os
from pathlib import Path
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import attached_worktree as edits
import scale
import scale_indexed_boundary as boundary
import shared_index_oracle as oracle


class AttachedTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.prepared = Path(temp.name).resolve()
        self.fixture = {
            "variants": {"identical": [], "body": [{"file": "p.go", "old": "n++", "new": "n += 1"}],
                         "api": [{"file": "p.go", "old": "F()", "new": "F(_ ...int)"}]}}
        self.data = {}
        for state, mutations in self.fixture["variants"].items():
            work = self.prepared / state
            work.mkdir()
            (work / "p.go").write_text("package p\nfunc F() { n := 0; n++ }\n")
            for mutation in mutations:
                oracle.replace(work, mutation)
            self.data[state] = (work / "p.go").read_bytes()
        self.root = self.prepared / "w11"
        self.plan = {"selectionSHA256": {k: scale.semantic_digest(k) for k in self.data},
                     "positions": edits.positions(self.data), "file": "p.go",
                     "affectedPackages": {"body": ["p"], "api": ["p", "q"]}}

    def test_driver_keeps_the_three_digests_when_inputs_are_replaced(self):
        root = self.prepared
        args = SimpleNamespace(
            prepared=root, corpus="ptah", broker=root / "broker", backend=root / "backend", go="go",
            oracle=root / "oracle.json", manifest=root / "manifest.json", attached_edits=root / "edit.json",
            output=root / "run.json", freeze_edits=False, repeats=1, settle_seconds=1, resume=False,
            arms=[boundary.benchmark.SHARED], scenarios=[edits.CONTROL], experimental_artifact_store=False,
        )
        info = {"manifestSHA256": "a" * 64}
        scale.dump(args.manifest, {"format": 1})
        tools = {"backendManifestSHA256": scale.digest(args.manifest)}
        scale.dump(args.oracle, dict(info, corpus=args.corpus, tools=tools, variants=dict.fromkeys(edits.STATES, {})))
        answers = scale.digest(args.oracle)
        scale.dump(args.attached_edits, dict(self.plan, format=1, fixture=info, tools=tools, oracleSHA256=answers,
                                            sourceSHA256={k: hashlib.sha256(v).hexdigest() for k, v in self.data.items()}))
        plan = scale.digest(args.attached_edits)
        protocol = {"qualification": {"backendManifest": True}, "profile": {"tests": False}, "comparison": {"queryWorkers": 6}}
        validate = edits.validate

        def replace_inputs(record, identity):
            validate(record, identity)
            for path in (args.manifest, args.oracle, args.attached_edits):
                scale.dump(path, {})

        with (
            patch.object(oracle, "verify_prepared", return_value=info),
            patch.object(oracle, "validate_tools", return_value=tools),
            patch.object(oracle, "query_fixture", return_value=self.fixture),
            patch.object(oracle, "manifest", return_value=protocol),
            patch.object(edits, "validate", side_effect=replace_inputs),
            patch.object(boundary.shared, "probes", return_value=[]),
            patch.object(boundary, "tool_record", return_value={}),
            patch.object(boundary, "execute_cell", return_value={"complete": True}),
        ):
            self.assertTrue(boundary.evaluate(args))
        actual = scale.read_manifest(args.output)
        for key, expected in (("editOracleSHA256", plan), ("oracleSHA256", answers),
                              ("backendManifestSHA256", tools["backendManifestSHA256"])):
            with self.subTest(key=key):
                self.assertEqual(actual[key], expected)

    def test_reviewer_does_not_bind_an_edit_to_a_replacement(self):
        path = self.prepared / "edit.json"
        identity = dict(fixture={}, tools={}, oracleSHA256="a" * 64)
        plan = dict(self.plan, **identity, format=1,
                    sourceSHA256={k: hashlib.sha256(v).hexdigest() for k, v in self.data.items()})
        scale.dump(path, plan)
        digest = scale.digest(path)
        parse = scale.parse_manifest

        def replace_after_read(data, name):
            parsed = parse(data, name)
            scale.dump(path, {})
            return parsed

        raw = dict(identity, editOracleSHA256=digest, editHarnessSHA256="b" * 64, settleSeconds=1)
        with patch.object(scale, "parse_manifest", side_effect=replace_after_read):
            self.assertEqual(edits.checked_plan(path, raw, self.fixture), plan)
        self.assertNotEqual(scale.digest(path), digest)

    def test_patch_requires_exact_bytes(self):
        self.assertEqual(edits.sources(self.prepared, self.fixture), self.data)
        (self.prepared / "body" / "p.go").write_bytes(self.data["identical"])
        with self.assertRaisesRegex(ValueError, "edited bytes"):
            edits.sources(self.prepared, self.fixture)

    def test_invalid_or_multiple_paths(self):
        for name in ("../p.go", "/p.go", "x", "q.go"):
            with self.subTest(name=name), patch.dict(self.fixture["variants"]["body"][0], file=name):
                with self.assertRaises(ValueError):
                    edits.changed_file(self.fixture)

    def test_offsets_count_utf16(self):
        data = {"identical": "a\n😀b".encode(), "body": "a\n😀c".encode(), "api": "a\nb".encode()}
        self.assertEqual(edits.positions(data), [{"line": 1, "character": 2}, {"line": 1, "character": 0}])

    def test_closure_follows_reverse_edges(self):
        file = self.root / "p.go"
        graph = {"p": {"Dir": str(self.root), "GoFiles": ["p.go"]},
                 "q": {"Dir": "q", "Imports": ["p"]},
                 "r": {"Dir": "r", "Imports": ["q"]},
                 "s": {"Dir": "s"}, "other": {"Imports": ["p"], "DepOnly": True}}
        self.assertEqual(edits.affected_packages(graph, file), {"body": ["p"], "api": ["p", "q", "r"]})
        with self.assertRaisesRegex(ValueError, "selected package"):
            edits.affected_packages(graph, self.root / "ignored.go")

    def test_unstable_or_ambiguous_probe_blocks(self):
        edits.validate(self.plan, {"file": "p.go"})
        for state in ("body", "api"):
            with patch.dict(self.plan["selectionSHA256"], {state: self.plan["selectionSHA256"]["identical"]}):
                with self.assertRaisesRegex(ValueError, "stale document"):
                    edits.validate(self.plan, {"file": "p.go"})
        with patch.dict(self.plan["selectionSHA256"], api=self.plan["selectionSHA256"]["body"]):
            with self.assertRaisesRegex(ValueError, "stale document"):
                edits.validate(self.plan, {"file": "p.go"})
        with self.assertRaisesRegex(ValueError, "different attached edit"):
            edits.validate(self.plan, {"file": "q.go"})
        peer = Mock()
        for result in (None, [], [{"range": {}}] * 2):
            peer.call.return_value = result
            with self.assertRaisesRegex(ValueError, "missing editor selection"):
                edits.selection(SimpleNamespace(peer=peer), self.root / "p.go", self.plan["positions"])

    def test_dispose_worktree_when_query_fails(self):
        repository = self.prepared / "repository"
        env = dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
        oracle.create_small(repository, {"files": {"p.go": "package p\n"}}, env)
        revision = scale.git(repository, "rev-parse", "HEAD", env=env)
        for abort in (False, True):
            with self.subTest(abort=abort):
                try:
                    with edits.checkout(self.prepared, env, revision) as root:
                        (root / "p.go").write_text("package changed\n")
                        if abort:
                            raise TimeoutError("no response")
                except TimeoutError:
                    self.assertTrue(abort)
                self.assertFalse(root.exists())
                self.assertEqual((repository / "p.go").read_text(), "package p\n")
                self.assertEqual(scale.git(repository, "worktree", "list", "--porcelain", env=env).count("worktree "), 1)

    def test_save_uses_one_client_and_requires_new_buffer_even_if_navigation_is_unchanged(self):
        self.root.mkdir()
        filename = self.root / self.plan["file"]
        client = Mock()
        client.initialize.return_value = (1, 2)
        variants = dict.fromkeys(edits.STATES, {})
        trial = edits.Edit(self.plan, self.data, self.fixture, variants, "e" * 64)
        for case, state in ((edits.CONTROL, None), ("attached-body", "body"), ("attached-api", "api"),
                            ("attached-api", "stale")):
            filename.write_bytes(self.data["identical"])
            client.reset_mock()
            key = "identical" if state in ("stale", None) else state
            replies = [self.plan["selectionSHA256"][s] for s in ("identical", key)]
            with self.subTest(state=state), ExitStack() as stack:
                agent = stack.enter_context(patch.object(edits.benchmark, "agent", return_value=nullcontext(client)))
                stack.enter_context(patch.object(edits.shared, "probes", return_value=[]))
                stack.enter_context(patch.object(edits, "selection", side_effect=replies))
                navigation = stack.enter_context(patch.object(edits.benchmark, "initial_queries", return_value=([], 1)))
                init, save = trial.attach(stack, None, {}, None, "shared-engine", None, self.root, case)
                self.assertEqual(init["selectionSHA256"], replies[0])
                if state == "stale":
                    with self.assertRaisesRegex(ValueError, "stale editor buffer"):
                        save()
                    self.assertEqual(navigation.call_count, 1)
                elif state:
                    self.assertEqual(save()["selectionSHA256"], replies[1])
                    self.assertEqual(filename.read_bytes(), self.data[state])
                    self.assertEqual(navigation.call_count, 2)
                else:
                    self.assertIsNone(save)
                    self.assertEqual(filename.read_bytes(), self.data["identical"])
                agent.assert_called_once()
                client.initialize.assert_called_once()
                self.assertEqual([call.kwargs["method"] for call in client.peer.send.call_args_list],
                                 ["textDocument/didOpen"] + (["textDocument/didChange", "textDocument/didSave"] if state else []))

    def test_background_work_remains_fixed(self):
        clients = [Mock() for _ in range(10)]
        initial = [[i] for i in range(10)]
        tree = Mock()
        args = SimpleNamespace(frozen_comparison={"queryWorkers": 2})
        owner = threading.current_thread()

        def save():
            self.assertIs(threading.current_thread(), owner)
            return "saved"

        for control in (True, False):
            with (patch.object(boundary.benchmark, "observe_query", side_effect=lambda c, n: n) as observe,
                  patch.object(boundary, "ThreadPoolExecutor", wraps=boundary.ThreadPoolExecutor) as pool):
                tree.cpu_seconds.side_effect = [3.2, 4.1]
                row = boundary.boundary(args, None, None, None, tree, clients, initial, None,
                                        save=None if control else save)
                pool.assert_called_once_with(max_workers=2)
                self.assertEqual(row["background"], list(range(10)))
                self.assertEqual(observe.call_count, 10)
                self.assertIsNone(row["added"])
                self.assertEqual(row.get("saved"), None if control else "saved")
