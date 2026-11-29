#!/usr/bin/env python3
"""Render the Ptah worktree comparison from sanitized machine-readable evidence."""

import argparse
import csv
import json
import math
from pathlib import Path
import statistics

MODES = {
    "independent": ("Separate gopls processes", "#626d8a", "o", "-"),
    "shared": ("Shared gopls process", "#b15c0a", "s", "--"),
    "broker": ("goplsd", "#0e766e", "D", "-."),
}
GIB = 1 << 30


def summary(observations):
    rows = []
    groups = {}
    for item in observations:
        groups.setdefault((item["requested"], item["mode"]), []).append(item)
    for (requested, mode), trials in sorted(groups.items()):
        good = [trial for trial in trials if trial["complete"]]
        data = good or trials
        pss = [s["pssBytes"] for trial in data for s in trial["steadySamples"] if s["pssBytes"]]
        query = sorted(q["ms"] for trial in good for q in trial["queries"] if "failure" not in q)
        row = {"worktrees": requested, "mode": mode, "trials": len(trials), "completeTrials": len(good),
               "ready": min(trial.get("ready", 0) for trial in data),
               "verified": min(trial.get("worktreesWithAllQueries", trial.get("ready", 0) if trial["complete"] else 0)
                               for trial in data),
               "oomKills": sum(trial["oomKills"] for trial in trials),
               "steadyPSSGiB": statistics.median(pss) / GIB if pss else None,
               "peakReadyPSSGiB": med(trial["readyPeakPSSBytes"] / GIB for trial in data if "readyPeakPSSBytes" in trial),
               "readySeconds": med(trial["readyWallMs"] / 1000 for trial in good),
               "readyCPUSeconds": med(trial["readyCPUSeconds"] for trial in good),
               "queryP50Ms": med(query), "queryP95Ms": query[math.ceil(.95 * len(query)) - 1] if len(query) >= 20 else None,
               "queryCount": len(query)}
        rows.append(row)
    return rows


def med(values):
    values = list(values)
    return statistics.median(values) if values else None


def save_chart(fig, destination, title):
    fig.savefig(destination, bbox_inches="tight", metadata={"Title": title, "Date": None})
    if destination.suffix == ".svg":
        source = destination.read_text(encoding="utf-8")
        destination.write_text("\n".join(line.rstrip() for line in source.splitlines()) + "\n", encoding="utf-8")


def plot(rows, destination, limit, rounds):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    background, ink, grid = "#f6f8fc", "#1e2942", "#d8dfec"
    plt.rcParams.update({"font.family": "DejaVu Sans", "font.size": 11, "figure.facecolor": background,
                         "axes.labelcolor": ink, "xtick.color": ink, "ytick.color": ink,
                         "svg.fonttype": "none", "svg.hashsalt": "goplsd-ptah-scale"})
    fig, axes = plt.subplots(2, 2, figsize=(12.6, 8.6))
    fig.subplots_adjust(top=.79, bottom=.13, left=.082, right=.97, wspace=.26, hspace=.58)
    fig.text(.083, .941, "LIVE WORKTREE SCALE", color="#0e766e", fontsize=12, weight="bold")
    fig.text(.083, .883, "What changes as more Ptah worktrees stay active?", color=ink, fontsize=23, weight="bold")
    fig.text(.083, .837, "Pinned Ptah revision   /   identical backend binary   /   isolated per-worktree overlays",
             color="#495871", fontsize=11)
    metrics = (
        ("steadyPSSGiB", "Physical memory while worktrees are active", "Steady PSS · GiB"),
        ("readyCPUSeconds", "CPU work to open the workspace", "CPU time · s"),
        ("readySeconds", "Time until the full cohort is ready", "Elapsed time · s"),
        ("queryP50Ms", "Semantic query latency", "Median latency · ms"),
    )
    sizes = sorted({row["worktrees"] for row in rows})
    for ax, (field, title, units) in zip(axes.flat, metrics):
        ax.set_title(title, loc="left", color=ink, weight="bold", fontsize=13, pad=12)
        ax.set_ylabel(units, fontsize=10)
        ax.set_xlabel("Requested active worktrees", fontsize=10)
        ax.set_facecolor("#ffffff")
        ax.set_axisbelow(True)
        ax.grid(axis="y", color=grid, lw=.8)
        for spine in ax.spines.values():
            spine.set_visible(False)
        for mode, (label, color, marker, linestyle) in MODES.items():
            group = {row["worktrees"]: row for row in rows if row["mode"] == mode}
            y = [group[x][field] if x in group and group[x]["completeTrials"] and group[x][field] is not None else math.nan
                 for x in sizes]
            ax.plot(sizes, y, color=color, marker=marker, ms=5.5, lw=2.0, linestyle=linestyle, label=label)
            if field == "steadyPSSGiB":
                for x, row in group.items():
                    if not row["completeTrials"] and row[field] is not None:
                        ax.scatter([x], [row[field]], marker=marker, facecolors="none", edgecolors=color, s=55, zorder=3)
        ax.set_xticks(sizes)
        ax.set_ylim(bottom=0)
        if field == "steadyPSSGiB" and any(not row["completeTrials"] for row in rows):
            ax.text(.02, .97, "Open marks show partial cohorts", transform=ax.transAxes, va="top", fontsize=9, color="#495871")
    handles, labels = axes[0, 0].get_legend_handles_labels()
    fig.legend(handles, labels, loc="lower left", bbox_to_anchor=(.071, .038), ncol=3, frameon=False, fontsize=10)
    fig.text(.083, .026, f"Linux process PSS apportions shared pages.   /   Memory limit {limit / GIB:.0f} GiB.   /   {rounds} query attempts per ready worktree.",
             color="#495871", fontsize=9)
    save_chart(fig, destination, "Ptah worktree scale comparison")
    plt.close(fig)


def cache_plot(warm, typerefs, destination):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    fig, axes = plt.subplots(1, 2, figsize=(12.6, 5.4), facecolor="#f6f8fc")
    fig.subplots_adjust(top=.72, bottom=.18, left=.08, right=.97, wspace=.28)
    fig.text(.08, .93, "STARTUP AND CACHE REUSE", color="#0e766e", fontsize=12, weight="bold")
    fig.text(.08, .84, "An unchanged checkout and a sibling exercise different caches",
             color="#1e2942", fontsize=18, weight="bold")
    variants = (("baseline", "Unmodified upstream", "#626d8a"),
                ("candidate", "Experimental variant", "#0e766e"))
    stages = ("cold_root", "same_root", "sibling_root")
    for offset, (binary, label, color) in zip((-.18, .18), variants):
        medians, spread = [], [[], []]
        for stage in stages:
            values = [row["validatedReadyMs"] / 1000 for row in warm["observations"]
                      if row["binary"] == binary and row["stage"] == stage and row["state"] == "complete"]
            middle = med(values)
            medians.append(middle if middle is not None else math.nan)
            spread[0].append(middle - min(values) if values else 0)
            spread[1].append(max(values) - middle if values else 0)
        bars = axes[0].bar([i + offset for i in range(3)], medians, width=.34, color=color,
                           label=label, yerr=spread, capsize=3)
        axes[0].bar_label(bars, fmt="%.2f s", padding=3, fontsize=8)
        added = []
        for trial in {row["trial"] for row in typerefs["observations"]}:
            observations = {row["stage"]: row["typerefRecords"] for row in typerefs["observations"]
                            if row["trial"] == trial and row["binary"] == binary and row["state"] == "complete"}
            if "same_root" in observations and "sibling_root" in observations:
                added.append(observations["sibling_root"] - observations["same_root"])
        bar = axes[1].bar([offset], [med(added) if added else math.nan], width=.34, color=color)
        if added:
            axes[1].bar_label(bar, fmt=lambda value: f"{value:,.0f}", padding=4, fontsize=10)
    axes[0].set_title("Workspace ready with a validated definition", loc="left", weight="bold")
    axes[0].set_ylabel("Elapsed time · s")
    axes[0].set_xticks(range(3), ("Cold checkout", "Same checkout", "Sibling checkout"))
    axes[1].set_title("Records added by opening a sibling checkout", loc="left", weight="bold")
    axes[1].set_ylabel("New typerefs index records")
    axes[1].set_xticks([0], ["Same bytes in another worktree"])
    for ax in axes:
        ax.set_axisbelow(True)
        ax.grid(axis="y", color="#d8dfec")
        ax.set_ylim(bottom=0)
        ax.margins(y=.22)
        for spine in ax.spines.values():
            spine.set_visible(False)
    handles, labels = axes[0].get_legend_handles_labels()
    fig.legend(handles, labels, loc="lower left", bbox_to_anchor=(.07, .04), ncol=2, frameon=False)
    fig.text(.60, .066, "Bars show medians. Whiskers span observed runs.", color="#495871", fontsize=9)
    save_chart(fig, destination, "Ptah startup and type-index experiments")
    plt.close(fig)


def diagnostic_plot(reports, destination):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    cases = [row for report in reports for row in report["observations"]]
    fig, axes = plt.subplots(1, 2, figsize=(12.6, 5.5), facecolor="#f6f8fc")
    fig.subplots_adjust(top=.73, bottom=.18, left=.08, right=.97, wspace=.30)
    fig.text(.08, .93, "NAVIGATION-FIRST PROFILE", color="#0e766e", fontsize=12, weight="bold")
    fig.text(.08, .84, "How much memory does background diagnostics cost?",
             color="#1e2942", fontsize=21, weight="bold")
    styles = {"workspace": ("Whole-workspace diagnostics", "#626d8a", "o", "-"),
              "on-demand": ("Open-file diagnostics", "#0e766e", "D", "-.")}
    for profile, (label, color, marker, line) in styles.items():
        rows = sorted((row for row in cases if row["profile"] == profile), key=lambda row: row["requested"])
        sizes = [row["requested"] for row in rows]
        memory = [med(value / GIB for value in row["pssSamples"]) for row in rows]
        axes[0].plot(sizes, [value if row["complete"] else math.nan for row, value in zip(rows, memory)],
                     color=color, marker=marker, ls=line, lw=2, label=label)
        for x, y, row in zip(sizes, memory, rows):
            if y is not None and not row["complete"]:
                axes[0].scatter([x], [y], marker=marker, facecolors="none", edgecolors=color, s=65, zorder=3)
        axes[1].plot(sizes, [row.get("verified", 0) for row in rows], label=label,
                     color=color, marker=marker, ls=line, lw=2)
    sizes = sorted({row["requested"] for row in cases})
    axes[0].set_title("Sampled physical memory", loc="left", weight="bold")
    axes[0].set_ylabel("Steady PSS · GiB")
    axes[1].set_title("Worktrees with a rooted definition", loc="left", weight="bold")
    axes[1].set_ylabel("Verified worktrees")
    axes[1].plot(sizes, sizes, color="#bcc8d7", ls=":", lw=1, label="Full cohort")
    for ax in axes:
        ax.set_xticks(sizes)
        ax.set_xlabel("Requested active worktrees")
        ax.set_ylim(bottom=0)
        ax.set_axisbelow(True)
        ax.grid(axis="y", color="#d8dfec")
        for spine in ax.spines.values():
            spine.set_visible(False)
    handles, labels = axes[1].get_legend_handles_labels()
    fig.legend(handles, labels, loc="lower left", bbox_to_anchor=(.07, .05), ncol=3, frameon=False)
    fig.text(.08, .035, "Open markers show incomplete cohorts. Both profiles ran the same navigation checks.",
             color="#495871", fontsize=9)
    save_chart(fig, destination, "Ptah on-demand diagnostics experiment")
    plt.close(fig)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("measurements", nargs="+", type=Path)
    parser.add_argument("--chart", type=Path, required=True)
    parser.add_argument("--table", type=Path, required=True)
    parser.add_argument("--warm-load", type=Path)
    parser.add_argument("--typerefs", type=Path)
    parser.add_argument("--cache-chart", type=Path)
    parser.add_argument("--diagnostic-runs", nargs="+", type=Path)
    parser.add_argument("--diagnostic-chart", type=Path)
    args = parser.parse_args()
    if any((args.warm_load, args.typerefs, args.cache_chart)) and not all((args.warm_load, args.typerefs, args.cache_chart)):
        parser.error("pass both cache evidence files and the cache chart output")
    if bool(args.diagnostic_runs) != bool(args.diagnostic_chart):
        parser.error("pass the diagnostics evidence and chart output together")
    reports = [json.loads(path.read_text(encoding="utf-8")) for path in args.measurements]
    for key in ("revision", "backendSHA256", "memoryLimitBytes", "cpuQuota", "rounds"):
        if any(report[key] != reports[0][key] for report in reports):
            parser.error(f"reports have different {key}")
    rows = summary([row for report in reports for row in report["observations"]])
    plot(rows, args.chart, reports[0]["memoryLimitBytes"], reports[0]["rounds"])
    with args.table.open("w", newline="", encoding="utf-8") as output:
        table = csv.DictWriter(output, fieldnames=list(rows[0]), lineterminator="\n")
        table.writeheader()
        table.writerows(rows)
    if args.cache_chart:
        cache_plot(json.loads(args.warm_load.read_text(encoding="utf-8")),
                   json.loads(args.typerefs.read_text(encoding="utf-8")), args.cache_chart)
    if args.diagnostic_chart:
        diagnostic_plot([json.loads(path.read_text(encoding="utf-8")) for path in args.diagnostic_runs],
                        args.diagnostic_chart)


if __name__ == "__main__":
    main()
