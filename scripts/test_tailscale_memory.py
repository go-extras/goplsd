"""Recheck the Linux Tailscale memory comparison, including the missing PSS sample."""

from pathlib import Path
import unittest

from attachment_evidence import check_record


EVIDENCE = Path(__file__).resolve().parents[1] / "research/qualification/results/worktrees-linux-tailscale"
ORIGINAL = "09b45cee29c6afce0ebc5de28224d33707103bb8"
HEAP = "76c314f4f855d95a52b0b4c01628512e8532d24c"
SYNTAX = "c2a05cea7d3262ac7052d9d9a76bc6cbf05e4980"


class TailscaleMemory(unittest.TestCase):
    def test_paired_runs(self):
        for revision in (ORIGINAL, HEAP, SYNTAX):
            for state in ("identical", "diverged"):
                with self.subTest(revision=revision, state=state):
                    self.check_outcome(revision, state)
        self.check_outcome(ORIGINAL, "identical", missing=True)

    def check_outcome(self, revision, state, *, missing=False):
        summary = check_record(self, EVIDENCE / revision[:8], revision, "tailscale", state,
                               max_load=3.0, oracle_root=EVIDENCE, backend="gopls.manifest.json",
                               missing=missing)
        memory = summary["steadyMemoryGate"]
        answers = summary["firstCorrectMsByAttachment"]
        self.assertTrue(all(gate["status"] == "PASS" for gate in answers))
        expected = "FAIL" if state == "diverged" and revision != SYNTAX else "PASS"
        self.assertEqual(memory["status"], "BLOCKED" if missing else expected)
        self.assertEqual(summary["status"], memory["status"])
