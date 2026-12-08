"""Exercise the acceptance stages against owned Git and Go fixtures."""

from copy import deepcopy
import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

import acceptance_verdict
import oracle_test_scope
import scale
import shared_index_oracle


class TestScopeTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(prefix="oracle-scope-")
        self.addCleanup(scratch.cleanup)
        self.scratch = Path(scratch.name).resolve()
        self.go = scale.resolve_go(scale.absolute_program("go"))
        self.original = self.scratch / "original"
        self.mirror = self.scratch / "mirror"
        self.env = scale.environment(self.scratch, self.go, offline=True)
        self.env.update(GOWORK="off", GOFLAGS="-mod=readonly")
        Path(self.env["HOME"]).mkdir()
        self.cache = Path(self.env["GOMODCACHE"])
        self.cache.mkdir()
        self.sdk = Path(scale.run(self.go, "env", "GOROOT"))
        self.file(self.original, "app/go.mod", "module example.test/app\n\ngo 1.26.11\n")
        self.file(self.original, "app/app.go", "package app\n\nfunc Value() int { return 1 }\n")
        self.file(self.original, "app/app_test.go", "package app\n\nvar _ = Value()\n")

    def file(self, root, relative, contents):
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")

    def verify(self, replacements=()):
        def scope(root):
            return {"checkout": root / "app"} | {name: root / name for name in replacements}, self.env, ("./...",)

        return oracle_test_scope.verify(self.go, scope(self.original), scope(self.mirror),
                                        {"sdk": self.sdk, "modcache": self.cache})

    def copy_mirror(self):
        shutil.copytree(self.original, self.mirror, ignore=shutil.ignore_patterns("*_test.go"))

    def test_exact_package_scope_and_relative_replacement(self):
        self.file(self.original, "app/go.mod", "module example.test/app\n\ngo 1.26.11\n\n"
                  "require example.test/dep v0.0.0\nreplace example.test/dep => ../dep\n")
        self.file(self.original, "app/app.go", 'package app\nimport "example.test/dep"\nvar Value = dep.Value\n')
        self.file(self.original, "dep/go.mod", "module example.test/dep\n\ngo 1.26.11\n")
        self.file(self.original, "dep/dep.go", "package dep\nconst Value = 1\n")
        self.copy_mirror()
        result = self.verify(("dep",))
        self.assertEqual(result["packages"], 2)
        self.assertEqual(len(result["productionGraphSHA256"]), 64)
        self.assertEqual(result["removedTests"], [{"root": "checkout", "file": "app_test.go"}])
        with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "outside the declared root mappings"):
            self.verify()

    def test_differing_production_bytes_are_blocked(self):
        self.copy_mirror()
        self.file(self.mirror, "app/app.go", "package app\n\nfunc Value() int { return 2 }\n")
        with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "changes selected production inputs"):
            self.verify()

    def test_unused_local_replacement_is_part_of_the_module_graph(self):
        self.file(self.original, "app/go.mod", "module example.test/app\n\ngo 1.26.11\n\n"
                  "require example.test/dep v0.0.0\nreplace example.test/dep => ../dep\n")
        self.file(self.original, "dep/go.mod", "module example.test/dep\n\ngo 1.26.11\n")
        self.copy_mirror()
        self.assertEqual(self.verify(("dep",))["packages"], 1)
        with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "outside the declared root mappings"):
            self.verify()

    def test_test_files_may_be_production_embed_inputs(self):
        self.file(self.original, "app/app.go", 'package app\nimport "embed"\n\n'
                  "//go:embed *.go\nvar files embed.FS\n\nfunc Value() int { return 1 }\n")
        self.copy_mirror()
        with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "changes selected production inputs"):
            self.verify()

    def test_scope_keeps_selected_test_files_blocked(self):
        shutil.copytree(self.original, self.mirror)
        with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "still includes selected tests"):
            self.verify()

    def test_existing_oracle_driver_emits_the_mirror_verdict(self):
        self.copy_mirror()
        spec = self.scratch / "scope.json"
        output = self.scratch / "proof.json"

        def section(root):
            return {"roots": {"checkout": str(root / "app")}, "patterns": ["./..."], "workspace": "off"}

        scale.dump(spec, {"original": section(self.original), "mirror": section(self.mirror), "target": "linux/amd64",
                          "moduleCache": str(self.cache), "moduleMode": "readonly", "cgo": False, "tags": []})
        args = ["verify-mirror", "--scope", str(spec), "--go", str(self.go), "--output", str(output)]
        self.assertEqual(shared_index_oracle.main(args), 0)
        proof = json.loads(output.read_text(encoding="utf-8"))
        self.assertEqual(proof["status"], "PASS")
        self.assertEqual(proof["goExecutableSHA256"], scale.digest(self.go))

        self.file(self.mirror, "app/app.go", "package app\n\nfunc Value() int { return 2 }\n")
        self.assertEqual(shared_index_oracle.main(args), 1)
        proof = json.loads(output.read_text(encoding="utf-8"))
        self.assertEqual(proof["status"], "BLOCKED")
        self.assertIn("changes selected production inputs", proof["reason"])


class AcceptanceSourcesTests(unittest.TestCase):
    def test_seed_pins_do_not_replace_the_frozen_fixtures(self):
        fixtures = json.loads(shared_index_oracle.ACCEPTANCE_SOURCES.read_text(encoding="utf-8"))["corpora"]
        catalog = json.loads(shared_index_oracle.ACCEPTANCE_QUERIES.read_text(encoding="utf-8"))["corpora"]
        self.assertEqual([fixture["issue"] for fixture in fixtures], list(range(241, 251)))
        self.assertEqual(set(catalog), {fixture["id"] for fixture in fixtures})
        for fixture in fixtures:
            self.assertRegex(fixture["revision"], r"^[0-9a-f]{40}$")
            queries = catalog[fixture["id"]]["queries"]
            self.assertGreaterEqual(len(queries), 12)
            self.assertGreaterEqual(len({Path(query["file"]).parent for query in queries}), 4)
            self.assertIn("test", {query["scope"] for query in queries})
            self.assertIn("dependency", {query["scope"] for query in queries})
        self.assertNotEqual(fixtures[0]["revision"], "e4bfb85d0da1aa1ca4ab3090301e0517c48b6980")
        self.assertNotEqual(fixtures[4]["revision"], "1f9922d1dcc5836d5c5bcb552c8fed230f885372")

    def test_source_stage_checks_blobs_and_cleans_up_on_error(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-source-") as temporary:
            root = Path(temporary).resolve()
            go = scale.resolve_go(scale.absolute_program("go"))
            repo = root / "local"
            repo.mkdir()
            env = scale.environment(root, go, offline=True)
            Path(env["HOME"]).mkdir()
            (repo / "go.mod").write_text("module example.test/source\n\ngo 1.26.11\n", encoding="utf-8")
            (repo / "LICENSE").write_text("MIT License\n", encoding="utf-8")
            queries = []
            for package in "abcd":
                (repo / package).mkdir()
                filename = f"{package}/source.go"
                (repo / filename).write_text(f"package {package}\nvar X = 1\nvar Y = 2\nvar Z = 3\n", encoding="utf-8")
                queries.extend({"id": package + token, "file": filename, "module": ".", "scope": "workspace",
                                "anchor": f"var {token}", "token": token, "operations": ["definition"],
                                "includeDeclaration": True} for token in "XYZ")
            scale.git(repo, "init", "-q", "--object-format=sha1", env=env)
            scale.git(repo, "add", ".", env=env)
            scale.git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm",
                      "Test acceptance source", env=env)
            revision = scale.git(repo, "rev-parse", "HEAD", env=env)
            fixture = {"id": "fixture", "repository": "https://example.invalid/repository.git", "revision": revision,
                       "sourceCounts": {"trackedFiles": 6, "trackedGoFiles": 4},
                       "rootModule": {"gitBlob": scale.git(repo, "rev-parse", "HEAD:go.mod", env=env)},
                       "licenseFiles": [{"path": "LICENSE", "gitBlob": scale.git(repo, "rev-parse", "HEAD:LICENSE", env=env)}]}
            manifest = root / "sources.json"
            catalog = root / "queries.json"
            output = root / "prepared"
            args = ["prepare-source", "fixture", "--prepared", str(output), "--source", str(repo), "--go", str(go)]
            with (patch.object(shared_index_oracle, "ACCEPTANCE_SOURCES", manifest),
                  patch.object(shared_index_oracle, "ACCEPTANCE_QUERIES", catalog)):
                scale.dump(manifest, {"format": 1, "corpora": [fixture]})
                scale.dump(catalog, {"format": 1, "corpora": {"fixture": {"queries": queries}}})
                self.assertEqual(shared_index_oracle.main(args), 0)
                prepared = json.loads((output / "source.json").read_text(encoding="utf-8"))
                self.assertEqual(prepared["revision"], revision)
                self.assertEqual(prepared["trackedGoFiles"], 4)
                self.assertEqual(prepared["trackedFiles"], 6)
                self.assertEqual(len(prepared["queryPoints"]), 12)

                fixture["sourceCounts"]["trackedGoFiles"] = 0
                scale.dump(manifest, {"format": 1, "corpora": [fixture]})
                with self.assertRaisesRegex(ValueError, "does not match the pinned file counts"):
                    shared_index_oracle.main(args + ["--prepared", str(root / "rejected")])
                fixture["sourceCounts"]["trackedGoFiles"] = 4
                fixture["rootModule"]["gitBlob"] = "0" * 40
                scale.dump(manifest, {"format": 1, "corpora": [fixture]})
                with self.assertRaisesRegex(ValueError, "does not match the pinned go.mod"):
                    shared_index_oracle.main(args + ["--prepared", str(root / "rejected")])
                self.assertFalse((root / "rejected").exists())
                self.assertTrue((output / "source.json").is_file())

    def test_pinned_queries_resolve_to_unique_physical_module_files(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-anchors-") as temporary:
            root = Path(temporary).resolve()
            (root / "go.mod").write_text("module example.test/anchors\n", encoding="utf-8")
            queries = []
            for package in "abcd":
                for symbol in "XYZ":
                    file = root / package / f"{symbol.lower()}.go"
                    file.parent.mkdir(exist_ok=True)
                    source = f"package {package}\nvar _ = \"🦫\"; var {symbol} = 1\n"
                    file.write_text(source, encoding="utf-8")
                    queries.append({"id": package + symbol, "file": file.relative_to(root).as_posix(), "module": ".",
                                    "anchor": f"var {symbol} = 1", "token": symbol, "scope": "workspace",
                                    "operations": ["definition"], "includeDeclaration": True})
            tracked = {query["file"] for query in queries}
            points = shared_index_oracle.acceptance_query_points(root, queries, tracked)
            self.assertEqual(len(points), 12)
            self.assertEqual(points["aX"]["position"], {"line": 1, "character": 18})
            with self.assertRaisesRegex(ValueError, "12 query points"):
                shared_index_oracle.acceptance_query_points(root, queries[:-1], tracked)
            with self.assertRaisesRegex(ValueError, "invalid acceptance anchor: aX"):
                shared_index_oracle.acceptance_query_points(root, [dict(queries[0], anchor="absent"), *queries[1:]], tracked)
            (root / "a" / "go.mod").write_text("module example.test/nested\n", encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "crosses a nested module: aX"):
                shared_index_oracle.acceptance_query_points(root, queries, tracked)


class CampaignVerdictTests(unittest.TestCase):
    def setUp(self):
        self.digest = "a" * 64
        self.revision = "b" * 40
        identity = {key: self.digest for key in acceptance_verdict.IDENTITY_DIGESTS}
        identity.update(fixtureRevision="c" * 40, patches=[], corpus="fixture", profile={"indexTests": False},
                        host="linux/amd64", target="linux/arm64",
                        cacheStates={key: "empty" for key in acceptance_verdict.CACHE_KINDS})
        self.case = {"id": "fixture/indexed", "identity": identity,
                     "probes": {"definition": {"outcome": "ACCEPT", "engine": "indexed"},
                                "refusal": {"outcome": "REFUSE", "errorCode": "unsupported_index_query"}}}
        self.plan = {"format": 1, "candidateRevision": self.revision, "frozenAt": "2026-01-01T00:00:00Z",
                     "cells": [self.case, {"id": "fixture/excluded", "notApplicable": "requires a native cgo host"}]}
        self.evidence = {"cell": self.case["id"], "status": "PASS", "identity": deepcopy(identity),
                         "candidateRevision": self.revision, "planSHA256": self.digest,
                         "startedAt": "2026-01-01T01:00:00Z", "finishedAt": "2026-01-01T01:01:00Z",
                         "system": {"target": "linux/amd64", "filesystem": "ext4", "logicalCPUs": 8, "memoryBytes": 1000},
                         "seed": 42, "command": ["fixture-run"],
                         "probes": {"definition": {"outcome": "ACCEPTED", "oracleMatch": True, "answerCount": 2,
                                                   "engine": "indexed", "fallback": False},
                                    "refusal": {"outcome": "REFUSED", "errorCode": "unsupported_index_query", "fallback": False}}}

    def verdict(self, *records):
        return acceptance_verdict.reduce(self.plan, self.digest, list(records))

    def test_complete_match_distinguishes_success_and_expected_refusal(self):
        result = self.verdict(self.evidence)
        self.assertEqual(result["status"], "PASS")
        self.assertEqual(result["cells"][self.case["id"]]["probes"],
                         {"accepted": 1, "refused": 1, "failed": 0, "fallbacks": 0, "total": 2})
        self.assertEqual(result["cells"]["fixture/excluded"]["status"], "NOT APPLICABLE")

    def test_absence_stale_identity_and_duplicates_cannot_pass(self):
        self.assertEqual(self.verdict()["status"], "BLOCKED")
        for field in ("candidateRevision", "planSHA256", "startedAt"):
            with self.subTest(field=field):
                stale = deepcopy(self.evidence)
                stale[field] = "2025-01-01T00:00:00Z" if field == "startedAt" else "0" * len(stale[field])
                self.assertEqual(self.verdict(stale)["status"], "BLOCKED")
        self.evidence["identity"]["cacheStates"]["sqlite"] = "restored"
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")
        with self.assertRaisesRegex(ValueError, "duplicate cell evidence"):
            self.verdict(self.evidence, self.evidence)

    def test_wrong_refusal_or_shrunk_answer_cannot_pass(self):
        self.evidence["probes"]["refusal"]["errorCode"] = "not_ready"
        self.assertEqual(self.verdict(self.evidence)["status"], "FAIL")
        self.evidence["probes"]["refusal"]["errorCode"] = "unsupported_index_query"
        self.evidence["probes"]["definition"]["fallback"] = True
        self.assertEqual(self.verdict(self.evidence)["status"], "FAIL")
        self.evidence["probes"]["definition"]["fallback"] = False
        self.evidence["probes"]["definition"]["answerCount"] = 0
        self.assertEqual(self.verdict(self.evidence)["status"], "FAIL")
        self.evidence["probes"].pop("definition")
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")

    def test_performance_requires_frozen_budget_and_actual_measurement(self):
        self.case["performanceRequired"] = True
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")
        self.case["budget"] = {"baselineSHA256": self.digest, "max": {"warmP50Ms": 110}}
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")
        self.evidence["metrics"] = {"warmP50Ms": 111}
        self.assertEqual(self.verdict(self.evidence)["status"], "FAIL")
        self.evidence["metrics"]["warmP50Ms"] = 110
        self.assertEqual(self.verdict(self.evidence)["status"], "PASS")

    def test_cli_writes_blocked_verdict_when_required_evidence_is_missing(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-report-") as temporary:
            root = Path(temporary)
            plan, report = root / "plan.json", root / "report.json"
            scale.dump(plan, self.plan)
            result = shared_index_oracle.main(["campaign-report", "--plan", str(plan), "--output", str(report)])
            self.assertEqual(result, 1)
            verdict = json.loads(report.read_text(encoding="utf-8"))
            self.assertEqual(verdict["status"], "BLOCKED")
            self.assertIn("missing required cell evidence", verdict["cells"][self.case["id"]]["reason"])


if __name__ == "__main__":
    unittest.main()
