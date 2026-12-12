#!/usr/bin/env python3
"""Validate and reduce a paced 10-to-11 indexed boundary observation."""

import argparse
import json
from pathlib import Path

import scale
import scale_indexed_boundary as boundary


def summarize(raw):
    expected = raw["repeats"] * len(raw["arms"]) * len(raw["scenarios"])
    observations = raw.get("observations", [])
    if len(observations) != expected or any(not row.get("complete") for row in observations):
        raise ValueError("boundary cohort is incomplete")
    keys = {(row["repeat"], row["arm"], row["scenario"]) for row in observations}
    if len(keys) != expected:
        raise ValueError("boundary cohort contains duplicate cells")
    declared = {
        (repeat, arm, scenario)
        for repeat in range(raw["repeats"])
        for arm in raw["arms"]
        for scenario in raw["scenarios"]
    }
    if keys != declared:
        raise ValueError("boundary cohort does not match the declared cells")
    summary = boundary.summarize(observations, raw["repeats"])
    result = {
        "format": 1,
        "observationSHA256": None,
        "fixture": raw["fixture"],
        "platform": raw["platform"],
        "tools": raw["tools"],
        "broker": raw["broker"],
        "harnessSHA256": raw["harnessSHA256"],
        "repeats": raw["repeats"],
        "summary": summary,
    }
    for key in ("host", "profile", "indexTests", "workspace", "oracleSmoke", "cacheState", "routingHarnessSHA256"):
        if key in raw:
            result[key] = raw[key]
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    raw = json.loads(args.input.read_text(encoding="utf-8"))
    result = summarize(raw)
    result["observationSHA256"] = scale.digest(args.input)
    scale.dump(args.output, result)


if __name__ == "__main__":
    main()
