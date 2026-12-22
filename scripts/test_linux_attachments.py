"""Recheck Kubernetes attachment times and PSS against the pinned Linux workload."""

from pathlib import Path
import unittest

from attachment_evidence import check_record


EVIDENCE = Path(__file__).resolve().parents[1] / "research/qualification/results/worktrees-linux-kubernetes"
CONTROL = "09b45cee29c6afce0ebc5de28224d33707103bb8"
CANDIDATE = "625a0b9bb67139c6d02fac52c3c52f3a9c38f365"
WORKSPACE = "07d6af9915f9ea39e2c76789429ae767e9670556"


class KubernetesAttachments(unittest.TestCase):
    def test_paired_runs(self):
        for revision in (CONTROL, CANDIDATE, WORKSPACE):
            for state in ("identical", "diverged"):
                with self.subTest(revision=revision, state=state):
                    self.check_outcome(revision, state)

    def check_outcome(self, revision, state):
        summary = check_record(self, EVIDENCE / revision[:8], revision, "kubernetes", state,
                               max_load=3.0, oracle_root=EVIDENCE, backend="gopls.manifest.json")
        memory = summary["steadyMemoryGate"]
        answers = summary["firstCorrectMsByAttachment"]
        self.assertEqual(memory["status"], "PASS")
        missed = [i for i, gate in enumerate(answers, 1) if gate["status"] != "PASS"]
        self.assertEqual(missed, [1] if (revision, state) == (CONTROL, "identical") else [])
        self.assertEqual(summary["status"], "FAIL" if missed else "PASS")
