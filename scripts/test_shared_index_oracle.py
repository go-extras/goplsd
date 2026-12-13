"""Focused regressions for frozen-oracle scope projection."""

import json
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
        with tempfile.TemporaryDirectory() as temporary:
            prepared = Path(temporary).resolve()
            repository = prepared / "repository"
            go = prepared / "go"
            env = oracle.environment(prepared, go, prepared)
            original = "package fixture\n"
            files = {path: original for path, _ in oracle.DIVERGED_FILES}
            files["core/query/query.go"] = "package query\n"
            oracle.create_small(repository, {"files": files}, env)
            revision = oracle.scale.git(repository, "rev-parse", "HEAD", env=env)

            # Subprocess polling uses the shared time module.
            with mock.patch.object(oracle, "time") as clock:
                with self.assertRaisesRegex(RuntimeError, "measurement interrupted"):
                    with oracle.diverged_worktrees(prepared, go, revision, 2) as roots:
                        for number, root in enumerate(roots, 1):
                            for path, label in oracle.DIVERGED_FILES:
                                self.assertIn(f"goplsdDivergedAgent{number:02}{label}",
                                              (root / path).read_text(encoding="utf-8"))
                            self.assertIn(f"goplsdDivergedAgent{number:02}Query",
                                          (root / oracle.DIVERGED_NEW_FILE).read_text(encoding="utf-8"))
                        raise RuntimeError("measurement interrupted")
                clock.sleep.assert_called_once_with(2.1)

            self.assertEqual(list(prepared.glob("diverged-*")), [])
            self.assertEqual(oracle.scale.git(repository, "status", "--porcelain", env=env), "")


if __name__ == "__main__":
    unittest.main()
