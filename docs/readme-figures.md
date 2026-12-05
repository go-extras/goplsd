# README figures and animations

The pictures in the [README](../README.md) are generated. Nothing in
`docs/readme/` is drawn by hand, and every number in them comes from a
published report. This guide explains how to render them again, how to change
them, and which rules they follow.

| File in `docs/readme/` | What it shows | Generator |
| --- | --- | --- |
| `memory-light.svg`, `memory-dark.svg` | Memory for ten agents: ten gopls, one shared gopls, goplsd indexed | `memory_figure` in [scripts/readme_figures.py](../scripts/readme_figures.py) |
| `results-light.svg`, `results-dark.svg` | Four results against one shared gopls daemon, on macOS arm64 and Linux arm64 | `results_figure` in the same file |
| `architecture-light.svg`, `architecture-dark.svg` | One gopls per agent next to one goplsd with a shared index | `architecture_figure` in the same file |
| `hero.gif` | The animation at the top of the README: the memory change, then the four results | `hero_frame` in [scripts/readme_animation.py](../scripts/readme_animation.py) |
| `evolution.gif` | The seven-stage timeline in "The road to 0.1.0" | `frame` in the same file |

[scripts/test_readme_figures.py](../scripts/test_readme_figures.py) guards the
static figures and the numbers. It runs with the other script tests in
`make check-repo`.

## Requirements

The static figures need Python 3.10 or newer and nothing else.

The animations also need two command-line tools:

| Tool | Used for | macOS | Debian or Ubuntu |
| --- | --- | --- | --- |
| `rsvg-convert` | Turns each SVG frame into a PNG | `brew install librsvg` | `apt install librsvg2-bin` |
| `ffmpeg` | Builds the GIF from the PNG frames | `brew install ffmpeg` | `apt install ffmpeg` |

Render the animations on macOS. Their text uses `Helvetica Neue`, and every
position was checked with that font. On a system without it, `rsvg-convert`
substitutes a wider font and labels can run into each other. If you must
render elsewhere, inspect the frames as described under
[Check single frames](#check-single-frames).

The committed GIFs were rendered with rsvg-convert 2.63.4 and ffmpeg 9.1 on
macOS arm64. With those versions a new render is byte-identical to the
committed files. Other versions produce a correct GIF with different bytes,
which is why no test compares the GIF files.

## Render everything

Run both commands from the repository root:

```sh
python3 scripts/readme_figures.py static docs/readme      # the six SVG files, under a second
python3 scripts/readme_figures.py animation docs/readme   # both GIF files, about one minute
python3 -m unittest discover -s scripts -p test_readme_figures.py
```

`git status` then shows what changed. Commit the generator and its output in
the same commit, so the files in the repository always match the scripts.

## Where the numbers come from

Change a number in its report first, then in the generator, then render. The
reports are the source; the figures only repeat them.

| Constant | File | Used by | Source report |
| --- | --- | --- | --- |
| `MEMORY_MACOS` | `readme_figures.py` | `memory-*.svg` | [indexed acceptance](indexed-agent-acceptance.md) |
| `PANELS` | `readme_figures.py` | `results-*.svg`, the second scene of `hero.gif`, the last stage of `evolution.gif` | [indexed acceptance](indexed-agent-acceptance.md) |
| `SEPARATE`, `SHARED`, `INDEXED` | `readme_animation.py` | The circle sizes and counters of both animations | [indexed acceptance](indexed-agent-acceptance.md) |
| `STEPS` | `readme_animation.py` | The latency steps of stage five | The reports named in the module docstring |
| `CRITERIA` | `readme_animation.py` | The six criteria of stage six | [indexed acceptance](indexed-agent-acceptance.md), [in-memory completion](in-memory-optimization-completion.md) |
| Text inside `stage_one` to `stage_four`, `stage_six`, `hero_memory`, `hero_results` | `readme_animation.py` | Sentences with a number, such as "4.9% less memory" or "6,359 edits" | The reports named in the module docstring |

`PANELS` is shared on purpose. The animations import it, so the static results
figure and the two animations cannot show different values. The test checks
that `readme_animation.FINAL` is the same object as the macOS row of `PANELS`.

Each row of `PANELS` is `(label, unit, shared gopls, goplsd indexed, factor)`.
The factor is written by hand, for example `"3.4x faster"`. The test divides
the two values and requires the result, rounded to the digits you wrote, to
equal the number in the string. If you change a value, change its factor too
or the test fails.

Three places outside the generators repeat numbers and are not generated:

- the bullets at the top of the README and the "Measured, not estimated"
  section;
- the `alt` text of every image in the README. A screen reader gets the
  numbers only from there. The test requires the three memory values of
  `MEMORY_MACOS` to appear in the README;
- the `v0.1.0` section of the [changelog](../CHANGELOG.md).

## Static figures

Each figure is a function that takes a theme name and returns an SVG document
as a string. `STATIC` maps a file name to its function, and `write_static`
writes every figure once per theme.

- `THEMES` holds the colors of the light and the dark variant.
- `text`, `bar`, and `document` are the only drawing helpers. `bar` is square
  at the baseline and rounded at the data end.
- `number` formats a value: whole numbers and values from 1,000 get thousands
  separators and no decimals (`10,640`, `1,323`), values from 10 get one
  decimal (`128.3`), and smaller values up to two (`3.4`, `0.49`).
- The width is always 880, which is the width the README displays.

The README embeds a pair with a `<picture>` element, so GitHub picks the
variant for the reader's theme:

```html
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/readme/results-dark.svg">
  <img src="docs/readme/results-light.svg" width="880" alt="...">
</picture>
```

The reader's browser draws the text with its own system font, so label widths
differ between macOS, Windows and Linux. Leave room after every label, and do
not place one text right after another on the same line unless the second one
has a fixed start.

To add a figure, write a function like `memory_figure`, add it to `STATIC`,
render, embed the pair with `<picture>`, and write the `alt` text. The test
picks the new figure up from `STATIC`: the committed files must equal the
generator output and must be well-formed XML.

## Animations

An animation is a function of time. `hero_frame(t)` and `frame(t)` return the
SVG of the frame at `t` seconds, and nothing is kept between frames. That makes
any moment reproducible: to see second 13.0, call the function with 13.0.

`ANIMATIONS` maps a file name to `(function, duration in seconds)`.
`write_animation` renders `duration * FPS` frames for each entry, converts
every frame with `rsvg-convert`, and lets `ffmpeg` build a looping GIF with a
palette of 96 colors and no dithering. `FPS` is 12.5, so one frame lasts
0.08 seconds; keep every duration a multiple of that.

| Animation | Canvas | Duration | Frames | Size |
| --- | --- | --- | --- | --- |
| `hero.gif` | 960 x 380 | 15.2 s | 190 | about 0.5 MB |
| `evolution.gif` | 960 x 540 | 31.6 s | 395 | about 1.25 MB |

The README shows both at a width of 880, so a 12-pixel label is displayed at
about 11 pixels. Do not go below 12.

### Timing helpers

All motion is built from four small functions:

| Helper | Meaning |
| --- | --- |
| `clamp(value)` | Limits a value to the range 0 to 1 |
| `ease(value)` | Smooth start and stop for a progress value from 0 to 1 |
| `span(t, start, duration)` | Eased progress of an interval that begins at `start` seconds: 0 before it, 1 after it |
| `lerp(a, b, k)` | The value between `a` and `b` at progress `k` |

An element fades in with `opacity=span(t, 4.3, 0.5)` and out with
`opacity=1 - span(t, 6.8, 0.45)`. A bar grows with
`width * span(t, start, 0.8)`, and a counter runs with
`lerp(0, 23994, span(t, 0.2, 1.2))`. `text`, `circle`, and `rect` return an
empty string when the opacity is at most 0.01, so an invisible element costs
nothing.

### The timeline animation

`STAGES` lists the seven stages as `(start, end, date, short name)`. The total
duration is the end of the last stage.

- `chrome(t)` draws the header and the timeline with its seven nodes in every
  frame.
- `organism(t)` draws the memory shape of stages one to four. The circle areas
  use one scale: `UNIT_RADIUS` is one gopls process, and the other radii follow
  from the square root of the memory ratio. The shrinking shape is therefore
  the measured change, not an illustration.
- `stage_one` to `stage_four` add the text block on the right through `card`.
- `stage_five` draws the latency steps on a logarithmic scale from 100 ms to
  10 s, with the scale labeled.
- `stage_six` shows the six criteria and the two-hour run.
- `stage_seven` shows the four rows of `PANELS` and the repository address.

To make a stage longer, change its end and shift every later stage by the same
amount. Times inside a stage function are written relative to the stage start,
so they move with it.

### The animation at the top

`hero_frame` has two scenes. `hero_memory` runs first and fades out at
`HERO_SWITCH`; `hero_results` fades in after it and stays until
`HERO_DURATION`. The second scene shows one tile per row of `PANELS`, then the
line about the two-hour run.

A GIF cannot follow the reader's theme. Both animations therefore use the dark
palette on a filled background, which reads correctly on a light page as well.

## Change an animation

1. Edit the numbers, the text, or the times in `readme_animation.py`.
2. Check single frames before rendering anything.
3. Render both GIFs.
4. Check the result.
5. Update the `alt` text in the README and run the test.

### Check single frames

Write one frame to an SVG file and convert it:

```sh
python3 - <<'EOF'
import sys
sys.path.insert(0, "scripts")
import readme_animation

with open("/tmp/frame.svg", "w", encoding="utf-8") as output:
    output.write(readme_animation.hero_frame(13.0))   # or readme_animation.frame(27.0)
EOF
rsvg-convert /tmp/frame.svg -o /tmp/frame.png
```

Run it from the repository root. The files go to `/tmp`, so nothing is left in
the checkout.

Look at these moments at least:

- the first frame and the last frame;
- the middle of every fade between two scenes or stages, where two texts can
  share one place;
- the frame in which the longest label of each tile or row is fully visible;
- the end of each scene, with every element on screen.

In each frame check that no text touches another text, a bar, or the edge of
its tile, and that every value has its unit.

To get every frame at once, give the renderer a second directory. It keeps the
SVG and PNG of each frame there, in one subdirectory per animation:

```sh
python3 scripts/readme_animation.py /tmp/readme-out /tmp/readme-frames
```

### Render and check the result

```sh
python3 scripts/readme_figures.py animation docs/readme
ls -l docs/readme/*.gif
ffprobe -v error -show_entries format=duration -of csv=p=0 docs/readme/hero.gif
ffmpeg -y -loglevel error -ss 13.5 -i docs/readme/hero.gif -frames:v 1 /tmp/frame-from-gif.png
```

- The duration must equal the value in `ANIMATIONS`.
- The frame taken from the GIF shows what the 96-color palette did to the
  picture. Check the green pass mark and the two bar colors there.
- Compare the file size with the table above. A much larger file usually means
  that something moves in every frame. A scene that stands still costs almost
  nothing, because only the changed rectangle of each frame is stored.

Then open the README on your branch on GitHub and watch both animations once
from start to end, in the light and in the dark theme.

## Rules for every figure

These rules keep the pictures honest and readable. A change that breaks one of
them needs a reason in its pull request.

Numbers:

- Every number on screen is in a report under `docs/`, and the module
  docstring names that report.
- State the platform and the baseline next to the numbers, for example
  "macOS arm64" and "against one shared gopls daemon".
- State the direction when it is not obvious: "Lower is better".
- Shapes are to scale. Bars in one row share one scale, and a circle's area is
  proportional to its value. If a scale is logarithmic, label it.
- One measure per axis. Two measures with different units get two panels, not
  two axes on one chart.

Color:

- One accent color marks goplsd: `#257de0` on a light surface, `#338ced` on a
  dark one. The small dots for per-worktree changes in the animations use a
  lighter tint of the same blue, `#6cb6ff`.
- One neutral gray marks every gopls baseline: `#8b949e` on light, `#59626d`
  on dark. Both have a contrast of about 3:1 against the page. A lighter gray
  was tried and rejected at 2.1:1.
- Text uses the ink colors only (`ink` and `muted` in `THEMES`). Never color a
  label with the color of its series; the colored mark next to it carries the
  identity.
- Green means "passed" and nothing else. It always appears as a check mark
  beside its label, never as the color of a series.
- Every bar has its value written next to it, so no reading depends on telling
  two colors apart.

Motion:

- Give the reader time. In the current files every line is fully visible for
  at least 1.3 seconds before it fades, and the complete last frame of an
  animation stands for 2.4 seconds or more before the loop restarts. Do not go
  below these values.
- Reveal items one after another, about 0.3 to 0.6 seconds apart, so the eye
  can follow.
- A counter may run, but it must stop on the exact reported value.
- The loop restarts without a transition. Do not leave the first second empty.

## What to update together

A change to a number or a figure touches several files. Use this list before
you open the pull request:

- [ ] the report under `docs/` that owns the number;
- [ ] the constant or sentence in `scripts/readme_figures.py` or
      `scripts/readme_animation.py`, and the list of sources in the module
      docstring if a report was added;
- [ ] the factor string when a value in `PANELS` changed;
- [ ] the rendered files in `docs/readme/`, in the same commit as the scripts;
- [ ] the `alt` text of the image in the README;
- [ ] the README bullets, the "Measured, not estimated" section, and the
      changelog section if they repeat the number;
- [ ] `python3 -m unittest discover -s scripts -p test_readme_figures.py`.

## Problems and causes

| Symptom | Cause | Fix |
| --- | --- | --- |
| `rsvg-convert is required to render the animations` | A tool is missing | Install both tools from [Requirements](#requirements) |
| The test reports that a committed figure differs from the generator | A static generator changed without a render | Run the `static` command and commit the SVG files |
| The test fails in `test_stated_factors_follow_from_the_plotted_values` | A value in `PANELS` changed and its factor did not | Correct the factor string; the failure message prints both |
| The test fails in `test_readme_quotes_the_plotted_memory_values` | `MEMORY_MACOS` changed and the README still has the old value | Update the README text and `alt` text |
| Labels overlap in a rendered frame | The font differs from `Helvetica Neue`, or a label became longer | Render on macOS, shorten the label, or move the element |
| The GIF bytes differ from the committed file although nothing changed | Another version of `rsvg-convert` or `ffmpeg` | Expected. Check the frames instead of the bytes |
| Colors show visible steps in a gradient or fade | The palette is too small for the new content | Raise `max_colors` in `write_animation`, then check the file size |
| The GIF is much larger than before | An element changes in every frame | Let it settle: end its `span` so later frames are identical |
