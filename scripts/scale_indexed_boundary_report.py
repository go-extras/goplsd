#!/usr/bin/env python3
"""Validate and reduce a paced 10-to-11 indexed boundary observation."""

import argparse
import hashlib
from pathlib import Path
import re
import statistics
import zipfile

import acceptance_runtime
import acceptance_verdict
import attached_worktree
import engine_corpus_budget
import release
import scale
import scale_indexed_boundary as boundary
import steady_admission


ENGINE_CPU_LIMITS = {"identical": 0.50, "body": 0.50, "api": 1.00}
FIRST_ANSWER_LIMIT = 1.10


def gate(timings, limit):
    ratio = timings["medianRatio"]
    return dict(timings, status="BLOCKED" if ratio is None or limit is None else "PASS" if ratio <= limit else "FAIL",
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


def answer_digests(answers, queries, case):
    results = answers["variants"][case]["answers"]
    if len(results) != len(queries) or any(
        not isinstance(answer, dict) or set(answer) != set(query["operations"])
        for query, answer in zip(queries, results, strict=True)
    ):
        raise ValueError("the oracle must cover every frozen query and operation")
    return [scale.semantic_digest(answer) for answer in results]


def verify_answers(rows, answers, protocol, queries, *, edit_plan=None):
    digests = {case: answer_digests(answers, queries, case) for case in ENGINE_CPU_LIMITS}
    initial = digests["identical"]

    def verify(samples, expected):
        if [sample.get("answerSHA256") for sample in samples] != expected:
            raise ValueError("a completed observation does not match the oracle query schedule")

    for row in rows:
        if not row.get("complete"):
            continue
        if len(row["initial"]) != protocol["initialWorktrees"] or len(row["warm"]) != protocol["initialWorktrees"]:
            raise ValueError("a completed observation must preserve every initial and warmed worktree")
        for index, observed in enumerate(row["initial"]):
            if observed.get("scheduledOffsetMs") != index * protocol["scheduledInitialAdmissionSpacingSeconds"] * 1000:
                raise ValueError("the initial admission spacing must match the frozen schedule")
            verify(observed["pairs"], initial)
        warm = [initial[index % len(initial)] for index in range(protocol["warmRoundsPerWorktree"])]
        for observed in row["warm"]:
            verify(observed, warm)
        verify(row["boundary"]["background"], [initial[0]] * protocol["initialWorktrees"])
        if edit_plan is not None:
            attached_worktree.check_answers(edit_plan, row, digests)
        elif row["scenario"] != "ten-only":
            verify(row["boundary"]["added"]["pairs"], digests[row["scenario"]])
        elif row["boundary"]["added"] is not None:
            raise ValueError("the ten-only control must not admit another worktree")
        engine_corpus_budget.check_boundary_timing(row["boundary"])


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
    for key in ("host", "profile", "indexTests", "workspace", "oracleSmoke", "cacheState",
                "routingHarnessSHA256", "resourceSamplerSHA256"):
        if key in raw:
            result[key] = raw[key]
    return result


def verified_engine_work(raw, rows, initial, *, attached=False):
    """Report broker-wide work between the two session checks, including the ten-only control."""
    samples = []
    for row in rows:
        if not row["complete"] or row["arm"] != boundary.benchmark.ENGINE:
            continue
        before_count = initial + int(attached)
        after_count = initial + int(attached or row["scenario"] != "ten-only")
        for field, count in (("serviceBefore", before_count), ("serviceAfter", after_count)):
            state = boundary.benchmark.validate_engine_state(row.get(field), count)
            if raw["format"] in (2, 3) and state.get("brokerSHA256") != raw["broker"]["sha256"]:
                raise ValueError("the engine observation must identify the measured broker")
        before, after = row["serviceBefore"], row["serviceAfter"]
        # A new engine can run the same binary and already have higher counters.
        epoch = before.get("epoch")
        if type(epoch) is not int or epoch <= 0 or type(after.get("epoch")) is not int or after["epoch"] != epoch:
            raise ValueError("the work samples must come from the same engine epoch")
        samples.append({
            "repeat": row["repeat"],
            "scenario": row["scenario"],
            "delta": steady_admission.work_delta(before, after),
            "gaugesBefore": {key: before["work"][key] for key in steady_admission.GAUGES},
            "gaugesAfter": {key: after["work"][key] for key in steady_admission.GAUGES},
        })
    return samples


def verify_inputs(raw, oracle_path, backend_manifest):
    """Reconstruct the frozen workload independently of the caller's environment."""
    fixture = raw["fixture"]
    corpus = fixture["corpus"]
    if corpus not in ("ptah", "x-tools", *engine_corpus_budget.NEW_CORPORA):
        raise ValueError("boundary qualification requires a frozen engine corpus")
    pin = boundary.oracle.engine_manifest(corpus)
    manifests = {hashlib.sha256(boundary.oracle.engine_manifest_bytes(pin)).hexdigest()}
    if corpus == "ptah":
        # The original Ptah cohorts used the checked-in JSON's field order.
        manifests.add(scale.digest(boundary.oracle.ENGINE_MANIFEST))
    plan = boundary.oracle.qualification_protocol(pin)
    source = plan["corpora"][corpus]
    protocol = plan["comparison"]
    profile = plan["profile"]
    # A vendored workspace discovers go.work in each checkout. Derive
    # the expected setting from the pinned corpus, never from the run.
    environment = dict(profile["environment"])
    if source.get("workspace", False):
        environment.pop("GOWORK", None)
    answers, oracle_digest = scale.read_manifest_with_digest(oracle_path)
    backend, manifest_digest = scale.read_manifest_with_digest(backend_manifest)
    tools = raw["tools"]
    if (
        fixture["manifestSHA256"] not in manifests
        or fixture["revision"] != source["revision"]
        or raw["oracleSHA256"] != oracle_digest
        or answers["manifestSHA256"] != fixture["manifestSHA256"]
        or answers["corpus"] != fixture["corpus"]
        or answers["tools"] != tools
        or tools["goVersion"] != pin["qualification"]["goVersion"]
        or tools["goExecutableSHA256"] != fixture["goExecutableSHA256"]
        or tools["backendManifestSHA256"] != raw["backendManifestSHA256"]
        or manifest_digest != tools["backendManifestSHA256"]
        or backend["format"] != 1
        or backend["binarySHA256"] != tools["backendExecutableSHA256"]
        or backend["goVersion"].split()[2:3] != [tools["goVersion"]]
        or any(backend.get(key) != value for key, value in pin["qualification"]["backendManifest"].items())
        or answers.get("analysisTarget") != fixture.get("analysisTarget")
        or answers.get("layoutProbeSHA256")
        or answers.get("smoke") is not False
        or raw.get("oracleSmoke") is not False
        or raw["indexTests"] != profile["tests"]
        or answers["indexTests"] != profile["tests"]
        or raw["profile"] != environment
    ):
        raise ValueError(f"fixture, oracle, profile, and tools must match the frozen {corpus} plan")
    return answers, protocol, source


def reference_load_gate(raw, rows, expected):
    limit = raw.get("maxReferenceLoad1Before")
    if limit is None:
        return {"status": "BLOCKED", "reason": "the recording has no per-cell idle load limit"}
    acceptance_verdict.require(acceptance_verdict.metric(limit), "invalid frozen admission load limit")
    observed = [row for row in rows if row["complete"]]
    for row in observed:
        acceptance_verdict.require_reference_start(row.get("referenceLoadBefore"), limit, row["arm"])
    return {"status": "PASS" if len(observed) == expected else "BLOCKED", "maxLoad1": limit,
            "observations": len(observed)}


def overall_status(result, rows):
    """Missing observations cannot hide a failure in a completed comparison."""
    gates = [result["referenceLoadGate"], result["oracleAnswerGate"],
             *result["incrementalCPUGates"].values(), *result["firstCorrectAnswerGates"].values()]
    if "corpusBudget" in result:
        gates.append(result["corpusBudget"])
    # The driver records a preflight stop separately and can resume it. A
    # measurement that started but failed stays in the observation list.
    failed = any(not row["complete"] and row.get("failurePhase") != "reference-preflight" for row in rows)
    if failed or any(gate["status"] == "FAIL" for gate in gates):
        return "FAIL"
    return "PASS" if all(gate["status"] == "PASS" for gate in gates) else "BLOCKED"


def qualify(raw, oracle_path, backend_manifest, candidate_revision, *, archive=None, sha256=None,
            edit_oracle=None):
    answers, protocol, source = verify_inputs(raw, oracle_path, backend_manifest)
    if raw.get("workspace", False) is not source.get("workspace", False):
        raise ValueError("the boundary workspace mode differs from the frozen corpus")
    fixture = raw["fixture"]
    corpus = fixture["corpus"]
    tools = raw["tools"]
    expected_arms = {boundary.benchmark.ENGINE, boundary.benchmark.SHARED}
    attached = edit_oracle is not None
    if attached:
        if raw["format"] != 3 or not archive:
            raise ValueError("saved edits require their own recording and a standalone archive")
        if raw.get("saveOnController") is not True:
            raise ValueError("a save must use the controller and leave the background pool unchanged")
        edit_plan = attached_worktree.checked_plan(edit_oracle, raw, source)
        scenarios = attached_worktree.CASES
    else:
        if raw["format"] not in (1, 2) or (archive is not None and raw["format"] != 2):
            raise ValueError("standalone qualification requires observations with running broker digests")
        edit_plan = None
        scenarios = boundary.SCENARIOS
    package = verify_broker(raw, candidate_revision, archive, sha256)
    if (
        len(raw["arms"]) != len(expected_arms) or set(raw["arms"]) != expected_arms
        or tuple(raw["scenarios"]) != scenarios
        or raw["repeats"] != protocol["repetitions"]
        or raw["initialContexts"] != protocol["initialWorktrees"]
        or raw["backgroundPairs"] != protocol["initialWorktrees"]
        or any(raw.get(field) != protocol[field] for field in (
            "queryWorkers", "warmRoundsPerWorktree", "scheduledInitialAdmissionSpacingSeconds",
        ))
        or raw["cacheState"] != "per-cell copy of prepared Go caches; fresh gopls analysis cache"
        or not raw["host"]
    ):
        raise ValueError(f"the measured schedule must match the frozen {corpus} plan")

    rows = raw["observations"]
    repeats = range(raw["repeats"])
    expected_cells = [(repeat, arm, case) for repeat in repeats
                      for arm in boundary.arm_order(raw["arms"], repeat) for case in scenarios]
    keys = [(row["repeat"], row["arm"], row["scenario"]) for row in rows]
    present = set(keys)
    if keys != [cell for cell in expected_cells if cell in present]:
        raise ValueError("the run contains duplicate, unexpected, or out-of-order cells")

    if any(type(row.get("complete")) is not bool for row in rows):
        raise ValueError("each observation must report a boolean completion status")
    if any(row["complete"] and ("failure" in row or "failurePhase" in row) for row in rows):
        raise ValueError("a completed observation cannot also report a failure")
    engine_work = verified_engine_work(raw, rows, protocol["initialWorktrees"], attached=attached)
    verify_answers(rows, answers, protocol, source["queries"], edit_plan=edit_plan)
    completed = sum(row.get("complete", False) for row in rows)
    cpu_limits, first_limit, budget = ENGINE_CPU_LIMITS, FIRST_ANSWER_LIMIT, None
    if not attached and corpus in engine_corpus_budget.NEW_CORPORA:
        # A new corpus has no historical threshold; a missing budget blocks its verdict.
        limits, budget = engine_corpus_budget.frozen_limits(corpus, raw["platform"], inputs=raw)
        cpu_limits = dict.fromkeys(ENGINE_CPU_LIMITS) if limits is None else limits["incrementalCPU"]
        first_limit = None if limits is None else limits["firstCorrect"]
    result = {
        "format": 1,
        "candidateRevision": candidate_revision,
        **package,
        "observationSHA256": None,
        "fixture": fixture,
        "host": raw["host"],
        "tools": tools,
        "brokerSHA256": raw["broker"]["sha256"],
        "oracleSHA256": raw["oracleSHA256"],
        "harnessSHA256": raw["harnessSHA256"],
        "cellsExpected": len(expected_cells),
        "cellsCompleted": completed,
        "engineWork": engine_work,
        "referenceLoadGate": reference_load_gate(raw, rows, len(expected_cells)),
        "oracleAnswerGate": {"status": "PASS" if completed == len(expected_cells) else "BLOCKED"},
        "incrementalCPUGates": {} if attached else {
            scenario: gate(boundary.paired_engine_cpu(rows, scenario, repeats), limit)
            for scenario, limit in cpu_limits.items()
        },
        "firstCorrectAnswerGates": {} if attached else {
            scenario: gate(paired_first_answer(rows, scenario, repeats), first_limit)
            for scenario in ENGINE_CPU_LIMITS
        },
    }
    if attached:
        result.update(workload="attached-edits", editOracleSHA256=raw["editOracleSHA256"],
                      editHarnessSHA256=raw["editHarnessSHA256"], affectedPackages=edit_plan["affectedPackages"],
                      editComparisons=attached_worktree.comparisons(rows, raw["arms"], repeats))
    if budget is not None:
        result["corpusBudget"] = budget
    if "resourceSamplerSHA256" in raw:
        result["resourceSamplerSHA256"] = raw["resourceSamplerSHA256"]
    result["status"] = overall_status(result, rows)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--candidate", help="qualify a frozen Ptah or x/tools run for this Git SHA")
    parser.add_argument("--oracle", type=Path, help="independent answers used in the qualification")
    parser.add_argument("--backend-manifest", type=Path, help="build manifest of the private gopls used in the qualification")
    parser.add_argument("--archive", type=Path, help="standalone engine ZIP used for the measured broker")
    parser.add_argument("--sha256", help="expected SHA-256 of the standalone ZIP")
    parser.add_argument("--attached-edits", type=Path, help="frozen probes for a saved-edit recording")
    args = parser.parse_args()
    if (args.archive is not None or args.sha256 is not None) and not (args.archive and args.sha256 and args.candidate):
        parser.error("--archive and --sha256 must be supplied together with --candidate")
    inputs = (args.candidate, args.oracle, args.backend_manifest)
    if any(value is not None for value in inputs) and not all(inputs):
        parser.error("--candidate, --oracle, and --backend-manifest must be supplied together")
    try:
        data = args.input.read_bytes()
        raw = scale.parse_manifest(data, args.input.name)
        if (args.attached_edits and not args.candidate) or (raw.get("format") == 3 and not args.attached_edits):
            parser.error("a saved-edit recording needs --attached-edits and the qualification inputs")
        if args.candidate:
            result = qualify(raw, args.oracle, args.backend_manifest, args.candidate, archive=args.archive,
                             sha256=args.sha256, edit_oracle=args.attached_edits)
        else:
            result = summarize(raw)
        result["observationSHA256"] = hashlib.sha256(data).hexdigest()
        scale.dump(args.output, result)
    except (ValueError, KeyError, TypeError, IndexError, AttributeError, ArithmeticError, OSError, zipfile.BadZipFile) as exc:
        parser.error(str(exc))
    if args.candidate:
        return {"PASS": 0, "FAIL": 1, "BLOCKED": 3}[result["status"]]
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
