#!/usr/bin/env python3
"""Validate and summarize an indexed broker-binary A/B."""

import argparse
import hashlib
import json
import math
from pathlib import Path
import statistics

import scale
import scale_indexed_report as report


def percentile(values, fraction):
    ordered = sorted(values)
    return ordered[math.ceil(fraction * len(ordered)) - 1]


def summarize(raw):
    inputs = raw["driverInputs"]
    repeats = raw["workload"]["repeats"]
    if type(repeats) is not int or repeats < 1 or len(raw["observations"]) != repeats * 2:
        raise ValueError("A/B does not contain its recorded number of complete pairs")
    groups = {"baseline": [], "candidate": []}
    rounds = {}
    pseudo = {
        "samples": inputs["samples"],
    }
    for item in raw["observations"]:
        row = report.validated(item["observation"], pseudo)
        values = [sample["ms"] for client in row["warm"] for sample in client]
        if len(values) != raw["workload"]["contexts"] * raw["workload"]["requestsPerAgent"]:
            raise ValueError("A/B cell has an incomplete request cohort")
        steady_pss = row.get("steadyPSSBytes")
        if steady_pss is None:
            raise ValueError("A/B cell has no steady PSS measurement")
        cell = {
            "repeat": item["repeat"],
            "position": item["position"],
            "n": len(values),
            "p50Ms": statistics.median(values),
            "p95Ms": percentile(values, .95),
            "attachTotalSeconds": sum(item["elapsedMs"] for item in row["initial"]) / 1000,
            "attachCPUSeconds": row["attachCPUSeconds"],
            "warmWallSeconds": row["warmWallMs"] / 1000,
            "warmCPUSeconds": row["warmCPUSeconds"],
            "steadyPSSMiB": steady_pss / (1 << 20),
        }
        if "warmService" in row:
            cell["inventoryScans"] = row["warmService"]["indexedInventoryScanDelta"]
            cell["proofAttempts"] = row["warmService"]["indexedProofAttemptsDelta"]
        groups[item["build"]].extend(values)
        pair = rounds.setdefault(item["repeat"], {})
        if item["build"] in pair:
            raise ValueError("A/B contains a duplicate repeat/build observation")
        pair[item["build"]] = cell
    if set(rounds) != set(range(repeats)) or any(
            set(pair) != {"baseline", "candidate"} for pair in rounds.values()):
        raise ValueError("A/B round is incomplete")
    paired = []
    for repeat in sorted(rounds):
        pair = rounds[repeat]
        paired.append({
            "repeat": repeat,
            "order": [name for name, _ in sorted(pair.items(), key=lambda item: item[1]["position"])],
            "baseline": pair["baseline"],
            "candidate": pair["candidate"],
            "candidateToBaselineP50": pair["candidate"]["p50Ms"] / pair["baseline"]["p50Ms"],
            "candidateToBaselineP95": pair["candidate"]["p95Ms"] / pair["baseline"]["p95Ms"],
            "candidateToBaseline": {
                key: pair["candidate"][key] / pair["baseline"][key]
                for key in ("attachTotalSeconds", "attachCPUSeconds", "warmWallSeconds",
                            "warmCPUSeconds", "steadyPSSMiB")
            },
        })
    builds = {}
    for name, values in groups.items():
        builds[name] = {
            "n": len(values),
            "p50Ms": statistics.median(values),
            "p95Ms": percentile(values, .95),
            "minMs": min(values),
            "maxMs": max(values),
        }
        for key in ("attachTotalSeconds", "attachCPUSeconds", "warmWallSeconds", "warmCPUSeconds", "steadyPSSMiB"):
            cells = [pair[name][key] for pair in rounds.values()]
            builds[name][key] = {
                "median": statistics.median(cells),
                "min": min(cells),
                "max": max(cells),
            }
        for key in ("inventoryScans", "proofAttempts"):
            cells = [pair[name][key] for pair in rounds.values() if key in pair[name]]
            if cells:
                if len(cells) != repeats:
                    raise ValueError(f"only part of the {name} cells record {key}")
                builds[name][key] = {
                    "median": statistics.median(cells),
                    "min": min(cells),
                    "max": max(cells),
                }
    builds["candidate"]["toBaselineP50"] = builds["candidate"]["p50Ms"] / builds["baseline"]["p50Ms"]
    builds["candidate"]["toBaselineP95"] = builds["candidate"]["p95Ms"] / builds["baseline"]["p95Ms"]
    return {
        "observationsSHA256": hashlib.sha256(
            json.dumps(raw["observations"], sort_keys=True, separators=(",", ":")).encode()
        ).hexdigest(),
        "workload": raw["workload"],
        "platform": raw["platform"],
        "filesystem": raw["filesystem"],
        "environment": {
            "loadOneMinuteRange": [
                min(item["hostLoadBefore"][0] for item in raw["observations"]),
                max(item["hostLoadAfter"][0] for item in raw["observations"]),
            ],
            "minimumFreeSystemDescriptors": min(
                min(item["freeSystemDescriptorsBefore"], item["freeSystemDescriptorsAfter"])
                for item in raw["observations"]
            ),
            "descriptorGuard": raw["descriptorGuard"],
        },
        "builds": builds,
        "paired": paired,
        "pairedMedianCandidateToBaselineP50": statistics.median(
            pair["candidateToBaselineP50"] for pair in paired
        ),
        "pairedMedianCandidateToBaselineP95": statistics.median(
            pair["candidateToBaselineP95"] for pair in paired
        ),
        "pairedMedianCandidateToBaseline": {
            key: statistics.median(pair["candidateToBaseline"][key] for pair in paired)
            for key in paired[0]["candidateToBaseline"]
        },
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.output.exists():
        parser.error("select a new output file")
    raw = json.loads(args.input.read_text(encoding="utf-8"))
    scale.dump(args.output, summarize(raw))


if __name__ == "__main__":
    main()
