from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import scale
import scale_artifact


class ScaleTests(unittest.TestCase):
    def test_summary_keeps_timeouts_and_mismatches(self):
        group = {"fixture": "small", "mode": "independent", "cacheState": "cold_cache"}
        rows = [dict(group, state="complete", semanticMs=value) for value in range(1, 21)]
        rows.extend([dict(group, state="timeout"), dict(group, state="mismatch", semanticMs=0.01)])
        report = scale.summarize(rows)["small/independent/cold_cache"]
        self.assertEqual(report["outcomes"], {"complete": 20, "failed": 0, "timeout": 1, "mismatch": 1})
        self.assertEqual(report["semanticMs"]["p50"], 10.5)
        self.assertEqual(report["semanticMs"]["p95"], 19)
        self.assertIsNone(scale.stats([0.01, 2])["p95"])

    def test_semantic_normalization_preserves_locations_and_kinds(self):
        with TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            one, two = root / "first", root / "second"

            def symbols(checkout, kind):
                return [{
                    "name": "Marker",
                    "kind": kind,
                    "location": {
                        "uri": (checkout / "api.go").as_uri(),
                        "range": {"start": {"line": 0, "character": 0}},
                    },
                }]

            self.assertEqual(scale.normalize(one, symbols(one, 5)), scale.normalize(two, symbols(two, 5)))
            self.assertNotEqual(scale.normalize(one, symbols(one, 5)), scale.normalize(two, symbols(two, 12)))
            with self.assertRaises(ValueError):
                scale.prove(scale.normalize(one, symbols(one, 5)), ["Different", "api.go"])


    def test_prototype_rebinds_utf16_locations_to_current_checkout(self):
        with TemporaryDirectory() as directory:
            path = Path(directory).resolve() / "second" / "api.go"
            source = "package probe\n// 🐙 appears before a name\nvar One = \"🦉\"; var Two int\n".encode()
            payload = [{"name": "Two", "offset": source.index(b"Two")}]
            self.assertEqual(scale_artifact.reconstruct(payload, source, path), [["Two", path.as_uri(), 2, 20]])
            payload[0]["offset"] = 1
            with self.assertRaises(ValueError):
                scale_artifact.reconstruct(payload, source, path)

    def test_preparation_disables_implicit_downloads_in_measurement(self):
        root = Path("/tmp/owned-scale")
        go = Path("/opt/go/bin/go")
        env = scale.environment(root, go, offline=True)
        self.assertEqual(env["GOPROXY"], "off")
        self.assertEqual(env["GOSUMDB"], "off")
        self.assertEqual(env["GOMODCACHE"], str(root / "modcache"))
        self.assertEqual(env["GOCACHE"], str(root / "gocache"))
        self.assertEqual(env["GOTOOLCHAIN"], "local")

    def test_trial_orders_cold_before_warm_and_uses_one_namespace(self):
        with TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            cache = root / "cache"
            cache.mkdir()
            args = SimpleNamespace(operations=3)
            invocations = []
            def operation(_args, env, _mode, _root, _runtime, _sampler, _query, _expected):
                invocations.append(env["GOPLSCACHE"])
                return {"state": "complete", "semanticMs": 100 + len(invocations)}
            with patch.object(scale, "one_operation", side_effect=operation):
                rows, _ = scale.measure_trial(args, {}, root, {"query": "a", "expected": ["a", "a"]}, "independent", cache, root)
            self.assertEqual(invocations, [str(cache)] * 3)
            self.assertEqual([row["cacheState"] for row in rows], ["cold_cache", "warm_disk_cache", "warm_disk_cache"])
            self.assertEqual([row["semanticMs"] for row in rows], [101, 102, 103])

    def test_differential_hash_reports_wrong_symbols_even_when_faster(self):
        self.assertNotEqual(scale.semantic_digest([["Right", 5]]), scale.semantic_digest([["Wrong", 5]]))
        self.assertEqual(list(scale_artifact.json_stream('{"name":"one"}\n{"name":"two"}')), [{"name": "one"}, {"name": "two"}])


if __name__ == "__main__":
    unittest.main()
