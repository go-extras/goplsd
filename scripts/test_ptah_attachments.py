"""Replay the Linux Ptah attachment workload before and after the x/tools fix."""

from pathlib import Path
import unittest

from attachment_evidence import check_record


ROOT = Path(__file__).resolve().parents[1] / "research/qualification/results"
ORIGINAL = "022ce56c319cfa7b6355b07d0a9ef14ef10e0bb0"
CANDIDATE = "a0c73030da67272db105068720455b247b9fbb42"


class PtahAttachments(unittest.TestCase):
    def test_paired_runs(self):
        for revision in (ORIGINAL, CANDIDATE):
            directory = ROOT / f"worktrees-{revision[:8]}/linux-amd64"
            for state in ("identical", "diverged"):
                with self.subTest(revision=revision, state=state):
                    summary = check_record(self, directory, revision, "ptah", state, max_load=1.5)
                    first = summary["firstCorrectMsByAttachment"]
                    missed = [i for i, g in enumerate(first, 1) if g["status"] != "PASS"]
                    expected = [3] if (revision, state) == (ORIGINAL, "diverged") else []
                    self.assertEqual(missed, expected)
                    self.assertEqual(summary["steadyMemoryGate"]["status"], "PASS")
                    self.assertEqual(summary["status"], "FAIL" if missed else "PASS")
