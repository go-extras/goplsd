"""Recheck Kubernetes attachment times and PSS against the pinned Linux workload."""

import gzip
import hashlib
from pathlib import Path
import tempfile
import unittest

import scale
import scale_engine_navigation_report as report


EVIDENCE = Path(__file__).resolve().parents[1] / "research/qualification/results/worktrees-linux-kubernetes"
CONTROL = "09b45cee29c6afce0ebc5de28224d33707103bb8"
CANDIDATE = "625a0b9bb67139c6d02fac52c3c52f3a9c38f365"


class KubernetesAttachments(unittest.TestCase):
    def test_paired_runs(self):
        for revision in (CONTROL, CANDIDATE):
            for state in ("identical", "diverged"):
                with self.subTest(revision=revision, state=state):
                    self.check_record(revision, state)

    def check_record(self, revision, state):
        directory = EVIDENCE / revision[:8]
        stem = f"mem-kubernetes-{state}-warm-10"
        summary = scale.read_manifest(directory / (stem + "-summary.json"))
        data = gzip.decompress((directory / (stem + ".json.gz")).read_bytes())
        self.assertEqual(hashlib.sha256(data).hexdigest(), summary["observationSHA256"])
        raw = scale.parse_manifest(data.decode(), stem)
        self.assertEqual(summary["candidateRevision"], revision)
        self.assertEqual(raw["fixture"]["corpus"], "kubernetes")
        self.assertEqual(raw["worktreeState"], state)
        self.assertEqual(raw["platform"], {"os": "Linux", "arch": "x86_64"})
        self.assertEqual(raw["maxReferenceLoad1Before"], 3.0)
        self.assertEqual(raw["cache"]["goBuild"], "copied prepared fixture cache")
        report.verify_schedule(raw, False, False, None, 10)
        inputs = report.measurement_inputs(raw, False)
        with tempfile.TemporaryDirectory() as temporary:
            answers = Path(temporary) / "kubernetes-oracle.json"
            answers.write_bytes(gzip.decompress((EVIDENCE / "kubernetes-oracle.json.gz").read_bytes()))
            oracle, _, source = report.boundary.verify_inputs(inputs, answers, EVIDENCE / "gopls.manifest.json")
        digests = report.boundary.answer_digests(oracle, source["queries"], "identical")
        self.assertEqual(inputs["broker"]["sha256"], summary["brokerSHA256"])
        self.assertEqual(inputs["oracleSHA256"], summary["oracleSHA256"])
        self.assertEqual(len(raw["observations"]), 10)
        self.assertEqual((summary["cellsCompleted"], summary["cellsExpected"]), (10, 10))
        self.assertEqual((summary["failedCells"], summary["blockedCells"]), ([], []))
        trials = []
        for i in range(5):
            arms = [report.SHARED, report.ENGINE] if i % 2 == 0 else [report.ENGINE, report.SHARED]
            cells = {}
            for arm, row in zip(arms, raw["observations"][2 * i:2 * i + 2], strict=True):
                self.assertEqual((row["arm"], row["repeat"]), (arm, i))
                cells[arm] = report.observation(row, arm, False, digests, summary["brokerSHA256"], 3.0,
                                                contexts=10, batch=False, single=None, operations=None)
            trials.append({"repeat": i, "order": arms, "cells": cells})
        self.assertEqual(trials, summary["trials"])
        limits, budget = report.engine_corpus_budget.frozen_limits("kubernetes", raw["platform"], inputs=inputs)
        self.assertEqual(summary["corpusBudget"], budget)
        self.assertIsNotNone(limits)
        memory = report.paired_gate(trials, "steadyBytes", limits["steadyMemory"])
        answers = [report.paired_gate(trials, "firstCorrectMs", limits["firstCorrect"], pos)
                   for pos in range(10)]
        self.assertEqual(memory, summary["steadyMemoryGate"])
        self.assertEqual(answers, summary["firstCorrectMsByAttachment"])
        self.assertEqual(memory["status"], "PASS")
        missed = [i for i, gate in enumerate(answers, 1) if gate["status"] != "PASS"]
        self.assertEqual(missed, [1] if (revision, state) == (CONTROL, "identical") else [])
        self.assertEqual(summary["status"], "FAIL" if missed else "PASS")
