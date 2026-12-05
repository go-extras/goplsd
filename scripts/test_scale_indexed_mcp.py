import json
import os
from pathlib import Path
import tempfile
import unittest

import scale_indexed_mcp as benchmark


class ResumeWorktreeTests(unittest.TestCase):
    def test_resume_rejects_a_different_worktree_state(self):
        observations = [{"complete": True}]
        clean = {"worktreeState": "identical"}
        diverged = {"worktreeState": "diverged", "divergedChanges": {"modifiedFiles": ["entry.go"]}}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "result.json"
            for previous, other in ((clean, diverged), (diverged, clean)):
                path.write_text(json.dumps(dict(previous, observations=observations)), encoding="utf-8")
                self.assertEqual(benchmark.resume_observations(path, previous)["observations"], observations)
                with self.assertRaisesRegex(ValueError, "same tools and workload"):
                    benchmark.resume_observations(path, other)

    def test_resume_normalizes_older_clean_results(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "result.json"
            path.write_text('{"observations": []}', encoding="utf-8")
            result = benchmark.resume_observations(path, {"worktreeState": "identical"})
            self.assertEqual(result["worktreeState"], "identical")

    @unittest.skipIf(os.name == "nt", "the scale harness uses POSIX fixture links")
    def test_seeded_cell_writes_do_not_reach_a_linked_seed(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            prepared = root / "fixture"
            prepared.mkdir()
            caches = root / "caches"
            caches.mkdir()
            for name in ("gocache", "modcache"):
                seed = caches / name
                seed.mkdir()
                (seed / "entry").write_text("seed", encoding="utf-8")
                (prepared / name).symlink_to(seed, target_is_directory=True)
            for cell in ("first", "second"):
                runtime = root / cell
                runtime.mkdir()
                benchmark.shared.seed_caches(prepared, runtime)
                for name in ("gocache", "modcache"):
                    copy = runtime / name / "entry"
                    self.assertFalse((runtime / name).is_symlink())
                    self.assertEqual(copy.read_text(encoding="utf-8"), "seed")
                    copy.write_text(cell, encoding="utf-8")
                    self.assertEqual((caches / name / "entry").read_text(encoding="utf-8"), "seed")


if __name__ == "__main__":
    unittest.main()
