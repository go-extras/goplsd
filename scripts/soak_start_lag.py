"""Summarize the native Ptah agent's start delays in a Linux A16 active window."""

import argparse
import gzip
import json
import math
from pathlib import Path
import statistics

AGENT = 5
HALF_HOUR = 1800


def read(path):
    with (gzip.open(path, "rt", encoding="utf-8") if path.suffix == ".gz"
          else path.open(encoding="utf-8")) as source:
        return json.load(source)


def lag(row):
    # The driver records scheduled and actual starts in seconds to three places.
    return round(row[1] * 1000) - round(row[0] * 1000)


def p95(values):
    return sorted(values)[math.ceil(len(values) * .95) - 1]


def half_hour(agent, start):
    end = start + HALF_HOUR
    delays = [lag(row) for row in agent if start <= row[0] < end]
    return {
        "events": len(delays),
        "medianMs": statistics.median(delays),
        "p95Ms": p95(delays),
        "maxMs": max(delays),
        "lastMs": delays[-1],
        "withinOneSecond": sum(delay <= 1000 for delay in delays),
        # Include earlier cohorts. An event in progress has already started.
        "pendingStarts": sum(scheduled < end <= actual for scheduled, actual, *_ in agent),
        "over120s": sum(delay > 120_000 for delay in delays),
    }


def check_stream_times(rows):
    # Workers run concurrently but each worker finishes one event before
    # starting another. Rounding both start times to milliseconds can
    # account for up to 1 ms of apparent overlap.
    finished = {}
    for planned, actual, worker, _, _, duration_ms in rows:
        if not (0 <= planned <= actual and duration_ms >= 0
                and math.isfinite(actual) and math.isfinite(duration_ms)):
            raise ValueError("invalid event timing")
        start_ms = round(actual * 1000)
        if start_ms + 1 < finished.get(worker, 0):
            raise ValueError(f"overlapping events for worker {worker}")
        finished[worker] = start_ms + duration_ms


def summarize(run):
    rows = run["eventLog"]
    if len(rows) != 13735 or any(row[4] != "ok" for row in rows):
        raise ValueError("expected a complete two-hour window of successful operations")
    check_stream_times(rows)
    agent = sorted((row for row in rows if row[2] == AGENT), key=lambda row: row[0])
    diagnostics = [row for row in agent if row[3] == "diagnostics"]
    if len(agent) != 1289 or len(diagnostics) != 777:
        raise ValueError("unexpected Ptah event counts")
    samples = run["samples"]
    if len(samples) < 2 or any(s["memoryMetric"] != "pssBytes" for s in samples):
        raise ValueError("expected active-window process tree samples with PSS")
    elapsed = samples[-1]["seconds"] - samples[0]["seconds"]
    cpu = samples[-1]["cpuSeconds"] - samples[0]["cpuSeconds"]
    if not (math.isfinite(elapsed) and elapsed > 0 and math.isfinite(cpu) and cpu >= 0):
        raise ValueError("invalid active-window CPU interval")
    descriptors = [s["descriptors"] for s in samples]
    if not all(type(count) is int and count > 0 for count in descriptors):
        raise ValueError("missing active-window descriptor count")
    return {
        "revision": run["candidateRevision"],
        "store": run["cell"]["store"],
        "sourceSHA256": run["publication"]["sourceSHA256"],
        "activeSeconds": round(run["activeSeconds"], 3),
        "otherMaxMs": max(lag(row) for row in rows if row[2] != AGENT),
        "diagnosticsSeconds": round(sum(row[5] for row in diagnostics) / 1000, 3),
        "sampleSeconds": round(elapsed, 2),
        "cpuSeconds": round(cpu, 2),
        "cores": round(cpu / elapsed, 3),
        "peakPSSMiB": round(max(s["memoryBytes"] for s in samples) / (1024 ** 2), 1),
        "p95Descriptors": p95(descriptors),
        "peakDescriptors": max(descriptors),
        # Use the scheduled time. A backlog can push actual starts past two hours.
        "halfHours": [half_hour(agent, i) for i in range(0, 7200, HALF_HOUR)],
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("reports", type=Path, nargs="+")
    args = parser.parse_args()
    print(json.dumps([summarize(read(path)) for path in args.reports], indent=2))
