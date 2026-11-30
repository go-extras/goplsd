#!/usr/bin/env python3
"""Plot the alternating Git worktree routing benchmark."""

import argparse
import json
from pathlib import Path
from statistics import median

from scale_report import save_chart


def plot(data, output):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    counts = sorted({row["registered"] for trial in data["samples"] for row in trial["observations"]})
    figure, (timing, commands) = plt.subplots(1, 2, figsize=(9.5, 4), layout="constrained")
    for arm, label, color, marker in (("before", "Full membership checks", "#9b4a20", "s"),
                                      ("after", "Scoped membership checks", "#0b796e", "o")):
        groups = [[row for trial in data["samples"] if trial["arm"] == arm
                   for row in trial["observations"] if row["registered"] == count] for count in counts]
        samples = [[row["nsPerOp"] / 1e6 for row in group] for group in groups]
        medians = [median(values) for values in samples]
        timing.errorbar(counts, medians, yerr=[[center - min(values) for center, values in zip(medians, samples)],
                                                [max(values) - center for center, values in zip(medians, samples)]],
                        color=color, marker=marker, linewidth=2, capsize=4, label=label)
        commands.plot(counts, [median(row["gitCommandsPerOp"] for row in group) for group in groups],
                      color=color, marker=marker, linewidth=2)
    timing.set_title("Workspace resolution")
    timing.set_ylabel("Milliseconds per operation")
    timing.legend(loc="upper left", frameon=False)
    commands.set_title("Git subprocesses")
    commands.set_ylabel("Commands per operation")
    for axis in (timing, commands):
        axis.set(xlabel="Registered sibling worktrees", xticks=counts, ylim=(0, None))
        axis.grid(axis="y", alpha=.25)
    figure.suptitle("Workspace routing in six alternating benchmark blocks", fontweight="bold")
    save_chart(figure, output, "Git commands and workspace resolution time on macOS arm64")
    plt.close(figure)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("samples", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    plot(json.loads(args.samples.read_text(encoding="utf-8")), args.output)


if __name__ == "__main__":
    main()
