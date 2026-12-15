#!/usr/bin/env python3
"""Validate and summarize Darwin worktree comparisons."""

import argparse
import gzip
import json
import math
from pathlib import Path
import statistics

import scale
import scale_indexed_mcp as benchmark
import scale_indexed_report as indexed_report


MODE_ORDER = ("independent-gopls", "shared-gopls", "indexed-mcp", "indexed-batch", benchmark.ENGINE)
LABELS = {
    "independent-gopls": "Independent gopls",
    "shared-gopls": "Shared gopls",
    benchmark.ENGINE: "Shared engine (LSP)",
    "indexed-mcp": "goplsd, two calls",
    "indexed-batch": "goplsd, one batch",
}
COLORS = {
    "independent-gopls": "#ef8354",
    "shared-gopls": "#f6c85f",
    benchmark.ENGINE: "#ba9eff",
    "indexed-mcp": "#6f7bf7",
    "indexed-batch": "#16b68a",
}


def median_range(values):
    return {"median": statistics.median(values), "minimum": min(values), "maximum": max(values)}


def load(paths, descriptor_limit, *, paired_batch=False):
    if paired_batch and len(paths) != 1:
        raise ValueError("paired batch latency requires one interleaved recording")
    rows = []
    common = None
    arms = []
    for path in paths:
        if path.suffix == ".gz":
            with gzip.open(path, "rt", encoding="utf-8") as stream:
                value = json.load(stream)
        else:
            value = json.loads(path.read_text())
        header = {key: value[key] for key in (
            "format", "platform", "memoryMetric", "fixture", "sourceScope", "contexts",
            "clientsPerContext", "roundsPerContext", "repetitions",
        )}
        header.update({key: value[key] for key in ("system", "tools", "cache") if key in value})
        header.update({key: value[key] for key in ("worktreeState", "seedCleanBase", "divergedChanges") if key in value})
        if value.get("operation"):
            header["operation"] = value["operation"]
        header.update({key: value[key] for key in ("host", "analysisProfile", "oracleSmoke", "maxReferenceLoad1Before",
                                                     "engineBatch", "engineSingle", "warmSchedule") if key in value})
        if paired_batch:
            header["pairedWarmBatch"] = indexed_report.paired_warm_batch(value)
            header["pairedWarmBatch"]["recordingSHA256"] = scale.digest(path)
        if common is None:
            common = header
        elif header != common:
            raise ValueError(f"incompatible observation header: {path}")
        arms.extend(value["arms"])
        rows.extend(value["observations"])
    count, rounds = common["contexts"], common["roundsPerContext"]
    operation = common.get("operation")
    engine_run = benchmark.ENGINE in arms
    sizes = (1, 5, 10) if engine_run else (10,)
    if (type(count) is not int or count not in sizes or common["clientsPerContext"] != 1
            or common["repetitions"] != 5 or type(rounds) is not int or rounds < 1):
        raise ValueError("report requires five repetitions with one agent per qualified worktree")
    if operation and operation not in benchmark.oracle.OPERATIONS:
        raise ValueError("unknown warm operation")
    if any(row["mode"] not in arms or "failure" in row for row in rows):
        raise ValueError("observation failed or used an undeclared arm")
    if len(arms) != len(set(arms)):
        raise ValueError("an arm appears in multiple inputs")
    keys = [(row["repeat"], row["mode"]) for row in rows]
    if len(keys) != len(set(keys)):
        raise ValueError("duplicate repetition and arm")
    for arm in arms:
        selected = [row for row in rows if row["mode"] == arm]
        if len(selected) != 5 or {row["repeat"] for row in selected} != set(range(5)):
            raise ValueError(f"{arm} does not contain five independent repetitions")
        for row in selected:
            if row["agentClients"] != count or row["editors"] != 0:
                raise ValueError(f"{arm} has an invalid workload topology")
            indexed = indexed_report.indexed_engine_mode(common, row, arm)
            if arm == benchmark.ENGINE or indexed:
                broker = common.get("tools", {}).get("broker", {}).get("sha256")
                if indexed:
                    indexed_report.validate_indexed_engine(row, arm, broker, single=common.get("engineSingle"))
                else:
                    indexed_report.validate_engine_samples(row, count, broker)
                samples = row["steady"]
                footprint = [sample["physicalFootprintBytes"] for sample in samples]
                if len(samples) != 5 or statistics.median(footprint) != row["steadyPhysicalFootprintBytes"]:
                    raise ValueError("shared engine footprint differs from its steady samples")
            seed = row.get("seed")
            if common.get("seedCleanBase"):
                if not seed or len(seed.get("queries", ())) != 2:
                    raise ValueError(f"{arm} lacks the qualified clean-base seed")
            elif seed is not None:
                raise ValueError(f"{arm} unexpectedly used a clean-base seed")
            if any(len(row[key]) != count for key in ("attachMs", "initial", "warm")):
                raise ValueError(f"{arm} has an incomplete client cohort")
            pairs = sum(len(client["queries"]) for client in row["initial"])
            if (not all(client["queries"] for client in row["initial"])
                    or row["verifiedQueryPairs"] != pairs + (0 if operation else count * rounds)
                    or operation and row.get("verifiedOperations") != count * rounds
                    or not engine_run and not operation and row["verifiedQueryPairs"] != 100):
                raise ValueError(f"{arm} has an incomplete workload")
            initial = [dict(client, pairs=client["queries"]) for client in row["initial"]]
            indexed_report.validate_queries(initial, row["warm"], rounds, operation)
            validate_guard(row, descriptor_limit)
            expected_contexts = count + (1 if common.get("seedCleanBase") else 0)
            if row.get("service") and (
                row["service"]["indexedContexts"] != expected_contexts
                or row["service"]["nativeBackends"]
                or row["service"]["nativeSessions"]
                or row["service"]["editorSessions"]
            ):
                raise ValueError(f"{arm} used an unexpected indexed topology")
    common["descriptorValidationLimit"] = descriptor_limit
    return common, arms, rows


def validate_guard(row, descriptor_limit):
    arm, guard = row["mode"], row["descriptorGuard"]
    if guard["validProductSamples"] < 1 or guard["minSampledFree"] < guard["stopFloor"]:
        raise ValueError(f"{arm} lacks a valid descriptor guard")
    if guard["peakPerProcessFDs"] > descriptor_limit:
        raise ValueError(f"{arm} exceeded the qualified per-process descriptor cap")


def summarize(common, arms, rows):
    result = dict(common, arms={})
    for arm in arms:
        selected = [row for row in rows if row["mode"] == arm]
        # Older engine batch recordings cached a midpoint p50. Use the same
        # order statistics as the paired gate without rewriting the recording.
        if common.get("engineBatch") or common.get("engineSingle"):
            percentiles = [benchmark.warm_percentiles(row["warm"]) for row in selected]
        else:
            percentiles = [(row["warmP50Ms"], row["warmP95Ms"]) for row in selected]
        result["arms"][arm] = {
            "observations": len(selected),
            "verifiedQueryPairs": sum(row["verifiedQueryPairs"] for row in selected),
            "attachTotalMs": median_range([sum(row["attachMs"]) for row in selected]),
            "attachCPUSeconds": median_range([row["attachTreeCPUSeconds"] for row in selected]),
            "warmP50Ms": median_range([p50 for p50, _ in percentiles]),
            "warmP95Ms": median_range([p95 for _, p95 in percentiles]),
            "warmCPUSeconds": median_range([row["warmTreeCPUSeconds"] for row in selected]),
            "steadyPhysicalFootprintMiB": median_range([
                row["steadyPhysicalFootprintBytes"] / 2**20 for row in selected
            ]),
            "sampledPeakPhysicalFootprintMiB": median_range([
                row["sampledPeakPhysicalFootprintBytes"] / 2**20 for row in selected
            ]),
            "peakPerProcessFDs": median_range([
                row["descriptorGuard"]["peakPerProcessFDs"] for row in selected
            ]),
        }
        if common.get("operation"):
            result["arms"][arm]["verifiedOperations"] = sum(row["verifiedOperations"] for row in selected)
        services = [row["service"] for row in selected if row.get("service")]
        if services:
            if len(services) != len(selected):
                raise ValueError(f"{arm} has incomplete service observations")
            for key in ("indexedInventoryScans", "indexedInventorySeeds", "metadataJobs", "typeChecks"):
                # The first ten-agent recordings predate the seed counter.
                if key == "indexedInventorySeeds" and all(key not in service for service in services):
                    continue
                if any(key not in service for service in services):
                    raise ValueError(f"{arm} has incomplete {key} evidence")
                result["arms"][arm][key] = median_range([service[key] for service in services])
    candidate = result["arms"].get("indexed-batch")
    if candidate:
        result["relative"] = {}
        for control in ("independent-gopls", "shared-gopls"):
            if control not in result["arms"]:
                continue
            baseline = result["arms"][control]
            result["relative"][control] = {
                "attachSpeedup": baseline["attachTotalMs"]["median"] / candidate["attachTotalMs"]["median"],
                "attachCPUReductionPercent": 100 * (
                    1 - candidate["attachCPUSeconds"]["median"] / baseline["attachCPUSeconds"]["median"]
                ),
                "warmP50ReductionPercent": 100 * (
                    1 - candidate["warmP50Ms"]["median"] / baseline["warmP50Ms"]["median"]
                ),
                "warmP95ReductionPercent": 100 * (
                    1 - candidate["warmP95Ms"]["median"] / baseline["warmP95Ms"]["median"]
                ),
                "warmCPUReductionPercent": 100 * (
                    1 - candidate["warmCPUSeconds"]["median"] / baseline["warmCPUSeconds"]["median"]
                ),
                "footprintReductionPercent": 100 * (
                    1 - candidate["steadyPhysicalFootprintMiB"]["median"]
                    / baseline["steadyPhysicalFootprintMiB"]["median"]
                ),
            }
    return result


def svg(summary):
    modes = [mode for mode in MODE_ORDER if mode in summary["arms"]]
    width, height = 1180, 510
    panels = [
        ("Attach wall time", "s", "attachTotalMs", 1 / 1000, False),
        ("Warm " + summary.get("operation", "semantic pair"), "ms", "warmP50Ms", 1, False),
        ("Steady physical footprint", "MiB · log scale", "steadyPhysicalFootprintMiB", 1, True),
    ]
    worktree_state = summary.get("worktreeState", "identical")
    scenario = "live clean base" if summary.get("seedCleanBase") else "cold restart"
    number = {1: "One", 5: "Five", 10: "Ten"}[summary["contexts"]]
    cohort = number + (" agent" if summary["contexts"] == 1 else " agents")
    heading = f"{cohort} · {worktree_state} linked worktrees · five repetitions"
    output = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" viewBox="0 0 {width} {height}" role="img" aria-labelledby="title desc">',
        f'<title id="title">{number}-agent worktree comparison</title>',
        '<desc id="desc">Attach time, warm semantic latency, and process-tree physical footprint across direct gopls and goplsd modes.</desc>',
        '<rect width="100%" height="100%" rx="24" fill="#0c1323"/>',
        f'<text x="44" y="48" fill="#f7f9ff" font-family="system-ui,sans-serif" font-size="25" font-weight="700">{heading}</text>',
        f'<text x="44" y="76" fill="#9aa8c7" font-family="system-ui,sans-serif" font-size="14">{scenario}; medians; labels show observed ranges. Lower is better.</text>',
    ]
    panel_width = 350
    for panel_index, (title, unit, key, scale, logarithmic) in enumerate(panels):
        left = 40 + panel_index * 380
        top, bottom = 112, 440
        values = [summary["arms"][mode][key]["median"] * scale for mode in modes]
        transformed = [math.log10(max(value, 1)) if logarithmic else value for value in values]
        maximum = max(transformed) * 1.08 or 1
        output.append(f'<rect x="{left}" y="96" width="{panel_width}" height="368" rx="16" fill="#131d32"/>')
        output.append(f'<text x="{left + 18}" y="128" fill="#f7f9ff" font-family="system-ui,sans-serif" font-size="17" font-weight="650">{title}</text>')
        output.append(f'<text x="{left + 18}" y="149" fill="#8291b2" font-family="system-ui,sans-serif" font-size="12">{unit}</text>')
        bar_width, gap = (48, 16) if len(modes) > 4 else (56, 22)
        for index, (mode, value, plotted) in enumerate(zip(modes, values, transformed, strict=True)):
            x = left + 18 + index * (bar_width + gap)
            bar_height = 230 * plotted / maximum
            y = bottom - bar_height
            metric = summary["arms"][mode][key]
            minimum, maximum_value = metric["minimum"] * scale, metric["maximum"] * scale
            decimals = 2 if value < 10 else 1
            output.append(f'<rect x="{x}" y="{y:.1f}" width="{bar_width}" height="{bar_height:.1f}" rx="8" fill="{COLORS[mode]}"/>')
            output.append(f'<text x="{x + bar_width / 2}" y="{y - 10:.1f}" fill="#f7f9ff" text-anchor="middle" font-family="ui-monospace,monospace" font-size="12">{value:.{decimals}f}</text>')
            output.append(f'<text x="{x + bar_width / 2}" y="{bottom + 18}" fill="#9aa8c7" text-anchor="middle" font-family="system-ui,sans-serif" font-size="10">{index + 1}</text>')
            output.append(f'<text x="{x + bar_width / 2}" y="{bottom + 36}" fill="#647391" text-anchor="middle" font-family="ui-monospace,monospace" font-size="8">{minimum:.1f}–{maximum_value:.1f}</text>')
    legend_x = 48
    for index, mode in enumerate(modes):
        x = legend_x + index * (220 if len(modes) > 4 else 270)
        output.append(f'<circle cx="{x}" cy="488" r="6" fill="{COLORS[mode]}"/>')
        output.append(f'<text x="{x + 12}" y="493" fill="#c8d1e6" font-family="system-ui,sans-serif" font-size="13">{index + 1}. {LABELS[mode]}</text>')
    output.append("</svg>")
    return "\n".join(output) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("inputs", nargs="+", type=Path)
    parser.add_argument("--summary", type=Path, required=True)
    parser.add_argument("--figure", type=Path, required=True)
    parser.add_argument("--descriptor-limit", type=int, default=224)
    parser.add_argument("--paired-batch", action="store_true", help="compare five alternating Ptah indexed-batch and shared-gopls pairs")
    args = parser.parse_args()
    common, arms, rows = load(args.inputs, args.descriptor_limit, paired_batch=args.paired_batch)
    result = summarize(common, arms, rows)
    args.summary.write_text(json.dumps(result, sort_keys=True, indent=2) + "\n")
    args.figure.write_text(svg(result))


if __name__ == "__main__":
    main()
