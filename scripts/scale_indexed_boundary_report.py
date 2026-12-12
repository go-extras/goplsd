#!/usr/bin/env python3
"""Validate and reduce a paced 10-to-11 indexed boundary observation."""

import argparse
import json
from pathlib import Path
import re

import scale
import scale_indexed_boundary as boundary


ENGINE_CPU_LIMITS = {"identical": 0.50, "body": 0.50, "api": 1.00}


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


def qualify_ptah(raw, oracle_path, backend_manifest, candidate_revision):
    """Reduce only the frozen Ptah workload, preserving every paired result."""
    plan_path = boundary.oracle.BASE_MANIFEST.parents[1] / "qualification/shared-engine-ptah.json"
    pin = json.loads(plan_path.read_text(encoding="utf-8"))
    base_path = boundary.oracle.BASE_MANIFEST
    plan = json.loads(base_path.read_text(encoding="utf-8"))
    protocol = plan["comparison"]
    profile = plan["profile"]
    fixture = raw["fixture"]
    answers = json.loads(oracle_path.read_text(encoding="utf-8"))
    backend = json.loads(backend_manifest.read_text(encoding="utf-8"))
    expected_arms = {boundary.benchmark.ENGINE, boundary.benchmark.SHARED}
    tools = raw["tools"]
    if (
        pin["baseManifestSHA256"] != scale.digest(base_path)
        or fixture["manifestSHA256"] != scale.digest(plan_path)
        or fixture["corpus"] != pin["frozenCorpus"]
        or fixture["revision"] != plan["corpora"][fixture["corpus"]]["revision"]
        or raw["oracleSHA256"] != scale.digest(oracle_path)
        or answers["manifestSHA256"] != fixture["manifestSHA256"]
        or answers["corpus"] != fixture["corpus"]
        or answers["tools"] != tools
        or tools["goVersion"] != pin["qualification"]["goVersion"]
        or tools["goExecutableSHA256"] != fixture["goExecutableSHA256"]
        or tools["backendManifestSHA256"] != raw["backendManifestSHA256"]
        or scale.digest(backend_manifest) != tools["backendManifestSHA256"]
        or backend["format"] != 1
        or backend["binarySHA256"] != tools["backendExecutableSHA256"]
        or backend["goVersion"].split()[2:3] != [tools["goVersion"]]
        or any(backend.get(key) != value for key, value in pin["qualification"]["backendManifest"].items())
        or answers.get("analysisTarget") != fixture.get("analysisTarget")
        or answers.get("smoke") is not False
        or raw.get("oracleSmoke") is not False
        or raw["indexTests"] != profile["tests"]
        or answers["indexTests"] != profile["tests"]
        or raw["profile"] != profile["environment"]
    ):
        raise ValueError("fixture, oracle, profile, and tools must match the frozen Ptah plan")
    build = raw["broker"]["build"].splitlines()
    if (
        re.fullmatch(r"[a-f0-9]{40}", candidate_revision) is None
        or f"\tbuild\tvcs.revision={candidate_revision}" not in build
        or "\tbuild\tvcs.modified=false" not in build
    ):
        raise ValueError("the broker must be built from the specified clean revision")
    if (
        len(raw["arms"]) != len(expected_arms) or set(raw["arms"]) != expected_arms
        or tuple(raw["scenarios"]) != boundary.SCENARIOS
        or raw["repeats"] != protocol["repetitions"]
        or raw["initialContexts"] != protocol["initialWorktrees"]
        or raw["backgroundPairs"] != protocol["initialWorktrees"]
        or any(raw.get(field) != protocol[field] for field in (
            "queryWorkers", "warmRoundsPerWorktree", "scheduledInitialAdmissionSpacingSeconds",
        ))
        or raw["cacheState"] != "per-cell copy of prepared Go caches; fresh gopls analysis cache"
        or not raw["host"]
    ):
        raise ValueError("the measured schedule must match the frozen Ptah plan")

    rows = raw["observations"]
    repeats = range(raw["repeats"])
    expected_cells = {(repeat, arm, case) for repeat in repeats for arm in expected_arms for case in boundary.SCENARIOS}
    keys = {(row["repeat"], row["arm"], row["scenario"]) for row in rows}
    if len(keys) != len(rows) or not keys <= expected_cells:
        raise ValueError("the run contains duplicate or unexpected cells")

    gates = {}
    for scenario, limit in ENGINE_CPU_LIMITS.items():
        paired = boundary.paired_engine_cpu(rows, scenario, repeats)
        ratio = paired["medianRatio"]
        status = "BLOCKED" if ratio is None else "PASS" if ratio <= limit else "FAIL"
        gates[scenario] = dict(paired, status=status, maxRatio=limit)
    return {
        "format": 1,
        "candidateRevision": candidate_revision,
        "observationSHA256": None,
        "fixture": fixture,
        "host": raw["host"],
        "tools": tools,
        "brokerSHA256": raw["broker"]["sha256"],
        "oracleSHA256": raw["oracleSHA256"],
        "harnessSHA256": raw["harnessSHA256"],
        "cellsExpected": len(expected_cells),
        "cellsCompleted": sum(row.get("complete", False) for row in rows),
        "incrementalCPUGates": gates,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--candidate", help="produce a frozen Ptah qualification report for this Git SHA")
    parser.add_argument("--oracle", type=Path, help="independent answers used in the Ptah qualification")
    parser.add_argument("--backend-manifest", type=Path, help="build manifest of the private gopls used in the qualification")
    args = parser.parse_args()
    if any((args.candidate, args.oracle, args.backend_manifest)) and not all((args.candidate, args.oracle, args.backend_manifest)):
        parser.error("--candidate, --oracle, and --backend-manifest must be supplied together")
    raw = json.loads(args.input.read_text(encoding="utf-8"))
    result = qualify_ptah(raw, args.oracle, args.backend_manifest, args.candidate) if args.candidate else summarize(raw)
    result["observationSHA256"] = scale.digest(args.input)
    scale.dump(args.output, result)


if __name__ == "__main__":
    main()
