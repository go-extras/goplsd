#!/usr/bin/env python3
"""Compare product builds against the same indexed MCP oracle and workload."""

import argparse
import html
import json
from pathlib import Path

import scale
from scale_indexed_mcp import INDEXED_ARMS, SHARED
from scale_indexed_report import plot, summarize
from scale_report import save_chart


WORKLOAD_KEYS = ("format", "platform", "fixture", "variant", "cache", "cgroup", "limits", "samples", "repeats",
                 "harnessSHA256", "oracleSHA256", "backendManifestSHA256", "tools", "arms", "scenarios",
                 "requestedContexts")
PALETTE = (("#526695", "o"), ("#b65f16", "s"), ("#0b796e", "D"), ("#8d4d8b", "^"), ("#424c58", "x"))


def semantic_latency_metric(workload):
    operation = workload["samples"].get("operation")
    if operation:
        return "warmOperationMs", f"Median {operation}"
    return "warmPairMs", "Median definition and references"


def build_identity(data, native):
    if native:
        vcs = data.get("backendVCS", {})
        # Older samples retain the exact backend digest but not its VCS fields.
        # Leave that revision unknown instead of attributing the unused broker.
        identity = {"revision": vcs.get("vcs.revision"),
                    "executableSHA256": data["tools"]["backendExecutableSHA256"]}
        if vcs and vcs.get("vcs.modified") != "false":
            raise ValueError("native gopls does not use a clean backend build")
        return identity
    vcs = data["brokerVCS"]
    if vcs["vcs.modified"] != "false":
        raise ValueError("indexed arm does not use a clean broker build")
    return {"revision": vcs["vcs.revision"], "executableSHA256": data["brokerSHA256"]}


def compare(variants):
    workload = None
    rows, inputs, builds = [], [], {}
    seen = set()
    for name, *paths in variants:
        combined = None
        for path in map(Path, paths):
            data = json.loads(path.read_text(encoding="utf-8"))
            current = {key: data[key] for key in WORKLOAD_KEYS}
            current["saveVariant"] = data.get("saveVariant")
            reconnect = current["saveVariant"] == "module-comment-reconnect"
            body_save = current["saveVariant"] == "body"
            arms = data["arms"]
            if reconnect or body_save:
                del current["repeats"]
            del current["arms"]
            if workload is None:
                workload = current
            native = arms in (["independent-gopls"], [SHARED])
            if current != workload or not (native or len(arms) == 1 and arms[0] in INDEXED_ARMS) or data["smoke"]:
                raise ValueError(f"{path.name} has a different workload")
            identity = build_identity(data, native)
            if builds.setdefault(name, identity) != identity:
                raise ValueError(f"{path.name} does not use the clean build for {name}")
            inputs.append({"variant": name, "file": path.name, "sha256": scale.digest(path)})
            if combined is None:
                combined = dict(data, observations=[], repeats=0)
            offset = combined["repeats"]
            combined["observations"].extend(row | {"repeat": row["repeat"] + offset}
                                            for row in data["observations"])
            combined["repeats"] += data["repeats"]
        report = summarize(combined)
        expected = {(scenario, count) for scenario in combined["scenarios"]
                    for count in combined["requestedContexts"]}
        if {(row["scenario"], row["contexts"]) for row in report} != expected:
            raise ValueError(f"{name} does not contain exactly its requested scenarios")
        for row in report:
            cell = name, row["scenario"], row["contexts"]
            if cell in seen:
                raise ValueError(f"duplicate cell {cell}")
            seen.add(cell)
            rows.append(row | {"arm": name, "productArm": row["arm"]})
    return {"workload": workload, "builds": builds, "inputs": inputs, "rows": rows}


def plot_svg_bars(rows, output, styles, metrics, title):
    """Render the comparison without an optional plotting dependency."""
    width, top, row_height, panel_width = 1200, 84, 47, 390
    label_width, bar_width = 175, 175
    height = top + len(rows) * row_height + 58
    parts = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" viewBox="0 0 {width} {height}">',
        "<style>text{font-family:ui-sans-serif,system-ui,sans-serif;fill:#263238}.title{font-size:19px;font-weight:700}"
        ".heading{font-size:14px;font-weight:700}.label{font-size:12px}.value{font-size:12px;font-weight:600}"
        ".axis{stroke:#b0bec5;stroke-width:1}.grid{stroke:#eceff1;stroke-width:1}</style>",
        '<rect width="100%" height="100%" fill="#fff"/>',
        f'<text class="title" x="{width / 2}" y="30" text-anchor="middle">{html.escape(title)}</text>',
    ]
    for panel, (metric, label, divisor) in enumerate(metrics):
        x = panel * panel_width + 10
        bar_x = x + label_width
        values = [None if row[metric]["median"] is None else row[metric]["median"] / divisor for row in rows]
        maximum = max((value for value in values if value is not None), default=0) or 1
        parts.extend((
            f'<text class="heading" x="{x + panel_width / 2}" y="58" text-anchor="middle">{html.escape(label)}</text>',
            f'<line class="axis" x1="{bar_x}" y1="{top - 12}" x2="{bar_x}" y2="{top + len(rows) * row_height - 12}"/>',
        ))
        for index, (row, value) in enumerate(zip(rows, values, strict=True)):
            y = top + index * row_height
            name, color, _ = styles[row["arm"]]
            label = f'{name} · {row.get("scenario", "unknown")}/{row.get("contexts", "?")}w'
            value_label = "No complete trial" if value is None else f"{value:.3f}"
            value = value or 0
            extent = bar_width * value / maximum
            parts.extend((
                f'<line class="grid" x1="{bar_x}" y1="{y + 25}" x2="{bar_x + bar_width}" y2="{y + 25}"/>',
                f'<text class="label" x="{bar_x - 8}" y="{y + 17}" text-anchor="end">{html.escape(label)}</text>',
                f'<rect x="{bar_x}" y="{y + 4}" width="{extent:.2f}" height="22" rx="3" fill="{color}"/>',
                f'<text class="value" x="{bar_x + extent + 6:.2f}" y="{y + 19}">{value_label}</text>',
            ))
    parts.append("</svg>\n")
    output.write_text("\n".join(parts), encoding="utf-8")


def plot_bursts(rows, output, styles, metrics, title):
    try:
        import matplotlib
    except ModuleNotFoundError:
        plot_svg_bars(rows, output, styles, metrics, title)
        return
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    figure, axes = plt.subplots(1, 3, figsize=(11, 3.2), layout="constrained")
    for axis, (metric, label, divisor) in zip(axes, metrics, strict=True):
        for i, row in enumerate(rows):
            _, color, _ = styles[row["arm"]]
            value = row[metric]["median"]
            if value is None:
                axis.text(0.05, i, "No complete trial", va="center")
                continue
            stats = row[metric]
            extent = [[(value - stats["min"]) / divisor], [(stats["max"] - value) / divisor]]
            no_error_bar = metric in ("warmPairMs", "warmOperationMs")
            bar = axis.barh(i, value / divisor, color=color, xerr=extent if stats["n"] > 1 and not no_error_bar else None)
            axis.bar_label(bar, fmt="%.2f", padding=5)
        axis.set_title(label)
        axis.set_yticks(range(len(rows)), [styles[row["arm"]][0] for row in rows] if axis is axes[0] else [])
        axis.invert_yaxis()
        axis.set_xlabel("Seconds")
        axis.margins(x=.22)
        axis.grid(axis="x", alpha=.25)
    figure.suptitle(title, fontweight="bold")
    save_chart(figure, output, title)
    plt.close(figure)


def plot_pss_by_role(rows, output, styles):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    jobs = (("broker", "Broker"), ("broker-descendants", "Broker descendants"),
            ("client", "Editor launcher"), ("mcp-launcher", "MCP launchers"),
            ("backend", "Independent gopls"), ("backend-descendants", "Independent descendants"))
    colors = ("#0b796e", "#5972b0", "#52605a", "#946538", "#773564", "#c49bb7")
    figure, axis = plt.subplots(figsize=(10.2, 3.3), layout="constrained")
    labels = [styles[row["arm"]][0] for row in rows]
    positions = range(len(rows))
    left = [0] * len(rows)
    for (role, label), color in zip(jobs, colors, strict=True):
        values = [(row["steadyPSSByRoleMiB"].get(role, {}).get("median") or 0) / 1024 for row in rows]
        if any(values):
            axis.barh(positions, values, left=left, label=label, color=color)
            left = [start + value for start, value in zip(left, values, strict=True)]
    for i, row in enumerate(rows):
        median = row["steadyPSSMiB"]["median"]
        label = f"{median / 1024:.2f}" if median is not None else "No complete trial"
        axis.annotate(label, (left[i], i), xytext=(6, 0), textcoords="offset points", va="center")
    axis.set_yticks(positions, labels)
    axis.invert_yaxis()
    axis.set_xlabel("Steady process-tree PSS (GiB)")
    axis.set_title("Ten active worktrees and a native editor", fontweight="bold")
    axis.margins(x=.12)
    axis.grid(axis="x", alpha=.2)
    axis.legend(loc="upper center", bbox_to_anchor=(.5, -.22), ncol=3, frameon=False)
    save_chart(figure, output, "Steady process-tree memory by role")
    plt.close(figure)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--variant", nargs="+", action="append", required=True, metavar="LABEL_OR_JSON")
    parser.add_argument("--summary", type=Path, required=True)
    parser.add_argument("--figure", type=Path)
    args = parser.parse_args()
    if any(len(variant) < 2 for variant in args.variant) or len(args.variant) > len(PALETTE):
        parser.error("supply a label and at least one raw file per variant, up to five variants")
    names = [variant[0] for variant in args.variant]
    if len(names) != len(set(names)):
        parser.error("variant labels must be unique")
    result = compare(args.variant)
    scale.dump(args.summary, result)
    if args.figure:
        styles = {name: (name, *style) for name, style in zip(names, PALETTE)}
        clients = result["workload"]["samples"].get("clientsPerWorktree", 1)
        latency_metric, latency_label = semantic_latency_metric(result["workload"])
        if result["workload"]["samples"].get("pssByRole") and {(row["scenario"], row["contexts"]) for row in result["rows"]} == {("mixed-editor", 10)}:
            plot_pss_by_role(result["rows"], args.figure, styles)
        elif result["workload"]["saveVariant"] == "module-comment-reconnect":
            metrics = (("saveToCorrectMs", "Save to verified answer", 1000),
                       ("reconnectCPUSeconds", "CPU for the reconnect", 1),
                       ("attachSeconds", "Initial connection", 1))
            plot_bursts(result["rows"], args.figure, styles, metrics, "Reconnect after a go.mod comment edit")
        elif result["workload"]["saveVariant"] == "body" and {(row["scenario"], row["contexts"]) for row in result["rows"]} == {("saved", 1)}:
            metrics = ((latency_metric, latency_label, 1000),
                       ("saveToCorrectMs", "Save to verified answer", 1000),
                       ("warmCPUSeconds", "CPU for the warm burst", 1))
            plot_bursts(result["rows"], args.figure, styles, metrics, "Warm requests and a saved function-body edit")
        elif clients > 1 and {(row["scenario"], row["contexts"]) for row in result["rows"]} == {("saved", 1)}:
            metrics = ((latency_metric, latency_label, 1000),
                       ("warmWallSeconds", "Full concurrent burst", 1),
                       ("warmCPUSeconds", "CPU for the burst", 1))
            plot_bursts(result["rows"], args.figure, styles, metrics, f"{clients} MCP clients sharing one indexed worktree")
        else:
            title = "Indexed MCP verification under concurrent load"
            try:
                plot(result["rows"], args.figure, styles=styles, title=title)
            except ModuleNotFoundError:
                metrics = (("steadyPSSMiB", "Steady product PSS (GiB)", 1024),
                           (latency_metric, latency_label, 1000),
                           ("warmCPUSeconds", "CPU for warm burst (s)", 1))
                plot_svg_bars(result["rows"], args.figure, styles, metrics, title)


if __name__ == "__main__":
    main()
