"""Focused regressions for frozen-oracle scope projection."""

import io
import json
import shutil
import tempfile
from pathlib import Path
import unittest
from unittest import mock

import shared_index_oracle as oracle


class CampaignQueryTests(unittest.TestCase):
    def test_the_revision_check_ignores_exported_git_variables(self):
        source = {"corpus": "hugo", "revision": "r"}
        seen = []

        def git(root, *words, env):
            seen.append(env)
            return "r"

        with tempfile.TemporaryDirectory() as directory:
            prepared = Path(directory)
            (prepared / "source.json").write_text(json.dumps(source), encoding="utf-8")
            with mock.patch.dict(oracle.os.environ, {"GIT_DIR": "/elsewhere/.git", "GIT_WORK_TREE": "/elsewhere"}), \
                    mock.patch.object(oracle, "verify_campaign_source"), \
                    mock.patch.object(oracle.scale, "git", git):
                _, queries = oracle.read_campaign_queries(prepared, ["hugo-deploy-command"])
        self.assertEqual([query["id"] for query in queries], ["hugo-deploy-command"])
        self.assertFalse([key for key in seen[0] if key.startswith("GIT_") and key not in
                          ("GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL")])


class OracleScopeTests(unittest.TestCase):
    def test_native_test_references_follow_declared_scope(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            production = root / "fixture.go"
            test = root / "fixture_test.go"
            production.write_text("package fixture\n", encoding="utf-8")
            test.write_text("package fixture\n", encoding="utf-8")
            references = [{"uri": production.as_uri()}, {"uri": test.as_uri()}]

            projected = oracle.project_answer(root, {
                "native": True, "definition": [], "references": references,
            })
            self.assertEqual(projected["references"], references[:1])
            self.assertEqual(projected["excludedNativeReferences"], 1)

            inclusive = oracle.project_answer(root, {
                "native": True, "includeTests": True,
                "definition": [], "references": references,
            })
            self.assertEqual(inclusive["references"], references)
            self.assertEqual(inclusive["excludedNativeReferences"], 0)

    def test_vendor_oracle_includes_only_selected_vendor_dependencies(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            packages = [
                {"Dir": str(root / "app"), "GoFiles": ["main.go"]},
                {"Dir": str(root / "vendor" / "dep"), "DepOnly": True, "GoFiles": ["dep.go"]},
                {"Dir": str(root.parent / "sdk"), "DepOnly": True, "GoFiles": ["sdk.go"]},
                {"Dir": str(root / "other"), "DepOnly": True, "GoFiles": ["other.go"]},
            ]
            output = "\n".join(json.dumps(package) for package in packages)
            with mock.patch.object(oracle.scale, "run", return_value=output) as command:
                selected = oracle.source_files("go", root, {"GOFLAGS": "-mod=vendor"}, (), 1)
            self.assertIn("-deps", command.call_args.args)
            self.assertEqual(selected, {"app/main.go", "vendor/dep/dep.go"})

    def test_diverged_worktrees_have_distinct_edits_and_cleanup_on_failure(self):
        for corpus in ("ptah", "x-tools"):
            with self.subTest(corpus=corpus):
                self.check_diverged_worktrees(corpus)

    def divergence_repository(self, prepared, corpus):
        repository = prepared / "repository"
        go = prepared / "go"
        env = oracle.environment(prepared, go, prepared)
        original = "package fixture\n"
        markers, new_file, package = oracle.ATTACH_EDITS[corpus]
        files = {path: original for path, _ in markers}
        files[str(Path(new_file).with_name("existing.go"))] = f"package {package}\n"
        oracle.create_small(repository, {"files": files}, env)
        revision = oracle.scale.git(repository, "rev-parse", "HEAD", env=env)
        return go, repository, env, revision

    def test_cleanup_removes_metadata_for_a_missing_checkout_and_skips_foreign_trees(self):
        with tempfile.TemporaryDirectory() as temporary:
            prepared = Path(temporary).resolve()
            go, repo, env, revision = self.divergence_repository(prepared, "x-tools")
            foreign = prepared / "diverged-02"
            oracle.add_worktree(repo, foreign, revision, env)
            with mock.patch.object(oracle, "time"):
                with self.assertRaisesRegex(ValueError, "already exists"):
                    with oracle.diverged_worktrees(prepared, go, revision, 2, corpus="x-tools"):
                        self.fail("the driver reused an existing worktree")
                with oracle.diverged_worktrees(prepared, go, revision, 1, corpus="x-tools") as roots:
                    shutil.rmtree(roots[0])
                    roots.append(foreign)
            self.assertTrue(foreign.is_dir())
            listing = oracle.scale.git(repo, "worktree", "list", "--porcelain", env=env)
            self.assertNotIn("diverged-01", listing)
            self.assertIn("diverged-02", listing)

    def test_one_locked_worktree_does_not_prevent_other_removals(self):
        for interrupted, write_error in ((False, None), (True, None), (True, BrokenPipeError), (True, ValueError)):
            with self.subTest(interrupted=interrupted, write_error=write_error), tempfile.TemporaryDirectory() as temporary:
                prepared = Path(temporary).resolve()
                go, repo, env, revision = self.divergence_repository(prepared, "tailscale")
                failure = TimeoutError("measurement timed out")
                error = TimeoutError if interrupted else RuntimeError
                with mock.patch.object(oracle, "time"), mock.patch("sys.stderr", new_callable=io.StringIO) as log:
                    if write_error:
                        log.write = mock.Mock(side_effect=write_error)
                    with self.assertRaises(error) as caught:
                        with oracle.diverged_worktrees(prepared, go, revision, 3, corpus="tailscale") as roots:
                            oracle.scale.git(repo, "worktree", "lock", str(roots[1]), env=env)
                            if interrupted:
                                raise failure
                if interrupted:
                    self.assertIs(caught.exception, failure)
                    if write_error:
                        log.write.assert_called()
                    else:
                        self.assertIn("diverged-02", log.getvalue())
                else:
                    self.assertIn("diverged-02", str(caught.exception))
                self.assertEqual(list(prepared.glob("diverged-*")), [roots[1]])
                listing = oracle.scale.git(repo, "worktree", "list", "--porcelain", env=env)
                self.assertNotIn("diverged-01", listing)
                self.assertNotIn("diverged-03", listing)
                self.assertIn("locked", listing)

    def check_diverged_worktrees(self, corpus):
        with tempfile.TemporaryDirectory() as temporary:
            prepared = Path(temporary).resolve()
            go, repository, env, revision = self.divergence_repository(prepared, corpus)
            markers, new_file, package = oracle.ATTACH_EDITS[corpus]
            original = "package fixture\n"

            # Subprocess polling uses the shared time module.
            with mock.patch.object(oracle, "time") as clock:
                with self.assertRaisesRegex(RuntimeError, "measurement interrupted"):
                    with oracle.diverged_worktrees(prepared, go, revision, 2, corpus=corpus) as roots:
                        plan = oracle.diverged_changes(corpus, 2)
                        self.assertEqual(len(set(plan["patchesSHA256"])), 2)
                        for number, root in enumerate(roots, 1):
                            additions = {path: (root / path).read_text().removeprefix(original) for path, _ in markers}
                            additions[new_file] = (root / new_file).read_text()
                            self.assertEqual(plan["patchesSHA256"][number - 1], oracle.scale.semantic_digest(additions))
                            self.assertTrue(additions[new_file].startswith(f"package {package}\n"))
                            for path, label in markers:
                                self.assertIn(f"goplsdDivergedAgent{number:02}{label}",
                                              (root / path).read_text(encoding="utf-8"))
                            self.assertIn(f"goplsdDivergedAgent{number:02}Query",
                                          additions[new_file])
                        raise RuntimeError("measurement interrupted")
                clock.sleep.assert_called_once_with(2.1)

            def wrong_slot(root, name, number):
                apply(root, name, number + 1)

            apply = oracle.apply_attach_edits
            with mock.patch.object(oracle, "apply_attach_edits", side_effect=wrong_slot):
                with self.assertRaisesRegex(ValueError, "bytes differ from the frozen patch"):
                    with oracle.diverged_worktrees(prepared, go, revision, 1, corpus=corpus):
                        self.fail("a different worktree's edits passed the path check")

            self.assertEqual(list(prepared.glob("diverged-*")), [])
            self.assertEqual(oracle.scale.git(repository, "status", "--porcelain", env=env), "")


if __name__ == "__main__":
    unittest.main()
