"""Verify the retained macOS x/tools answers, timing, memory and failed controls."""

import gzip
import hashlib
from pathlib import Path
import unittest

import scale
import scale_engine_navigation_report as report


EVIDENCE = Path(__file__).resolve().parents[1] / "research/qualification/results/worktrees-macos-x-tools"
REVISIONS = (
    "a0c73030da67272db105068720455b247b9fbb42",
    "89ad92e5cb787848626ba66a6e3cd07311855217",
    "edcf11bf1b3c7bd6bbe60458e22f6c28a6ba4940",
)

# The historical misses include later clients on the edited trees.
MISSES = {
    ("a0c73030", "identical", "warm"): [1],
    ("a0c73030", "diverged", "warm"): [1, 2, 3, 4, 5, 8, 9],
    ("a0c73030", "diverged", "cold"): [1, 2, 3, 4, 7, 9],
    ("89ad92e5", "identical", "warm"): [1],
    ("89ad92e5", "diverged", "warm"): [1, 3],
    ("89ad92e5", "diverged", "cold"): [1, 3, 4],
}


class MacAttachments(unittest.TestCase):
    def test_paired_runs(self):
        for revision in REVISIONS:
            for state in ("identical", "diverged"):
                for cache in ("warm", "cold"):
                    with self.subTest(revision=revision[:8], state=state, cache=cache):
                        self.check_record(revision, state, cache)

    def check_record(self, revision, state, cache):
        directory = EVIDENCE / revision[:8]
        stem = f"mem-x-tools-{state}-{cache}-10"
        summary = scale.read_manifest(directory / (stem + "-summary.json"))
        data = gzip.decompress((directory / (stem + ".json.gz")).read_bytes())
        self.assertEqual(hashlib.sha256(data).hexdigest(), summary["observationSHA256"])
        raw = scale.parse_manifest(data.decode(), stem)
        self.assertEqual(summary["candidateRevision"], revision)
        self.assertEqual(raw["fixture"]["corpus"], "x-tools")
        self.assertEqual(raw["worktreeState"], state)
        self.assertEqual(raw["platform"], {"os": "darwin", "architecture": "arm64"})
        self.assertEqual(raw["maxReferenceLoad1Before"], 1.5)
        self.assertEqual(raw["cache"]["goBuild"].startswith("empty"), cache == "cold")
        report.verify_schedule(raw, True, False, None, 10)
        inputs = report.measurement_inputs(raw, True)
        oracle, _, source = report.boundary.verify_inputs(inputs, EVIDENCE / "answer.json",
                                                         EVIDENCE / "gopls.manifest.json")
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
                self.assertEqual((row["mode"], row["repeat"]), (arm, i))
                cells[arm] = report.observation(row, arm, True, digests, summary["brokerSHA256"], 1.5,
                                                contexts=10, batch=False, single=None, operations=None)
            trials.append({"repeat": i, "order": arms, "cells": cells})
        self.assertEqual(trials, summary["trials"])
        memory = report.paired_gate(trials, "steadyBytes", 0.70)
        answers = [report.paired_gate(trials, "firstCorrectMs", 1.10, pos) for pos in range(10)]
        self.assertEqual(memory, summary["steadyMemoryGate"])
        self.assertEqual(answers, summary["firstCorrectMsByAttachment"])
        self.assertEqual(memory["status"], "PASS")
        missed = [i for i, gate in enumerate(answers, 1) if gate["status"] != "PASS"]
        self.assertEqual(missed, MISSES.get((revision[:8], state, cache), []))
        self.assertEqual(summary["status"], "FAIL" if missed else "PASS")
