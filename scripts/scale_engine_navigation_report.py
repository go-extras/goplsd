#!/usr/bin/env python3
"""Check a paired Ptah or x/tools navigation recording against a standalone engine ZIP."""

import argparse
import json
from pathlib import Path
import statistics
from typing import NamedTuple

from acceptance_runtime import platform_target
from acceptance_verdict import load_observation, metric, require, require_reference_start
import engine_corpus_budget
import scale
import scale_agent_worktrees_report as darwin
import scale_indexed_boundary_report as boundary
import scale_indexed_mcp as benchmark
import scale_indexed_report as indexed

ENGINE, SHARED = benchmark.ENGINE, benchmark.SHARED


class Single(NamedTuple):
    storage: str
    operation: str
    rounds: int


def measurement_inputs(raw, mac):
    """Normalize the two recording formats without substituting local tool identities."""
    profile = dict(raw["analysisProfile"])
    tools = raw["tools"]
    if mac:
        require(profile.pop("GOMAXPROCS", None) == "4", "unexpected macOS worker limit")
        platform = {"os": "Darwin", "arch": raw["platform"]["architecture"]}
        broker = tools["broker"]["sha256"]
        digests = {"goVersion": tools["go"]["version"].split()[2], "goExecutableSHA256": tools["go"]["sha256"],
                   "backendExecutableSHA256": tools["backend"]["sha256"], "backendManifestSHA256": tools["backendManifestSHA256"]}
        records = tools
    else:
        platform, broker, digests, records = raw["platform"], raw["brokerSHA256"], tools, raw
    host = raw["host"]
    require(platform["os"] == host["system"] and platform["arch"] == host["architecture"]
            and host["processor"] and host["logicalCPUs"] > 0 and host["memoryBytes"] > 0,
            "the recording must identify the measurement host")
    require(all(indexed.is_sha256(digests[key]) for key in ("goExecutableSHA256", "backendExecutableSHA256")),
            "the recording must include SDK and baseline digests")
    return {"fixture": raw["fixture"], "tools": digests, "profile": profile,
            "platform": platform, "broker": {"sha256": broker}, "indexTests": False if mac else raw["indexTests"],
            "oracleSmoke": raw["oracleSmoke"], "oracleSHA256": records["oracleSHA256"],
            "backendManifestSHA256": records["backendManifestSHA256"]}


def verify_schedule(raw, mac, batch, single, contexts, indexed_corpus=None):
    require(raw.get("engineBatch", False) is batch and raw.get("engineSingle") == (single.storage if single else None),
            "the requested protocol differs from the recording")
    schedule = raw if mac else raw["samples"]
    rounds = schedule["roundsPerContext" if mac else "warmRoundsPerContext"]
    if single:
        require(not batch and single.storage in ("default", "off") and single.operation in benchmark.oracle.OPERATIONS
                and type(single.rounds) is int and single.rounds in (1, 8)
                and schedule.get("operation") == single.operation and type(rounds) is int and rounds == single.rounds
                and schedule.get("warmSchedule") == "simultaneous-per-agent", "incorrect single-operation schedule")
    else:
        require(rounds == 8 and not schedule.get("operation")
                and (mac or schedule["warmSchedule"] == "sequential-per-agent"), "unexpected navigation schedule")
    if mac:
        valid = (raw["contexts"] == contexts and raw["clientsPerContext"] == 1
                 and raw["repetitions"] == 5 and not raw.get("seedCleanBase")
                 and raw["sourceScope"] == "saved non-test Go packages" and raw["memoryMetric"] == "physical-footprint")
        builds = ("empty per observation", "per-observation copy of prepared cache")
        modules, disk = "per-observation copy of prepared offline cache", "empty per observation"
    else:
        samples = raw["samples"]
        valid = (raw["platform"]["os"] == "Linux" and raw["scenarios"] == ["saved"] and raw["requestedContexts"] == [contexts]
                 and raw["variant"] == "identical" and raw["repeats"] == 5 and raw["smoke"] is False
                 and raw["limits"] == "extended" and not raw.get("saveVariant") and not raw.get("afterRestart")
                 and samples["clientsPerWorktree"] == 1)
        builds = ("empty per cell", "copied prepared fixture cache")
        modules, disk = "copied offline cache", "empty per cell"
    cache = raw["cache"]
    corpus = raw["fixture"]["corpus"]
    if indexed_corpus is not None:
        require((batch or single) and indexed_corpus in benchmark.INDEXED_CORPORA,
                "select an indexed corpus only for a single or batch run")
    if batch or single:
        require(corpus == (indexed_corpus or "ptah"), "the indexed corpus differs from the requested workload")
        require(cache["goBuild"] == builds[1], "the indexed run needs warm caches")
        if mac:
            require(raw["platform"]["architecture"] == "arm64" and raw["host"]["logicalCPUs"] == 18
                    and (not batch or raw["worktreeState"] == "diverged"),
                    "the macOS indexed run needs the 18-CPU Apple Silicon reference host and the required tree state")
        else:
            require(platform_target("Linux", raw["platform"]["arch"]) == "linux/amd64"
                    and raw.get("serviceRequestTimeoutSeconds") is None,
                    "the Linux indexed run needs amd64 with the default request timeout")
    candidate = benchmark.INDEXED_BATCH if batch else ENGINE
    if single:
        candidate = benchmark.INDEXED
    require(valid and corpus in ("ptah", "x-tools", *engine_corpus_budget.NEW_CORPORA)
            and not raw["fixture"].get("analysisTarget")
            and sorted(raw["arms"]) == sorted((candidate, SHARED)) and raw["worktreeState"] in ("identical", "diverged"),
            "expected the requested Ptah or x/tools saved navigation schedule")
    require(cache["goBuild"] in builds and cache["goModule"] == modules and cache["goplsDisk"] == disk,
            "each observation needs isolated Go and gopls caches")
    changes = raw.get("divergedChanges", {})
    require(isinstance(changes, dict), "invalid divergence record")
    if raw["worktreeState"] == "diverged":
        plan = benchmark.oracle.divergence_plan(corpus, contexts)
        require(changes.get("uniquePerWorktree") is True and all(changes.get(k) == v for k, v in plan.items())
                and indexed.is_sha256(changes.get("fixtureBuilderSHA256")), "incorrect diverged worktree evidence")
    else:
        require(not any(changes.values()), "unexpected worktree edits")


def check_single_queries(initial, warm, single, expected):
    # The per-client digests come from the driver. Bind them directly to
    # the independent oracle even if every client repeats the same error.
    operation = single.operation
    entries = initial.get("operationDigests")
    require(isinstance(entries, list) and all(isinstance(entry, dict) for entry in entries)
            and [entry.get(operation) for entry in entries] == expected
            and len(warm) == single.rounds, "incomplete or incorrect single-operation answers")
    for i, sample in enumerate(warm):
        require(isinstance(sample, dict), "invalid single-operation sample")
        probe = i % len(expected)
        elapsed = sample.get("ms")
        timings = sample.get("operationMs")
        require(type(sample.get("probeIndex")) is int and sample["probeIndex"] == probe
                and sample.get("operation") == operation and sample.get("answerSHA256") == expected[probe],
                "single-operation answer differs from the frozen oracle")
        require(metric(elapsed) and elapsed > 0 and timings == {operation: elapsed} and metric(timings[operation]),
                "invalid single-operation latency")


def steady_memory(row, mac):
    key = "physicalFootprintBytes" if mac else "pssBytes"
    samples = row["steady"]
    require(len(samples) == 5, "expected five full process-tree samples")
    memory = []
    for sample in samples:
        value = sample[key]
        if "exitedChildAttempt" in sample:
            prior = sample["exitedChildAttempt"]
            require(not mac and indexed.process_sample_matches(prior, sample["rootProcessCount"])
                    and set(prior) == {"pssBytes", "descriptors", "cpuSeconds", "rootProcessCount", "processCount"}
                    and prior["pssBytes"] is None and prior["descriptors"] is None and prior["cpuSeconds"] is None,
                    "invalid steady PSS retry after an exited child")
        # ProductTree marks both counters unavailable if any member could
        # not be sampled. A partial sum would understate the tree's cost.
        if not mac and value is None:
            require("descriptors" in sample and sample["descriptors"] is None, "inconsistent missing PSS sample")
            continue
        require(metric(value) and value > 0, "invalid process-tree memory sample")
        memory.append(value)
    steady = statistics.median(memory) if len(memory) == 5 else None
    peak = row["sampledPeakPhysicalFootprintBytes" if mac else "peakPSSBytes"]
    reported = row["steadyPhysicalFootprintBytes" if mac else "steadyPSSBytes"]
    require((reported is None if steady is None else metric(reported) and reported == steady)
            and ((not memory and peak is None) or (metric(peak) and peak > 0 and all(v <= peak for v in memory))),
            "memory totals disagree with process-tree samples")
    return steady


def observation(row, arm, mac, digests, broker, limit, *, contexts, batch, single, operations):
    require_reference_start(row.get("referenceLoadBefore"), limit, arm)
    require(load_observation(row.get("hostLoadAfter")), "missing host load after the measurement")
    if mac:
        darwin.validate_guard(row, 224)
        require(len(row["attachMs"]) == contexts, "incorrect macOS attachment count")
        require(row["agentClients"] == contexts and row["editors"] == 0 and not row.get("seed")
                and row["verifiedQueryPairs"] == contexts * (len(digests) + (0 if single else 8))
                and (not single or row.get("verifiedOperations") == contexts * single.rounds), "unexpected macOS workload")
    else:
        require(row["scenario"] == "saved" and row["contexts"] == contexts, "unexpected Linux workload")
    require(len(row["initial"]) == len(row["warm"]) == contexts, "missing navigation client")
    first = []
    for index, (initial, warm) in enumerate(zip(row["initial"], row["warm"], strict=True)):
        queries = initial["queries" if mac else "pairs"]
        require([q["answerSHA256"] for q in queries] == digests, "answers differ from the frozen oracle")
        if single:
            check_single_queries(initial, warm, single, operations)
        else:
            require([q["answerSHA256"] for q in warm] == digests * 4, "answers differ from the frozen oracle")
        elapsed = row["attachMs"][index] if mac else initial.get("elapsedMs")
        first.append(engine_corpus_budget.check_admission_timing(
            initial, queries, elapsed, indexed=arm in benchmark.INDEXED_ARMS))
    if batch or single:
        indexed.validate_indexed_engine(row, arm, broker, single=single.storage if single else None)
    elif arm == ENGINE:
        indexed.validate_engine_samples(row, contexts, broker)
    elif arm == benchmark.shared.INDEPENDENT:
        require(all(indexed.process_sample_matches(s, contexts) for s in row["steady"]),
                "missing independent gopls process")
    else:
        require(arm == SHARED and all(indexed.process_sample_matches(s, 1) for s in row["steady"]),
                "missing shared gopls process")
    steady = steady_memory(row, mac)
    return {"steadyBytes": steady, "firstCorrectMs": first, "loadBefore": row["referenceLoadBefore"],
            "loadAfter": row["hostLoadAfter"]}


def independent_control(path, paired, mac, digests, contexts):
    """Check a same-workload reference without adding it to any paired gate."""
    raw, digest = scale.read_manifest_with_digest(path)
    arm = benchmark.shared.INDEPENDENT
    require(isinstance(raw, dict) and raw.get("arms") == [arm] and "pairedEngineFootprint" not in raw,
            "expected one independent gopls per worktree")

    def header(recording):
        # The macOS recorder adds a derived comparison to the two-arm input.
        shared = {k: v for k, v in recording.items() if k not in ("arms", "observations", "pairedEngineFootprint")}
        if "publication" in shared:
            # Each public copy names its own raw file. Keep every other
            # field, including the redaction policy, in the comparison.
            info = shared["publication"]
            require(isinstance(info, dict) and indexed.is_sha256(info.get("sourceSHA256"))
                    and isinstance(info.get("redactedFields"), list),
                    "invalid publication record for the independent comparison")
            shared["publication"] = {k: v for k, v in info.items() if k != "sourceSHA256"}
        return json.dumps(shared, sort_keys=True, allow_nan=False)

    require(header(raw) == header(paired), "the independent run differs from the paired workload or host")
    rows = raw.get("observations")
    require(isinstance(rows, list) and len(rows) == 5, "expected five independent observations")
    checked = []
    for repeat, row in enumerate(rows):
        require(isinstance(row, dict) and type(row.get("repeat")) is int and row["repeat"] == repeat
                and row.get("mode" if mac else "arm") == arm and "failure" not in row and not row.get("failurePhase")
                and row.get("engine") is None and row.get("service") is None
                and (mac or row.get("complete") is True and not row.get("oomKills")),
                "expected complete independent observations in execution order")
        cell = observation(row, arm, mac, digests, None, raw["maxReferenceLoad1Before"], contexts=contexts,
                           batch=False, single=None, operations=None)
        attach = row["attachTreeCPUSeconds" if mac else "attachCPUSeconds"]
        warm = row["warmTreeCPUSeconds" if mac else "warmCPUSeconds"]
        require(cell["steadyBytes"] is not None and metric(attach) and metric(warm),
                "incomplete independent memory or CPU readings")
        checked.append(dict(cell, repeat=repeat, attachCPUSeconds=attach, warmCPUSeconds=warm))
    return {"arm": arm, "observationSHA256": digest,
            "observations": checked, "medianSteadyBytes": statistics.median(c["steadyBytes"] for c in checked)}


def paired_gate(trials, key, limit, position=None):
    pairs = []
    for trial in trials:
        def value(arm):
            cell = trial["cells"].get(arm)
            if cell is not None:
                return cell[key] if position is None else cell[key][position]
            return None

        engine, shared = value(ENGINE), value(SHARED)
        ratio = engine / shared if engine and shared else None
        require(ratio is None or metric(ratio), "invalid paired ratio")
        pairs.append({"repeat": trial["repeat"], "engine": engine, "sharedGopls": shared, "ratio": ratio})
    ratios = [pair["ratio"] for pair in pairs if pair["ratio"] is not None]
    median = statistics.median(ratios) if len(ratios) == 5 else None
    report = {"medianRatio": median, "pairs": pairs, "range": [min(ratios), max(ratios)] if ratios else None}
    return report if limit is None else boundary.gate(report, limit)


def single_gate(single, trials, pooled, failures):
    # #44 applies the absolute limit to the pooled nearest-rank p95. The
    # paired ratios describe variance and never replace that denominator.
    for trial in trials:
        cells = trial["cells"]
        if len(cells) == 2:
            trial["operationRatios"] = {
                key: cells[benchmark.INDEXED]["operationMs"][key] / cells[SHARED]["operationMs"][key]
                for key in ("p50", "p95")
            }
            require(all(metric(ratio) for ratio in trial["operationRatios"].values()), "invalid operation ratio")
    count = 5 * 10 * single.rounds
    gate = {"operation": single.operation, "inFlightPerAgent": single.rounds, "storage": single.storage,
            "maxP95Ms": 300, "expectedPerArm": count, "verified": {k: len(v) for k, v in pooled.items()},
            "status": "FAIL" if failures else "BLOCKED"}
    if all(len(values) == count for values in pooled.values()):
        gate["pooledMs"] = {arm: indexed.distribution(values, latency=True) for arm, values in pooled.items()}
        gate["status"] = "PASS" if gate["pooledMs"][benchmark.INDEXED]["p95"] <= gate["maxP95Ms"] else "FAIL"
    return gate


def qualify(raw, oracle, backend_manifest, candidate, archive, sha256, *,
            batch_platform=None, single=None, contexts=10, indexed_corpus=None, independent=None):
    batch = batch_platform is not None
    require(type(contexts) is int and contexts in (1, 5, 10) and (contexts == 10 or not (batch or single)),
            "warm operation and batch gates require ten worktrees")
    if batch:
        require(batch_platform in ("Linux", "darwin") and raw["platform"]["os"] == batch_platform,
                "the selected batch gate requires its own reference platform")
    mac = raw["platform"]["os"] == "darwin"
    verify_schedule(raw, mac, batch, single, contexts, indexed_corpus)
    inputs = measurement_inputs(raw, mac)
    answers, _, source = boundary.verify_inputs(inputs, oracle, backend_manifest)
    package = boundary.verify_broker(inputs, candidate, archive, sha256)
    digests = boundary.answer_digests(answers, source["queries"], "identical")
    operations = None
    if single:
        operations = [scale.semantic_digest(result[single.operation])
                      for result in answers["variants"]["identical"]["answers"]]
        pooled = {benchmark.INDEXED: [], SHARED: []}
    limit, broker = raw["maxReferenceLoad1Before"], inputs["broker"]["sha256"]
    require(metric(limit), "the run needs a frozen starting load limit")
    trials = [{"repeat": r, "order": raw["arms"] if r % 2 == 0 else raw["arms"][::-1], "cells": {}} for r in range(5)]
    expected = [(t["repeat"], arm) for t in trials for arm in t["order"]]
    rows = raw["observations"]
    keys = [(row["repeat"], row["mode" if mac else "arm"]) for row in rows]
    require(all(type(repeat) is int for repeat, _ in keys) and keys == expected[:len(rows)],
            "expected alternating pairs in execution order")
    failures, blocked = [], []
    for (repeat, arm), row in zip(keys, rows, strict=True):
        if row.get("failurePhase") == "reference-preflight":
            blocked.append({"repeat": repeat, "arm": arm, "reason": row["failure"]})
            continue
        if "failure" in row or not mac and (row["complete"] is not True or row.get("oomKills")):
            failures.append({"repeat": repeat, "arm": arm})
            continue
        cell = observation(row, arm, mac, digests, broker, limit, contexts=contexts,
                           batch=batch, single=single, operations=operations)
        if cell["steadyBytes"] is None:
            missing = [i for i, sample in enumerate(row["steady"]) if sample["pssBytes"] is None]
            blocked.append({"repeat": repeat, "arm": arm, "reason": "missing Linux process-tree PSS",
                            "missingSampleIndexes": missing})
            # First answers are independent of memory. Operation and batch
            # comparisons require a complete trial before pooling any data.
            if single or batch:
                continue
        trials[repeat]["cells"][arm] = cell
        if single:
            p50, p95 = benchmark.warm_percentiles(row["warm"])
            cell["operationMs"] = {"p50": p50, "p95": p95}
            pooled[arm].extend(sample["ms"] for client in row["warm"] for sample in client)
    if single:
        gates = {"singleOperation": single_gate(single, trials, pooled, failures)}
        statuses = {gates["singleOperation"]["status"]}
    elif batch:
        if len(rows) == len(expected) and not failures and not blocked:
            paired = indexed.paired_warm_batch(raw, corpus=indexed_corpus or "ptah")
        else:
            paired = {key: {"status": "BLOCKED", "medianRatio": None, "maxRatio": 1.10} for key in ("p50", "p95")}
        gates = {"pairedWarmBatch": paired, "batchTarget": platform_target(batch_platform, inputs["platform"]["arch"])}
        statuses = {paired[key]["status"] for key in ("p50", "p95")}
    elif contexts == 10:
        gates = {}
        limits = {"steadyMemory": .70, "firstCorrect": 1.10}
        corpus = raw["fixture"]["corpus"]
        if corpus in engine_corpus_budget.NEW_CORPORA:
            # A new corpus has no historical threshold; a missing budget blocks its verdict.
            limits, gates["corpusBudget"] = engine_corpus_budget.frozen_limits(corpus, raw["platform"], inputs=inputs)
        if limits is None:
            memory = dict(paired_gate(trials, "steadyBytes", None), status="BLOCKED", maxRatio=None)
            latency = [dict(paired_gate(trials, "firstCorrectMs", None, i), status="BLOCKED", maxRatio=None)
                       for i in range(10)]
        else:
            memory = paired_gate(trials, "steadyBytes", limits["steadyMemory"])
            latency = [paired_gate(trials, "firstCorrectMs", limits["firstCorrect"], i) for i in range(10)]
        gates.update(steadyMemoryGate=memory, firstCorrectMsByAttachment=latency)
        statuses = {gate["status"] for gate in [memory, *latency]}
    else:
        memory = paired_gate(trials, "steadyBytes", None)
        latency = [paired_gate(trials, "firstCorrectMs", None, i) for i in range(contexts)]
        gates = {"steadyMemoryComparison": memory, "firstCorrectMsByAttachment": latency}
        statuses = {"BLOCKED" if memory["medianRatio"] is None else "PASS"}
    if independent is not None:
        require(not (single or batch), "independent controls require a saved editor comparison")
        gates["independentControl"] = independent_control(independent, raw, mac, digests, contexts)
    return {"format": 1, "candidateRevision": candidate, **package, "brokerSHA256": broker,
            "tools": inputs["tools"], "oracleSHA256": inputs["oracleSHA256"], "host": raw["host"],
            "fixture": raw["fixture"], "contexts": contexts, "worktreeState": raw["worktreeState"], "cache": raw["cache"],
            "divergedChanges": raw.get("divergedChanges"),
            "analysisProfile": raw["analysisProfile"], "maxReferenceLoad1Before": limit,
            "cellsExpected": len(expected), "cellsCompleted": len(rows) - len(failures) - len(blocked),
            "failedCells": failures, "blockedCells": blocked,
            "trials": trials, "memoryMetric": "physicalFootprintBytes" if mac else "pssBytes",
            **gates,
            "status": "FAIL" if failures or "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    for name in ("oracle", "backend-manifest", "archive", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--engine-batch", dest="batch_platform", action="store_const", const="darwin",
                       help="verify warm batches on macOS (only Ptah qualifies #228)")
    modes.add_argument("--linux-batch", dest="batch_platform", action="store_const", const="Linux",
                       help="verify the Linux warm batch gate for #251")
    modes.add_argument("--engine-single", choices=("default", "off"),
                       help="verify indexed single requests with this storage setting")
    parser.add_argument("--indexed-corpus", choices=benchmark.INDEXED_CORPORA,
                        help="require this single or batch workload (default ptah)")
    parser.add_argument("--operation", choices=benchmark.oracle.OPERATIONS)
    parser.add_argument("--rounds", type=int, choices=(1, 8))
    parser.add_argument("--contexts", type=int, choices=(1, 5, 10), default=10,
                        help="require the selected saved navigation cohort")
    parser.add_argument("--independent-control", type=Path,
                        help="report five separate gopls controls on the same host and saved worktrees")
    parser.add_argument("--candidate", required=True)
    parser.add_argument("--sha256", required=True)
    args = parser.parse_args()
    single = Single(args.engine_single, args.operation, args.rounds)
    if any(single) and not all(single):
        parser.error("--engine-single, --operation and --rounds must be specified together")
    try:
        raw, digest = scale.read_manifest_with_digest(args.input)
        report = qualify(raw, args.oracle, args.backend_manifest,
                         args.candidate, args.archive, args.sha256, batch_platform=args.batch_platform,
                         single=single if all(single) else None, contexts=args.contexts,
                         indexed_corpus=args.indexed_corpus, independent=args.independent_control)
    except (ValueError, KeyError, TypeError, IndexError, OSError, OverflowError) as exc:
        parser.error(str(exc))
    report["observationSHA256"] = digest
    scale.dump(args.output, report)
    return {"PASS": 0, "FAIL": 1, "BLOCKED": 3}[report["status"]]


if __name__ == "__main__":
    raise SystemExit(main())
