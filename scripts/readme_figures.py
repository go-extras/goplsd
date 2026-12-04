#!/usr/bin/env python3
"""Render the README figures from the published measurements.

Every number comes from docs/indexed-agent-acceptance.md or the report named
next to it. Change the numbers there first, then here, and rerender:

    python3 scripts/readme_figures.py static docs/readme
    python3 scripts/readme_figures.py animation docs/readme

The static figures are plain SVG in a light and a dark variant and need only
the Python standard library; a test requires the committed files to equal the
generator output. The two GIF animations (readme_animation.py) also need
rsvg-convert and ffmpeg, and their bytes depend on the versions of those tools.
"""

from __future__ import annotations

import argparse
from html import escape
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

FONT = '-apple-system, BlinkMacSystemFont, "Segoe UI", "Noto Sans", Helvetica, Arial, sans-serif'
MONO = 'ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, monospace'

# Marks use one accent hue for goplsd and one neutral for every gopls control.
# Text uses ink colors only. The accent steps are the validated blue of the
# palette for each surface.
THEMES = {
    "light": {"ink": "#1f2328", "muted": "#59636e", "rule": "#d1d9e0", "accent": "#257de0", "control": "#8b949e", "panel": "#f6f8fa", "surface": "#ffffff"},
    "dark": {"ink": "#f0f6fc", "muted": "#9198a1", "rule": "#3d444d", "accent": "#338ced", "control": "#59626d", "panel": "#151b23", "surface": "#0d1117"},
}

# docs/indexed-agent-acceptance.md, ten agents in ten linked worktrees of one
# large repository, compared with one shared gopls daemon.
MEMORY_MACOS = [
    ("Ten separate gopls processes", 23994, False),
    ("One shared gopls daemon", 10640, False),
    ("goplsd mcp --indexed", 475, True),
]
PANELS = {
    "macOS arm64": [
        ("Steady memory", "MiB", 10640, 475, "22x less"),
        ("Attach ten agents", "s", 128.34, 37.27, "3.4x faster"),
        ("CPU for an 11th worktree", "s", 35.77, 3.40, "10.5x less"),
        ("Definition + references p95", "ms", 663.80, 419.34, "1.6x faster"),
    ],
    "Linux arm64": [
        ("Steady memory", "MiB", 12165, 485, "25x less"),
        ("Attach ten agents", "s", 47.09, 7.88, "6.0x faster"),
        ("CPU for an 11th worktree", "s", 44.42, 0.49, "91x less"),
        ("Definition + references p95", "ms", 1323.11, 29.18, "45x faster"),
    ],
}


def number(value):
    if isinstance(value, int) or value >= 1000:
        return f"{value:,.0f}"
    return f"{value:,.2f}".rstrip("0").rstrip(".") if value < 10 else f"{value:,.1f}"


def text(x, y, content, size, fill, weight=400, anchor="start", family=FONT, extra=""):
    return (f'<text x="{x:.1f}" y="{y:.1f}" font-family=\'{family}\' font-size="{size}" font-weight="{weight}" '
            f'fill="{fill}" text-anchor="{anchor}"{extra}>{escape(content)}</text>')


def bar(x, y, width, height, fill):
    # Square at the baseline, rounded at the data end.
    width = max(width, 2.0)
    radius = min(4.0, width / 2, height / 2)
    return (f'<path d="M{x:.1f},{y:.1f} h{width - radius:.1f} a{radius:.1f},{radius:.1f} 0 0 1 {radius:.1f},{radius:.1f} '
            f'v{height - 2 * radius:.1f} a{radius:.1f},{radius:.1f} 0 0 1 -{radius:.1f},{radius:.1f} h-{width - radius:.1f} z" fill="{fill}"/>')


def document(width, height, body, title):
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {width} {height}" width="{width}" height="{height}" role="img" '
            f'aria-label="{escape(title)}">\n<title>{escape(title)}</title>\n' + "\n".join(body) + "\n</svg>\n")


def memory_figure(theme):
    c = THEMES[theme]
    width, height, left, right = 880, 250, 28, 150
    body = [
        text(left, 34, "Memory for ten agents in ten worktrees of one repository", 19, c["ink"], 600),
        text(left, 58, "Steady physical footprint on macOS arm64. Lower is better.", 14, c["muted"]),
    ]
    scale = (width - left - right) / max(value for _, value, _ in MEMORY_MACOS)
    y = 92
    for label, value, accent in MEMORY_MACOS:
        fill = c["accent"] if accent else c["control"]
        family = MONO if accent else FONT
        body.append(text(left, y, label, 14, c["ink"], 600 if accent else 400, family=family))
        body.append(bar(left, y + 9, value * scale, 20, fill))
        body.append(text(left + max(value * scale, 2) + 10, y + 24, f"{number(value)} MiB", 14, c["ink"], 600 if accent else 400))
        if accent:
            body.append(text(left + value * scale + 96, y + 24, "95.5% less than shared gopls", 14, c["muted"]))
        y += 52
    body.insert(0, f'<line x1="{left}" y1="92" x2="{left}" y2="{y - 20}" stroke="{c["rule"]}" stroke-width="1"/>')
    return document(width, height, body, "Memory for ten agents in ten worktrees: 23,994 MiB with ten gopls processes, 10,640 MiB with one shared gopls daemon, 475 MiB with goplsd indexed")


def results_figure(theme):
    c = THEMES[theme]
    width, left, gap = 880, 28, 20
    panel_width = (width - 2 * left - 3 * gap) / 4
    row_height = 168
    height = 84 + row_height * len(PANELS) + 8
    body = [
        text(left, 34, "Ten agents, ten worktrees: goplsd against one shared gopls daemon", 19, c["ink"], 600),
        f'<rect x="{left}" y="49" width="12" height="12" rx="2" fill="{c["control"]}"/>',
        text(left + 18, 60, "shared gopls", 14, c["muted"]),
        f'<rect x="{left + 118}" y="49" width="12" height="12" rx="2" fill="{c["accent"]}"/>',
        text(left + 136, 60, "goplsd mcp --indexed", 14, c["muted"]),
        text(width - left, 60, "Lower is better in every panel.", 14, c["muted"], anchor="end"),
    ]
    top = 84
    for platform, panels in PANELS.items():
        body.append(text(left, top + 16, platform, 13, c["muted"], 600, extra=' letter-spacing="0.4"'))
        for index, (label, unit, control, measured, factor) in enumerate(panels):
            x = left + index * (panel_width + gap)
            y = top + 28
            body.append(f'<rect x="{x:.1f}" y="{y}" width="{panel_width:.1f}" height="{row_height - 44}" rx="8" fill="{c["panel"]}"/>')
            body.append(text(x + 12, y + 22, label, 13, c["ink"], 600))
            usable = panel_width - 24 - 78
            scale = usable / max(control, measured)
            body.append(bar(x + 12, y + 36, control * scale, 14, c["control"]))
            body.append(text(x + 12 + max(control * scale, 2) + 6, y + 48, f"{number(control)} {unit}", 12, c["muted"]))
            body.append(bar(x + 12, y + 56, measured * scale, 14, c["accent"]))
            body.append(text(x + 12 + max(measured * scale, 2) + 6, y + 68, f"{number(measured)} {unit}", 12, c["ink"], 600))
            body.append(text(x + 12, y + 104, factor, 20, c["ink"], 600))
        top += row_height
    return document(width, height, body, "goplsd indexed compared with one shared gopls daemon on macOS arm64 and Linux arm64: memory, attach time, CPU for an eleventh worktree and batch p95 latency")


def architecture_figure(theme):
    c = THEMES[theme]
    width, height = 880, 330
    body = []

    def box(x, y, w, h, label, sub=None, fill=None, stroke=None, bold=False, mono=False):
        body.append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="8" fill="{fill or c["panel"]}" stroke="{stroke or c["rule"]}" stroke-width="1"/>')
        cy = y + h / 2 + (5 if sub is None else -3)
        body.append(text(x + w / 2, cy, label, 13, c["ink"], 600 if bold else 400, anchor="middle", family=MONO if mono else FONT))
        if sub:
            body.append(text(x + w / 2, cy + 17, sub, 12, c["muted"], anchor="middle"))

    def arrow(x1, y1, x2, y2):
        body.append(f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" stroke="{c["muted"]}" stroke-width="1.5" marker-end="url(#tip)"/>')

    body.append(f'<defs><marker id="tip" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="7" markerHeight="7" orient="auto"><path d="M0,0 L8,4 L0,8 z" fill="{c["muted"]}"/></marker></defs>')
    # Left: one language server per agent.
    body.append(text(28, 30, "One gopls per agent", 16, c["ink"], 600))
    body.append(text(28, 51, "Every process loads and type-checks the whole module.", 13, c["muted"]))
    for index in range(3):
        x = 28 + index * 132
        box(x, 76, 116, 40, f"agent {index + 1}", f"worktree {index + 1}")
        arrow(x + 58, 116, x + 58, 148)
        box(x, 150, 116, 40, "gopls", None, mono=True)
        arrow(x + 58, 190, x + 58, 220)
        body.append(f'<rect x="{x}" y="222" width="116" height="74" rx="8" fill="{c["control"]}"/>')
        body.append(text(x + 58, 254, "full analysis", 13, c["ink"], 600, anchor="middle"))
        body.append(text(x + 58, 273, "about 2.3 GiB", 12, c["ink"], anchor="middle"))
    body.append(text(214, 318, "memory grows with every worktree", 13, c["muted"], anchor="middle"))
    body.append(f'<line x1="440" y1="20" x2="440" y2="312" stroke="{c["rule"]}" stroke-width="1"/>')
    # Right: one service, one shared base, small per-worktree deltas.
    body.append(text(468, 30, "One goplsd for every agent", 16, c["ink"], 600))
    body.append(text(468, 51, "Packages are analyzed once. A worktree keeps only its changes.", 13, c["muted"]))
    for index in range(3):
        x = 468 + index * 132
        box(x, 76, 116, 40, f"agent {index + 1}", f"worktree {index + 1}")
        arrow(x + 58, 116, 468 + 190, 148)
    box(468, 150, 380, 40, "goplsd mcp --indexed", None, stroke=c["accent"], bold=True, mono=True)
    arrow(658, 190, 658, 220)
    body.append(f'<rect x="468" y="222" width="230" height="74" rx="8" fill="{c["accent"]}"/>')
    body.append(text(583, 254, "shared package index", 13, "#ffffff", 600, anchor="middle"))
    body.append(text(583, 273, "immutable, built once", 12, "#ffffff", anchor="middle"))
    for index in range(3):
        y = 222 + index * 26
        body.append(f'<rect x="708" y="{y}" width="140" height="22" rx="6" fill="{c["panel"]}" stroke="{c["accent"]}" stroke-width="1"/>')
        body.append(text(778, y + 15, f"worktree {index + 1} changes", 12, c["ink"], anchor="middle"))
    body.append(text(658, 318, "475 MiB for ten worktrees", 13, c["muted"], anchor="middle"))
    return document(width, height, body, "Left: every agent starts its own gopls, and each one holds a full analysis of the module. Right: every agent talks to one goplsd, which keeps one shared package index and a small set of changes per worktree")


STATIC = {"memory": memory_figure, "results": results_figure, "architecture": architecture_figure}


def write_static(directory):
    directory.mkdir(parents=True, exist_ok=True)
    for name, build in STATIC.items():
        for theme in THEMES:
            (directory / f"{name}-{theme}.svg").write_text(build(theme), encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["static", "animation"])
    parser.add_argument("directory", type=Path)
    args = parser.parse_args()
    if args.command == "static":
        write_static(args.directory)
    else:
        from readme_animation import write_animation

        for output in write_animation(args.directory):
            print(output)
    return 0


if __name__ == "__main__":
    sys.exit(main())
