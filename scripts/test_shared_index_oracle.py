"""Focused regressions for frozen-oracle scope projection."""

import tempfile
from pathlib import Path
import unittest
from unittest import mock

import shared_index_oracle as oracle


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
