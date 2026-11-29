#!/usr/bin/env python3
"""Plot the polling and admission-rate controls from retained evidence."""

import argparse
import json
import math
from pathlib import Path
from statistics import median

from scale_report import GIB, save_chart


def observations(path):
    return json.loads(path.read_text(encoding="utf-8"))["observations"]


def query_summary(rows, mode):
    samples = sorted(query["ms"] for row in rows if row["mode"] == mode and row["complete"]
                     for query in row["queries"] if "failure" not in query)
    return median(samples), samples[math.ceil(.95 * len(samples)) - 1]


def draw(repository, destination):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    evidence = repository / "research" / "performance-evidence"
    original = observations(repository / "research" / "m3-evidence" / "ptah-scale.json")
    single = observations(evidence / "lsp-single.json")
    sparse = observations(evidence / "lsp-single-sparse-poll.json")
    paced = observations(evidence / "ptah-shared-paced.json")[0]
    latencies = [query_summary(single, "shared"), query_summary(single, "broker"),
                 query_summary(sparse, "broker")]
    capacity = [next(row for row in original if row["requested"] == 50 and row["mode"] == mode)
                for mode in ("shared", "broker")]
    capacity.insert(1, paced)

    style = {"font.family": "DejaVu Sans", "font.size": 11, "svg.fonttype": "none",
             "svg.hashsalt": "goplsd-lsp-attribution"}
    plt.rcParams.update(style)
    fig, (latency, cohort) = plt.subplots(1, 2, figsize=(12.6, 5.6), facecolor="#f6f8fc")
    fig.subplots_adjust(top=.74, bottom=.20, left=.18, right=.965, wspace=.67)
    fig.text(.055, .94, "CONTROLLED LSP COMPARISONS", color="#0e766e", weight="bold", fontsize=11)
    fig.text(.055, .865, "Polling delay and workspace admission were tested separately",
             color="#1e2942", weight="bold", fontsize=19)
    fig.text(.055, .815, "Pinned Ptah worktrees   /   same qualified gopls backend   /   44 GiB memory limit",
             color="#495871", fontsize=10)
    colors = ("#626d8a", "#b15c0a", "#0e766e")
    p50, p95 = zip(*latencies)
    order = range(3)
    for index, middle, tail, color in zip(order, p50, p95, colors):
        latency.hlines(index, middle, tail, color=color, lw=2)
        latency.plot(middle, index, marker="o", color=color)
        latency.plot(tail, index, marker="|", ms=10, color=color)
        latency.text(tail + .035 * max(p95), index, f"{middle:.0f} ms", va="center", fontsize=9)
    latency.set_yticks(order, ("Shared gopls", "Broker, 1 s poll", "Broker, 1 h poll"))
    latency.set_xlim(0, max(p95) * 1.27)
    latency.set_title("One worktree query latency", loc="left", weight="bold", fontsize=12)
    latency.set_xlabel("Median and p95 · ms")

    labels = ("Shared gopls", "Paced shared gopls", "Broker")
    for index, row, color in zip(order, capacity, colors):
        ready = row["worktreesWithAllQueries"]
        memory = median(sample["pssBytes"] for sample in row["steadySamples"]) / GIB
        cohort.barh(index, ready, color=color, height=.46)
        cohort.text(ready + 1, index, f"{ready}/50   ·   {memory:.1f} GiB", va="center", fontsize=9)
    cohort.set_yticks(order, labels)
    cohort.set_xlim(0, 75)
    cohort.set_xticks((0, 10, 20, 30, 40, 50))
    cohort.axvline(50, color="#9caabe", lw=1, ls=":")
    cohort.set_title("Fifty requested worktrees", loc="left", weight="bold", fontsize=12)
    cohort.set_xlabel("Worktrees with all queries verified")

    for ax in (latency, cohort):
        ax.invert_yaxis()
        ax.set_facecolor("white")
        ax.set_axisbelow(True)
        ax.grid(axis="x", color="#d8dfec")
        for spine in ax.spines.values():
            spine.set_visible(False)
    fig.text(.055, .065, "The one-hour polling control uses an unchanged checkout. PSS for partial cohorts describes the admitted worktrees.",
             color="#495871", fontsize=9)
    save_chart(fig, destination, "Ptah LSP polling and workspace admission controls")
    plt.close(fig)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", type=Path, default=Path.cwd())
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    draw(args.repository, args.output)


if __name__ == "__main__":
    main()
