"""Focused regressions for frozen-oracle scope projection."""

import tempfile
from pathlib import Path
import unittest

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


if __name__ == "__main__":
    unittest.main()
