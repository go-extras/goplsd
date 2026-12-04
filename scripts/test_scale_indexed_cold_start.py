"""Focused correctness checks for cold-start qualification."""

from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

import scale_indexed_cold_start as cold


class ColdStartTests(unittest.TestCase):
    def test_answer_digest_accepts_decoded_batch_location_lists(self):
        with TemporaryDirectory() as directory:
            root = Path(directory)
            location = {
                "uri": "file:///fixture/probe.go",
                "range": {
                    "start": {"line": 1, "character": 2},
                    "end": {"line": 1, "character": 7},
                },
            }
            with patch.object(cold.oracle, "location_path", return_value=root / "probe.go"):
                digest, counts = cold.answer_digest(root, [[location], [location, location]])
        self.assertEqual(len(digest), 64)
        self.assertEqual(counts, [1, 2])

    def test_query_rejects_an_answer_that_differs_from_the_oracle(self):
        class Probe:
            def verify(self, _answer):
                raise ValueError("definition differs from the independent oracle")

        class Client:
            def __init__(self, *_args):
                pass

            def query(self, _probe):
                return {"definition": [], "references": []}

        with patch.object(cold.shared, "probes", return_value=[Probe()]), patch.object(
            cold.oracle, "query_fixture", return_value={"queries": [{}]}
        ), patch.object(cold.benchmark, "IndexedMCP", Client):
            with self.assertRaisesRegex(ValueError, "independent oracle"):
                cold.query(object(), Path("/fixture"), "sample", {})


if __name__ == "__main__":
    unittest.main()
