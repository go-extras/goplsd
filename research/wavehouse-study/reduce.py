"""Reduce the #431 cell records to the tables of the WaveHouse report.

Usage: python3 reduce.py CELLS_DIR SUMMARY_JSON

It writes the summary and prints the report tables as Markdown.

Each cell file is named ARM-COUNT-STATE-rREP.json for the main matrix and
ARM-COUNT-VARIANT-rREP.json for the single-variable variants. The reducer
keeps every repetition and reports the median with its range. A gopls
server is goplsd's service process, or one of the N largest gopls
processes when N stock clients have started; the small gopls child that each
server starts is reported only in the tree total.
"""

import json
from pathlib import Path
import re
import statistics
import sys

NAME = re.compile(r"^(stock|goplsd)-(\d+)-([a-z-]+)-r(\d+)\.json$")


def median_range(values, digits=1):
    values = [value for value in values if value is not None]
    if not values:
        return None
    return {"median": round(statistics.median(values), digits), "min": round(min(values), digits),
            "max": round(max(values), digits), "n": len(values)}


def percentile(values, share):
    values = sorted(values)
    if not values:
        return None
    index = min(len(values) - 1, max(0, round(share * (len(values) - 1))))
    return values[index]


def checkpoint(cell, name):
    point = cell["checkpoints"].get(name)
    return point["memory"]["totalPssMiB"] if point else None


def servers(cell, name):
    """Return the language servers: goplsd's service, or the largest gopls processes.

    Every stock gopls starts a small gopls child. The servers are the N
    largest gopls processes, where N counts the stock clients started so far.
    """
    point = cell["checkpoints"].get(name)
    if not point:
        return []
    rows = point["memory"]["processes"]
    if cell["arm"] == "goplsd":
        return [row for row in rows if row["role"] == "service"]
    started = len([row for row in cell["admissions"] if row.get("probe")])
    if name != "afterIntegration":
        started = len([row for row in cell["admissions"] if row.get("profile") == "default"])
    rows = sorted((row for row in rows if row["comm"] == "gopls"), key=lambda row: -(row["pssKiB"] or 0))
    return rows[:started]


def unchecked(cell, row):
    """Admissions without an oracle answer; early cells recorded them as correct."""
    return row.get("probe") and (row.get("correct") is None or cell["variant"].get("stripTests"))


def reduce_cell(cell):
    admissions = [row for row in cell["admissions"] if row.get("profile") == "default"]
    tagged = [row for row in cell["admissions"] if row.get("profile") not in (None, "default")]
    queries = cell.get("queries", [])
    warm = [row["pairMs"] for row in queries if row["repetition"] > 1]
    first_pass = [row["pairMs"] for row in queries if row["repetition"] == 1]
    status = (cell["checkpoints"].get("afterSequence") or {}).get("status") or {}
    work = ((status.get("backendProcesses") or {}).get("work")) or {}
    # Clients are in start order: the default-profile servers, then the
    # integration-profile server.
    heap = [row.get("HeapAlloc") for row in (cell.get("finalLiveHeap") or [])[:len(admissions)]
            if isinstance(row, dict)]
    load_servers = servers(cell, "afterLoad")
    sequence_servers = servers(cell, "afterSequence")
    return {
        "errors": cell["errors"],
        "pssAfterLoadMiB": checkpoint(cell, "afterLoad"),
        "pssAfterSequenceMiB": checkpoint(cell, "afterSequence"),
        "pssAfterCloseMiB": checkpoint(cell, "afterClose"),
        "pssAfterIntegrationMiB": checkpoint(cell, "afterIntegration"),
        "pssAfterOpenAllMiB": checkpoint(cell, "afterOpenAll"),
        "openAll": cell.get("openAll"),
        "serverPssAfterLoadMiB": [round(row["pssKiB"] / 1024) for row in load_servers],
        "serverPssAfterSequenceMiB": [round(row["pssKiB"] / 1024) for row in sequence_servers],
        "serverPeakRssMiB": [round(row["hwmKiB"] / 1024) for row in servers(cell, "afterIntegration")],
        "admissionCPUSeconds": [row.get("admissionCPUSeconds") for row in admissions],
        # Unchecked admissions report the time to their first answer.
        "firstCorrectMs": [row.get("firstAnswerMs", row.get("firstCorrectMs")) if unchecked(cell, row)
                           else row.get("firstCorrectMs") for row in admissions],
        "pssAfterAdmissionMiB": [row.get("memory", {}).get("totalPssMiB") for row in admissions],
        "integrationAdmission": [{key: row.get(key) for key in ("correct", "firstCorrectMs", "admissionCPUSeconds")}
                                 | {"pssAfterMiB": row.get("memory", {}).get("totalPssMiB")} for row in tagged],
        "sequenceCPUSeconds": (cell.get("sequence") or {}).get("cpuSeconds"),
        "idleCPUShareAfterLoad": cell.get("idleCPUShareAfterLoad"),
        "warmPairMs": {"p50": percentile(warm, .5), "p95": percentile(warm, .95), "n": len(warm)},
        "firstPassPairMs": {"p50": percentile(first_pass, .5), "max": max(first_pass) if first_pass else None},
        "answers": {"correct": sum(row["correct"] is True for row in queries)
                    + sum(row.get("correct") is True for row in cell["admissions"]
                          if row.get("probe") and not unchecked(cell, row)),
                    "wrong": sum(row["correct"] is False for row in queries)
                    + sum(row.get("correct") is False for row in cell["admissions"]
                          if row.get("probe") and not unchecked(cell, row)),
                    "unchecked": sum(row["correct"] is None for row in queries)
                    + sum(bool(unchecked(cell, row)) for row in cell["admissions"])},
        "diagnosticsItems": sorted({row.get("diagnostics") for row in queries if row["repetition"] == 1},
                                   key=lambda value: (value is None, value)),
        "finalLiveHeapMiB": [round(value / 2**20) for value in heap if value is not None],
        "engineWork": {key: work.get(key) for key in ("LoadedPackages", "SyntaxChecks", "ImportChecks",
                                                     "ExportHits", "SharedBinds", "SharedCores", "AnalysisRuns",
                                                     "AnalysisHits", "Retained", "RetainedBytes")} if work else None,
        "loadAverage": cell["host"]["loadAverage"],
    }


def group(cells):
    groups = {}
    for (arm, count, shape, _), row in sorted(cells.items()):
        groups.setdefault((arm, count, shape), []).append(row)
    summary = {}
    for (arm, count, shape), rows in groups.items():
        per_admission = list(zip(*[row["admissionCPUSeconds"] for row in rows]))
        first = list(zip(*[row["firstCorrectMs"] for row in rows]))
        warm = [row["warmPairMs"]["p50"] for row in rows]
        warm95 = [row["warmPairMs"]["p95"] for row in rows]
        summary[f"{arm}-{count}-{shape}"] = {
            "repetitions": len(rows),
            "errors": [error for row in rows for error in row["errors"]],
            "pssAfterLoadMiB": median_range([row["pssAfterLoadMiB"] for row in rows]),
            "pssAfterSequenceMiB": median_range([row["pssAfterSequenceMiB"] for row in rows]),
            "pssAfterIntegrationMiB": median_range([row["pssAfterIntegrationMiB"] for row in rows]),
            "serverPssAfterSequenceMiB": median_range([value for row in rows
                                                       for value in row["serverPssAfterSequenceMiB"]]),
            "serverPeakRssMiB": median_range([value for row in rows for value in row["serverPeakRssMiB"]]),
            "admissionCPUSeconds": [median_range(list(values)) for values in per_admission],
            "firstCorrectMs": [median_range(list(values)) for values in first],
            "integrationCPUSeconds": median_range([item["admissionCPUSeconds"] for row in rows
                                                   for item in row["integrationAdmission"]]),
            "integrationPssDeltaMiB": median_range([
                row["pssAfterIntegrationMiB"] - row["pssAfterCloseMiB"] for row in rows
                if row["integrationAdmission"] and row["pssAfterIntegrationMiB"] is not None
                and row["pssAfterCloseMiB"] is not None]),
            "pssAfterCloseMiB": median_range([row["pssAfterCloseMiB"] for row in rows]),
            "warmPairP50Ms": median_range(warm), "warmPairP95Ms": median_range(warm95),
            "answers": {key: sum(row["answers"][key] for row in rows) for key in ("correct", "wrong", "unchecked")},
            "diagnosticsItems": sorted({value for row in rows for value in row["diagnosticsItems"]},
                                       key=lambda value: (value is None, value)),
            "finalLiveHeapMiB": median_range([value for row in rows for value in row["finalLiveHeapMiB"]]),
            "engineWork": rows[0]["engineWork"],
            # Shares are small; one decimal would round most of them to zero.
            "idleCPUShareAfterLoad": median_range([row["idleCPUShareAfterLoad"] for row in rows], digits=3),
        }
        opened = [row["openAll"] for row in rows if row.get("openAll")]
        if opened:
            summary[f"{arm}-{count}-{shape}"]["openAll"] = {
                "files": opened[0]["files"], "directories": opened[0]["directories"],
                "pssMiB": median_range([row["pssAfterOpenAllMiB"] for row in rows]),
                "settledAfterSeconds": median_range([item["settledAfterSeconds"] for item in opened]),
                "cpuSeconds": median_range([item["cpuSeconds"] for item in opened])}
    return summary


def fmt(value, digits=0):
    if value is None:
        return "–"
    middle = value["median"]
    text = f"{middle:,.{digits}f}"
    if value["n"] > 1 and value["min"] != value["max"]:
        text += f" ({value['min']:,.{digits}f}–{value['max']:,.{digits}f})"
    return text


def order(item):
    arm, count, shape = item[0].split("-", 2)
    main = {"identical": 0, "diverged": 1}
    return (shape not in main, main.get(shape, 0), shape, int(count), arm != "stock")


def tables(groups):
    """Print the report tables: medians with the range over repetitions."""
    groups = dict(sorted(groups.items(), key=order))
    lines = ["| Cell | Reps | PSS after load MiB | PSS, files open MiB | Per server, files open MiB "
             "| PSS after close MiB | Live heap per gopls MiB | Correct/wrong |",
             "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |"]
    for name, row in groups.items():
        answers = row["answers"]
        checked = f"{answers['correct']}/{answers['wrong']}"
        if answers["unchecked"]:
            checked += f" ({answers['unchecked']} unchecked)"
        lines.append(f"| {name} | {row['repetitions']} | {fmt(row['pssAfterLoadMiB'])} | "
                     f"{fmt(row['pssAfterSequenceMiB'])} | {fmt(row['serverPssAfterSequenceMiB'])} | "
                     f"{fmt(row['pssAfterCloseMiB'])} | {fmt(row['finalLiveHeapMiB'])} | {checked} |")
    lines += ["", "| Cell | CPU s per admission (1st, 2nd, …) | First correct answer ms (1st, 2nd, …) "
              "| Warm pair p50 ms | Warm pair p95 ms | Integration profile: CPU s, PSS delta MiB |",
              "| --- | --- | --- | ---: | ---: | --- |"]
    for name, row in groups.items():
        cpu = ", ".join(fmt(value, 1) for value in row["admissionCPUSeconds"])
        first = ", ".join(fmt(value) for value in row["firstCorrectMs"])
        lines.append(f"| {name} | {cpu} | {first} | {fmt(row['warmPairP50Ms'], 1)} | {fmt(row['warmPairP95Ms'], 1)} | "
                     f"{fmt(row['integrationCPUSeconds'], 1)}, {fmt(row['integrationPssDeltaMiB'])} |")
    wide = {name: row for name, row in groups.items() if row.get("openAll")}
    if wide:
        lines += ["", "| Cell | Files opened | PSS before MiB | PSS with all files open MiB | Quiet after s "
                  "| CPU s | Live heap per gopls MiB |", "| --- | ---: | ---: | ---: | ---: | ---: | ---: |"]
        for name, row in wide.items():
            item = row["openAll"]
            lines.append(f"| {name} | {item['files']} | {fmt(row['pssAfterIntegrationMiB'])} | {fmt(item['pssMiB'])} | "
                         f"{fmt(item['settledAfterSeconds'], 1)} | {fmt(item['cpuSeconds'], 1)} | "
                         f"{fmt(row['finalLiveHeapMiB'])} |")
    return "\n".join(lines)


def main():
    source, output = Path(sys.argv[1]), Path(sys.argv[2])
    cells = {}
    for path in sorted(source.glob("*.json")):
        match = NAME.match(path.name)
        if not match:
            continue
        arm, count, shape, repetition = match.groups()
        cells[(arm, int(count), shape, int(repetition))] = reduce_cell(json.loads(path.read_text()))
    result = {"format": 1, "cells": {f"{a}-{c}-{s}-r{r}": row for (a, c, s, r), row in sorted(cells.items())},
              "groups": group(cells)}
    output.write_text(json.dumps(result, indent=1) + "\n")
    print(tables(result["groups"]))


if __name__ == "__main__":
    main()
