"""Focused correctness checks for cold-start qualification."""

from pathlib import Path
import unittest
from unittest.mock import patch

import scale_indexed_cold_start as cold


class ColdStartTests(unittest.TestCase):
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
