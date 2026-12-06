#!/usr/bin/env python3
"""Validate and summarize a sustained indexed-MCP churn observation."""

import argparse
from collections import Counter, defaultdict
import json
import math
from pathlib import Path
import statistics

import scale
import scale_indexed_churn as churn


MIB = 1 << 20
MIN_DURATION_SECONDS = 7200
MIN_IDLE_SECONDS = 600
# The sustained-edit store rule in docs/persistent-index-restart.md,
# committed before the runs that apply it.
STORE_FILE_LIMIT_BYTES = 2 << 30
MAXIMUM_COST_RATIO = 1.10


def topology(state, *, clients):
    expected = {
        "indexedContexts": churn.CONTEXTS,
        "mcpClients": clients,
        "editorSessions": 1,
        "nativeSessions": 1,
        "nativeBackends": 1,
    }
    actual = {name: state.get(name) for name in expected}
    if actual != expected:
        raise ValueError(f"unexpected product topology: {actual!r}")
    return actual


def slope(points):
    """Return the least-squares bytes/second slope for (seconds, bytes)."""
    if len(points) < 2:
        return None
    x_mean = statistics.mean(point[0] for point in points)
    y_mean = statistics.mean(point[1] for point in points)
    denominator = sum((point[0] - x_mean) ** 2 for point in points)
    if denominator == 0:
        return None
    return sum((x - x_mean) * (y - y_mean) for x, y in points) / denominator


def store_summary(raw, phases, named, edits):
    """Summarize the artifact store's files and writer across a store run."""
    if any("storeFiles" not in phase for phase in phases) or "storeFiles" not in raw:
        raise ValueError("a store run lacks file samples")
    writer = raw["finalService"].get("artifactStore")
    begin_writer = named["begin"]["service"].get("artifactStore")
    if not writer or not begin_writer:
        raise ValueError("a store run lacks the service's artifact store status")
    if writer.get("pending", 0) != 0:
        raise ValueError("the artifact store still had pending saves at the end")
    points = [(phase["elapsedSeconds"], phase["storeFiles"].get("db", 0))
              for phase in phases if phase["phase"] in {"begin", "churn", "end"}]
    halfway = len(points) // 2
    whole, late = slope(points), slope(points[halfway:])
    saved = writer["saved"] - begin_writer["saved"]
    # Every directory total actually observed: the 50 ms samples' peak, the
    # memory phases, the idle samples, and the files after the stop.
    observed = [raw["storeFiles"]["peakBytes"]["total"], raw["storeFiles"]["afterStopBytes"]["total"]]
    observed.extend(phase["storeFiles"]["total"] for phase in phases)
    observed.extend(sample["storeFiles"]["total"] for sample in raw.get("idle", []) if "storeFiles" in sample)
    return {
        "beginBytes": named["begin"]["storeFiles"],
        "endBytes": named["end"]["storeFiles"],
        "afterIdleBytes": named["after-idle"]["storeFiles"],
        "peakBytes": raw["storeFiles"]["peakBytes"],
        "afterStopBytes": raw["storeFiles"]["afterStopBytes"],
        "maxObservedTotalBytes": max(observed),
        "databaseSlopeMiBPerHour": whole * 3600 / MIB if whole is not None else None,
        "lateDatabaseSlopeMiBPerHour": late * 3600 / MIB if late is not None else None,
        "savedDuringChurn": saved,
        "savedPerEdit": saved / len(edits) if edits else None,
        "writer": writer,
        "restore": {key: raw["finalService"].get(key, 0) for key in ("storeHits", "storeMisses", "storeErrors")},
    }


# Present only in the store arm of the full-store pair.
STORE_ONLY_WORKLOAD = ("artifactStore", "storePrefillBytes")


def store_fill(raw):
    """Check that a filled store was the broker's and lost filler during the edits.

    These are the conditions the full-store rule sets before its timed pair.
    """
    fill = raw.get("storeFill")
    if not fill:
        return None
    begin, end, closed = fill.get("begin"), fill.get("end"), fill["afterClose"]
    if begin is None or end is None:
        raise ValueError("a filled store run lacks its filler counts before or after the edits")
    checks = {
        "onlyTheFilledDatabase": fill.get("databases") == [fill["database"]],
        "exactFillAfterClose": (closed["filler"]["bytes"] == fill["requestedBytes"]
                                and closed["other"]["payloads"] == 0),
        "fillerYoungerThanMaxAge": end["unixTime"] - closed["filler"]["oldestUse"] < churn.STORE_MAX_AGE_SECONDS,
        "fillerOlderThanRunPayloads": (end["other"]["oldestUse"] is None
                                       or closed["filler"]["newestUse"] <= end["other"]["oldestUse"]),
        "fillerShrankDuringEdits": (end["filler"]["payloads"] < begin["filler"]["payloads"]
                                    and end["filler"]["bytes"] < begin["filler"]["bytes"]),
    }
    return {
        "afterCloseBytes": fill["afterCloseBytes"],
        "fillerBytes": {"afterClose": closed["filler"]["bytes"], "begin": begin["filler"]["bytes"],
                        "end": end["filler"]["bytes"]},
        "fillerPayloads": {"afterClose": closed["filler"]["payloads"], "begin": begin["filler"]["payloads"],
                           "end": end["filler"]["payloads"]},
        "runPayloadBytes": {"begin": begin["other"]["bytes"], "end": end["other"]["bytes"]},
        "checks": checks,
        "proceed": all(checks.values()),
    }


def nearest_rank(values, fraction):
    ordered = sorted(values)
    return ordered[max(0, math.ceil(len(ordered) * fraction) - 1)]


def costs(raw):
    edits = [edit["elapsedMs"] for edit in raw["edits"]]
    memory = {phase["phase"]: phase["medianBytes"] for phase in raw["memory"]}
    return {
        "cpuSecondsPerEdit": raw["churnCPUSeconds"] / len(edits),
        "editMedianMs": statistics.median(edits),
        "editP95Ms": nearest_rank(edits, .95),
        "endMemoryBytes": memory["end"],
        "afterIdleMemoryBytes": memory["after-idle"],
    }


def compare(store_raw, baseline_raw, *, smoke=False):
    """Apply the sustained-edit store rule to a store run and its baseline."""
    store, baseline = summarize(store_raw, smoke=smoke), summarize(baseline_raw, smoke=smoke)
    if "artifactStore" not in store or "artifactStore" in baseline:
        raise ValueError("compare a store run with a run without the store")
    for key in ("corpus", "fixture", "manifestSHA256", "baseManifestSHA256", "platform", "tools",
                "brokerSHA256", "backendManifestSHA256", "harnessSHA256"):
        if store_raw.get(key) != baseline_raw.get(key):
            raise ValueError(f"the runs differ in {key}")
    if any(key in baseline_raw["workload"] for key in STORE_ONLY_WORKLOAD[1:]):
        raise ValueError("compare a store run with a run without the store")
    workload = {key: value for key, value in store_raw["workload"].items() if key not in STORE_ONLY_WORKLOAD}
    if workload != {key: value for key, value in baseline_raw["workload"].items() if key not in STORE_ONLY_WORKLOAD}:
        raise ValueError("the runs have different workloads")
    if store["memory"]["metric"] != baseline["memory"]["metric"]:
        raise ValueError("the runs use different memory metrics")
    with_store, without = costs(store_raw), costs(baseline_raw)
    ratios = {name: with_store[name] / without[name] for name in with_store}
    files = store["artifactStore"]
    writer = files["writer"]
    criteria = {
        "storeFilesBelowLimit": files["maxObservedTotalBytes"] < STORE_FILE_LIMIT_BYTES,
        "writerClean": writer["failed"] == 0 and writer["pending"] == 0,
        **{f"{name}WithinLimit": ratio <= MAXIMUM_COST_RATIO for name, ratio in ratios.items()},
    }
    return {"withStore": with_store, "withoutStore": without, "ratios": ratios, "criteria": criteria,
            "dropped": writer["dropped"], "verdict": "PASS" if all(criteria.values()) else "FAIL"}


def summarize(raw, *, smoke=False):
    if raw.get("status") != "complete":
        raise ValueError("churn observation is not complete")
    workload = raw["workload"]
    if (workload.get("contexts") != churn.CONTEXTS
            or workload.get("agents") != churn.CONTEXTS
            or workload.get("editors") != 1):
        raise ValueError("churn observation does not cover the required clients")
    if not smoke and (workload.get("durationSeconds", 0) < MIN_DURATION_SECONDS
                      or workload.get("idleSeconds", 0) < MIN_IDLE_SECONDS):
        raise ValueError("churn observation is shorter than the qualification window")
    if not smoke and (raw.get("churnElapsedSeconds", 0) < workload["durationSeconds"]
                      or raw.get("idleElapsedSeconds", 0) < workload["idleSeconds"]):
        raise ValueError("recorded churn or idle execution is shorter than requested")

    lifecycle = raw["lifecycle"]
    if len(lifecycle["firstOpen"]["clients"]) != churn.CONTEXTS:
        raise ValueError("first-open cohort is incomplete")
    if len(lifecycle["reopened"]["clients"]) != churn.CONTEXTS:
        raise ValueError("reopened cohort is incomplete")
    topology(lifecycle["firstOpen"]["service"], clients=churn.CONTEXTS)
    topology(lifecycle["closed"]["service"], clients=0)
    topology(lifecycle["reopened"]["service"], clients=churn.CONTEXTS)
    topology(raw["finalService"], clients=churn.CONTEXTS)

    edits = raw.get("edits", [])
    counts = Counter(edit.get("worktree") for edit in edits)
    if set(counts) != set(range(churn.CONTEXTS)):
        raise ValueError("continuous edits did not reach every worktree")
    generations = defaultdict(list)
    for edit in edits:
        digest = edit.get("answerSHA256")
        if not isinstance(digest, str) or len(digest) != 64:
            raise ValueError("an edit lacks a verified semantic answer")
        try:
            generations[edit["worktree"]].append(int(edit["generation"]))
        except (KeyError, TypeError, ValueError) as exc:
            raise ValueError("an edit lacks generation provenance") from exc
    if any(any(current <= previous for previous, current in zip(values, values[1:]))
           for values in generations.values()):
        raise ValueError("a worktree did not publish strictly increasing generations")

    after_idle = raw.get("afterIdleQueries", [])
    if len(after_idle) != churn.CONTEXTS:
        raise ValueError("post-idle verification did not reach every worktree")
    if any(not isinstance(query.get("answerSHA256"), str) for query in after_idle):
        raise ValueError("post-idle verification lacks semantic answer evidence")

    phases = raw.get("memory", [])
    named = {phase["phase"]: phase for phase in phases if phase["phase"] != "churn"}
    if not {"begin", "end", "after-idle"} <= set(named):
        raise ValueError("begin, end, and post-idle memory phases are required")
    metrics = {phase["metric"] for phase in phases}
    if len(metrics) != 1:
        raise ValueError("memory samples use different metrics")
    for phase in phases:
        if phase["medianBytes"] < 0 or phase["rangeBytes"][0] > phase["rangeBytes"][1]:
            raise ValueError("invalid memory sample")
        topology(phase["service"], clients=churn.CONTEXTS)
    churn_phases = [phase for phase in phases if phase["phase"] == "churn"]
    if not smoke and len(churn_phases) < 10:
        raise ValueError("qualification lacks periodic memory samples")
    idle = raw.get("idle", [])
    if not idle:
        raise ValueError("idle retention was not sampled")
    for sample in idle:
        topology(sample["service"], clients=churn.CONTEXTS)
        if sample["memory"]["metric"] not in metrics:
            raise ValueError("idle sample uses a different memory metric")

    begin = named["begin"]["medianBytes"]
    end = named["end"]["medianBytes"]
    after = named["after-idle"]["medianBytes"]
    points = [(phase["elapsedSeconds"], phase["medianBytes"])
              for phase in phases if phase["phase"] in {"begin", "churn", "end"}]
    halfway = len(points) // 2
    observed_peaks = [phase["rangeBytes"][1] for phase in phases]
    observed_peaks.extend(sample["memory"]["bytes"] for sample in idle)
    retained = [phase["service"].get("retainedGraphBytes") for phase in phases]
    retained = [value for value in retained if value is not None]
    summary = {
        "qualified": not smoke,
        "observationSHA256": None,
        "corpus": raw["corpus"],
        "platform": raw["platform"],
        "workload": workload,
        "observed": {
            "churnSeconds": raw.get("churnElapsedSeconds"),
            "idleSeconds": raw.get("idleElapsedSeconds"),
        },
        "lifecycle": {
            "firstOpen": topology(lifecycle["firstOpen"]["service"], clients=churn.CONTEXTS),
            "agentsClosed": topology(lifecycle["closed"]["service"], clients=0),
            "reopened": topology(lifecycle["reopened"]["service"], clients=churn.CONTEXTS),
        },
        "edits": {
            "total": len(edits),
            "perWorktree": {str(index): counts[index] for index in range(churn.CONTEXTS)},
            "sameIndexEpoch": sum(bool(edit.get("sameIndexEpoch")) for edit in edits),
            "churnCPUSeconds": raw.get("churnCPUSeconds"),
        },
        "memory": {
            "metric": metrics.pop(),
            "beginMiB": begin / MIB,
            "endMiB": end / MIB,
            "afterIdleMiB": after / MIB,
            "peakObservedMiB": max(observed_peaks) / MIB,
            "endDeltaMiB": (end - begin) / MIB,
            "afterIdleDeltaMiB": (after - begin) / MIB,
            "wholeWindowSlopeMiBPerHour": slope(points) * 3600 / MIB if slope(points) is not None else None,
            "lateWindowSlopeMiBPerHour": (
                slope(points[halfway:]) * 3600 / MIB
                if slope(points[halfway:]) is not None else None
            ),
            "periodicSamples": len(churn_phases),
            "idleSamples": len(idle),
            "retainedGraphBeginBytes": retained[0] if retained else None,
            "retainedGraphEndBytes": retained[-1] if retained else None,
        },
        "postIdle": {
            "verifiedAgents": len(after_idle),
            "overlayQueryMs": raw.get("afterIdleOverlayMs"),
            "topology": topology(raw["finalService"], clients=churn.CONTEXTS),
        },
        "interpretation": (
            "This finite observation reports growth and recovery; it does not by itself prove a "
            "mathematical absence of unbounded growth."
        ),
    }
    if workload.get("artifactStore"):
        summary["artifactStore"] = store_summary(raw, phases, named, edits)
        if "storePrefillBytes" in workload:
            summary["storeFill"] = store_fill(raw)
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--smoke", action="store_true")
    parser.add_argument("--baseline", type=Path, help="compare a store run with this run without the store")
    args = parser.parse_args()
    raw = json.loads(args.input.read_text(encoding="utf-8"))
    result = summarize(raw, smoke=args.smoke)
    result["observationSHA256"] = scale.digest(args.input)
    if args.baseline:
        baseline = json.loads(args.baseline.read_text(encoding="utf-8"))
        result["storeComparison"] = compare(raw, baseline, smoke=args.smoke)
        result["storeComparison"]["baselineSHA256"] = scale.digest(args.baseline)
    scale.dump(args.output, result)


if __name__ == "__main__":
    main()
