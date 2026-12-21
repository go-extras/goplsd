"""Check both x/tools workloads on all four Linux builds, including every miss."""

from pathlib import Path
import unittest

from attachment_evidence import check_record


ROOT = Path(__file__).resolve().parents[1] / "research/qualification/results"


class XToolsAttachments(unittest.TestCase):
    def test_paired_runs(self):
        for build, expected in (
                ("022ce56c319cfa7b6355b07d0a9ef14ef10e0bb0", ([1, 3], [1, 2, 3, 10])),
                ("adee1f3d8a537b90188e3effe90853e655bf889b", ([1], [1])),
                ("09b45cee29c6afce0ebc5de28224d33707103bb8", ([1], [1])),
                ("a0c73030da67272db105068720455b247b9fbb42", ([], []))):
            directory = ROOT / f"worktrees-{build[:8]}/linux-amd64"
            for state, missed in zip(("identical", "diverged"), expected, strict=True):
                with self.subTest(build=build, state=state):
                    summary = check_record(self, directory, build, "x-tools", state, max_load=1.5)
                    self.assertEqual(summary["steadyMemoryGate"]["status"], "PASS")
                    first = summary["firstCorrectMsByAttachment"]
                    self.assertEqual([i for i, g in enumerate(first, 1) if g["status"] != "PASS"], missed)
                    self.assertEqual(summary["status"], "FAIL" if missed else "PASS")
