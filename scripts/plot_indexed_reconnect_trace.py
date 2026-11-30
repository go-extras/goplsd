#!/usr/bin/env python3
"""Plot the attach and first verified tool pair in an indexed reconnect trace."""

import argparse
import csv
from pathlib import Path

from scale_report import save_chart


def plot(source, output):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    spans = {}
    with source.open(encoding="utf-8") as stream:
        for row in csv.DictReader(stream, delimiter="\t"):
            start = int(row["startNsAfterAttach"]) / 1e9
            duration = int(row["durationNs"]) / 1e9
            spans.setdefault(row["stage"], []).append((start, duration))

    attach, = spans["attach.total"]
    definition, references = spans["query.total"]
    attached = attach[0] + attach[1]
    gap = definition[0] - attached
    if gap < 0 or references[0] < definition[0] + definition[1]:
        raise ValueError("trace must describe one attach followed by a query pair")

    chart, axis = plt.subplots(figsize=(10.6, 3.7), layout="constrained")
    stages = (
        (0, "Attach", "#3e6096", [attach]),
        (0, "Interval before the first tool", "#b96622", [(attached, gap)]),
        (0, "Semantic requests", "#624976", [definition, references]),
        (1, "Checkout inventory", "#20947e", spans["attach.checkout.before"] + spans["attach.checkout.after"]),
        (1, "Go metadata", "#708438", spans["index.go-list"]),
        (1, "External inventory", "#ae7458", spans["index.external-inventory"] + spans["attach.readiness"]),
        (1, "Package key and analysis", "#323744", spans["index.package-keys-and-checks"]),
        (2, None, "#20947e", spans["query.checkout"]),
        (3, None, "#ae7458", spans["query.external"]),
    )
    for row, label, color, intervals in stages:
        axis.broken_barh(intervals, (row - .28, .56), facecolors=color, label=label)
    title = "From indexed attach to the first verified answer"
    axis.set_yticks(range(4), ["Client lifecycle", "Attach stages", "Query checkout I/O", "Query external I/O"])
    axis.invert_yaxis()
    axis.set_xlabel("Seconds after attach starts")
    axis.set_title(title, fontweight="bold")
    axis.set_xlim(left=0)
    axis.set_axisbelow(True)
    axis.grid(axis="x", alpha=.2)
    axis.legend(loc="upper center", bbox_to_anchor=(.5, -.2), ncol=3, frameon=False)
    save_chart(chart, output, title)
    plt.close(chart)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("spans", type=Path)
    parser.add_argument("figure", type=Path)
    args = parser.parse_args()
    plot(args.spans, args.figure)


if __name__ == "__main__":
    main()
