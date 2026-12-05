#!/usr/bin/env python3
"""Validate and summarize an editor-attached-agent broker A/B."""

import argparse
import hashlib
import json
import math
from pathlib import Path
import statistics

import scale

MIB = 1 << 20


def percentile(values, fraction):
    ordered = sorted(values)
    return ordered[math.ceil(fraction * len(ordered)) - 1]


def distribution(values):
    values = list(values)
    if not values:
        raise ValueError("distribution is empty")
    return {
        "n": len(values),
        "min": min(values),
        "p50": statistics.median(values),
        "p95": percentile(values, .95),
        "max": max(values),
    }


def validate_cell(raw, item):
    workload = raw["workload"]
    phase = item["phase"]
    agents = workload["attachedAgents"]
    rounds = workload["rounds"]
    if (item["brokerSHA256"] != raw["brokers"][item["build"]]
            or phase.get("phase") != "attached_editor_agents"
            or phase.get("requestedAgents") != agents
            or len(phase.get("connect", ())) != agents
            or len(phase.get("rounds", ())) != rounds):
        raise ValueError("A/B cell does not match the recorded workload")
    if any("ms" not in row for row in phase["connect"]):
        raise ValueError("A/B cell has an incomplete connection")
    queries = []
    bursts = []
    for burst in phase["rounds"]:
        if len(burst.get("queries", ())) != agents or "burstMs" not in burst:
            raise ValueError("A/B cell has an incomplete request burst")
        bursts.append(burst["burstMs"])
        for query in burst["queries"]:
            if not all(key in query for key in ("ms", "generation", "sequence")):
                raise ValueError("A/B cell has an unverified semantic answer")
            queries.append(query["ms"])
    counters = phase.get("diskProofCounters", ())
    if len(counters) != 1:
        raise ValueError("A/B cell does not identify exactly one editor session")
    resources = phase["resources"]
    pss = [process["pssBytes"] for process in resources["processes"]]
    if not pss or any(value is None for value in pss):
        raise ValueError("A/B cell lacks complete PSS accounting")
    counter, = counters
    return {
        "repeat": item["repeat"],
        "position": item["position"],
        "build": item["build"],
        "queries": queries,
        "bursts": bursts,
        "connect": [row["ms"] for row in phase["connect"]],
        "queryP50Ms": statistics.median(queries),
        "queryP95Ms": percentile(queries, .95),
        "burstP50Ms": statistics.median(bursts),
        "burstP95Ms": percentile(bursts, .95),
        "cpuSeconds": phase["cpuSeconds"],
        "pssMiB": sum(pss) / MIB,
        "diskProofs": counter["diskProofs"],
        "diskScans": counter["diskScans"],
        "diskHashedMiB": counter["diskHashedBytes"] / MIB,
        "diskReusedMiB": counter["diskReusedBytes"] / MIB,
    }


def summarize(raw):
    workload = raw["workload"]
    repeats = workload["repeats"]
    if type(repeats) is not int or repeats < 1 or len(raw.get("observations", ())) != repeats * 2:
        raise ValueError("A/B does not contain its recorded number of complete pairs")
    cells = [validate_cell(raw, item) for item in raw["observations"]]
    pairs = {}
    for cell in cells:
        if cell["build"] not in ("baseline", "candidate") or not 0 <= cell["repeat"] < repeats:
            raise ValueError("A/B cell has an unknown build or repeat")
        pair = pairs.setdefault(cell["repeat"], {})
        if cell["build"] in pair:
            raise ValueError("A/B contains a duplicate repeat/build observation")
        pair[cell["build"]] = cell
    if set(pairs) != set(range(repeats)) or any(set(pair) != {"baseline", "candidate"} for pair in pairs.values()):
        raise ValueError("A/B round is incomplete")
    paired = []
    for repeat, pair in sorted(pairs.items()):
        before, after = pair["baseline"], pair["candidate"]
        paired.append({
            "repeat": repeat,
            "order": [cell["build"] for cell in sorted(pair.values(), key=lambda cell: cell["position"])],
            "baseline": {key: before[key] for key in before if key not in ("queries", "bursts", "connect")},
            "candidate": {key: after[key] for key in after if key not in ("queries", "bursts", "connect")},
            "candidateToBaseline": {
                key: after[key] / before[key]
                for key in ("queryP50Ms", "queryP95Ms", "burstP50Ms", "burstP95Ms", "cpuSeconds", "pssMiB")
            },
        })
    builds = {}
    for build in ("baseline", "candidate"):
        selected = [cell for cell in cells if cell["build"] == build]
        builds[build] = {
            "queryMs": distribution(value for cell in selected for value in cell["queries"]),
            "burstMs": distribution(value for cell in selected for value in cell["bursts"]),
            "connectMs": distribution(value for cell in selected for value in cell["connect"]),
            "cpuSeconds": distribution(cell["cpuSeconds"] for cell in selected),
            "pssMiB": distribution(cell["pssMiB"] for cell in selected),
            "diskProofs": distribution(cell["diskProofs"] for cell in selected),
            "diskScans": distribution(cell["diskScans"] for cell in selected),
            "diskHashedMiB": distribution(cell["diskHashedMiB"] for cell in selected),
            "diskReusedMiB": distribution(cell["diskReusedMiB"] for cell in selected),
        }
    ratios = {key: statistics.median(pair["candidateToBaseline"][key] for pair in paired)
              for key in paired[0]["candidateToBaseline"]}
    return {
        "observationsSHA256": hashlib.sha256(
            json.dumps(raw["observations"], sort_keys=True, separators=(",", ":")).encode()
        ).hexdigest(),
        "purpose": raw["purpose"],
        "platform": raw["platform"],
        "workload": workload,
        "brokers": raw["brokers"],
        "backendSHA256": raw["backendSHA256"],
        "builds": builds,
        "paired": paired,
        "pairedMedianCandidateToBaseline": ratios,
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
