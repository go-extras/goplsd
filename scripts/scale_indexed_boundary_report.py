#!/usr/bin/env python3
"""Validate and reduce a paced 10-to-11 indexed boundary observation."""

import argparse
import json
from pathlib import Path
import re
import statistics

import acceptance_runtime
import release
import scale
import scale_indexed_boundary as boundary


ENGINE_CPU_LIMITS = {"identical": 0.50, "body": 0.50, "api": 1.00}
FIRST_ANSWER_LIMIT = 1.10


def gate(timings, limit):
    ratio = timings["medianRatio"]
    return dict(timings, status="BLOCKED" if ratio is None else "PASS" if ratio <= limit else "FAIL",
                maxRatio=limit)


def paired_first_answer(rows, scenario, repeats):
    times = {
        (row["repeat"], row["arm"]): row["boundary"]["added"].get("firstCorrectMs")
        for row in rows if row.get("complete") and row["scenario"] == scenario
    }
    pairs = []
    for repeat in repeats:
        candidate = times.get((repeat, boundary.benchmark.ENGINE))
        baseline = times.get((repeat, boundary.benchmark.SHARED))
        ratio = (candidate / baseline if boundary.valid_cpu_seconds(candidate) and candidate > 0
                 and boundary.valid_cpu_seconds(baseline) and baseline > 0 else None)
        pairs.append({"repeat": repeat, "engineMs": candidate, "sharedGoplsMs": baseline, "ratio": ratio})
    ratios = [pair["ratio"] for pair in pairs if boundary.valid_cpu_seconds(pair["ratio"])]
    return {"pairs": pairs, "medianRatio": statistics.median(ratios) if len(ratios) == len(pairs) else None}


def verify_broker(raw, candidate_revision, archive, sha256):
    """Check a VCS-stamped build or the independently reproduced standalone package."""
    broker = raw["broker"]
    if not release.HEX.fullmatch(broker["sha256"]):
        raise ValueError("the measured broker must have a SHA-256 digest")
    if archive is None and sha256 is None:
        build = broker["build"].splitlines()
        if (
            re.fullmatch(r"[a-f0-9]{40}", candidate_revision) is None
            or f"\tbuild\tvcs.revision={candidate_revision}" not in build
            or "\tbuild\tvcs.modified=false" not in build
        ):
            raise ValueError("the broker must be built from the specified clean revision")
        return {}
    if archive is None or sha256 is None:
        raise ValueError("a standalone candidate needs both its archive and SHA-256")

    # release.py uses -buildvcs=false for reproducible packages. Read the
    # revision only after verifying the ZIP and every file in its inventory.
    package = release.verify_archive(archive, sha256, engine=True)
    target = acceptance_runtime.platform_target(raw["platform"]["os"], raw["platform"]["arch"])
    if (
        package.get("dirty") is not False
        or package["revision"] != candidate_revision
        or package["goos"] not in ("linux", "darwin")
        or package["goos"] + "/" + package["goarch"] != target
        or package["goVersion"] != raw["tools"]["goVersion"]
        or package["files"]["bin/goplsd"]["sha256"] != broker["sha256"]
    ):
        raise ValueError("the standalone archive must match the clean candidate, host, SDK, and broker")
    return {"archiveSHA256": sha256, "forkModules": package["engine"]["modules"]}


def verify_answers(rows, answers, protocol):
    digests = {case: [scale.semantic_digest(answer) for answer in answers["variants"][case]["answers"]]
               for case in ENGINE_CPU_LIMITS}
    initial = digests["identical"]
    if not all(digests.values()):
        raise ValueError("the oracle must provide answers for each Ptah scenario")

    def verify(samples, expected):
        if [sample.get("answerSHA256") for sample in samples] != expected:
            raise ValueError("a completed observation does not match the oracle query schedule")

    for row in rows:
        if not row.get("complete"):
            continue
        if len(row["initial"]) != protocol["initialWorktrees"] or len(row["warm"]) != protocol["initialWorktrees"]:
            raise ValueError("a completed observation must preserve every initial and warmed worktree")
        for observed in row["initial"]:
            verify(observed["pairs"], initial)
        warm = [initial[index % len(initial)] for index in range(protocol["warmRoundsPerWorktree"])]
        for observed in row["warm"]:
            verify(observed, warm)
        verify(row["boundary"]["background"], [initial[0]] * protocol["initialWorktrees"])
        if row["scenario"] != "ten-only":
            verify(row["boundary"]["added"]["pairs"], digests[row["scenario"]])
        elif row["boundary"]["added"] is not None:
            raise ValueError("the ten-only control must not admit another worktree")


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

    verify_answers(rows, answers, protocol)
    completed = sum(row.get("complete", False) for row in rows)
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
        "cellsCompleted": completed,
        "oracleAnswerGate": {"status": "PASS" if completed == len(expected_cells) else "BLOCKED"},
        "incrementalCPUGates": {
            scenario: gate(boundary.paired_engine_cpu(rows, scenario, repeats), limit)
            for scenario, limit in ENGINE_CPU_LIMITS.items()
        },
        "firstCorrectAnswerGates": {
            scenario: gate(paired_first_answer(rows, scenario, repeats), FIRST_ANSWER_LIMIT)
            for scenario in ENGINE_CPU_LIMITS
        },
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
