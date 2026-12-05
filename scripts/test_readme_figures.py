"""The committed README figures must match their generator and its numbers."""

from pathlib import Path
import re
import unittest
import xml.etree.ElementTree as ET

import readme_animation
import readme_figures


ROOT = Path(__file__).resolve().parents[1]


class ReadmeFigureTests(unittest.TestCase):
    def test_committed_figures_match_the_generator(self):
        for name, build in readme_figures.STATIC.items():
            for theme in readme_figures.THEMES:
                with self.subTest(figure=name, theme=theme):
                    committed = (ROOT / "docs/readme" / f"{name}-{theme}.svg").read_text(encoding="utf-8")
                    self.assertEqual(committed, build(theme))
                    ET.fromstring(committed)

    def test_stated_factors_follow_from_the_plotted_values(self):
        rows = [row for panels in readme_figures.PANELS.values() for row in panels]
        rows += [(label, unit, control, measured, factor) for label, control, measured, unit, factor in readme_animation.FINAL]
        for label, _, control, measured, factor in rows:
            with self.subTest(label=label, factor=factor):
                stated = re.match(r"[0-9.]+", factor).group()
                digits = len(stated.partition(".")[2])
                self.assertEqual(f"{control / measured:.{digits}f}", stated)

    def test_readme_quotes_the_plotted_memory_values(self):
        readme = (ROOT / "README.md").read_text(encoding="utf-8")
        for _, value, _ in readme_figures.MEMORY_MACOS:
            self.assertIn(f"{value:,} MiB", readme)

    def test_every_animation_frame_is_well_formed(self):
        frames = int(readme_animation.DURATION * readme_animation.FPS)
        for index in range(0, frames, 5):
            ET.fromstring(readme_animation.frame(index / readme_animation.FPS))


if __name__ == "__main__":
    unittest.main()
