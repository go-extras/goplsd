#!/usr/bin/env python3
"""Validate and reduce paired method-reference study observations."""

import argparse
import json
import re
import statistics
from pathlib import Path


def median(values):
    return statistics.median(values)


def paired_ratio(baseline, candidate, field):
    ratios = [candidate[round_number][field] / baseline[round_number][field]
              for round_number in sorted(baseline)]
    return {"median": median(ratios), "range": [min(ratios), max(ratios)]}


def load(path):
    with path.open(encoding="utf-8") as source:
        value = json.load(source)
    match = re.fullmatch(r"(baseline|candidate)-(\d+)\.json", path.name)
    if not match or value.get("label") != match.group(1):
        raise ValueError(f"unexpected observation name or label: {path.name}")
    if value.get("expectation") != value["label"]:
        raise ValueError(f"unvalidated expectation in {path.name}")
    if value["coverage"] != value["update"]["coverage"]:
        raise ValueError(f"coverage changed after the edit in {path.name}")
    return int(match.group(2)), value


def compact(value):
    return {
        "revision": value["revision"],
        "attachWallNanos": value["attach"]["wallNanos"],
        "updateWallNanos": value["update"]["wallNanos"],
        "factIndexNanos": value["update"]["work"]["stageNanos"]["fact-index"],
        "artifactFileBytes": value["artifact"]["fileBytes"],
        "queryP50Nanos": value["query"]["p50Nanos"],
        "queryP95Nanos": value["query"]["p95Nanos"],
        "queryTotalNanos": value["query"]["totalNanos"],
        "queryCalls": value["query"]["calls"],
    }


def coverage(value):
    return {
        "total": value["coverage"]["Total"],
        "complete": value["coverage"]["Complete"],
        "refused": value["coverage"]["Refused"],
        "refusalReasons": value["coverage"]["refusalReasons"],
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("observations", nargs="+", type=Path)
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()

    groups = {"baseline": {}, "candidate": {}}
    full = {}
    for path in args.observations:
        round_number, value = load(path)
        label = value["label"]
        if round_number in groups[label]:
            raise ValueError(f"duplicate {label} round {round_number}")
        groups[label][round_number] = compact(value)
        full[(label, round_number)] = value
    if sorted(groups["baseline"]) != [1, 2, 3, 4, 5] or sorted(groups["candidate"]) != [1, 2, 3, 4, 5]:
        raise ValueError("five paired rounds are required")

    first_baseline = full[("baseline", 1)]
    first_candidate = full[("candidate", 1)]
    invariant = ("corpus", "environment")
    expected_query_workload = {
        field: first_baseline["query"][field]
        for field in ("scope", "iterations", "calls")
    }
    for value in full.values():
        for field in invariant:
            if value[field] != first_baseline[field]:
                raise ValueError(f"mismatched {field}")
        query_workload = {
            field: value["query"][field]
            for field in ("scope", "iterations", "calls")
        }
        if query_workload != expected_query_workload:
            raise ValueError("mismatched query workload")
    for label, rows in groups.items():
        expected_coverage = coverage(full[(label, 1)])
        expected_revision = rows[1]["revision"]
        for round_number, row in rows.items():
            if row["revision"] != expected_revision:
                raise ValueError(f"mismatched {label} revision")
            if coverage(full[(label, round_number)]) != expected_coverage:
                raise ValueError(f"unstable {label} coverage")

    metrics = ["attachWallNanos", "updateWallNanos", "factIndexNanos", "artifactFileBytes",
               "queryP50Nanos", "queryP95Nanos", "queryTotalNanos"]
    summary = {}
    for field in metrics:
        baseline_values = [groups["baseline"][round_number][field] for round_number in range(1, 6)]
        candidate_values = [groups["candidate"][round_number][field] for round_number in range(1, 6)]
        summary[field] = {
            "baselineMedian": median(baseline_values),
            "candidateMedian": median(candidate_values),
            "pairedCandidateOverBaseline": paired_ratio(groups["baseline"], groups["candidate"], field),
        }

    baseline_coverage = coverage(first_baseline)
    candidate_coverage = coverage(first_candidate)
    result = {
        "format": 1,
        "corpus": first_baseline["corpus"],
        "environment": first_baseline["environment"],
        "coverage": {
            "baseline": baseline_coverage,
            "candidate": candidate_coverage,
            "additionalCompleteQueries": candidate_coverage["complete"] - baseline_coverage["complete"],
            "completePercentagePointIncrease":
                100 * (candidate_coverage["complete"] - baseline_coverage["complete"]) / baseline_coverage["total"],
        },
        "workload": {
            "pairedRounds": 5,
            "iterationsPerRound": first_baseline["query"]["iterations"],
            "queryScope": first_baseline["query"]["scope"],
        },
        "summary": summary,
        "rounds": {label: [dict(round=round_number, **groups[label][round_number])
                            for round_number in range(1, 6)]
                   for label in ("baseline", "candidate")},
    }
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with args.output.open("x", encoding="utf-8") as destination:
        json.dump(result, destination, indent=2, sort_keys=True)
        destination.write("\n")


if __name__ == "__main__":
    main()
