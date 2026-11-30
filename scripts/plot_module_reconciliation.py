#!/usr/bin/env python3
"""Plot reconciliation work after a module annotation edit."""

import argparse
import json
from pathlib import Path
from statistics import median

from scale_report import save_chart


def plot(data, destination):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    samples = [[row for row in data["samples"] if row["variant"] == name] for name in ("before", "after")]
    unit, divisor = ("Seconds", 1e9) if data.get("timingUnit") == "s" else ("Milliseconds", 1e6)
    durations = [[row["nsPerOp"] / divisor for row in group] for group in samples]
    elapsed = [median(values) for values in durations]
    ranges = [[center - min(values) for center, values in zip(elapsed, durations, strict=True)],
              [max(values) - center for center, values in zip(elapsed, durations, strict=True)]]
    checks = [median(row["typeChecksPerOp"] for row in group) for group in samples]
    names = ["Declaration bytes in key", "Selected package inputs"]
    colors = ["#526695", "#0b796e"]

    figure, (timing, type_checks) = plt.subplots(1, 2, figsize=(10, 3.1), layout="constrained")
    timing.bar_label(timing.barh(names, elapsed, color=colors, xerr=ranges, capsize=4), fmt="%.2f" if divisor == 1e9 else "%.1f", padding=7)
    type_checks.bar_label(type_checks.barh(names, checks, color=colors), fmt="%g", padding=5)
    timing.set(xlabel=f"{unit} per reconciliation", title="Median and observed range")
    type_checks.set(xlabel="Type checks per reconciliation", title="Package analysis work")
    type_checks.tick_params(axis="y", labelleft=False)
    for axis in (timing, type_checks):
        axis.invert_yaxis()
        axis.margins(x=.23)
        axis.grid(axis="x", alpha=.25)
    title = data.get("title", f"Comment-only go.mod edits in a {data['packages']}-package fixture")
    figure.suptitle(title, fontweight="bold")
    save_chart(figure, destination, title)
    plt.close(figure)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("samples", type=Path)
    parser.add_argument("figure", type=Path)
    args = parser.parse_args()
    plot(json.loads(args.samples.read_text(encoding="utf-8")), args.figure)


if __name__ == "__main__":
    main()
