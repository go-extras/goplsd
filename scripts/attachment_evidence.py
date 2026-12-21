"""Offline checks for published Linux editor attachment pairs."""

import gzip
import hashlib
from pathlib import Path
import tempfile

import scale
import scale_engine_navigation_report as report


def check_record(case, directory, revision, corpus, state, *, max_load, oracle_root=None,
                 backend="backend.json", missing=False):
    """Check all recording fields used by the gates. The ZIP is verified separately."""
    oracle_root = oracle_root or directory
    stem = f"mem-{corpus}-{state}-warm-10" + ("-missing-pss" if missing else "")
    summary = scale.read_manifest(directory / (stem + "-summary.json"))
    data = gzip.decompress((directory / (stem + ".json.gz")).read_bytes())
    case.assertEqual(hashlib.sha256(data).hexdigest(), summary["observationSHA256"])
    raw = scale.parse_manifest(data.decode(), stem)
    case.assertEqual(summary["candidateRevision"], revision)
    case.assertEqual(raw["fixture"]["corpus"], corpus)
    case.assertEqual(raw["worktreeState"], state)
    case.assertEqual(raw["platform"], {"os": "Linux", "arch": "x86_64"})
    case.assertEqual(raw["maxReferenceLoad1Before"], max_load)
    case.assertEqual(raw["cache"]["goBuild"], "copied prepared fixture cache")
    report.verify_schedule(raw, False, False, None, 10)
    inputs = report.measurement_inputs(raw, False)
    with tempfile.TemporaryDirectory() as temporary:
        answers = Path(temporary) / f"{corpus}-oracle.json"
        answers.write_bytes(gzip.decompress((oracle_root / f"{corpus}-oracle.json.gz").read_bytes()))
        oracle, _, source = report.boundary.verify_inputs(inputs, answers, oracle_root / backend)
    digests = report.boundary.answer_digests(oracle, source["queries"], "identical")
    case.assertEqual(inputs["broker"]["sha256"], summary["brokerSHA256"])
    case.assertEqual(inputs["oracleSHA256"], summary["oracleSHA256"])
    case.assertEqual(len(raw["observations"]), 10)
    case.assertEqual(summary["cellsExpected"], 10)
    case.assertEqual(summary["cellsCompleted"], 9 if missing else 10)
    case.assertEqual(summary["failedCells"], [])
    blocked = []
    trials = []
    for i in range(5):
        arms = [report.SHARED, report.ENGINE] if i % 2 == 0 else [report.ENGINE, report.SHARED]
        cells = {}
        for arm, row in zip(arms, raw["observations"][2 * i:2 * i + 2], strict=True):
            case.assertEqual((row["arm"], row["repeat"]), (arm, i))
            case.assertIs(row["complete"], True)
            case.assertFalse(row.get("oomKills"))
            case.assertNotIn("failure", row)
            cells[arm] = report.observation(row, arm, False, digests, summary["brokerSHA256"], max_load,
                                            contexts=10, batch=False, single=None, operations=None)
            if cells[arm]["steadyBytes"] is None:
                indexes = [j for j, sample in enumerate(row["steady"]) if sample["pssBytes"] is None]
                blocked.append((i, arm, indexes))
        trials.append({"repeat": i, "order": arms, "cells": cells})
    case.assertEqual(blocked, [(1, report.SHARED, [1])] if missing else [])
    case.assertEqual(blocked, [(r["repeat"], r["arm"], r["missingSampleIndexes"])
                               for r in summary["blockedCells"]])
    case.assertEqual(trials, summary["trials"])
    if corpus in ("ptah", "x-tools"):
        limits = {"steadyMemory": .70, "firstCorrect": 1.10}
        case.assertNotIn("corpusBudget", summary)
    else:
        limits, budget = report.engine_corpus_budget.frozen_limits(corpus, raw["platform"], inputs=inputs)
        case.assertEqual(summary["corpusBudget"], budget)
        case.assertIsNotNone(limits)
    memory = report.paired_gate(trials, "steadyBytes", limits["steadyMemory"])
    answers = [report.paired_gate(trials, "firstCorrectMs", limits["firstCorrect"], pos)
               for pos in range(10)]
    case.assertEqual(memory, summary["steadyMemoryGate"])
    case.assertEqual(answers, summary["firstCorrectMsByAttachment"])
    return summary
