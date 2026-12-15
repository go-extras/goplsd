import hashlib
"""Regressions for the persistent index end-to-end verdict."""

import argparse
from contextlib import closing
import copy
import gzip
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest import mock

import scale_index_restart_store as store


def arm(first, start=(1000, 1.0), hits=40, errors=0, checks=0, memory=100):
    return {"start": {"wallMs": start[0], "cpuSeconds": start[1]}, "steadyMemoryBytes": memory,
            "first": {"wallMs": first[0], "cpuSeconds": first[1],
                      "index": {"typeChecks": checks, "storeHits": hits, "storeErrors": errors}}}


def pair(disabled, enabled, disabled_memory=100, **kwargs):
    return {store.DISABLED: arm(disabled, memory=disabled_memory), store.ENABLED: arm(enabled, **kwargs)}


def result(pairs):
    return {"fixture": {"corpus": "ptah"}, "platform": {"os": "Linux", "arch": "x86_64"}, "pairs": pairs}


class VerdictTests(unittest.TestCase):
    def test_saving_counts_the_service_start_in_both_arms(self):
        # (1000 + 3000) / (1000 + 9000) leaves a 60% saving.
        row = pair((9000, 9.0), (3000, 3.0))
        self.assertAlmostEqual(store.saving(row, "wallMs"), 0.6)
        self.assertAlmostEqual(store.saving(row, "cpuSeconds"), 0.6)

    def test_pass_requires_both_wall_and_cpu_at_the_inclusive_threshold(self):
        # (1000 + 6000) / (1000 + 9000) is exactly a 30% saving.
        self.assertEqual(store.summarize(result([pair((9000, 9.0), (6000, 6.0))] * 5))["verdict"], "PASS")
        summary = store.summarize(result([pair((9000, 9.0), (6000, 7.5))] * 5))
        self.assertTrue(summary["criteria"]["wallSaving"])
        self.assertFalse(summary["criteria"]["cpuSaving"])
        self.assertEqual(summary["verdict"], "FAIL")

    def test_a_store_that_restores_nothing_invalidates_the_run(self):
        for name, broken in (("no hits", pair((9000, 9.0), (3000, 3.0), hits=0)),
                             ("errors", pair((9000, 9.0), (3000, 3.0), errors=2))):
            with self.subTest(name):
                rows = [pair((9000, 9.0), (3000, 3.0))] * 4 + [broken]
                summary = store.summarize(result(rows))
                self.assertFalse(summary["criteria"]["storeRestores"])
                self.assertEqual(summary["verdict"], "INVALID")

    def test_steady_memory_may_grow_by_at_most_ten_percent(self):
        within = store.summarize(result([pair((9000, 9.0), (3000, 3.0), memory=110)] * 5))
        self.assertTrue(within["criteria"]["steadyMemory"])
        self.assertAlmostEqual(within["steadyMemoryRatio"], 1.1)
        self.assertEqual(within["verdict"], "PASS")
        above = store.summarize(result([pair((9000, 9.0), (3000, 3.0), memory=111)] * 5))
        self.assertFalse(above["criteria"]["steadyMemory"])
        self.assertEqual(above["verdict"], "FAIL")

    def test_format_one_runs_report_memory_as_unsampled(self):
        rows = [pair((9000, 9.0), (3000, 3.0), memory=None)] * 5
        summary = store.summarize(result(rows))
        self.assertIsNone(summary["criteria"]["steadyMemory"])
        self.assertIsNone(summary["steadyMemoryBytes"])
        self.assertEqual(summary["steadyMemoryStatus"], "not sampled by format 1")
        self.assertEqual(summary["verdict"], "PASS")

    def test_one_missing_memory_sample_invalidates_a_current_run(self):
        rows = [pair((9000, 9.0), (3000, 3.0)) for _ in range(5)]
        rows[3][store.ENABLED]["steadyMemoryBytes"] = None
        summary = store.summarize({**result(rows), "format": 2})
        self.assertIsNone(summary["criteria"]["steadyMemory"])
        self.assertEqual(summary["steadyMemoryStatus"], "incomplete")
        self.assertEqual(summary["verdict"], "INVALID")

    def test_unreadable_memory_stops_the_run(self):
        class Tree:
            def __init__(self, values):
                self.values = iter(values)

            def memory_bytes(self):
                return next(self.values)

        with mock.patch.object(store.time, "sleep"):
            with self.assertRaises(RuntimeError):
                store.steady_memory(Tree([None] * store.MEMORY_SAMPLES))
            # A process that exits during one sample leaves the arm unmeasured.
            samples, median = store.steady_memory(Tree([5, None, 5, 5, 5]))
            self.assertEqual(len(samples), store.MEMORY_SAMPLES)
            self.assertIsNone(median)
            self.assertEqual(store.steady_memory(Tree([4, 6, 5, 7, 3]))[1], 5)

    def test_run_preserves_the_completed_arm_and_empty_error(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            args = argparse.Namespace(prepared=root, oracle=root / "oracle.json", corpus="ptah", broker=root / "broker",
                                      manifest=root / "manifest", cache_parent=None, pairs=5, output=root / "raw.json",
                                      store_state=store.FULL)
            store.scale.dump(args.oracle, {"tools": {}, "corpus": "ptah", "manifestSHA256": "fixture",
                                           "variants": {"identical": {}}})
            with (mock.patch.object(store.oracle, "verify_prepared", return_value={"manifestSHA256": "fixture"}),
                  mock.patch.object(store.oracle, "validate_tools", return_value={}),
                  mock.patch.object(store.oracle, "query_fixture", return_value={}),
                  mock.patch.object(store.scale, "digest", return_value="digest"),
                  mock.patch.object(store.os, "uname",
                                    return_value=argparse.Namespace(sysname="Darwin", machine="arm64", release="test"),
                                    create=True),
                  mock.patch.object(store.os, "getloadavg", return_value=(1, 2, 3), create=True),
                  mock.patch.object(store, "run_arm", side_effect=[arm((1, 1)), EOFError()])):
                with self.assertRaises(EOFError):
                    store.measure(args)
            raw = json.loads(args.output.read_text(encoding="utf-8"))
            self.assertEqual(raw["steadyMemoryMetric"], "physical-footprint")
            self.assertEqual(raw["storeState"], store.FULL)
            self.assertEqual(len(raw["pairs"]), 1)
            first = raw["pairs"][0]
            self.assertIn("start", first[store.DISABLED])
            self.assertEqual(first["failure"], store.ENABLED)
            self.assertEqual(first[store.ENABLED]["failure"], "EOFError")
            self.assertEqual(first[store.ENABLED]["hostLoadAverage"], {"before": [1, 2, 3], "after": [1, 2, 3]})

    def test_build_cache_can_use_a_separate_owned_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            prepared = root / "prepared"
            (prepared / "gocache").mkdir(parents=True)
            (prepared / "gocache" / "seed").write_text("prepared", encoding="utf-8")
            cache_parent = root / "cache"
            cache_parent.mkdir()
            args = argparse.Namespace(prepared=prepared, cache_parent=cache_parent, go=root / "go")
            used = {}

            def observe_previous_life(_args, env, runtime, _fixture, _answers):
                build_cache = Path(env["GOCACHE"])
                self.assertEqual(build_cache.parent.parent, cache_parent)
                self.assertEqual((build_cache / "seed").read_text(encoding="utf-8"), "prepared")
                self.assertFalse(runtime.is_relative_to(cache_parent))
                used.update(cache=build_cache, runtime=runtime)
                raise RuntimeError("stop after verifying fixture")

            with mock.patch.object(store.floor, "previous_life", side_effect=observe_previous_life):
                with self.assertRaisesRegex(RuntimeError, "stop after verifying fixture"):
                    store.run_arm(args, store.DISABLED, {}, {})
            self.assertFalse(used["cache"].exists())
            self.assertFalse(used["runtime"].exists())
            self.assertTrue((prepared / "gocache" / "seed").is_file())

    def test_incomplete_measurements_are_refused(self):
        rows = [pair((9000, 9.0), (3000, 3.0))] * 5
        failed = copy.deepcopy(rows)
        failed[2]["failure"] = "EOFError"
        interrupted = rows[:4] + [{store.DISABLED: rows[-1][store.DISABLED]}]
        for name, item in (("four pairs", rows[:4]), ("failed pair", failed), ("interrupted pair", interrupted)):
            with self.subTest(name), self.assertRaises(ValueError):
                store.summarize(result(item))


# The tables of internal/artifactstore/store.go that the states change.
SCHEMA = (
    "CREATE TABLE artifacts(key TEXT PRIMARY KEY, payload BLOB NOT NULL) STRICT",
    """CREATE TABLE artifact_use(key TEXT PRIMARY KEY REFERENCES artifacts(key) ON DELETE CASCADE,
       size INTEGER NOT NULL, used INTEGER NOT NULL) STRICT, WITHOUT ROWID""",
)


class StoreStateTests(unittest.TestCase):
    def filled(self, directory, count=200):
        path = Path(directory) / "artifacts-0123456789abcdef.db"
        with closing(sqlite3.connect(path)) as db, db:
            db.execute("PRAGMA journal_mode = WAL")
            for statement in SCHEMA:
                db.execute(statement)
            for number in range(count):
                key, payload = f"key-{number:03d}", bytes(range(number % 7, number % 7 + 32))
                db.execute("INSERT INTO artifacts VALUES (?, ?)", (key, payload))
                db.execute("INSERT INTO artifact_use VALUES (?, ?, 1)", (key, len(payload)))
        return path

    def rows(self, path):
        with closing(sqlite3.connect(path)) as db:
            artifacts = dict(db.execute("SELECT key, payload FROM artifacts"))
            uses = {key for (key,) in db.execute("SELECT key FROM artifact_use")}
            self.assertEqual(db.execute("PRAGMA foreign_key_check").fetchall(), [])
        return artifacts, uses

    def test_states_change_a_stable_part_of_the_store(self):
        with tempfile.TemporaryDirectory() as directory:
            before, _ = self.rows(self.filled(directory))
        chosen = {key for key in before if store.damaged(key)}
        # The selection is a fraction near one half, not all or nothing.
        self.assertLess(abs(len(chosen) - len(before) / 2), len(before) / 5)
        for state in store.STORE_STATES:
            if state == store.STALE_GRAPH:
                continue
            with self.subTest(state), tempfile.TemporaryDirectory() as directory:
                path = self.filled(directory)
                report = store.prepare_store(Path(directory), state)
                after, uses = self.rows(path)
                expected = {store.FULL: 0, store.EVICTED: len(chosen), store.CORRUPT: len(chosen),
                            store.UNRELATED: len(before)}[state]
                self.assertEqual(report, {"state": state, "payloads": len(before), "changed": expected, "graphs": 0})
                self.assertEqual(uses, set(after))
                if state == store.FULL:
                    self.assertEqual(after, before)
                elif state == store.EVICTED:
                    self.assertEqual(after, {key: value for key, value in before.items() if key not in chosen})
                elif state == store.CORRUPT:
                    self.assertEqual(set(after), set(before))
                    for key, payload in before.items():
                        differences = sum(a != b for a, b in zip(payload, after[key]))
                        self.assertEqual(differences, 1 if key in chosen else 0)
                else:
                    self.assertEqual(after, {"unrelated:" + key: value for key, value in before.items()})

    def test_a_stale_graph_names_one_export_go_list_no_longer_reports(self):
        packages = [
            {"ImportPath": "unsafe", "Dir": "/goroot/src/unsafe", "DepOnly": True, "Export": ""},
            {"ImportPath": "strings", "Dir": "/goroot/src/strings", "DepOnly": True, "Export": "/cache/aa-d"},
            {"ImportPath": "fixture", "Dir": "/work/fixture", "DepOnly": False, "Export": ""},
        ]
        graph = gzip.compress(b"".join(json.dumps(package).encode() + b"\n" for package in packages))
        with tempfile.TemporaryDirectory() as directory:
            path = self.filled(directory)
            before, _ = self.rows(path)
            with closing(sqlite3.connect(path)) as db, db:
                db.execute("INSERT INTO artifacts VALUES (?, ?)", ("package-graph:fixture", graph))
                db.execute("INSERT INTO artifact_use VALUES (?, ?, 1)", ("package-graph:fixture", len(graph)))
            report = store.prepare_store(Path(directory), store.STALE_GRAPH)
            after, uses = self.rows(path)
        self.assertEqual(report, {"state": store.STALE_GRAPH, "payloads": len(before) + 1, "changed": 1, "graphs": 1})
        self.assertEqual(uses, set(after))
        stale = [json.loads(line) for line in gzip.decompress(after.pop("package-graph:fixture")).splitlines()]
        self.assertEqual(after, before)
        packages[1]["Export"] += ".stale"
        self.assertEqual(stale, packages)

    def test_a_stale_source_graph_omits_one_selected_go_file(self):
        packages = [
            {"ImportPath": "fixture/dep", "Dir": "/work/fixture/dep", "DepOnly": True,
             "GoFiles": ["first.go", "second.go"]},
            {"ImportPath": "fixture", "Dir": "/work/fixture", "GoFiles": ["main.go"]},
        ]
        graph = gzip.compress(b"".join(json.dumps(package).encode() + b"\n" for package in packages))
        stale = [json.loads(line) for line in gzip.decompress(store.stale_graph(graph)).splitlines()]
        packages[0]["GoFiles"].pop()
        self.assertEqual(stale, packages)

    def test_a_stale_graph_with_restart_digests_keeps_the_seed_and_checksum(self):
        packages = [{"ImportPath": "fixture/dep", "Dir": "/work/fixture/dep", "DepOnly": True,
                     "GoFiles": ["first.go", "second.go"]}]
        graph = gzip.compress((json.dumps(packages[0]) + "\n").encode())
        seed = b"compressed external input digest evidence"
        prefix = store.RESTART_DIGESTS_MAGIC + b"\x01" * 32 + (1).to_bytes(4, "big")
        body = prefix + len(graph).to_bytes(4, "big") + graph + seed
        payload = body + hashlib.sha256(body).digest()
        updated = store.stale_graph(payload)
        final, checksum = updated[:-32], updated[-32:]
        self.assertEqual(hashlib.sha256(final).digest(), checksum)
        self.assertEqual(final[:len(prefix)], prefix)
        start = store.RESTART_DIGESTS_FIXED
        end = start + int.from_bytes(final[start-4:start], "big")
        self.assertEqual(final[end:], seed)
        packages[0]["GoFiles"].pop()
        self.assertEqual([json.loads(line) for line in gzip.decompress(final[start:end]).splitlines()], packages)
        with self.assertRaisesRegex(RuntimeError, "fail their checksum"):
            store.stale_graph(payload[:-1] + bytes([payload[-1] ^ 1]))

    def test_a_stale_graph_needs_a_stored_graph(self):
        with tempfile.TemporaryDirectory() as directory, self.assertRaises(RuntimeError):
            self.filled(directory)
            store.prepare_store(Path(directory), store.STALE_GRAPH)

    def test_a_missing_database_stops_the_run(self):
        with tempfile.TemporaryDirectory() as directory, self.assertRaises(RuntimeError):
            store.prepare_store(Path(directory), store.EVICTED)

    def test_a_partial_store_is_reported_but_decides_nothing(self):
        rows = [pair((9000, 9.0), (3000, 3.0), hits=20, errors=20, checks=20)] * 5
        summary = store.summarize({**result(rows), "storeState": store.CORRUPT})
        self.assertEqual(summary["verdict"], "SUPPLEMENTAL")
        self.assertIsNone(summary["criteria"]["storeRestores"])
        self.assertEqual((summary["storeState"], summary["enabledStoreErrors"]), (store.CORRUPT, 20))
        self.assertEqual(store.summarize(result(rows))["verdict"], "INVALID")


if __name__ == "__main__":
    unittest.main()
