"""Regressions for the restart and artifact-store fault scenarios."""

import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import textwrap
import unittest
from types import SimpleNamespace

import acceptance_restart as restart


def counters(hits=0, misses=0, errors=0, graphs=0, graph_misses=0):
    return {"storeHits": hits, "storeMisses": misses, "storeErrors": errors,
            "storedGraphs": graphs, "storedGraphMisses": graph_misses}


class StoreStateVerdictTests(unittest.TestCase):
    def verdict(self, state, observed, changed=3):
        return restart.store_state_verdict(state, {"changed": changed}, observed)[0]

    def test_each_state_requires_its_own_evidence(self):
        cases = {
            restart.FULL: (counters(hits=4, graphs=1), counters(hits=4, errors=1)),
            restart.EVICTED: (counters(hits=2, misses=2), counters(hits=4)),
            restart.CORRUPT: (counters(hits=2, errors=2), counters(hits=4, misses=2)),
            restart.UNRELATED: (counters(misses=4), counters(hits=1, misses=3)),
            restart.STALE_GRAPH: (counters(hits=4, graph_misses=1), counters(hits=4, graphs=1)),
        }
        for state, (passing, failing) in cases.items():
            with self.subTest(state=state):
                self.assertEqual(self.verdict(state, passing), "PASS")
                self.assertEqual(self.verdict(state, failing), "FAIL")

    def test_a_removed_graph_counts_as_an_observed_eviction(self):
        self.assertEqual(self.verdict(restart.EVICTED, counters(hits=4, graph_misses=1)), "PASS")

    def test_an_unrelated_store_must_not_restore_a_graph(self):
        self.assertEqual(self.verdict(restart.UNRELATED, counters(misses=4, graphs=1)), "FAIL")

    def test_damage_without_a_selected_payload_is_blocked(self):
        for state in (restart.EVICTED, restart.CORRUPT):
            with self.subTest(state=state):
                self.assertEqual(self.verdict(state, counters(hits=4), changed=0), "BLOCKED")


class StartupRefusalTests(unittest.TestCase):
    def test_only_an_early_named_refusal_passes(self):
        self.assertEqual(restart.startup_refusal(1, False, "open the artifact store: owned")[0], "PASS")
        self.assertEqual(restart.startup_refusal(None, True, "")[0], "FAIL")
        self.assertEqual(restart.startup_refusal(None, False, "")[0], "FAIL")
        self.assertEqual(restart.startup_refusal(0, False, "artifact store")[0], "FAIL")
        self.assertEqual(restart.startup_refusal(2, False, "backend failed")[0], "FAIL")


class RefusedStartTests(unittest.TestCase):
    """Drive refused_start with a stand-in broker; the product is not needed."""

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name).resolve()

    def tearDown(self):
        self.temporary.cleanup()

    def broker(self, body):
        program = self.root / "broker"
        program.write_text(textwrap.dedent(f"""\
            #!{sys.executable}
            import pathlib, sys, time
            runtime = pathlib.Path(sys.argv[sys.argv.index("--runtime-dir") + 1])
            {body}
            """))
        program.chmod(0o755)
        args = SimpleNamespace(broker=program, backend=program, manifest=program, go=program, timeout=2)
        directory = self.root / "runtime"
        directory.mkdir(mode=0o700)
        return restart.refused_start(args, directory, dict(os.environ), self.root / "store")

    def test_a_named_refusal_passes(self):
        result = self.broker('sys.stderr.write("open the artifact store: the artifact store is owned by another process\\n"); sys.exit(1)')
        self.assertEqual((result["status"], result["exitCode"]), ("PASS", 1))
        self.assertIn("owned by another process", result["stderrTail"])

    def test_a_bound_socket_fails(self):
        result = self.broker('(runtime / "broker.sock").touch(); time.sleep(30)')
        self.assertEqual(result["status"], "FAIL")
        self.assertIn("started", result["reason"])

    def test_a_hanging_start_fails_at_the_deadline(self):
        result = self.broker("time.sleep(30)")
        self.assertEqual(result["status"], "FAIL")
        self.assertIn("deadline", result["reason"])


class ModuleCacheTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.cache = Path(self.temporary.name).resolve() / "modcache"
        self.module = Path("k8s.io/klog/v2@v2.1.0")
        extracted = self.cache / self.module
        extracted.mkdir(parents=True)
        (extracted / "klog.go").write_text("package klog\n")
        download = self.cache / "cache/download/k8s.io/klog/v2/@v"
        download.mkdir(parents=True)
        for suffix in (".zip", ".ziphash", ".mod", ".info"):
            (download / ("v2.1.0" + suffix)).write_text(suffix)
        # The go command leaves extracted modules read-only.
        (extracted / "klog.go").chmod(0o444)
        extracted.chmod(0o555)

    def tearDown(self):
        for directory, _, _ in os.walk(self.cache):
            os.chmod(directory, stat.S_IRWXU)
        self.temporary.cleanup()

    def test_module_root_takes_the_first_module_cache_dependency(self):
        answers = {"q1": {"definition": [["sdk", "src/go/ast/ast.go", 1, 1, 1, 1]]},
                   "q2": {"definition": [["modcache", "cache/download/x/@v/list", 1, 1, 1, 1],
                                         ["modcache", "k8s.io/klog/v2@v2.1.0/klog.go", 3, 1, 3, 5]]}}
        self.assertEqual(restart.module_root(answers), self.module)
        self.assertIsNone(restart.module_root({"q": {"references": [["checkout", "a.go", 1, 1, 1, 2]]}}))

    def test_hiding_removes_the_tree_and_zip_until_restored(self):
        before = restart.cache_manifest(self.cache)
        renamed = restart.hide_module(self.cache, self.module)
        self.assertFalse((self.cache / self.module).exists())
        self.assertFalse((self.cache / "cache/download/k8s.io/klog/v2/@v/v2.1.0.zip").exists())
        self.assertTrue((self.cache / "cache/download/k8s.io/klog/v2/@v/v2.1.0.mod").exists())
        self.assertEqual(len(renamed), 3)
        restart.restore_module(renamed)
        self.assertEqual(restart.cache_manifest(self.cache), before)

    def test_a_module_that_is_not_extracted_is_blocked(self):
        with self.assertRaises(restart.Blocked):
            restart.hide_module(self.cache, Path("example.test/missing@v1.0.0"))


class CrashTests(unittest.TestCase):
    def test_each_crash_point_reads_its_own_status(self):
        busy = {"manager": {"pending": 1}, "index": {"artifactStore": {"pending": 0}}}
        saving = {"manager": {"pending": 0}, "index": {"artifactStore": {"pending": 2}}}
        self.assertTrue(restart.crash_point("crash-active-read", busy))
        self.assertFalse(restart.crash_point("crash-active-read", saving))
        for name in ("crash-queued-save", "crash-shutdown"):
            with self.subTest(name=name):
                self.assertTrue(restart.crash_point(name, saving))
                self.assertFalse(restart.crash_point(name, busy))
        self.assertFalse(restart.crash_point("crash-queued-save", {"manager": {}, "index": None}))

    def test_epochs_skip_contexts_without_an_identity(self):
        status = {"manager": {"contexts": [{"identity": {"backendEpoch": 7}}, {"state": "initializing"},
                                           {"identity": {"generation": 1}}]}}
        self.assertEqual(restart.epochs(status), {7})

    def test_descendants_follow_the_whole_tree(self):
        children = restart.process_tree(" 10  1\n 11 10\n 12 11\n 13 10\n 20  1\nPID PPID\n")
        self.assertEqual(sorted(restart.descendants(children, 10)), [11, 12, 13])
        self.assertEqual(restart.descendants(children, 20), [])

    def test_survivors_reports_only_live_processes(self):
        child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"])
        try:
            finished = subprocess.Popen([sys.executable, "-c", "pass"])
            finished.wait()
            self.assertEqual(restart.survivors([child.pid, finished.pid], 0.2), [child.pid])
        finally:
            child.kill()
            child.wait()

    def test_crash_verdict_rejects_each_unsafe_outcome(self):
        def life(errors=0, unavailable=None, epoch=9, project="p-1"):
            return {"index": {"artifactStoreUnavailable": unavailable} if unavailable else {}, "project": project,
                    "answers": {"counters": counters(hits=3, errors=errors), "identity": {"backendEpoch": epoch}}}
        def verdict(background, orphans, restarted):
            return restart.crash_verdict("c", background, orphans, restarted, {7}, "p-1")[0]
        self.assertEqual(verdict({"error": "EOFError"}, [], life()), "PASS")
        self.assertEqual(verdict({"wrong": "differs"}, [], life()), "FAIL")
        self.assertEqual(verdict({}, [123], life()), "FAIL")
        self.assertEqual(verdict({}, [], life(unavailable="locked")), "FAIL")
        self.assertEqual(verdict({}, [], life(errors=1)), "FAIL")
        self.assertEqual(verdict({}, [], life(epoch=7)), "FAIL")
        self.assertEqual(verdict({}, [], life(project="p-2")), "FAIL")


class KeyChangeTests(unittest.TestCase):
    def test_a_change_to_every_key_must_restore_nothing(self):
        def verdict(changed, reverted=counters(hits=5)):
            return restart.key_change_verdict(None, changed, reverted, every_key=True)[0]
        self.assertEqual(verdict(counters(misses=5)), "PASS")
        self.assertEqual(verdict(counters(hits=1, misses=4)), "FAIL")
        self.assertEqual(verdict(counters()), "BLOCKED")
        self.assertEqual(verdict(counters(misses=5), counters(misses=5)), "FAIL")
        self.assertEqual(verdict(counters(misses=4, errors=1)), "FAIL")

    def test_a_partial_change_must_miss_where_the_baseline_hit(self):
        baseline = counters(hits=5, misses=1)
        def verdict(changed, reverted=counters(hits=5, misses=1), base=baseline):
            return restart.key_change_verdict(base, changed, reverted, every_key=False)[0]
        self.assertEqual(verdict(counters(hits=3, misses=3)), "PASS")
        self.assertEqual(verdict(counters(hits=5, misses=1)), "FAIL")
        self.assertEqual(verdict(counters(hits=3, misses=3), counters(hits=4, misses=2)), "FAIL")
        self.assertEqual(verdict(counters(hits=3, misses=3), counters(hits=5, errors=1)), "FAIL")
        self.assertEqual(verdict(counters(misses=6), base=counters(misses=6)), "BLOCKED")

    def test_the_embedded_asset_is_chosen_deterministically(self):
        record = {"embeddedInputs": {"b/pkg": {"x.txt": {"path": "b/x.txt", "sha256": "1"}},
                                     "a/pkg": {"z.tmpl": {"path": "a/z.tmpl", "sha256": "2"},
                                               "y.tmpl": {"path": "a/y.tmpl", "sha256": "3"}}}}
        self.assertEqual(restart.embedded_asset(record), Path("a/y.tmpl"))
        self.assertIsNone(restart.embedded_asset({"embeddedInputs": {}}))
        self.assertIsNone(restart.embedded_asset({}))


class ReduceTests(unittest.TestCase):
    def test_reduction_keeps_failures_and_gaps_visible(self):
        def rows(*statuses):
            return {str(index): {"status": status} for index, status in enumerate(statuses)}
        self.assertEqual(restart.reduce(rows("PASS", "NOT APPLICABLE")), "PASS")
        self.assertEqual(restart.reduce(rows("PASS", "BLOCKED")), "BLOCKED")
        self.assertEqual(restart.reduce(rows("BLOCKED", "FAIL")), "FAIL")
        self.assertEqual(restart.reduce(rows("NOT APPLICABLE")), "BLOCKED")
        self.assertEqual(restart.reduce({}), "BLOCKED")


if __name__ == "__main__":
    unittest.main()
