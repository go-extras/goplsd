"""Reduce exact shared-index observations using the frozen paired gates."""

import argparse
from collections import defaultdict
from html import escape
import json
import math
from pathlib import Path
import statistics

import scale
import shared_index_oracle as oracle


def percentile(values, rank):
    ordered = sorted(values)
    return ordered[math.ceil(rank * len(ordered)) - 1] if ordered else None


def observations(row, comparison):
    warm = [query["ms"] for client in row["warm"] for query in client]
    if len(warm) != comparison["initialWorktrees"] * comparison["warmRoundsPerWorktree"]:
        raise ValueError("observation has an incomplete warm workload")
    boundary = row["boundary"]
    return {
        "steadyPSS": row["steadyPSSBytes"],
        "warmP50": percentile(warm, .5),
        "warmP95": percentile(warm, .95),
        "incrementalCPU": boundary["cpuSeconds"],
        "firstCorrect": boundary.get("firstCorrectMs"),
    }


def summarize(raw, controls, protocol):
    if raw["smoke"] or controls["smoke"] or raw["fixture"]["corpus"] != "ptah":
        raise ValueError("the decision requires exact Ptah evidence and exact controls")
    if raw["manifestSHA256"] != controls["manifestSHA256"] or raw["candidateSHA256"] != controls["candidateSHA256"]:
        raise ValueError("controls and measurements use different inputs")
    comparison = protocol["comparison"]
    repeated = defaultdict(dict)
    for row in raw["observations"]:
        key = (row["scenario"], row["repeat"])
        arm = row["arm"]
        if arm in repeated[key]:
            raise ValueError("duplicate paired observation")
        repeated[key][arm] = row
    limits = protocol["gates"]
    gates = {}
    lifecycle = controls.get("lifecycle", {})
    controls_pass = (set(controls["controls"]) == {item["name"] for item in protocol["corpora"]["small"]["controls"]}
                     and lifecycle.get("finalPayloads") == 0 and lifecycle.get("pinnedSiblingVerified") is True)
    scenario_names = [*protocol["corpora"]["ptah"]["variants"], "ten-only"]
    complete = all(
        row.get("complete") for name in scenario_names for repeat in range(comparison["repetitions"])
        for arm in comparison["arms"] for row in [repeated[name, repeat].get(arm, {})]
    )
    for scenario in scenario_names[:-1]:
        checks = {}
        ratios = defaultdict(list)
        for repeat in range(comparison["repetitions"]):
            group = repeated[scenario, repeat]
            native, sharing, control = (group.get(arm, {}) for arm in comparison["arms"])
            if not all(row.get("complete") for row in (native, sharing, control)):
                continue
            before, after = (observations(row, comparison) for row in (native, sharing))
            for metric in before:
                if before[metric] is not None and before[metric] > 0 and after[metric] is not None and after[metric] >= 0:
                    ratios[metric].append({"run": repeat, "baseline": before[metric], "sharing": after[metric],
                                           "ratio": after[metric] / before[metric]})
        thresholds = {
            "steadyPSS": 1 - limits["minimumTenWorktreeSteadyPSSReduction"],
            "warmP50": limits["maximumWarmLatencyRatio"],
            "warmP95": limits["maximumWarmLatencyRatio"],
            "firstCorrect": limits["maximumFirstCorrectLatencyRatio"],
        }
        if scenario in limits["incrementalCPUCaseNames"]:
            thresholds["incrementalCPU"] = limits["maximumIncrementalCPURatio"]
        for metric, threshold in thresholds.items():
            paired = ratios[metric]
            ratio = statistics.median(item["ratio"] for item in paired) if len(paired) == comparison["repetitions"] else None
            checks[metric] = {"threshold": threshold, "medianRatio": ratio, "pairs": paired,
                              "pass": ratio <= threshold if ratio is not None else None}
        gates[scenario] = checks
    reuse_pairs = {}
    for scenario in scenario_names:
        pairs = []
        for repeat in range(comparison["repetitions"]):
            group = repeated[scenario, repeat]
            off, on = (group.get(arm, {}) for arm in ("prototype-reuse-off", "prototype-reuse-on"))
            if not off.get("complete") or not on.get("complete"):
                continue
            before, after = (observations(row, comparison) for row in (off, on))
            paired = {name: {"reuseOff": before[name], "reuseOn": after[name]} for name in before}
            pairs.append({"run": repeat, "metrics": paired,
                          "reuseOffArtifacts": off["candidateStats"]["uniquePayloads"],
                          "reuseOnArtifacts": on["candidateStats"]["uniquePayloads"],
                          "reuseOffWork": off["boundary"].get("added", {}).get("work"),
                          "reuseOnWork": on["boundary"].get("added", {}).get("work")})
        reuse_pairs[scenario] = pairs
    ten_only = {
        arm: [repeated["ten-only", repeat][arm]["boundary"]["cpuSeconds"]
              for repeat in range(comparison["repetitions"])
              if repeated["ten-only", repeat].get(arm, {}).get("complete")]
        for arm in comparison["arms"]
    }
    no_duplicate = []
    for repeat in range(comparison["repetitions"]):
        group = repeated["identical", repeat]
        candidate = group.get("prototype-reuse-on", {})
        if candidate.get("complete"):
            attach = candidate["boundary"]["added"]["work"]
            stats = candidate["candidateStats"]
            no_duplicate.append(
                attach["parseActions"] <= limits["allowedIdenticalRepeatedParses"]
                and attach["typeCheckActions"] <= limits["allowedIdenticalRepeatedTypeChecks"]
                and attach["cacheMisses"] <= limits["allowedIdenticalExtraPayloads"]
                and stats["deltaEntries"] == 0)
    passes = [test["pass"] for scenario in gates.values() for test in scenario.values()]
    status = "INCOMPLETE"
    if complete and controls_pass and len(no_duplicate) == comparison["repetitions"] and None not in passes:
        status = "MEETS GATES" if all(passes) and all(no_duplicate) else "MISSES GATES"
    return {"status": status, "complete": complete, "controlsPass": controls_pass, "identicalReuse": no_duplicate,
            "gates": gates, "prototypeReusePairs": reuse_pairs, "tenOnlyCPUSeconds": ten_only}


def chart(summary):
    metrics = {"steadyPSS": "Steady PSS", "warmP50": "Warm p50", "warmP95": "Warm p95",
               "firstCorrect": "First correct", "incrementalCPU": "Incremental CPU"}
    rows = [(scenario, metrics[metric], result["medianRatio"], result["threshold"])
            for scenario, tests in summary["gates"].items() for metric, result in tests.items()]
    maximum = max(1.25, *(ratio or 0 for _, _, ratio, _ in rows))
    height = 116 + 32 * len(rows)
    width = 780
    base = 250
    usable = 390
    x = lambda value: base + usable * value / maximum
    items = [f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" '
             f'viewBox="0 0 {width} {height}" role="img" aria-labelledby="title">',
             '<title id="title">Shared-index resource and latency ratios</title>',
             f'<rect width="{width}" height="{height}" fill="#f4f6f8" rx="14"/>',
             '<g font-family="system-ui,sans-serif" fill="#1d2b39">',
             '<text x="24" y="33" font-weight="650" font-size="20">Shared index vs. shared gopls</text>',
             '<text x="24" y="58" font-size="13">Lower is better. Tick marks show acceptance thresholds.</text>']
    for number, (scenario, name, ratio, limit) in enumerate(rows):
        y = 85 + 32 * number
        color = "#176c61" if ratio is not None and ratio <= limit else "#b54637"
        items.append(f'<text x="24" y="{y+14}" font-size="13">{escape(scenario)} / {escape(name)}</text>')
        items.append(f'<line x1="{base}" x2="{base+usable}" y1="{y+10}" y2="{y+10}" stroke="#d6dee5"/>')
        if ratio is not None:
            items.append(f'<rect x="{base}" y="{y+3}" width="{x(ratio)-base:.1f}" height="14" fill="{color}" rx="3"/>')
        items.append(f'<line x1="{x(limit):.1f}" x2="{x(limit):.1f}" y1="{y}" y2="{y+20}" stroke="#1d2b39"/>')
        label = f"{ratio:.2f}×" if ratio is not None else "pending"
        items.append(f'<text x="665" y="{y+14}" font-size="13">{label}</text>')
    items.extend(["</g>", "</svg>"])
    return "\n".join(items) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("raw", type=Path)
    parser.add_argument("--controls", type=Path, required=True)
    parser.add_argument("--summary", type=Path, required=True)
    parser.add_argument("--chart", type=Path, required=True)
    args = parser.parse_args()
    result = summarize(json.loads(args.raw.read_text()), json.loads(args.controls.read_text()), oracle.manifest())
    scale.dump(args.summary, result)
    args.chart.write_text(chart(result), encoding="utf-8")


if __name__ == "__main__":
    main()
