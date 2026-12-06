#!/usr/bin/env python3
"""Validate and summarize a sustained indexed-MCP churn observation."""

import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path
import statistics

import scale
import scale_indexed_churn as churn


MIB = 1 << 20
MIN_DURATION_SECONDS = 7200
MIN_IDLE_SECONDS = 600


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


def summarize_store(disk, final_service):
    observations = disk["observations"]
    phases = [row for row in observations if row["phase"] != "churn"]
    if [row["phase"] for row in phases] != ["begin", "end", "after-idle"]:
        raise ValueError("store observation lacks ordered begin, end, and post-idle snapshots")
    peak = disk["peakBytes"]
    after_stop = disk["afterStopBytes"]
    if disk["samples"] < 1 or disk["intervalSeconds"] <= 0 or peak.get("total", 0) <= 0:
        raise ValueError("store observation lacks periodic file samples")
    observed = [row["bytes"] for row in observations] + [after_stop]
    for sizes in observed:
        if sizes.get("total") != sum(size for kind, size in sizes.items() if kind != "total"):
            raise ValueError("store file sample total does not match its components")
    if after_stop.get("db", 0) <= 0:
        raise ValueError("store observation lacks a database after shutdown")
    return {
        "sampleIntervalSeconds": disk["intervalSeconds"],
        "periodicSamples": disk["samples"],
        "periodicPeakBytes": peak,
        "observedPeakTotalBytes": max(peak["total"], *(sizes["total"] for sizes in observed)),
        "phaseFileBytes": {row["phase"]: row["bytes"] for row in phases},
        "afterStopBytes": after_stop,
        "beginSaved": phases[0]["counters"]["saved"],
        "writerAfterIdle": phases[-1]["counters"],
        "finalWriter": final_service["artifactStore"],
        "finalStoreErrors": final_service["storeErrors"],
    }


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
    if "artifactStoreDisk" in raw:
        summary["artifactStoreDisk"] = summarize_store(raw["artifactStoreDisk"], raw["finalService"])
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--smoke", action="store_true")
    args = parser.parse_args()
    raw = json.loads(args.input.read_text(encoding="utf-8"))
    result = summarize(raw, smoke=args.smoke)
    result["observationSHA256"] = scale.digest(args.input)
    scale.dump(args.output, result)


if __name__ == "__main__":
    main()
