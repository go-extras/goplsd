#!/usr/bin/env python3
"""Render the two README animations.

hero.gif       ten gopls processes become one shared index, then the measured
               results next to one shared gopls daemon, fifteen seconds
evolution.gif  how goplsd got from ten gopls to v0.1.0, seven stages

Each frame is an SVG built by frame(t) and rasterized with rsvg-convert;
ffmpeg assembles the GIF. Circle areas in the first four stages are drawn to
one memory scale, so the shrinking shape is the measured change.

Sources for the numbers, all under docs/:
  stage 1, 2, 7  indexed-agent-acceptance.md (macOS arm64, ten worktrees)
  stage 2        ptah-scale.md (first broker, Linux, ten active worktrees)
  stage 3        in-memory-optimization-completion.md (sharing on and off)
  stage 4        indexed-mcp-pilot.md (Linux, ten saved-file worktrees)
  stage 5        indexed-mcp-pilot.md, agent-worktree-results.md,
                 request-inventory-optimization.md, darwin-bulk-fd.md
  stage 6        indexed-agent-acceptance.md, in-memory-optimization-completion.md
The hero uses the stage 1 and stage 7 numbers and the two-hour run of stage 6.
"""

from __future__ import annotations

from html import escape
import math
from pathlib import Path
import shutil
import subprocess
import tempfile

from readme_figures import PANELS, number

W, H, FPS = 960, 540, 12.5
FONT = "Helvetica Neue, Helvetica, Arial, sans-serif"
BG, PANEL, RULE = "#0d1117", "#151b23", "#30363d"
INK, MUTED = "#f0f6fc", "#9198a1"
ACCENT, ACCENT_SOFT, CONTROL = "#338ced", "#1b4f8a", "#59626d"
GOOD = "#0aac23"

STAGES = [
    # start, end, date, short name
    (0.0, 3.6, "Nov 28", "one gopls each"),
    (3.6, 8.2, "Nov 29", "shared gopls"),
    (8.2, 12.4, "Nov 30", "shared index"),
    (12.4, 16.0, "Nov 30", "first service"),
    (16.0, 21.2, "Dec 1-3", "fast path"),
    (21.2, 25.6, "Dec 3-4", "proof"),
    (25.6, 31.6, "Dec 4", "v0.1.0"),
]
DURATION = STAGES[-1][1]
NODES = [80 + index * (800 / 6) for index in range(7)]

# One memory scale for the shapes: area is proportional to MiB.
UNIT_RADIUS = 31.0                       # one separate gopls, 2,399 MiB
SEPARATE, SHARED, INDEXED = 23994.0, 10640.0, 475.0
SHARED_RADIUS = UNIT_RADIUS * math.sqrt(SHARED / (SEPARATE / 10))
BROKER_RADIUS = SHARED_RADIUS * math.sqrt(1 - 0.049)
INDEX_RADIUS = UNIT_RADIUS * math.sqrt(INDEXED / (SEPARATE / 10))
CENTER = (250.0, 330.0)
GRID = [(CENTER[0] - 136 + column * 68, CENTER[1] - 34 + row * 68) for row in range(2) for column in range(5)]


def clamp(value, low=0.0, high=1.0):
    return max(low, min(high, value))


def ease(value):
    value = clamp(value)
    return value * value * (3 - 2 * value)


def span(t, start, duration):
    """Eased progress of an interval that starts at `start` seconds."""
    return ease((t - start) / duration)


def lerp(a, b, k):
    return a + (b - a) * k


def text(x, y, content, size, fill=INK, weight=400, anchor="start", opacity=1.0):
    if opacity <= 0.01:
        return ""
    return (f'<text x="{x:.1f}" y="{y:.1f}" font-family="{FONT}" font-size="{size}" font-weight="{weight}" fill="{fill}" '
            f'text-anchor="{anchor}" opacity="{opacity:.2f}">{escape(content)}</text>')


def circle(x, y, radius, fill, opacity=1.0, stroke=None):
    if opacity <= 0.01 or radius <= 0.05:
        return ""
    outline = f' stroke="{stroke}" stroke-width="1.5"' if stroke else ""
    return f'<circle cx="{x:.1f}" cy="{y:.1f}" r="{radius:.2f}" fill="{fill}" opacity="{opacity:.2f}"{outline}/>'


def rect(x, y, width, height, fill, radius=6, opacity=1.0, stroke=None):
    if opacity <= 0.01 or width <= 0.05:
        return ""
    outline = f' stroke="{stroke}" stroke-width="1"' if stroke else ""
    return f'<rect x="{x:.1f}" y="{y:.1f}" width="{width:.1f}" height="{height:.1f}" rx="{radius}" fill="{fill}" opacity="{opacity:.2f}"{outline}/>'


def count(value):
    return f"{value:,.0f}"


def chrome(t):
    """Header and timeline, present in every frame."""
    out = [
        f'<rect width="{W}" height="{H}" fill="{BG}"/>',
        text(40, 48, "goplsd", 24, INK, 700),
        text(128, 48, "the road to v0.1.0", 18, MUTED),
        text(W - 40, 48, "seven days, measured at every step", 15, MUTED, anchor="end"),
        f'<line x1="{NODES[0]}" y1="96" x2="{NODES[-1]}" y2="96" stroke="{RULE}" stroke-width="2"/>',
    ]
    current = max(index for index, stage in enumerate(STAGES) if t >= stage[0])
    start, end = STAGES[current][0], STAGES[current][1]
    travel = span(t, start, 0.6) if current else 1.0
    head = lerp(NODES[current - 1], NODES[current], travel) if current else NODES[0]
    out.append(f'<line x1="{NODES[0]}" y1="96" x2="{head:.1f}" y2="96" stroke="{ACCENT}" stroke-width="2"/>')
    for index, x in enumerate(NODES):
        reached = index < current or (index == current and travel > 0.95)
        active = index == current and reached
        out.append(circle(x, 96, 7 if active else 5, ACCENT if reached else BG, stroke=None if reached else RULE))
        if active:
            out.append(f'<circle cx="{x:.1f}" cy="96" r="11" fill="none" stroke="{ACCENT}" stroke-width="1.5" opacity="0.6"/>')
        out.append(text(x, 124, STAGES[index][2], 12, INK if active else MUTED, 700 if active else 400, anchor="middle"))
        out.append(text(x, 140, STAGES[index][3], 12, INK if active else MUTED, anchor="middle"))
    return out


def card(t, start, end, title, value, lines, x=500, value_size=52):
    """Right-hand text block of one stage, fading in and out."""
    opacity = min(span(t, start + 0.25, 0.5), 1 - span(t, end - 0.35, 0.35))
    out = [text(x, 218, title, 26, INK, 700, opacity=opacity), text(x, 290, value, value_size, INK, 700, opacity=opacity)]
    for index, (line, at) in enumerate(lines):
        shown = min(opacity, span(t, start + at, 0.45))
        out.append(text(x, 336 + index * 26, line, 17, MUTED, opacity=shown))
    return out


def organism(t):
    """Stages 1 to 4: the memory shape, drawn to one scale."""
    out = []
    s1, s2, s3, s4 = STAGES[0], STAGES[1], STAGES[2], STAGES[3]
    if t >= s4[1] + 0.4:
        return out
    fade = 1 - span(t, s4[1] - 0.35, 0.35)
    merge = span(t, s2[0] + 0.2, 1.0)             # ten circles become one
    broker = span(t, s2[0] + 2.2, 0.8)            # the first broker: 4.9 percent less
    shrink = span(t, s3[0] + 0.2, 1.1)            # shared index
    # Ten separate language servers.
    for index, (x, y) in enumerate(GRID):
        arrive = span(t, 0.25 + index * 0.13, 0.4)
        radius = UNIT_RADIUS * arrive * (1 - 0.35 * merge)
        out.append(circle(lerp(x, CENTER[0], merge), lerp(y, CENTER[1], merge), radius, CONTROL, fade * (1 - merge)))
    # One shared language server, then the broker on top of it, then the index.
    big = lerp(lerp(SHARED_RADIUS, BROKER_RADIUS, broker), INDEX_RADIUS, shrink)
    fill = CONTROL if shrink < 0.5 else ACCENT
    out.append(circle(CENTER[0], CENTER[1], big * merge, fill, fade * merge, stroke=BG if shrink > 0.5 else None))
    # Ghost of the starting footprint, for scale, once the shape has shrunk.
    ghost = span(t, s3[0] + 0.9, 0.6) * fade
    if ghost > 0.01:
        for x, y in GRID:
            out.append(f'<circle cx="{x:.1f}" cy="{y:.1f}" r="{UNIT_RADIUS:.1f}" fill="none" stroke="{RULE}" stroke-width="1" opacity="{ghost:.2f}"/>')
        out.append(text(CENTER[0], CENTER[1] + 124, "outline: ten separate gopls, same scale", 13, MUTED, anchor="middle", opacity=ghost))
    # Per-worktree changes around the shared core.
    for index in range(10):
        angle = -math.pi / 2 + index * math.pi / 5
        out.append(circle(CENTER[0] + 24 * math.cos(angle), CENTER[1] + 24 * math.sin(angle), 2.6, "#6cb6ff", fade * span(t, s3[0] + 1.3 + index * 0.06, 0.3)))
    # The first service was correct and small, but slow: a turning clock hand.
    slow = min(span(t, s4[0] + 0.3, 0.5), fade)
    if slow > 0.01:
        turn = (t - s4[0]) * 0.9
        out.append(f'<circle cx="{CENTER[0]}" cy="{CENTER[1]}" r="48" fill="none" stroke="{MUTED}" stroke-width="1.5" opacity="{slow:.2f}"/>')
        out.append(f'<line x1="{CENTER[0]}" y1="{CENTER[1]}" x2="{CENTER[0] + 40 * math.sin(turn):.1f}" y2="{CENTER[1] - 40 * math.cos(turn):.1f}" '
                   f'stroke="{INK}" stroke-width="2" stroke-linecap="round" opacity="{slow:.2f}"/>')
    labels = [
        (s1[0], s2[0], "ten gopls processes"),
        (s2[0] + 1.0, s3[0], "one shared gopls daemon"),
        (s3[0] + 1.3, s4[1], "one shared index + ten sets of changes"),
    ]
    for start, end, label in labels:
        opacity = min(span(t, start + 0.3, 0.4), 1 - span(t, end - 0.3, 0.3))
        y = CENTER[1] + (150 if start >= s3[0] else 124)
        out.append(text(CENTER[0], y, label, 15, INK, 700, anchor="middle", opacity=opacity))
    return out


def stage_one(t):
    start, end = STAGES[0][:2]
    value = count(lerp(0, SEPARATE, span(t, 0.3, 1.6))) + " MiB"
    return card(t, start, end, "Ten agents, ten worktrees", value, [
        ("Every agent starts its own gopls.", 0.6),
        ("Each one type-checks the same repository again.", 1.2),
    ])


def stage_two(t):
    start, end = STAGES[1][:2]
    value = count(lerp(SEPARATE, SHARED, span(t, start + 0.3, 1.2))) + " MiB"
    return card(t, start, end, "Idea 1: share one gopls", value, [
        ("One process, but still a full analysis per worktree.", 0.9),
        ("Our first broker on top of it: 4.9% less memory,", 2.2),
        ("median query from 674 ms to 1,516 ms. Not enough.", 2.5),
    ])


def stage_three(t):
    start, end = STAGES[2][:2]
    return card(t, start, end, "Idea 2: share the analysis", "86% less memory", [
        ("Analyze each package once and share the result.", 0.8),
        ("Measured in one binary with sharing on and off.", 1.5),
        ("An 11th identical worktree skips 2,044 type checks.", 2.2),
    ], value_size=46)


def stage_four(t):
    start, end = STAGES[3][:2]
    return card(t, start, end, "First service: small, but slow", "7.2 s per query", [
        ("467 MiB instead of 12,749 MiB with shared gopls.", 0.7),
        ("Shared gopls answered in 235 ms.", 1.3),
        ("Every request verified the whole checkout again.", 1.9),
    ])


STEPS = [
    # seconds after the stage start, milliseconds, what changed
    (0.0, 7208, "first service (Linux)"),
    (1.0, 453, "two calls after reuse work (macOS)"),
    (1.8, 231, "one batch: verify once, answer twice"),
    (2.6, 192, "bulk reads of the worktree inventory"),
    (3.4, 155, "one descriptor per directory walk"),
]


def stage_five(t):
    start, end = STAGES[4][:2]
    if not start - 0.1 <= t <= end + 0.1:
        return []
    opacity = min(span(t, start + 0.2, 0.5), 1 - span(t, end - 0.35, 0.35))
    out = [text(60, 206, "Take work off the request path", 26, INK, 700, opacity=opacity),
           text(60, 234, "Definition + references for ten agents, median", 16, MUTED, opacity=opacity)]
    # Log scale from 100 ms to 10 s; lower is to the left.
    left, right, y = 60.0, 900.0, 300.0

    def position(ms):
        return left + (math.log10(ms) - 2) / 2 * (right - left)

    out.append(f'<line x1="{left}" y1="{y}" x2="{right}" y2="{y}" stroke="{RULE}" stroke-width="2" opacity="{opacity:.2f}"/>')
    for ms, label in ((100, "100 ms"), (1000, "1 s"), (10000, "10 s")):
        out.append(f'<line x1="{position(ms):.1f}" y1="{y - 6}" x2="{position(ms):.1f}" y2="{y + 6}" stroke="{MUTED}" stroke-width="1" opacity="{opacity:.2f}"/>')
        out.append(text(position(ms), y + 24, label, 13, MUTED, anchor="middle", opacity=opacity))
    # Shared gopls measured 210 to 300 ms in the same macOS cohorts.
    out.append(rect(position(210), y - 5, position(300) - position(210), 10, CONTROL, 3, opacity))
    out.append(text(position(250), y - 16, "shared gopls", 13, MUTED, anchor="middle", opacity=opacity))
    elapsed = max(t - start, 0.0)
    reached = max(index for index, step in enumerate(STEPS) if elapsed >= step[0])
    previous = STEPS[max(reached - 1, 0)][1]
    current = STEPS[reached][1]
    move = span(t, start + STEPS[reached][0], 0.6)
    value = math.exp(lerp(math.log(previous), math.log(current), move))
    out.append(circle(position(value), y, 9, ACCENT, opacity, stroke=BG))
    label = f"{value / 1000:.1f} s" if value >= 1000 else f"{value:,.0f} ms"
    out.append(text(60, 392, label, 52, INK, 700, opacity=opacity))
    for index, (at, ms, what) in enumerate(STEPS):
        shown = min(opacity, span(t, start + at + 0.1, 0.4))
        active = index == reached
        row = 346 + index * 25
        out.append(text(430, row, f"{ms:,} ms", 15, INK if active else MUTED, 700 if active else 400, opacity=shown))
        out.append(text(520, row, what, 15, INK if active else MUTED, opacity=shown))
    return out


CRITERIA = [
    ("Memory at least 30% lower", "95.5% lower"),
    ("First correct answer within 110%", "faster"),
    ("CPU for an 11th worktree 2x lower", "3.5x to 91x"),
    ("Batch latency within 110%", "2% to 99% of gopls"),
    ("Single calls: p95 under 300 ms", "pass"),
    ("Same answers as gopls, or a refusal", "pass"),
]


def stage_six(t):
    start, end = STAGES[5][:2]
    if not start - 0.1 <= t <= end + 0.1:
        return []
    opacity = min(span(t, start + 0.2, 0.5), 1 - span(t, end - 0.35, 0.35))
    out = [text(60, 206, "Prove it: six criteria, fixed before measuring", 26, INK, 700, opacity=opacity)]
    for index, (criterion, result) in enumerate(CRITERIA):
        shown = min(opacity, span(t, start + 0.5 + index * 0.3, 0.35))
        y = 252 + index * 34
        out.append(check(72, y - 5, shown))
        out.append(text(94, y, criterion, 16, INK, opacity=shown))
        out.append(text(400, y, result, 16, MUTED, opacity=shown))
    side = min(opacity, span(t, start + 2.4, 0.5))
    out.append(rect(560, 232, 340, 206, PANEL, 10, side))
    out.append(text(584, 272, "Two hours of edits", 18, INK, 700, opacity=side))
    out.append(text(584, 298, "ten agents and one editor, golang/tools", 14, MUTED, opacity=side))
    edits = count(lerp(0, 6359, span(t, start + 2.5, 1.0)))
    out.append(text(584, 360, edits, 46, INK, 700, opacity=side))
    out.append(text(584, 384, "edits, each followed by a query", 14, MUTED, opacity=side))
    out.append(text(584, 420, "0 wrong answers. Memory fell while idle.", 15, INK, 700, opacity=min(side, span(t, start + 3.3, 0.4))))
    return out


# The same rows as the static results figure: label, unit, shared gopls,
# goplsd indexed, stated factor.
FINAL = PANELS["macOS arm64"]


def check(x, y, opacity):
    """A pass mark: status color with an icon, always next to its label."""
    if opacity <= 0.01:
        return ""
    return (circle(x, y, 9, GOOD, opacity)
            + f'<path d="M{x - 4.5:.1f},{y:.1f} l3.2,3.4 l6.2,-7" fill="none" stroke="#ffffff" stroke-width="2" '
              f'stroke-linecap="round" stroke-linejoin="round" opacity="{opacity:.2f}"/>')


def stage_seven(t):
    start, end = STAGES[6][:2]
    if t < start - 0.1:
        return []
    opacity = span(t, start + 0.2, 0.5)
    out = [text(60, 206, "v0.1.0: ten agents on one shared index", 26, INK, 700, opacity=opacity),
           text(60, 234, "macOS arm64, against one shared gopls daemon", 16, MUTED, opacity=opacity)]
    for index, (label, unit, control, measured, factor) in enumerate(FINAL):
        y = 276 + index * 54                 # row center; the label sits left of its two bars
        grow = span(t, start + 0.6 + index * 0.3, 0.8)
        left, scale = 284, 370 / control
        out.append(text(60, y + 5, label, 15, INK, 700, opacity=opacity))
        out.append(rect(left, y - 14, control * scale * grow, 12, CONTROL, 3, opacity))
        out.append(text(left + control * scale * grow + 8, y - 3, f"{number(control)} {unit}", 13, MUTED, opacity=opacity * grow))
        width = max(measured * scale * grow, 3 * grow)
        out.append(rect(left, y + 2, width, 12, ACCENT, 3, opacity))
        out.append(text(left + width + 8, y + 13, f"{number(measured)} {unit}", 13, INK, 700, opacity=opacity * grow))
        out.append(text(900, y + 10, factor, 28, INK, 700, anchor="end", opacity=min(opacity, span(t, start + 1.3 + index * 0.3, 0.5))))
    link = span(t, start + 3.0, 0.6)
    out.append(rect(60, 482, 840, 36, PANEL, 8, link))
    out.append(text(480, 506, "github.com/go-extras/goplsd", 16, INK, 700, anchor="middle", opacity=link))
    return out


def frame(t):
    body = chrome(t) + organism(t) + stage_five(t) + stage_six(t) + stage_seven(t)
    for index, stage in enumerate((stage_one, stage_two, stage_three, stage_four)):
        start, end = STAGES[index][:2]
        if start - 0.1 <= t <= end + 0.1:
            body += stage(t)
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {H}" width="{W}" height="{H}">\n'
            + "\n".join(part for part in body if part) + "\n</svg>\n")


HERO_H, HERO_DURATION = 380, 15.2
HERO_SWITCH = 6.8                        # the memory scene hands over to the results
HERO_CENTER = (250.0, 196.0)
HERO_GRID = [(HERO_CENTER[0] - 136 + column * 68, HERO_CENTER[1] - 34 + row * 68) for row in range(2) for column in range(5)]


def hero_memory(t):
    """First scene: 23,994 MiB becomes 475 MiB, drawn to one memory scale."""
    leave = 1 - span(t, HERO_SWITCH, 0.45)
    if leave <= 0.01:
        return []
    shrink = span(t, 2.4, 1.3)
    out = []
    for index, (x, y) in enumerate(HERO_GRID):
        arrive = span(t, 0.1 + index * 0.07, 0.3)
        out.append(f'<circle cx="{x:.1f}" cy="{y:.1f}" r="{UNIT_RADIUS:.1f}" fill="none" stroke="{RULE}" stroke-width="1" opacity="{shrink * leave:.2f}"/>')
        radius = UNIT_RADIUS * arrive * (1 - shrink)
        out.append(circle(lerp(x, HERO_CENTER[0], shrink), lerp(y, HERO_CENTER[1], shrink), radius, CONTROL, (1 - shrink) * leave))
    out.append(circle(HERO_CENTER[0], HERO_CENTER[1], INDEX_RADIUS * span(t, 3.0, 0.7), ACCENT, leave, stroke=BG))
    for index in range(10):
        angle = -math.pi / 2 + index * math.pi / 5
        out.append(circle(HERO_CENTER[0] + 24 * math.cos(angle), HERO_CENTER[1] + 24 * math.sin(angle), 2.6, "#6cb6ff", span(t, 3.6 + index * 0.05, 0.3) * leave))
    before = (1 - span(t, 2.4, 0.5)) * leave
    after = span(t, 3.3, 0.5) * leave
    out.append(text(HERO_CENTER[0], 330, "ten gopls processes", 15, INK, 700, anchor="middle", opacity=before))
    out.append(text(HERO_CENTER[0], 330, "one goplsd: a shared index and ten sets of changes", 15, INK, 700, anchor="middle", opacity=after))
    out.append(text(HERO_CENTER[0], 352, "outline: the ten gopls processes at the same scale", 13, MUTED, anchor="middle", opacity=after))
    value = lerp(lerp(0, SEPARATE, span(t, 0.2, 1.2)), INDEXED, span(t, 2.4, 1.6))
    out.append(text(500, 150, "Memory for all ten", 20, MUTED, opacity=leave))
    out.append(text(500, 226, count(value) + " MiB", 68, INK, 700, opacity=leave))
    out.append(text(500, 270, "Every agent starts its own gopls.", 18, MUTED, opacity=min(span(t, 0.9, 0.4), before)))
    out.append(text(500, 270, "Each package is analyzed once and shared.", 18, MUTED, opacity=after))
    out.append(text(500, 298, "One shared gopls daemon needs 10,640 MiB.", 18, MUTED, opacity=span(t, 4.3, 0.5) * leave))
    out.append(text(500, 326, "goplsd needs 95.5% less, with the same answers.", 18, INK, 700, opacity=span(t, 5.0, 0.5) * leave))
    return out


def hero_results(t):
    """Second scene: the four measured results and the two-hour run."""
    enter = span(t, HERO_SWITCH + 0.35, 0.5)
    if enter <= 0.01:
        return []
    out = [text(40, 98, "Against one shared gopls daemon", 20, INK, 700, opacity=enter),
           rect(430, 85, 12, 12, CONTROL, 2, enter), text(448, 96, "shared gopls", 14, MUTED, opacity=enter),
           rect(550, 85, 12, 12, ACCENT, 2, enter), text(568, 96, "goplsd mcp --indexed", 14, MUTED, opacity=enter),
           text(W - 40, 96, "macOS arm64", 14, MUTED, anchor="end", opacity=enter)]
    width, gap, top, height = 208.0, 16.0, 116.0, 166.0
    for index, (label, unit, control, measured, factor) in enumerate(FINAL):
        x = 40 + index * (width + gap)
        at = HERO_SWITCH + 0.7 + index * 0.55
        shown = span(t, at, 0.4)
        grow = span(t, at + 0.15, 0.7)
        scale = (width - 28 - 82) / control
        out.append(rect(x, top, width, height, PANEL, 10, shown))
        out.append(text(x + 14, top + 28, label, 13, INK, 700, opacity=shown))
        out.append(rect(x + 14, top + 44, control * scale * grow, 14, CONTROL, 3, shown))
        out.append(text(x + 14 + control * scale * grow + 7, top + 56, f"{number(control)} {unit}", 13, MUTED, opacity=shown * grow))
        bar = max(measured * scale * grow, 3 * grow)
        out.append(rect(x + 14, top + 66, bar, 14, ACCENT, 3, shown))
        out.append(text(x + 14 + bar + 7, top + 78, f"{number(measured)} {unit}", 13, INK, 700, opacity=shown * grow))
        out.append(text(x + 14, top + 136, factor, 32, INK, 700, opacity=min(shown, span(t, at + 0.7, 0.45))))
    proof = span(t, HERO_SWITCH + 3.8, 0.5)
    out.append(check(50, 318, proof))
    out.append(text(68, 324, "0 wrong answers in 6,359 edits", 18, INK, 700, opacity=proof))
    out.append(text(344, 324, "two hours on golang/tools, ten agents and one editor", 15, MUTED, opacity=proof))
    out.append(text(40, 356, "One MCP entry works in every worktree. macOS, Linux and Windows.", 15, MUTED, opacity=span(t, HERO_SWITCH + 4.5, 0.5)))
    return out


def hero_frame(t):
    """The loop at the top of the README: the memory change, then every measured result."""
    out = [f'<rect width="{W}" height="{HERO_H}" fill="{BG}"/>',
           text(40, 46, "goplsd", 24, INK, 700),
           text(128, 46, "ten agents, ten Git worktrees, one Go repository", 18, MUTED)]
    out += hero_memory(t) + hero_results(t)
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {HERO_H}" width="{W}" height="{HERO_H}">\n'
            + "\n".join(part for part in out if part) + "\n</svg>\n")


ANIMATIONS = {"hero": (hero_frame, HERO_DURATION), "evolution": (frame, DURATION)}


def write_animation(directory, keep_frames=None):
    for tool in ("rsvg-convert", "ffmpeg"):
        if not shutil.which(tool):
            raise SystemExit(f"{tool} is required to render the animations")
    directory.mkdir(parents=True, exist_ok=True)
    outputs = []
    for name, (build, duration) in ANIMATIONS.items():
        with tempfile.TemporaryDirectory(prefix=f"goplsd-{name}-") as temporary:
            work = Path(keep_frames) / name if keep_frames else Path(temporary)
            work.mkdir(parents=True, exist_ok=True)
            for index in range(int(duration * FPS)):
                svg = work / f"frame_{index:04d}.svg"
                svg.write_text(build(index / FPS), encoding="utf-8")
                subprocess.run(["rsvg-convert", str(svg), "-o", str(work / f"frame_{index:04d}.png")], check=True)
            output = directory / f"{name}.gif"
            subprocess.run([
                "ffmpeg", "-y", "-loglevel", "error", "-framerate", str(FPS), "-i", str(work / "frame_%04d.png"),
                "-vf", "split[a][b];[a]palettegen=max_colors=96:stats_mode=diff[p];[b][p]paletteuse=dither=none:diff_mode=rectangle",
                "-loop", "0", str(output),
            ], check=True)
            outputs.append(output)
    return outputs


if __name__ == "__main__":
    import sys
    print(write_animation(Path(sys.argv[1]), sys.argv[2] if len(sys.argv) > 2 else None))
