#!/usr/bin/env python3
"""Reduce storage study observations without hiding ranges or failures."""

import argparse
import json
from pathlib import Path
import statistics


BENCH_STAGES = (
    "open",
    "firstVerifiedAnswers",
    "restoreTenManifests",
    "lazyHydrateTen",
    "attachEleventhVariants",
    "artifactPointReads",
    "ordinaryReferences",
    "largeReferences",
    "concurrentReadersWriter",
    "generationChurn",
    "total",
)


def distribution(values):
    values = sorted(values)
    return {
        "n": len(values),
        "median": statistics.median(values) if values else None,
        "range": [values[0], values[-1]] if values else None,
        "samples": values,
    }


def metric(rows, selector):
    return distribution([selector(row) for row in rows])


def milliseconds(rows, stage):
    return metric(rows, lambda row: row["stageNanos"][stage] / 1_000_000)


def summarize_engine(rows, rounds):
    load = [row for row in rows if row["command"] == "load"]
    warm = [row for row in rows if row["command"] == "bench" and row.get("cache") == "warm"]
    cold = [row for row in rows if row["command"] == "bench" and row.get("cache") == "scoped-eviction"]
    recover = [row for row in rows if row["command"] == "recover"]
    corrupt = [row for row in rows if row["command"] == "corrupt"]
    result = {
        "complete": all(len(group) == rounds for group in (load, warm, cold, recover, corrupt)),
        "correct": all(row.get("correct") is True for row in rows),
        "load": {
            "totalMs": milliseconds(load, "total"),
            "durableWriteMs": milliseconds(load, "durableWrite"),
            "diskMiB": metric(load, lambda row: row["diskBytes"] / (1 << 20)),
            "cpuMs": metric(load, lambda row: (row["userNanos"] + row["systemNanos"]) / 1_000_000),
        },
        "warm": {
            "stagesMs": {stage: milliseconds(warm, stage) for stage in BENCH_STAGES},
            "pssOrRssMiB": metric(
                warm,
                lambda row: (row.get("memoryBytes", {}).get("pssBytes") or row["memoryBytes"]["rssBytes"]) / (1 << 20),
            ),
            "cpuMs": metric(warm, lambda row: (row["userNanos"] + row["systemNanos"]) / 1_000_000),
            "allocMiB": metric(warm, lambda row: row["allocBytes"] / (1 << 20)),
        },
        "scopedEviction": {
            "available": all(row.get("coldCacheEvicted") is True for row in cold),
            "stagesMs": {stage: milliseconds(cold, stage) for stage in BENCH_STAGES},
        },
        "crashRecovery": {
            "n": len(recover),
            "passed": all(row.get("counters", {}).get("rejectedUncommittedRoots") == 1 for row in recover),
        },
        "corruption": {
            "n": len(corrupt),
            "passed": all(row.get("counters", {}).get("detectedCorruptArtifacts") == 1 for row in corrupt),
        },
    }
    return result


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("input", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    raw = json.loads(args.input.read_text(encoding="utf-8"))
    by_engine = {}
    for row in raw["observations"]:
        by_engine.setdefault(row["engine"], []).append(row)
    summary = {
        "format": "goplsd-storage-study-summary-v1",
        "sourceFormat": raw["format"],
        "environment": raw["environment"],
        "corpus": raw["corpus"],
        "rounds": raw["rounds"],
        "observationCount": len(raw["observations"]),
        "engines": {name: summarize_engine(rows, raw["rounds"]) for name, rows in sorted(by_engine.items())},
    }
    args.output.write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
