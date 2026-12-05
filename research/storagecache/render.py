#!/usr/bin/env python3
"""Render the issue #55 storage summaries as one dependency-free SVG."""

import argparse
import html
import json
import math
from pathlib import Path


ENGINES = (
    "sqlite-inline",
    "sqlite-cas",
    "bbolt",
    "pebble",
    "badger",
    "filesystem",
    "duckdb-structured",
    "duckdb-artifact",
)
COLORS = {
    "sqlite-inline": "#2f6feb",
    "sqlite-cas": "#58a6ff",
    "bbolt": "#3fb950",
    "pebble": "#a371f7",
    "badger": "#d29922",
    "filesystem": "#8b949e",
    "duckdb-structured": "#f778ba",
    "duckdb-artifact": "#f85149",
}
PANELS = (
    ("Initial durable write", "ms", lambda value: value["load"]["durableWriteMs"]["median"]),
    ("Warm first verified answers", "ms", lambda value: value["warm"]["stagesMs"]["firstVerifiedAnswers"]["median"]),
    ("Steady process memory", "MiB", lambda value: value["warm"]["pssOrRssMiB"]["median"]),
    ("Store size", "MiB", lambda value: value["load"]["diskMiB"]["median"]),
)


def label(value):
    if value >= 1000:
        return f"{value:,.0f}"
    if value >= 100:
        return f"{value:.0f}"
    if value >= 10:
        return f"{value:.1f}"
    return f"{value:.2f}"


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path)
    parser.add_argument("summaries", nargs="+", type=Path)
    args = parser.parse_args()
    summaries = [json.loads(path.read_text(encoding="utf-8")) for path in args.summaries]
    summaries.sort(key=lambda value: value["environment"]["os"])

    width, height = 1440, 960
    parts = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" viewBox="0 0 {width} {height}" role="img" aria-labelledby="title desc">',
        '<title id="title">Persistent semantic-cache storage comparison</title>',
        '<desc id="desc">Four logarithmic bar charts compare durable write latency, warm verified-answer latency, process memory, and disk size across eight storage engines on Linux and macOS.</desc>',
        '<rect width="100%" height="100%" fill="#0d1117"/>',
        '<style>text{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;fill:#c9d1d9}.title{font-size:30px;font-weight:700;fill:#f0f6fc}.subtitle{font-size:15px;fill:#8b949e}.panel{font-size:19px;font-weight:650;fill:#f0f6fc}.engine{font-size:12px}.value{font-size:11px;font-weight:600;fill:#f0f6fc}.axis{stroke:#30363d;stroke-width:1}.note{font-size:12px;fill:#8b949e}</style>',
        '<text x="56" y="54" class="title">Persistent semantic-cache storage study</text>',
        '<text x="56" y="82" class="subtitle">Five runs per platform · lower is better · logarithmic bar length · Linux memory is PSS; macOS memory is RSS</text>',
    ]
    panel_width, panel_height = 660, 350
    for panel_index, (title, unit, selector) in enumerate(PANELS):
        x0 = 56 + (panel_index % 2) * 704
        y0 = 122 + (panel_index // 2) * 386
        parts.append(f'<rect x="{x0}" y="{y0}" width="{panel_width}" height="{panel_height}" rx="12" fill="#161b22" stroke="#30363d"/>')
        parts.append(f'<text x="{x0 + 22}" y="{y0 + 34}" class="panel">{html.escape(title)} ({unit})</text>')
        values = [selector(summary["engines"][engine]) for summary in summaries for engine in ENGINES]
        maximum = max(values)
        log_max = math.log10(maximum + 1)
        group_width = (panel_width - 44) / len(ENGINES)
        baseline = y0 + 285
        chart_height = 205
        parts.append(f'<line x1="{x0 + 22}" y1="{baseline}" x2="{x0 + panel_width - 22}" y2="{baseline}" class="axis"/>')
        bar_width = min(23, group_width / max(1, len(summaries)) - 3)
        for engine_index, engine in enumerate(ENGINES):
            center = x0 + 22 + group_width * (engine_index + 0.5)
            for platform_index, summary in enumerate(summaries):
                value = selector(summary["engines"][engine])
                bar_height = chart_height * math.log10(value + 1) / log_max
                left = center + (platform_index - (len(summaries) - 1) / 2) * (bar_width + 3) - bar_width / 2
                opacity = 1 if summary["environment"]["os"] == "linux" else 0.58
                parts.append(f'<rect x="{left:.1f}" y="{baseline - bar_height:.1f}" width="{bar_width:.1f}" height="{bar_height:.1f}" rx="3" fill="{COLORS[engine]}" opacity="{opacity}"/>')
                value_y = baseline - bar_height - 5 - platform_index * 11
                parts.append(f'<text x="{left + bar_width / 2:.1f}" y="{value_y:.1f}" text-anchor="middle" class="value">{label(value)}</text>')
            short = engine.replace("duckdb-", "duck-").replace("sqlite-", "sql-")
            parts.append(f'<text x="{center:.1f}" y="{baseline + 18}" text-anchor="end" transform="rotate(-35 {center:.1f} {baseline + 18})" class="engine">{html.escape(short)}</text>')
        legend_y = y0 + 333
        for platform_index, summary in enumerate(summaries):
            platform = summary["environment"]["os"] + "/" + summary["environment"]["architecture"]
            opacity = 1 if summary["environment"]["os"] == "linux" else 0.58
            lx = x0 + 22 + platform_index * 155
            parts.append(f'<rect x="{lx}" y="{legend_y - 10}" width="16" height="10" fill="#58a6ff" opacity="{opacity}"/>')
            parts.append(f'<text x="{lx + 22}" y="{legend_y}" class="note">{html.escape(platform)}</text>')
    parts.append('<text x="56" y="928" class="note">Bars compare isolated research backends, not end-to-end goplsd. Warm latency includes checksum validation and complete-answer verification.</text>')
    parts.append("</svg>")
    args.output.write_text("\n".join(parts) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
