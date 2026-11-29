#!/usr/bin/env python3
"""Render the request latency, freshness and idle retention panels."""

import argparse
import json
from pathlib import Path
from statistics import median

from scale_report import save_chart


def read(directory, name):
    return json.loads((directory / f"request-{name}.json").read_text(encoding="utf-8"))


def phase_rows(report, name):
    return [row for row in report["phases"] if row["phase"] == name and "failure" not in row]


def phase_trace(report, name):
    windows = phase_rows(report, name)
    return [event for event in report["trace"]
            if any(row["startMs"] <= event["startMs"] <= row["startMs"] + row["wallMs"] for row in windows)]


def plot(directory, destination):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    control, trace, idle = (read(directory, name) for name in ("large", "large-trace", "idle"))
    def warm_queries(*names):
        return [query["ms"] / 1e3 for name in names for row in phase_rows(read(directory, name), "warm_large_checkout")
                for query in row["queries"]]

    series = [
        ("Warm query", warm_queries("large-full-product", "large-control-reverse")),
        ("Warm query, shared scan", warm_queries("inventory-poc", "inventory-poc-reverse")),
        ("Ordinary save", [row["saveToCorrectMs"] / 1000 for row in phase_rows(control, "ordinary_save")]),
        ("Equal-size, equal-mtime save",
         [row["saveToCorrectMs"] / 1000 for row in phase_rows(control, "same_size_mtime_save")]),
    ]
    plt.rcParams.update({"font.family": "DejaVu Sans", "font.size": 11, "svg.fonttype": "none",
                         "svg.hashsalt": "goplsd-request-path"})
    fig, axes = plt.subplots(2, 2, figsize=(12.6, 8.4), facecolor="#f6f8fc")
    fig.subplots_adjust(top=.76, bottom=.11, left=.205, right=.965, wspace=.46, hspace=.60)
    fig.text(.065, .94, "REQUEST COST AND WARM RETENTION", color="#0e766e", fontsize=11, weight="bold")
    fig.text(.065, .875, "Inventory checks and keeper reloads dominate", color="#1e2942", fontsize=23, weight="bold")
    fig.text(.065, .825, "Warm and changed Ptah checkouts   /   idle sampling on a small Go module",
             color="#495871", fontsize=11)
    for ax in axes.flat:
        ax.set_facecolor("#ffffff")
        ax.set_axisbelow(True)
        for spine in ax.spines.values():
            spine.set_visible(False)

    colors = ("#626d8a", "#0e766e", "#b15c0a", "#586a87")
    latency = axes[0, 0]
    for y, ((label, samples), color) in enumerate(zip(series, colors)):
        center = median(samples)
        latency.errorbar(center, y, xerr=[[center - min(samples)], [max(samples) - center]],
                         color=color, marker="o", capsize=4)
        latency.text(max(samples) + .12, y, f"{center:.2f} s", fontsize=9, va="center", color="#1e2942")
    latency.set_yticks(range(len(series)), [label for label, _ in series])
    latency.invert_yaxis()
    latency.set_xlim(0, 6.5)
    latency.grid(axis="x", color="#d8dfec")
    latency.set_xlabel("Elapsed time · s")
    latency.set_title("First validated Ptah answer", loc="left", weight="bold")

    spans = phase_trace(trace, "warm_large_checkout")
    stages = (("keeper.refresh", "Refresh inventory"), ("result.accept", "Validate result"),
              ("native.tool", "Native search"), ("binding.check", "Resolve binding"))
    phase = axes[0, 1]
    centers = [median(event["ms"] for event in spans if event["stage"] == key) for key, _ in stages]
    bars = phase.barh([label for _, label in stages], centers, color="#0e766e")
    phase.bar_label(bars, fmt="%.0f ms", padding=4, fontsize=9)
    phase.invert_yaxis()
    phase.set_xlim(0, max(centers) * 1.23)
    phase.grid(axis="x", color="#d8dfec")
    phase.set_xlabel("Stage median · ms")
    phase.set_title("Warm saved-file request stages", loc="left", weight="bold")

    observed = phase_rows(idle, "idle")
    times = [row["seconds"] / 60 for row in observed]
    cpu = [row["cgroupCPUSeconds"] - observed[0]["cgroupCPUSeconds"] for row in observed]
    memory = [sum(proc["pssBytes"] for proc in row["processes"]) / (1 << 20) for row in observed]
    first_eviction = next((row["seconds"] / 60 for row in observed if not row["contextStates"].get("idle")), None)
    for ax, values, title, units, color in (
        (axes[1, 0], cpu, "CPU used without semantic requests", "CPU since start · s", "#b15c0a"),
        (axes[1, 1], memory, "Physical memory during warm idle", "PSS · MiB", "#0e766e"),
    ):
        ax.plot(times, values, color=color, marker="o", lw=1.8, ms=2.8)
        if first_eviction is not None:
            ax.axvline(first_eviction, color="#626d8a", ls="--", lw=1)
        ax.set_title(title, loc="left", weight="bold")
        ax.set_ylim(bottom=0)
        ax.set_xlabel("Elapsed idle time · min")
        ax.set_ylabel(units)
        ax.grid(axis="y", color="#d8dfec")
    fig.text(.065, .033, "Whiskers show observed ranges. The dashed line marks the first sample after eviction of the unleased keeper.",
             color="#495871", fontsize=9)
    save_chart(fig, destination, "MCP request cost and warm retention")
    plt.close(fig)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    plot(args.directory, args.output)


if __name__ == "__main__":
    main()
