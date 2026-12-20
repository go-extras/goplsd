"""Exercise the acceptance stages against owned Git and Go fixtures."""

from contextlib import nullcontext
from copy import deepcopy
import hashlib
import json
import os
from pathlib import Path
import shutil
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_cell
import acceptance_control
import acceptance_edits
import acceptance_guard
import acceptance_navigation
import acceptance_profiles
import acceptance_runtime
import acceptance_smoke
import acceptance_suite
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

    def test_pinned_literal_embed_inputs_require_sdk_selection_and_identify_bytes(self):
        self.file(self.original, "app/app.go", 'package app\nimport _ "embed"\n//go:embed asset.txt\nvar text string\n')
        self.file(self.original, "app/asset.txt", "first")
        root = self.original / "app"
        graph = oracle_test_scope.graph(self.go, root, self.env, ("./...",), (), 30)
        package = "example.test/app"

        def proof(expected, packages=graph):
            scope = oracle_test_scope.Scope({"checkout": root}, {"sdk": self.sdk, "modcache": self.cache})
            return oracle_test_scope.embedded_inputs(scope, packages, {package: expected})

        old = proof(["asset.txt"])
        self.assertEqual(old, {package: {"asset.txt": {"path": "asset.txt", "sha256": scale.digest(root / "asset.txt")}}})
        self.file(self.original, "app/asset.txt", "other")
        self.assertNotEqual(proof(["asset.txt"]), old)
        for graph_without_pin in ({}, {package: dict(graph[package], EmbedFiles=[])},
                                  {package: dict(graph[package], EmbedPatterns=["*.txt"])}):
            with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "differ from the frozen package"):
                proof(["asset.txt"], graph_without_pin)

    def test_package_membership_proves_selected_files_and_imports(self):
        self.file(self.original, "app/optional.go", '//go:build optional\n\npackage app\nimport _ "strings"\n')
        root = self.original / "app"
        scope = oracle_test_scope.Scope({"checkout": root}, {"sdk": self.sdk, "modcache": self.cache})
        for tags in ([], ["optional"]):
            with self.subTest(tags=tags):
                packages = oracle_test_scope.graph(self.go, root, self.env, ("./...",), tags, 30)
                check = {"directory": ".", "goFiles": {"optional.go": bool(tags)}, "imports": {"strings": bool(tags)}}
                proof = {"example.test/app": check}
                self.assertEqual(oracle_test_scope.package_membership(scope, packages, proof), proof)
                for field in ("goFiles", "imports"):
                    wrong = {"example.test/app": dict(check, **{field: {next(iter(check[field])): not tags}})}
                    with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "differ from the frozen membership"):
                        oracle_test_scope.package_membership(scope, packages, wrong)
                with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "differs from the frozen source"):
                    oracle_test_scope.package_membership(scope, {}, proof)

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

    def test_build_mirror_removes_only_the_selected_tests(self):
        extra = "app/ignored_test.go"
        self.file(self.original, extra, "//go:build outofscope\n\npackage app\n")
        self.file(self.original, "app/testonly/probe_test.go", "package testonly\n")
        root = self.original / "app"
        original = {"checkout": root}, self.env, ["./..."]
        fixed = {"sdk": self.sdk, "modcache": self.cache}
        graph = oracle_test_scope.graph(self.go, root, self.env, original[2], [], 30)
        mirror, proof = oracle_test_scope.build_mirror(self.go, self.original, self.mirror, original, fixed, graph, [], 30)
        self.assertEqual(mirror["roots"]["checkout"], str(self.mirror / "app"))
        self.assertEqual(proof["packages"], 1)
        self.assertEqual(proof["removedTestOnlyPackages"], ["example.test/app/testonly"])
        self.assertEqual(proof["removedTests"], [{"root": "checkout", "file": "app_test.go"},
                                                 {"root": "checkout", "file": "testonly/probe_test.go"}])
        self.assertTrue((root / "app_test.go").is_file())
        self.assertFalse((self.mirror / "app/app_test.go").exists())
        self.assertTrue((self.mirror / extra).is_file())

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


class NativeNavigationTests(unittest.TestCase):
    def test_native_only_hybrid_evidence_requires_its_reported_coverage(self):
        profile = {"target": "darwin/arm64", "cgo": True, "tags": [], "indexTests": True, "hybridIndexAvailable": False}
        evidence = {"engine": "native-gopls", "coverage": "native-workspace", "profileKey": "native-profile",
                    "identity": {"contextId": "native-context", "backendEpoch": 1, "generation": 1},
                    "scope": {"goos": "darwin", "goarch": "arm64", "cgoEnabled": True, "savedFiles": True,
                              "testScope": "native-workspace", "buildTags": None}}
        acceptance_navigation.verify_navigation_context(profile, "hybrid", evidence)
        for altered in (dict(evidence, coverage=None), dict(evidence, engine="shared-index")):
            with self.assertRaisesRegex(ValueError, "different engine or coverage"):
                acceptance_navigation.verify_navigation_context(profile, "hybrid", altered)

    def test_vendor_origin_refusal_requires_selected_vendor_sources_and_checks_both_operations(self):
        import scale_indexed_mcp

        with tempfile.TemporaryDirectory(prefix="acceptance-vendor-origin-") as temporary:
            root = Path(temporary).resolve()
            relative = "vendor/example.test/dep/object.go"
            source = root / relative
            source.parent.mkdir(parents=True)
            source.write_text("package dep\n\ntype Object interface {}\n", encoding="utf-8")
            spec = {"id": "vendor-origin", "scope": "vendor-origin", "file": relative,
                    "anchor": "type Object interface", "token": "Object", "operations": ["definition", "references"],
                    "includeDeclaration": True}
            profile = {"moduleMode": "vendor", "indexedRefusals": {spec["id"]: "unsupported_index_query"}}
            scope = oracle_test_scope.Scope({"checkout": root}, {})
            selected = {("checkout", relative)}
            requests = []

            def refuse(method, params):
                self.assertEqual(method, "tools/call")
                requests.append(params["name"])
                return {"isError": True, "_meta": {scale_indexed_mcp.ERROR_META: {"code": "unsupported_index_query"}}}

            peer = SimpleNamespace(call=refuse)
            trace = acceptance_runtime.Trace()
            trace.memory_kind = None
            with trace:
                answers = acceptance_navigation.navigation_refusals(peer, scope, selected, root, [spec], profile, "indexed", trace)
                self.assertEqual(requests, ["goplsd_index_definition", "goplsd_index_references"])
                result = answers[spec["id"]]
                self.assertEqual((result["outcome"], result["errorCode"], result["fallback"]),
                                 ("REFUSED", "unsupported_index_query", False))
                with self.assertRaisesRegex(ValueError, "unexpected origin scope"):
                    acceptance_navigation.navigation_refusals(peer, scope, set(), root, [spec], profile, "indexed", trace)
                with self.assertRaisesRegex(ValueError, "outside the selected vendor tree"):
                    acceptance_navigation.navigation_refusals(peer, scope, selected, root, [spec],
                                                              dict(profile, moduleMode="readonly"), "indexed", trace)

    def test_exact_unicode_locations_and_scope(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-navigation-") as temporary:
            root = Path(temporary).resolve()
            source = root / "source.go"
            source.write_text('var _ = "🦫"; var Name = 1\n', encoding="utf-8")
            other = root / "unselected.go"
            other.write_text('var _ = "🦫"; var Name = 1\n', encoding="utf-8")
            scope = oracle_test_scope.Scope({"checkout": root}, {})
            selected = {("checkout", "source.go")}
            interval = {"start": {"line": 0, "character": 18}, "end": {"line": 0, "character": 22}}
            location = {"uri": source.as_uri(), "range": interval}
            self.assertEqual(acceptance_navigation.normalized_locations(scope, selected, [location, location]),
                             [("checkout", "source.go", 0, 18, 0, 22)])
            with self.assertRaisesRegex(ValueError, "outside selected source files"):
                acceptance_navigation.normalized_locations(scope, selected, [dict(location, uri=other.as_uri())])
            with self.assertRaisesRegex(ValueError, "missing required native navigation answer"):
                acceptance_navigation.normalized_locations(scope, selected, [])
            interval["start"]["character"] = 10
            with self.assertRaisesRegex(ValueError, "splits a UTF-16 surrogate pair"):
                acceptance_navigation.normalized_locations(scope, selected, [location])

    def test_answer_files_are_read_once_until_they_change(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            source = root / "a.go"
            source.write_text("package a\n")
            scope = oracle_test_scope.Scope({"checkout": root}, {})
            self.assertEqual(scope.lines(source), ["package a", ""])
            with patch.object(Path, "read_text", side_effect=AssertionError("the file was opened again")):
                self.assertEqual(scope.lines(source), ["package a", ""])
            source.write_text("package other\n")
            self.assertEqual(scope.lines(source), ["package other", ""])

    def test_navigation_canonicalizes_only_graph_selected_aliases(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-navigation-alias-") as temporary:
            root = Path(temporary).resolve()
            checkout = root / "checkout"
            neighbor = root / "neighbor"
            checkout.mkdir()
            neighbor.mkdir()
            source = checkout / "source.go"
            other = checkout / "other.go"
            foreign = neighbor / "source.go"
            for path in (source, other, foreign):
                path.write_text("package test\nvar Name = 1\n", encoding="utf-8")
            alias = checkout / "source_test.go"
            try:
                alias.symlink_to(source)
            except OSError as error:
                self.skipTest(f"symlinks are unavailable: {error}")
            unselected = checkout / "ignored_test.go"
            unselected.symlink_to(source)
            scope = oracle_test_scope.Scope({"checkout": checkout, "neighbor": neighbor}, {})
            packages = {"test": {"Dir": str(checkout), "GoFiles": ["other.go"], "TestGoFiles": ["source_test.go"]}}
            files = scope.selected_sources(packages, tests=True)
            interval = {"start": {"line": 1, "character": 4}, "end": {"line": 1, "character": 8}}

            def locations(path):
                return acceptance_navigation.normalized_locations(scope, files, {"uri": path.as_uri(), "range": interval})

            self.assertEqual(locations(alias), [("checkout", "source.go", 1, 4, 1, 8)])
            with self.assertRaisesRegex(ValueError, "outside selected source files"):
                locations(unselected)
            alias.unlink()
            alias.symlink_to(other)
            with self.assertRaisesRegex(ValueError, "outside selected source files"):
                locations(alias)
            alias.unlink()
            alias.symlink_to(foreign)
            with self.assertRaisesRegex(oracle_test_scope.TestScopeBlocked, "source alias crosses declared roots"):
                scope.selected_sources(packages, tests=True)

    def test_compiler_settings_cannot_enable_network_downloads(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-profile-") as temporary:
            root = Path(temporary).resolve()
            spec = {"target": "linux/amd64", "moduleMode": "readonly", "cgo": False, "moduleCache": str(root),
                    "compilerEnvironment": {"GOPROXY": "direct"}}
            with self.assertRaisesRegex(ValueError, "unsupported campaign compiler setting"):
                shared_index_oracle.campaign_environment(scale.absolute_program("go"), spec, root, 1)

    def test_indexed_runner_rejects_an_oracle_from_another_scope(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-oracle-identity-") as temporary:
            root = Path(temporary).resolve()
            (root / "repository").mkdir()
            scope, expected, output = (root / filename for filename in ("scope.json", "oracle.json", "output.json"))
            scale.dump(scope, {"target": "windows/amd64"})
            source = {"corpus": "fixture", "revision": "a" * 40, "queryCatalogSHA256": "b" * 64}
            tools = {"backendSHA256": "c" * 64}
            scale.dump(expected, {"status": "PASS", "queries": ["definition"], "corpus": source["corpus"],
                                  "sourceRevision": source["revision"], "queryCatalogSHA256": source["queryCatalogSHA256"],
                                  "scopeSHA256": "d" * 64, "tools": tools, "answers": {"definition": {}}})
            go = str(scale.absolute_program("go"))
            args = ["campaign-replay", "--prepared", str(root), "--scope", str(scope), "--oracle", str(expected),
                    "--broker", go, "--backend", go, "--backend-manifest", str(expected), "--go", go, "--output", str(output)]
            with (patch.object(shared_index_oracle, "read_campaign_queries", return_value=(source, [{"id": "definition"}])),
                  patch.object(acceptance_navigation, "native_tools", return_value=tools),
                  patch.object(acceptance_navigation, "product_answers") as launch):
                self.assertEqual(shared_index_oracle.main(args), 1)
                launch.assert_not_called()
            result = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(result["status"], "BLOCKED")
            self.assertIn("does not match the candidate input identity", result["reason"])

    def test_closed_protocol_stream_records_oracle_and_candidate_verdicts(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-closed-peer-") as directory:
            root = Path(directory).resolve()
            checkout, cache = root / "repository", root / "modcache"
            checkout.mkdir()
            cache.mkdir()
            (checkout / "go.mod").write_text("module example.test/closed\n\ngo 1.23\n", encoding="utf-8")
            (checkout / "main.go").write_text("package closed\n\nfunc Value() int { return 1 }\n", encoding="utf-8")
            scope, baseline = root / "scope.json", root / "oracle.json"
            scale.dump(scope, {"target": "linux/amd64", "moduleMode": "readonly", "cgo": False, "indexTests": True,
                               "tags": [], "moduleCache": str(cache),
                               "original": {"roots": {"checkout": str(checkout)}, "workspace": "off", "patterns": ["./..."]}})
            source = {"corpus": "fixture", "revision": "a" * 40, "queryCatalogSHA256": "b" * 64}
            tools = {"backendSHA256": "c" * 64}
            query = {"id": "definition", "file": "main.go", "operations": ["definition"]}
            checkout_sha = acceptance_guard.snapshot_checkout(checkout)["sha256"]
            scale.dump(baseline, {"status": "PASS", "queries": [query["id"]], "corpus": source["corpus"],
                                  "sourceRevision": source["revision"], "queryCatalogSHA256": source["queryCatalogSHA256"],
                                  "scopeSHA256": scale.digest(scope), "tools": tools, "indexTests": True,
                                  "analysisTarget": "linux/amd64", "answers": {"definition": {}},
                                  "checkouts": {"source": {"afterSHA256": checkout_sha}}})
            go = str(scale.absolute_program("go"))
            common = ["--prepared", str(root), "--scope", str(scope), "--backend", go,
                      "--backend-manifest", str(baseline), "--go", go]
            with patch.object(shared_index_oracle, "read_campaign_queries", return_value=(source, [query])):
                output = root / "failed-oracle.json"
                with self.subTest(stage="oracle"), patch.object(
                    shared_index_oracle, "capture_campaign_oracle", side_effect=EOFError("protocol stream closed")
                ) as capture:
                    self.assertEqual(shared_index_oracle.main(
                        ["campaign-oracle", *common, "--query", query["id"], "--output", str(output)]), 1)
                    capture.assert_called_once()
                    result = acceptance_profiles.load(output)
                    self.assertEqual((result["status"], result["reason"]), ("BLOCKED", "protocol stream closed"))
                output = root / "failed-replay.json"
                with (self.subTest(stage="candidate"),
                      patch.object(acceptance_navigation, "native_tools", return_value=tools),
                      patch.object(shared_index_oracle, "verify_prepared_checkout"),
                      patch.object(acceptance_navigation, "product_answers", side_effect=EOFError("protocol stream closed")) as replay):
                    self.assertEqual(shared_index_oracle.main(["campaign-replay", *common, "--broker", go,
                                                              "--oracle", str(baseline), "--output", str(output)]), 1)
                    replay.assert_called_once()
                    result = acceptance_profiles.load(output)
                    self.assertEqual((result["status"], result["reason"]), ("FAIL", "protocol stream closed"))

    @unittest.skipUnless(os.environ.get("GOPLSD_TEST_PRIVATE_GOPLS"), "requires the qualified private LSP oracle")
    def test_test_only_embedding_changes_production_method_references(self):
        backend = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
        go = scale.resolve_go(scale.absolute_program("go"))
        acceptance_navigation.native_tools(go, backend, backend.with_name(backend.name + ".manifest.json"))
        source = ("package scope\n"
                  "type Reader interface{ Read(); Flush() }\n"
                  "type A struct{}\nfunc (A) Read() {}\n"
                  "type B struct{}\nfunc (B) Flush() {}\n"
                  "func use(a A) { a.Read() }\n")
        # A.Read acquires a reference relationship with Reader.Read only
        # because the test's embedded type satisfies the whole interface.
        test = "package scope\ntype combo struct { A; B }\nvar _ Reader = combo{}\n"
        spec = {"id": "reader", "file": "selected.go", "anchor": "interface{ Read();", "token": "Read",
                "operations": ["references"], "includeDeclaration": True}
        args = SimpleNamespace(backend=backend, timeout=60)
        with tempfile.TemporaryDirectory(prefix="acceptance-method-scope-") as temporary:
            scratch = Path(temporary).resolve()
            env = scale.environment(scratch, go, offline=True)
            Path(env["HOME"]).mkdir()
            Path(env["GOMODCACHE"]).mkdir()
            env.update(GOWORK="off", GOFLAGS="-mod=readonly")
            fixed = {"sdk": Path(scale.run(go, "env", "GOROOT", env=env)), "modcache": Path(env["GOMODCACHE"])}
            original, mirror = scratch / "original", scratch / "mirror"
            for root in (original, mirror):
                root.mkdir()
                (root / "go.mod").write_text("module example.test/scope\n\ngo 1.26.11\n", encoding="utf-8")
                (root / "selected.go").write_text(source, encoding="utf-8")
            (original / "selected_test.go").write_text(test, encoding="utf-8")
            proof = oracle_test_scope.verify(go, ({"checkout": original}, env, ("./...",)),
                                             ({"checkout": mirror}, env, ("./...",)), fixed)
            self.assertEqual(proof["removedTests"], [{"root": "checkout", "file": "selected_test.go"}])

            results = []
            for root, tests in ((original, True), (mirror, False)):
                scope = oracle_test_scope.Scope({"checkout": root}, fixed)
                packages = oracle_test_scope.graph(go, root, env, ("./...",), (), args.timeout, tests=tests)
                selected = scope.selected_sources(packages, tests)
                with scale.lsp(args, env, root, "independent", scratch, None, profile_env={}) as peer:
                    peer.initialize(root)
                    answer = acceptance_navigation.query(peer, root, spec, scope, selected)
                results.append(answer["references"])
        declaration = ["checkout", "selected.go", 1, 23, 1, 27]
        self.assertEqual(results, [[declaration, ["checkout", "selected.go", 6, 18, 6, 22]], [declaration]])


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
            (repo / "go.work").write_text("go 1.26.11\n\nuse .\n", encoding="utf-8")
            (repo / ".gitignore").write_text("/go.work.sum\n", encoding="utf-8")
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
            assets = root / "fixture-inputs"
            assets.mkdir()
            checksum = assets / "fixture-go.work.sum"
            checksum.write_text("pinned workspace checksums\n", encoding="utf-8")
            checksum_digest = scale.digest(checksum)
            source_patch = assets / "fixture.patch"
            source_patch.write_text("diff --git a/a/source.go b/a/source.go\n--- a/a/source.go\n+++ b/a/source.go\n"
                                    "@@ -1,4 +1,5 @@\n package a\n+// Fixture patch.\n var X = 1\n var Y = 2\n var Z = 3\n",
                                    encoding="utf-8")
            patch_digest = scale.digest(source_patch)
            patched_source = assets / "expected.go"
            patched_source.write_text("package a\n// Fixture patch.\nvar X = 1\nvar Y = 2\nvar Z = 3\n", encoding="utf-8")
            changed = {"a/source.go": scale.digest(patched_source)}
            fixture = {"id": "fixture", "repository": "https://example.invalid/repository.git", "revision": revision,
                       "sourceCounts": {"trackedFiles": 8, "trackedGoFiles": 4},
                       "rootModule": {"gitBlob": scale.git(repo, "rev-parse", "HEAD:go.mod", env=env)},
                       "committedWorkspace": {"gitBlob": scale.git(repo, "rev-parse", "HEAD:go.work", env=env)},
                       "workspaceChecksumFile": {"name": checksum.name, "sha256": checksum_digest},
                       "sourcePatch": {"name": source_patch.name, "sha256": patch_digest, "files": changed},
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
                self.assertEqual(prepared["trackedFiles"], 8)
                self.assertEqual(len(prepared["queryPoints"]), 12)
                self.assertEqual(prepared["patches"], [checksum_digest, patch_digest])
                self.assertEqual(prepared["sourcePatchFiles"], changed)
                copied = output / "repository/go.work.sum"
                self.assertEqual(copied.read_bytes(), checksum.read_bytes())
                source, _ = shared_index_oracle.read_campaign_queries(output, ["aX"])
                shared_index_oracle.verify_prepared_checkout(copied.parent, source, env)
                copied.write_text("different checksums\n", encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "differs from the pinned source and fixture inputs"):
                    shared_index_oracle.verify_prepared_checkout(copied.parent, source, env)
                copied.write_bytes(checksum.read_bytes())
                other = copied.parent / "unregistered"
                other.touch()
                with self.assertRaisesRegex(ValueError, "differs from the pinned source and fixture inputs"):
                    shared_index_oracle.verify_prepared_checkout(copied.parent, source, env)
                other.unlink()
                modified = copied.parent / "a/source.go"
                self.assertEqual(modified.read_bytes(), patched_source.read_bytes())
                modified.write_text("package a\n", encoding="utf-8")
                scale.git(copied.parent, "add", "a/source.go", env=env)
                with self.assertRaisesRegex(ValueError, "differs from the pinned source and fixture inputs"):
                    shared_index_oracle.verify_prepared_checkout(copied.parent, source, env)
                modified.write_bytes(patched_source.read_bytes())
                scale.git(copied.parent, "add", "a/source.go", env=env)
                shared_index_oracle.verify_prepared_checkout(copied.parent, source, env)
                checksum.write_text("a substituted fixture asset\n", encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "workspace checksum input differs from its manifest digest"):
                    shared_index_oracle.main(args + ["--prepared", str(root / "rejected")])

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
            with self.assertRaisesRegex(ValueError, "invalid acceptance query targets: aX"):
                shared_index_oracle.acceptance_query_points(root, [dict(queries[0], targets=["windows/arm64"]), *queries[1:]], tracked)
            with self.assertRaisesRegex(ValueError, "invalid acceptance query profiles: aX"):
                shared_index_oracle.acceptance_query_points(root, [dict(queries[0], profiles=["pure", "pure"]), *queries[1:]], tracked)
            (root / "a" / "go.mod").write_text("module example.test/nested\n", encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "crosses a nested module: aX"):
                shared_index_oracle.acceptance_query_points(root, queries, tracked)


class CampaignVerdictTests(unittest.TestCase):
    def setUp(self):
        self.digest = "a" * 64
        self.revision = "b" * 40
        self.source = {"format": 1, "corpora": [{"id": "fixture", "revision": "c" * 40}]}
        self.source_digests = {"fixture": self.digest}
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
        return acceptance_verdict.reduce(self.plan, self.digest, list(records), self.source, self.source_digests)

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

    def test_malformed_probe_evidence_blocks_only_its_cell(self):
        second = dict(deepcopy(self.case), id="fixture/second")
        self.plan["cells"].append(second)
        malformed = dict(deepcopy(self.evidence), cell=second["id"], probes=[])
        result = self.verdict(self.evidence, malformed)
        self.assertEqual(result["status"], "BLOCKED")
        self.assertEqual(result["cells"][self.case["id"]]["status"], "PASS")
        self.assertIn("keyed by probe id", result["cells"][second["id"]]["reason"])
        summary, = result["byCorpusProfile"]
        self.assertEqual(summary["cellsWithProbeEvidence"], 1)
        self.assertEqual(summary["requiredCells"], 2)
        self.assertEqual(summary["expectedProbes"], 4)
        self.assertEqual(summary["probes"]["total"], 2)
        self.assertEqual(summary["fallbackRate"], 0)

    def test_plan_cannot_substitute_a_different_fixture_pin(self):
        self.case["identity"]["fixtureRevision"] = "0" * 40
        self.evidence["identity"] = deepcopy(self.case["identity"])
        with self.assertRaisesRegex(ValueError, "does not match the pinned acceptance source"):
            self.verdict(self.evidence)

    def test_plan_requires_every_pinned_fixture_input(self):
        checksum, patch_digest = "d" * 64, "e" * 64
        self.source["corpora"][0].update(workspaceChecksumFile={"name": "fixture-go.work.sum", "sha256": checksum},
                                         sourcePatch={"name": "fixture.patch", "sha256": patch_digest})
        with self.assertRaisesRegex(ValueError, "does not match the pinned fixture inputs"):
            self.verdict(self.evidence)
        self.case["identity"]["patches"] = [checksum]
        with self.assertRaisesRegex(ValueError, "does not match the pinned fixture inputs"):
            self.verdict(self.evidence)
        self.case["identity"]["patches"] = [checksum, patch_digest]
        self.evidence["identity"] = deepcopy(self.case["identity"])
        self.assertEqual(self.verdict(self.evidence)["status"], "PASS")
        self.case["identity"]["patches"] = ["0" * 64]
        with self.assertRaisesRegex(ValueError, "does not match the pinned fixture inputs"):
            self.verdict(self.evidence)

    def test_host_evidence_rejects_an_edited_replay(self):
        key = "fixture/single/indexed"
        expected_definition = ["modcache", "example.test/dep@v1.0.0/dep.go"]
        membership = {"example.test/source": {"directory": ".", "goFiles": {"optional.go": False},
                                                "imports": {"strings": False}}}
        recipe = {"target": "linux/arm64", "moduleMode": "readonly", "cgo": False, "indexTests": False, "tags": [],
                  "root": ".", "workspace": "off", "selection": "main-modules",
                  "indexedRefusals": {"refusal": "unsupported_index_query"},
                  "definitionFiles": {"definition": expected_definition}, "packageMembership": membership}
        cell = dict(self.case, id=key, frontend="indexed",
                    identity=dict(self.case["identity"], profile="single"),
                    probes=acceptance_suite.expected_probes(["definition"], "indexed", recipe))
        plan = dict(self.plan, cells=[cell])
        identity = cell["identity"]
        query = {"id": "definition", "file": "source.go", "operations": ["definition"]}
        refused_query = {"id": "refusal", "file": "query_test.go", "operations": ["definition", "references"]}
        points = {row["id"]: {"file": row["file"], "byteOffset": 10, "position": {"line": 1, "character": 0}}
                  for row in (query, refused_query)}
        fixture = self.source["corpora"][0]
        counts = {"trackedFiles": 4, "trackedGoFiles": 2}
        fixture.update(sourceCounts=counts, rootModule={"gitBlob": "4" * 40},
                       licenseFiles=[{"path": "LICENSE", "gitBlob": "5" * 40}])
        source = {"corpus": "fixture", "revision": identity["fixtureRevision"], "sourceManifestSHA256": self.digest,
                  "gitBlobs": {"go.mod": "4" * 40, "LICENSE": "5" * 40}, "queryPoints": points, **counts}
        report = {"host": identity["host"], "archiveSHA256": identity["archiveSHA256"],
                  "candidateSHA256": identity["candidateSHA256"], "backendSHA256": identity["backendSHA256"],
                  "candidateRevision": self.revision, "selection": "pinned", "sdkSHA256": identity["sdkSHA256"], "controls": {}}
        with tempfile.TemporaryDirectory(prefix="acceptance-host-audit-") as directory:
            root = Path(directory).resolve()
            queries_path, profiles_path = root / "queries.json", root / "profiles.json"
            scale.dump(queries_path, {"format": 1, "corpora": {"fixture": {"queries": [query, refused_query]}}})
            scale.dump(profiles_path, {"format": 1, "defaults": {}, "corpora": {"fixture": {"single": recipe}}})
            source["queryCatalogSHA256"] = scale.manifest_entry_digest(queries_path, "fixture")
            scope = root / "fixture/single"
            scope.mkdir(parents=True)
            source_path = scope.parent / "source.json"
            scale.dump(source_path, source)
            identity["fixtureSHA256"] = scale.digest(source_path)
            plan_path = root / "plan.json"
            oracle_path = scope / "oracle.json"
            replay_path = scope / "indexed-replay.json"
            scope_path = scope / "scope.json"
            scale.dump(scope_path, dict(recipe, profileID="single",
                                        profileManifestSHA256=scale.manifest_entry_digest(profiles_path, "fixture"),
                                        directoryFilters=[],
                                        original={"roots": {"checkout": "/prepared/source"}, "workspace": "off", "patterns": ["./..."]},
                                        mirror={"roots": {"checkout": "/prepared/mirror"}}))
            identity["scopeSHA256"] = scale.digest(scope_path)
            scale.dump(plan_path, plan)
            proof = {"packages": 1, "productionGraphSHA256": self.digest, "removedTestOnlyPackages": [],
                     "removedTests": [{"root": "checkout", "file": "selected_test.go"}]}
            checkout = {"beforeSHA256": self.digest, "afterSHA256": self.digest}
            preparation_path = scope / "preparation.json"
            preparation = {"status": "PASS", "scopeSHA256": identity["scopeSHA256"], "sdkSHA256": identity["sdkSHA256"],
                           "corpus": "fixture", "profile": "single", "sourceRevision": identity["fixtureRevision"],
                           "queries": [query["id"]], "checkout": checkout, "testExcludedProof": proof,
                           "mainModules": [{"directory": ".", "path": "example.test/source", "goVersion": "1.27"}],
                           "offlineGoEnvironment": oracle_test_scope.OFFLINE, "directoryFilters": []}
            scale.dump(preparation_path, preparation)
            native = {"status": "PASS", "scopeSHA256": identity["scopeSHA256"], "corpus": "fixture",
                      "sourceRevision": identity["fixtureRevision"], "analysisTarget": identity["target"],
                      "queryCatalogSHA256": source["queryCatalogSHA256"],
                      "queries": ["definition"], "indexTests": False, "packages": 1, "testExcludedProof": proof,
                      "tools": {name: identity[name] for name in ("backendSHA256", "sdkSHA256")}}
            native["answers"] = {"definition": {"definition": [[*expected_definition, 0, 0, 0, 3]]}}
            native["checkouts"] = {"source": checkout, "mirror": {"beforeSHA256": "e" * 64, "afterSHA256": "e" * 64}}
            native["packageMembership"] = membership
            scale.dump(oracle_path, native)
            refusal = dict(self.evidence["probes"]["refusal"], operations={
                operation: self.evidence["probes"]["refusal"] for operation in ("definition", "references")})
            replay = {"status": "PASS", "frontend": "indexed", "corpus": "fixture", "analysisTarget": identity["target"],
                      "candidateSHA256": identity["candidateSHA256"], "scopeSHA256": identity["scopeSHA256"],
                      "nativeOracleSHA256": scale.digest(oracle_path), "check": "navigation", "differences": {},
                      "answers": deepcopy(native["answers"]), "refusals": {"refusal": refusal},
                      "context": {"engine": "shared-index", "scope": {"mainModules": 1, "savedFiles": True,
                                                                     "tests": False, "cgoEnabled": False,
                                                                     "goos": "linux", "goarch": "arm64", "buildTags": []},
                                  "profileKey": self.digest, "identity": {"contextId": "indexed-context",
                                                                         "backendEpoch": 1, "generation": 1}},
                      "checkout": checkout, "packageMembership": membership,
                      "toolCatalog": [{"name": "goplsd_index_" + name, "inputSchema": {"properties": dict.fromkeys(fields, {})}}
                                      for name, fields in (("definition", ("uri", "byteOffset")),
                                                           ("references", ("uri", "byteOffset", "includeDeclaration")),
                                                           ("batch", ("queries",)))]}
            record = dict(self.evidence, cell=key, frontend="indexed", identity=identity, planSHA256=scale.digest(plan_path),
                          probes=acceptance_cell.observed_probes(replay, native))
            report_path = root / "report.json"

            def pack(row):
                scale.dump(replay_path, row)
                record["rawSHA256"] = scale.digest(replay_path)
                scale.dump(scope / "indexed-cell.json", record)
                report["cells"] = acceptance_verdict.reduce(plan, scale.digest(plan_path), [record],
                                                            self.source, self.source_digests)["cells"]
                scale.dump(report_path, report)

            def verify(profiles=("fixture/single",)):
                acceptance_suite.verify_host_evidence(report_path, report, profiles, self.source, self.source_digests)

            pack(replay)
            with (patch.object(acceptance_profiles, "load_recipe", return_value=(recipe, ["."], [query])),
                  patch.object(acceptance_profiles, "corpus_queries", return_value=[query, refused_query]),
                  patch.object(shared_index_oracle, "ACCEPTANCE_QUERIES", queries_path),
                  patch.object(acceptance_profiles, "PROFILES", profiles_path)):
                verify()
                source_path.unlink()
                with self.assertRaisesRegex(ValueError, "missing prepared source record"):
                    verify()
                scale.dump(source_path, dict(source, trackedGoFiles=1))
                with self.assertRaisesRegex(ValueError, "source record differs from the pinned"):
                    verify()
                moved = dict(points, definition=dict(points["definition"], byteOffset=11))
                scale.dump(source_path, dict(source, queryPoints=moved))
                with self.assertRaisesRegex(ValueError, "recorded fixture digest"):
                    verify()
                scale.dump(source_path, source)
                substituted = dict(preparation["mainModules"][0], directory="foreign")
                scale.dump(preparation_path, dict(preparation, mainModules=[substituted]))
                with self.assertRaisesRegex(ValueError, "pinned main module directories"):
                    verify()
                scale.dump(preparation_path, dict(preparation, offlineGoEnvironment={"GOPROXY": "direct"}))
                with self.assertRaisesRegex(ValueError, "preparation record does not match"):
                    verify()
                scale.dump(preparation_path, preparation)
                verify()
                for selection in ("pinned", "corpus"):
                    report.update(selection=selection, sdkSHA256="f" * 64)
                    with self.subTest(selection=selection), self.assertRaisesRegex(ValueError, "different native archive"):
                        verify()
                    report["sdkSHA256"] = identity["sdkSHA256"]
                    verify()
                for altered in (dict(native, testExcludedProof=None), dict(native, testExcludedProof=dict(proof, removedTests=[])),
                                dict(native, checkouts={"source": checkout})):
                    with self.subTest(altered=altered), self.assertRaisesRegex(ValueError, "test-free mirror"):
                        scale.dump(oracle_path, altered)
                        acceptance_suite.verify_frozen_scope(root, scope_path, oracle_path, cell)
                incomplete = {"definition": dict(native["answers"]["definition"], references=[])}
                scale.dump(oracle_path, dict(native, answers=incomplete))
                with self.assertRaisesRegex(ValueError, "lacks the pinned query operations"):
                    acceptance_suite.verify_frozen_scope(root, scope_path, oracle_path, cell)
                scale.dump(oracle_path, native)
                pack(dict(replay, toolCatalog=replay["toolCatalog"][:-1]))
                with self.assertRaisesRegex(ValueError, "tool catalog differs from the admitted profile"):
                    verify()
                changed_schema = deepcopy(replay)
                changed_schema["toolCatalog"][1]["inputSchema"]["properties"].pop("includeDeclaration")
                pack(changed_schema)
                with self.assertRaisesRegex(ValueError, "tool catalog does not describe the required query inputs"):
                    verify()
                replay_path.write_text("{}", encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "missing or changed raw replay evidence"):
                    verify()
                different = deepcopy(replay)
                different["answers"]["definition"]["definition"][0][-1] += 1
                for malformed in (different, dict(replay, answers={}), dict(replay, answers=[]),
                                  dict(replay, checkout={**checkout, "afterSHA256": "d" * 64}),
                                  dict(replay, packageMembership={}),
                                  dict(replay, context=dict(replay["context"], scope=dict(replay["context"]["scope"], mainModules=0)))):
                    with self.subTest(replay=malformed):
                        pack(malformed)
                        with self.assertRaisesRegex(ValueError, "raw replay .*cell"):
                            verify()
                context = replay["context"]
                for field, altered in (("savedFiles", False), ("tests", True), ("cgoEnabled", True),
                                       ("goarch", "amd64"), ("buildTags", ["foreign"])):
                    with self.subTest(field=field):
                        pack(dict(replay, context=dict(context, scope=dict(context["scope"], **{field: altered}))))
                        with self.assertRaisesRegex(ValueError, "different source profile"):
                            verify()
                for field, altered in (("profileKey", ""), ("identity", {"contextId": "indexed-context", "generation": 1})):
                    with self.subTest(field=field):
                        pack(dict(replay, context=dict(context, **{field: altered})))
                        with self.assertRaisesRegex(ValueError, "lacks profile or generation provenance"):
                            verify()
                for operations in ({"definition": refusal["operations"]["definition"]},
                                   dict(refusal["operations"], references=dict(refusal["operations"]["references"], fallback=True))):
                    with self.subTest(operations=operations):
                        altered = dict(refusal, operations=operations)
                        record["probes"]["refusal"] = altered
                        pack(dict(replay, refusals={"refusal": altered}))
                        with self.assertRaisesRegex(ValueError, "matching refusal evidence for each pinned operation"):
                            verify()
                record["probes"]["refusal"] = refusal
                pack(replay)
                with self.assertRaisesRegex(ValueError, "broker inventory limit differs"):
                    limited = dict(replay, runtime={"inventoryLimitBytes": 512 << 20})
                    acceptance_suite.verify_passing_replay(limited, native, cell, record, profile=dict(recipe, maxInventoryBytes=768 << 20))
                runtime = {"memoryKind": None, "operations": [{"operation": "definition", "probe": "definition", "status": "returned",
                                                                "round": 0, "startMs": 25, "elapsedMs": 75}]}
                performance = dict(cell, performanceRequired=True, budget={"baselineSHA256": scale.digest(oracle_path)})
                reference = {"referenceLoadBefore": [2.4, 2.5, 2.0], "referenceLoadAfter": [3.1, 2.6, 2.1]}
                timed = dict(replay, runtime=runtime, **reference)
                timed_record = dict(record, metrics={"firstCorrectAnswerMs": 100}, **reference)
                acceptance_suite.verify_passing_replay(timed, native, performance, timed_record, profile=recipe)
                with self.assertRaisesRegex(ValueError, "raw replay timing differs"):
                    acceptance_suite.verify_passing_replay(timed, native, performance,
                                                           dict(timed_record, referenceLoadBefore=[1.0, 2.5, 2.0]), profile=recipe)
                with self.assertRaisesRegex(ValueError, "does not cover every navigation round"):
                    acceptance_suite.verify_passing_replay(timed, native, performance, timed_record,
                                                           profile=dict(recipe, warmRepeats=1))
                with self.assertRaisesRegex(ValueError, "raw replay timing differs"):
                    acceptance_suite.verify_passing_replay(timed, native, performance,
                                                           dict(timed_record, metrics={"firstCorrectAnswerMs": 1}), profile=recipe)
                substitute = "fixture/other/indexed"
                cell["id"] = record["cell"] = substitute
                scale.dump(plan_path, plan)
                record["planSHA256"] = scale.digest(plan_path)
                pack(replay)
                shutil.copytree(scope, root / "fixture/other")
                with self.assertRaisesRegex(ValueError, "cell id differs from its profile and frontend"):
                    verify(("fixture/other",))
                scale.dump(oracle_path, dict(native, packageMembership={}))
                with self.assertRaisesRegex(ValueError, "lacks the pinned package membership"):
                    acceptance_suite.verify_frozen_scope(root, scope_path, oracle_path, cell)
                for paths in ([], [["checkout", expected_definition[1]]], [["modcache", "example.test/dep@v1.1.0/dep.go"]]):
                    native["answers"]["definition"]["definition"] = [[*path, 0, 0, 0, 3] for path in paths]
                    scale.dump(oracle_path, native)
                    with self.subTest(paths=paths), self.assertRaisesRegex(ValueError, "pinned definition file"):
                        acceptance_suite.verify_frozen_scope(root, scope_path, oracle_path, cell)

    def test_host_evidence_binds_recovery_to_the_same_sdk_as_the_suite(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            scale.dump(root / "plan.json", dict(self.plan, cells=[]))
            (root / "controls").mkdir()
            path = root / "controls/repair.json"
            proof = {"control": "repair", "status": "PASS", "candidateSHA256": self.digest, "sourceRevision": "c" * 40,
                     "backend": {"backendSHA256": self.digest, "sdkSHA256": self.digest}}
            scale.dump(path, proof)
            report = {"candidateRevision": self.revision, "candidateSHA256": self.digest, "backendSHA256": self.digest,
                      "cells": {}, "controls": {"repair": {"status": "PASS", "sha256": scale.digest(path)}}}

            def verify():
                acceptance_suite.verify_host_evidence(root / "report.json", report, [], self.source, self.source_digests)

            with (patch.object(acceptance_suite, "controls_for", return_value={"repair": {"corpus": "fixture"}}),
                  patch.object(acceptance_control, "verify_passing_control", return_value=True)):
                for selection in ("pinned", "corpus"):
                    report.update(selection=selection, sdkSHA256=self.digest)
                    verify()
                    report["sdkSHA256"] = "d" * 64
                    with self.subTest(selection=selection), self.assertRaisesRegex(ValueError, "passing mutation control"):
                        verify()

    def test_performance_requires_frozen_budget_and_actual_measurement(self):
        self.case["performanceRequired"] = True
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")
        self.case["budget"] = {"baselineSHA256": self.digest, "max": {"warmP50Ms": 110}, "maxReferenceLoad1Before": 2.0}
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")
        self.evidence["metrics"] = []
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")
        self.evidence["metrics"] = {"warmP50Ms": 110}
        unverified = self.verdict(self.evidence)["cells"][self.case["id"]]
        self.assertEqual(unverified["status"], "BLOCKED")
        self.assertIn("did not verify the frozen baseline", unverified["reason"])
        self.evidence["baselineSHA256"] = self.digest
        self.assertIn("missing reference host load", self.verdict(self.evidence)["cells"][self.case["id"]]["reason"])
        self.evidence.update(referenceLoadBefore=[0.1, 0.1, 0.1], referenceLoadAfter=[1.0, 0.8, 0.5])
        self.evidence["metrics"] = []
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")
        self.evidence["metrics"] = {"warmP50Ms": 111}
        self.assertEqual(self.verdict(self.evidence)["status"], "FAIL")
        self.evidence["metrics"]["warmP50Ms"] = 110
        del self.case["budget"]["maxReferenceLoad1Before"]
        self.assertEqual(self.verdict(self.evidence)["status"], "BLOCKED")
        self.case["budget"]["maxReferenceLoad1Before"] = 2.0
        self.evidence["referenceLoadBefore"][0] = 2.01
        high_load = self.verdict(self.evidence)["cells"][self.case["id"]]
        self.assertEqual(high_load["status"], "BLOCKED")
        self.assertIn("candidate starting load1", high_load["reason"])
        self.evidence["referenceLoadBefore"][0] = 2.0
        self.assertEqual(self.verdict(self.evidence)["status"], "PASS")

    def test_performance_suite_blocks_an_unbudgeted_cell_before_replay(self):
        manifest_path = shared_index_oracle.ACCEPTANCE_SOURCES
        manifest = acceptance_profiles.load(manifest_path)
        fixture = manifest["corpora"][0]
        digest = scale.manifest_entry_digest(manifest_path, fixture["id"])
        digests = acceptance_suite.pinned_digests()
        source_digests = digests["sourceManifestSHA256ByCorpus"]
        archive = {"host": "linux/amd64", **{key: self.digest for key in
                   ("archiveSHA256", "candidateSHA256", "backendSHA256", "sdkSHA256")}}
        identity = dict(self.case["identity"], **archive, corpus=fixture["id"], profile="root",
                        fixtureRevision=fixture["revision"], sourceManifestSHA256=digest,
                        patches=acceptance_verdict.fixture_input_digests(fixture))
        case = dict(self.case, identity=identity, frontend="indexed", seed=42, id=f"{fixture['id']}/root/indexed")
        calibration = {"status": "PASS", "scope": "independent oracle calibration", "candidateRevision": self.revision,
                       "archiveSHA256": archive["archiveSHA256"], "host": archive["host"], "profiles": ["x-tools-current/tools"],
                       **acceptance_suite.corpus_bindings(source_digests, digests)}
        with tempfile.TemporaryDirectory(prefix="frozen-campaign-") as directory:
            root = Path(directory)
            output = root / "output"
            output.mkdir()
            args = SimpleNamespace(performance_plan=root / "input.json", calibration=root / "calibration/report.json",
                                   output=output, sha256=archive["archiveSHA256"])
            plan = dict(self.plan, cells=[case])
            with (patch.object(acceptance_suite, "unpack_candidate", return_value=(self.revision, "go", {}, archive)),
                  patch.object(acceptance_suite, "performance_cell") as replay):
                for flags in ({}, {"performanceRequired": True, "budget": {"baselineSHA256": self.digest, "max": {}}}):
                    with self.subTest(flags=flags):
                        scale.dump(args.performance_plan, dict(plan, cells=[dict(case, **flags)]))
                        result = acceptance_suite.run_performance(args, root, calibration, root)
                        self.assertEqual(result["status"], "BLOCKED")
                        self.assertIn("missing frozen performance", result["cells"][case["id"]]["reason"])
                        self.assertEqual(result["sourceManifestSHA256ByCorpus"], {fixture["id"]: digest})
                        replay.assert_not_called()
                # The plan replays one corpus, so only that corpus's calibration binding counts.
                other = next(corpus for corpus in source_digests if corpus != fixture["id"])
                for field in digests:
                    with self.subTest(field=field):
                        elsewhere = dict(calibration, **{field: dict(calibration[field], **{other: "0" * 64})})
                        result = acceptance_suite.run_performance(args, root, elsewhere, root)
                        self.assertIn("missing frozen performance", result["cells"][case["id"]]["reason"])
                        changed = dict(calibration, **{field: dict(calibration[field], **{fixture["id"]: "0" * 64})})
                        with self.assertRaisesRegex(ValueError, "calibration and plan must match"):
                            acceptance_suite.run_performance(args, root, changed, root)
                replay.assert_not_called()
                case.update(performanceRequired=True, budget={"baselineSHA256": self.digest, "max": {"warmP50Ms": 110}})
                scale.dump(args.performance_plan, plan)
                blocked = acceptance_suite.run_performance(args, root, calibration, root)
                self.assertIn("frozen reference host load1 limit", blocked["cells"][case["id"]]["reason"])
                replay.assert_not_called()
                case["budget"]["maxReferenceLoad1Before"] = 2.0
                scale.dump(args.performance_plan, plan)
                replay.side_effect = ValueError("the retained calibration inputs changed")
                result = acceptance_suite.run_performance(args, root, calibration, root)
                self.assertEqual(result["status"], "BLOCKED")
                self.assertEqual(result["cells"][case["id"]]["reason"], "the retained calibration inputs changed")
                replay.assert_called_once()
            name = "x-tools-analysis-type-error"
            recovery = dict(plan, cells=[], recoveryControls={name: {"maxFirstCorrectAfterRestoreMs": None}})
            scale.dump(args.performance_plan, recovery)
            with (patch.object(acceptance_suite, "unpack_candidate", return_value=(self.revision, "go", {}, archive)),
                  patch.object(acceptance_control, "main") as control):
                result = acceptance_suite.run_performance(args, root, calibration, root)
                self.assertEqual(result["status"], "BLOCKED")
                self.assertEqual(result["recoveryControls"][name]["reason"], "missing or invalid frozen recovery limit")
                control.assert_not_called()

    def test_cli_writes_blocked_verdict_when_required_evidence_is_missing(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-report-") as temporary:
            root = Path(temporary)
            plan, report = root / "plan.json", root / "report.json"
            sources = root / "sources.json"
            scale.dump(sources, self.source)
            self.case["identity"]["sourceManifestSHA256"] = scale.manifest_entry_digest(sources, "fixture")
            scale.dump(plan, self.plan)
            with patch.object(shared_index_oracle, "ACCEPTANCE_SOURCES", sources):
                result = shared_index_oracle.main(["campaign-report", "--plan", str(plan), "--output", str(report)])
            self.assertEqual(result, 1)
            verdict = json.loads(report.read_text(encoding="utf-8"))
            self.assertEqual(verdict["status"], "BLOCKED")
            self.assertIn("missing required cell evidence", verdict["cells"][self.case["id"]]["reason"])


class PackagedCellTests(unittest.TestCase):
    def test_reference_load_settles_within_a_bounded_wait(self):
        high, idle = (3.15, 2.5, 2.0), (2.9, 2.5, 2.0)
        with (patch.object(acceptance_runtime.os, "getloadavg", side_effect=[high, idle], create=True),
              patch.object(acceptance_runtime.time, "monotonic", side_effect=[10, 10, 10]),
              patch.object(acceptance_runtime.time, "sleep") as sleep):
            self.assertEqual(acceptance_runtime.reference_start(3, 5, "calibration"), idle)
            sleep.assert_called_once_with(5)
        with (patch.object(acceptance_runtime.os, "getloadavg", return_value=high, create=True),
              patch.object(acceptance_runtime.time, "monotonic", side_effect=[10, 10, 10, 15]),
              patch.object(acceptance_runtime.time, "sleep") as sleep):
            with self.assertRaisesRegex(ValueError, "candidate starting load1.*exceeds the frozen limit"):
                acceptance_runtime.reference_start(3, 5, "candidate")
            sleep.assert_called_once_with(5)

    def test_recovery_waits_for_reference_load_before_starting_the_control(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-recovery-load-") as temporary:
            root = Path(temporary).resolve()
            output, plan, baseline = (root / name for name in ("result.json", "plan.json", "baseline.json"))
            scale.dump(plan, {"maxReferenceLoad1Before": 3})
            command = ["--control", "x-tools-analysis-type-error", "--backend", str(root / "gopls"),
                       "--backend-manifest", str(root / "manifest.json"), "--output", str(output), "--timeout", "10"]
            for arm, flags in (("calibration", ["--calibrate", "--max-reference-load1", "3"]),
                               ("candidate", ["--broker", str(root / "goplsd"), "--recovery-plan", str(plan),
                                              "--baseline", str(baseline)])):
                with (self.subTest(arm=arm), patch.object(acceptance_control, "run") as run,
                      patch.object(acceptance_runtime, "reference_start", side_effect=ValueError("reference host stayed busy")) as wait):
                    self.assertEqual(acceptance_control.main(command + flags), 1)
                    wait.assert_called_once_with(3, 10, "recovery " + arm)
                    run.assert_not_called()
                    self.assertEqual(acceptance_profiles.load(output)["status"], "BLOCKED")

    def test_native_compiler_preserves_the_macos_sdk_when_resolving_clang(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-cgo-compiler-") as temporary:
            work = Path(temporary).resolve()
            clang = work / "clang"
            clang.write_bytes(b"selected compiler")
            sysroot = work / "macOS SDK"
            sysroot.mkdir()
            settings = sysroot / "SDKSettings.json"
            settings.write_bytes(b"sdk identity")
            default_flags = {"CGO_CFLAGS": "-O2 -g", "CGO_CPPFLAGS": "", "CGO_CXXFLAGS": "-O2 -g", "CGO_LDFLAGS": "-O2 -g"}
            commands = {
                ("/usr/bin/xcrun", "--find", "clang"): str(clang),
                ("/usr/bin/xcrun", "--sdk", "macosx", "--show-sdk-path"): str(sysroot),
                (work / "go", "env", "-json", *default_flags): json.dumps(default_flags),
                (clang, "--version"): "Test clang",
                (work / "go", "env", "GOROOT"): str(work),
            }
            with (patch.object(acceptance_profiles.sys, "platform", "darwin"),
                  patch.object(acceptance_profiles.shutil, "which", return_value="/usr/bin/clang"),
                  patch.object(acceptance_profiles.scale, "run", side_effect=lambda *args, **kwargs: commands[args])):
                env, proof = acceptance_profiles.native_compiler(work / "go", {"PATH": "/usr/bin"}, "clang", 30)
                self.assertEqual(env["CC"], str(clang))
                self.assertEqual(env["CGO_CPPFLAGS"], f"-isysroot '{sysroot}'")
                self.assertEqual(env["CGO_LDFLAGS"], f"-O2 -g -isysroot '{sysroot}'")
                self.assertEqual(proof["sysroot"], {"settings": str(settings), "sha256": scale.digest(settings)})
                spec = {"target": "darwin/arm64", "moduleMode": "readonly", "cgo": True, "moduleCache": str(work),
                        "compilerEnvironment": env, "compiler": proof}
                actual, _ = shared_index_oracle.campaign_environment(work / "go", spec, work, 30)
                self.assertEqual(actual["CGO_CPPFLAGS"], env["CGO_CPPFLAGS"])
                settings.write_bytes(b"different sdk")
                with self.assertRaisesRegex(ValueError, "macOS SDK differs"):
                    shared_index_oracle.campaign_environment(work / "go", spec, work, 30)

    def test_cgo_preparation_stops_on_a_failed_offline_compile(self):
        packages = ["crypto", "crypto/kzg4844"]
        offline = {"GOPROXY": "off", "GOTOOLCHAIN": "local"}
        failure = SimpleNamespace(returncode=1, stdout="fatal error: 'stdlib.h' file not found\n")
        with tempfile.TemporaryDirectory(prefix="acceptance-cgo-preflight-") as temporary:
            root = Path(temporary)
            with patch.object(acceptance_profiles.subprocess, "run", return_value=failure) as run:
                with self.assertRaisesRegex(ValueError, "offline cgo compilation failed.*") as error:
                    acceptance_profiles.compile_cgo(root / "go", root, root, offline, ["ckzg"], packages, 30)
                self.assertIn("'stdlib.h' file not found", str(error.exception))
                command = run.call_args.args[0]
                self.assertEqual(command[1:3], ["test", "-c"])
                self.assertEqual(command[-2:], ["./crypto", "./crypto/kzg4844"])
                self.assertEqual(run.call_args.kwargs["env"]["GOPROXY"], "off")

    def test_native_barrier_admits_a_tool_only_workspace_module(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-tool-module-") as temporary:
            work = Path(temporary).resolve()
            root = work / "checkout"
            tools = root / "tools"
            tools.mkdir(parents=True)
            (root / "go.mod").write_text("module example.test/source\n\ngo 1.26.11\n", encoding="utf-8")
            (root / "go.work").write_text("go 1.26.11\n\nuse (\n .\n ./tools\n)\n", encoding="utf-8")
            (root / "source.go").write_text("package source\n", encoding="utf-8")
            (tools / "go.mod").write_text("module example.test/tools\n\ngo 1.26.11\n", encoding="utf-8")
            (tools / "tools.go").write_text("//go:build tools\n\npackage tools\n", encoding="utf-8")
            go = scale.resolve_go(scale.absolute_program("go"))
            env = dict(scale.environment(work, go, offline=True), GOWORK=str(root / "go.work"), GOFLAGS="-mod=readonly")
            result = acceptance_profiles.prepare_native_inputs(go, root, [".", "tools"], env, env, [], 30)
            self.assertEqual(result, {"status": "PASS", "packagesByModule": {".": 1, "tools": 0}})
            result = acceptance_profiles.prepare_native_inputs(go, root, ["tools"], env, env, [], 30)
            self.assertEqual(result["status"], "BLOCKED")
            self.assertIn("empty across the selected main modules", result["reason"])

    def test_inventory_measures_selected_source_bytes_by_root(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-inventory-bytes-") as temporary:
            root = Path(temporary).resolve()
            checkout, cache = root / "checkout", root / "modcache"
            checkout.mkdir()
            cache.mkdir()
            (checkout / "main.go").write_bytes(b"package main\n")
            (cache / "dep.go").write_bytes(b"package dep\nconst Value = 1\n")
            (cache / "not-selected.go").write_bytes(b"unused")
            scope = oracle_test_scope.Scope({"checkout": checkout}, {"modcache": cache})
            inventory = acceptance_profiles.profile_inventory({}, scope, {("checkout", "main.go"), ("modcache", "dep.go")})
            self.assertEqual(inventory["goFilesByRoot"], {"checkout": 1, "modcache": 1})
            self.assertEqual(inventory["goFileBytesByRoot"], {"checkout": 13, "modcache": 28})

    def test_explicit_filters_preserve_the_selected_modules_packages_and_assets(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-filter-inputs-") as temporary:
            root = Path(temporary).resolve()
            frontend = root / "frontend"
            frontend.mkdir()
            packages = {"app": {"Dir": str(root), "GoFiles": ["main.go"]}}
            modules = [root]
            filters = ["-frontend"]

            def verify(graph=packages, main=modules, tests=True):
                acceptance_profiles.verify_filter_inputs(root, graph, main, filters, tests=tests)

            verify()
            with self.assertRaisesRegex(ValueError, "selected main module"):
                verify(main=[frontend])
            with self.assertRaisesRegex(ValueError, "selected Go package"):
                verify({"app/frontend": {"Dir": str(frontend)}})
            with self.assertRaisesRegex(ValueError, "selected build input"):
                verify({"app": dict(packages["app"], EmbedFiles=["frontend/asset.txt"])})
            test_source = {"app": dict(packages["app"], TestGoFiles=["frontend/embedded_test.go"])}
            verify(test_source, tests=False)
            with self.assertRaisesRegex(ValueError, "selected build input"):
                verify(test_source)
            test_embed = {"app": dict(packages["app"], XTestEmbedFiles=["frontend/test-data.txt"])}
            with self.assertRaisesRegex(ValueError, "selected build input"):
                verify(test_embed)

    def test_candidate_archive_revision_and_both_executables_are_bound(self):
        args = SimpleNamespace(archive=Path("fixture.zip"), broker=Path("goplsd"), backend=Path("gopls"),
                               backend_manifest=Path("gopls.manifest.json"))
        plan = {"candidateRevision": "b" * 40}
        identity = {"archiveSHA256": "a" * 64, "host": "darwin/arm64"}
        manifest = {"goos": "darwin", "goarch": "arm64", "dirty": False, "revision": plan["candidateRevision"],
                    "backend": {"binarySHA256": "d" * 64}, "files": {"bin/goplsd": {"sha256": "c" * 64}}}
        tools = {"backendSHA256": "d" * 64, "sdkSHA256": "e" * 64}
        with (patch.object(acceptance_cell.release, "verify_archive", return_value=manifest) as verify,
              patch.object(acceptance_cell.scale, "digest", return_value="c" * 64),
              patch.object(acceptance_navigation, "native_tools", return_value=tools)):
            self.assertEqual(acceptance_cell.package_identity(args, plan, identity, Path("go")),
                             dict(tools, candidateSHA256="c" * 64))
            verify.assert_called_once_with(args.archive, identity["archiveSHA256"], engine=False)
            mismatches = {"revision": "0" * 40, "backend": {"binarySHA256": "0" * 64},
                          "files": {"bin/goplsd": {"sha256": "0" * 64}}}
            for field, value in mismatches.items():
                with self.subTest(field=field):
                    with patch.dict(manifest, {field: value}), self.assertRaisesRegex(ValueError, "differ from the pinned native package"):
                        acceptance_cell.package_identity(args, plan, identity, Path("go"))

    def test_smoke_checks_the_released_parser_and_selected_platform_file(self):
        _, ptah = acceptance_smoke.SMOKE["ptah-current"]
        result = {"answers": {ptah: {"definition": [["modcache", "ptah.run/sqlsyntax@v0.2.0/pgsyntax/example.go", 1, 0, 1, 4]]}}}
        acceptance_smoke.assert_scope("ptah-current", "linux/amd64", result)
        result["answers"][ptah]["definition"][0] = ["checkout", "sqlsyntax/pgsyntax/example.go", 1, 0, 1, 4]
        with self.assertRaisesRegex(ValueError, "pinned released SQL parser"):
            acceptance_smoke.assert_scope("ptah-current", "linux/amd64", result)
        _, tailscale = acceptance_smoke.SMOKE["tailscale"]
        result = {"answers": {tailscale: {"definition": [["checkout", "atomicfile/atomicfile_windows.go", 1, 0, 1, 6]]}}}
        acceptance_smoke.assert_scope("tailscale", "windows/amd64", result)
        with self.assertRaisesRegex(ValueError, "selected platform source"):
            acceptance_smoke.assert_scope("tailscale", "linux/amd64", result)

    def test_smoke_selects_dependencies_of_newly_included_children(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-smoke-scope-") as temporary:
            scratch = Path(temporary).resolve()
            root = scratch / "source"
            root.mkdir()
            (root / "go.mod").write_text("module example.test/closure\n\ngo 1.26.11\n", encoding="utf-8")
            packages = {"probe": ("probe", 'import _ "example.test/closure/dep"'), "dep": ("dep", ""),
                        "dep/child": ("child", 'import _ "example.test/closure/more"'), "more": ("more", ""),
                        "unrelated": ("unrelated", "")}
            for path, (name, imports) in packages.items():
                directory = root / path
                directory.mkdir(parents=True, exist_ok=True)
                (directory / "file.go").write_text(f"package {name}\n{imports}\n", encoding="utf-8")
            go = scale.resolve_go(scale.absolute_program("go"))
            env = scale.environment(scratch, go, offline=True)
            env.update(GOWORK="off", GOFLAGS="-mod=readonly")
            Path(env["HOME"]).mkdir()
            patterns, directories = acceptance_profiles.local_dependency_scope(go, root, env, ["probe"], 30)
            self.assertEqual(directories, ["dep", "more", "probe"])
            self.assertEqual(patterns, ["./dep/...", "./more/...", "./probe/..."])

    def test_pinned_profiles_cover_all_corpora_and_query_origins(self):
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)["corpora"]
        sources = acceptance_profiles.load(shared_index_oracle.ACCEPTANCE_SOURCES)["corpora"]
        queries = acceptance_profiles.load(shared_index_oracle.ACCEPTANCE_QUERIES)["corpora"]
        self.assertEqual(set(catalog), {fixture["id"] for fixture in sources})
        for fixture in sources:
            corpus = fixture["id"]
            covered = set()
            for name in catalog[corpus]:
                profile, modules, selected = acceptance_profiles.load_recipe({"corpus": corpus}, name)
                self.assertTrue(profile["target"] in shared_index_oracle.ANALYSIS_TARGETS or
                                profile["target"] == "host" and profile["cgo"])
                self.assertTrue(all(query["module"] in modules for query in selected))
                covered.update(query["id"] for query in selected)
                covered.update(profile.get("indexedRefusals", {}))
            self.assertEqual(covered, {query["id"] for query in queries[corpus]["queries"]}, corpus)

    def test_kubernetes_profiles_keep_the_full_vendored_workspace(self):
        definitions = {
            "deployment-api": ["checkout", "staging/src/k8s.io/api/apps/v1/types.go"],
            "scheduler-pod-type": ["checkout", "staging/src/k8s.io/api/core/v1/types.go"],
            "scheduler-pod-deepcopy": ["checkout", "staging/src/k8s.io/api/core/v1/zz_generated.deepcopy.go"],
            "scheduler-client-interface": ["checkout", "staging/src/k8s.io/client-go/kubernetes/clientset.go"],
            "scheduler-object-metadata": ["checkout", "staging/src/k8s.io/apimachinery/pkg/apis/meta/v1/types.go"],
            "scheduler-vendor-klog": ["checkout", "vendor/k8s.io/klog/v2/contextual.go"],
        }
        profiles = (("staging-vendor", True), ("staging-vendor-without-tests", False))
        for name, tests in profiles:
            with self.subTest(profile=name):
                recipe, modules, queries = acceptance_profiles.load_recipe({"corpus": "kubernetes"}, name)
                self.assertEqual((recipe["workspace"], recipe["selection"], recipe["moduleMode"], recipe["indexTests"]),
                                 ("committed", "main-modules", "vendor", tests))
                self.assertEqual(len(modules), 36)
                for module in (".", "staging/src/k8s.io/api", "staging/src/k8s.io/apimachinery", "staging/src/k8s.io/client-go"):
                    self.assertIn(module, modules)
                self.assertEqual(recipe["definitionFiles"], definitions)
                by_id = {probe["id"]: probe for probe in queries}
                self.assertEqual(by_id["scheduler-pod-deepcopy"]["operations"], ["definition", "references"])
                self.assertIn("scheduler-vendor-klog", by_id)
                self.assertNotIn("vendor-klog-origin", by_id)
                self.assertEqual("set-generic-test" in by_id, tests)
                refusals = {"vendor-klog-origin": "unsupported_index_query"}
                if not tests:
                    refusals["set-generic-test"] = "unsupported_index_query"
                    self.assertEqual(recipe["hybridRefusals"], {"set-generic-test": "unsupported_index_query"})
                self.assertEqual(recipe["indexedRefusals"], refusals)

    def test_kubernetes_staging_api_uses_its_own_module_and_local_replacement(self):
        profile, modules, queries = acceptance_profiles.load_recipe({"corpus": "kubernetes"}, "staging-api")
        self.assertEqual((profile["workspace"], profile["selection"], profile["moduleMode"], modules),
                         ("off", "anchor-packages", "readonly", ["staging/src/k8s.io/api"]))
        self.assertEqual({query["id"] for query in queries},
                         {"api-pod-type", "api-pod-deepcopy", "api-runtime-object", "api-taint-string-test"})
        self.assertEqual(profile["definitionFiles"]["api-pod-deepcopy"], ["checkout", "core/v1/zz_generated.deepcopy.go"])
        self.assertEqual(profile["definitionFiles"]["api-runtime-object"],
                         ["repository", "staging/src/k8s.io/apimachinery/pkg/runtime/interfaces.go"])

    def test_cilium_profile_pins_generated_definitions_and_admitted_vendor_sources(self):
        recipe, _, queries = acceptance_profiles.load_recipe({"corpus": "cilium"}, "linux-vendor")
        self.assertEqual((recipe["target"], recipe["cgo"], recipe["moduleMode"], recipe["tags"]),
                         ("linux/amd64", False, "vendor", ["osusergo"]))
        self.assertEqual(recipe["definitionFiles"], {
            "k8s-generated-backend-copy": ["checkout", "pkg/k8s/zz_generated.deepcopy.go"],
            "k8s-vendor-runtime-object": ["checkout", "vendor/k8s.io/apimachinery/pkg/runtime/interfaces.go"],
            "aws-vendor-instance-type-info": ["checkout", "vendor/github.com/aws/aws-sdk-go-v2/service/ec2/types/types.go"],
            "endpoint-generated-model": ["checkout", "api/v1/models/endpoint.go"],
        })
        probes = acceptance_suite.expected_probes([query["id"] for query in queries], "indexed", recipe)
        self.assertNotIn("vendor-runtime-object-origin", {query["id"] for query in queries})
        self.assertEqual(probes["vendor-runtime-object-origin"], {"outcome": "REFUSE", "errorCode": "unsupported_index_query"})

    def test_hugo_profiles_pin_the_two_deploy_definitions_and_the_same_wasm_assets(self):
        assets = ["wasm/avif.wasm", "wasm/quickjs.wasm", "wasm/renderkatex.wasm", "wasm/webp.wasm"]
        for profile, tags, filename in (("default", [], "deploy_off.go"), ("deploy", ["withdeploy"], "deploy.go")):
            with self.subTest(profile=profile):
                recipe, _, queries = acceptance_profiles.load_recipe({"corpus": "hugo"}, profile)
                self.assertEqual((recipe["cgo"], recipe["workspace"], recipe["tags"]), (False, "off", tags))
                self.assertEqual(recipe["definitionFiles"]["hugo-deploy-command"], ["checkout", f"commands/{filename}"])
                self.assertEqual(recipe["embedFiles"], {"github.com/gohugoio/hugo/internal/warpc": assets})
                self.assertTrue({"hugo-deploy-command", "hugo-wasm-webp"} <= {query["id"] for query in queries})

    def test_grafana_profiles_keep_full_workspace_and_an_independent_logger_module(self):
        def load(name):
            return acceptance_profiles.load_recipe({"corpus": "grafana"}, name)

        complete, modules, queries = load("committed-workspace")
        filtered, filtered_modules, filtered_queries = load("filtered-workspace")
        logger, logger_modules, logger_queries = load("logger-module")
        self.assertEqual(len(modules), 44)
        self.assertEqual((complete["selection"], filtered["selection"]), ("main-modules", "main-modules"))
        self.assertEqual((filtered_modules, filtered_queries), (modules, queries))
        self.assertEqual(filtered["directoryFilters"], ["-public/app/features"])
        self.assertEqual((complete["maxInventoryBytes"], filtered["maxInventoryBytes"]), (768 << 20, 768 << 20))
        self.assertEqual(complete["definitionFiles"], filtered["definitionFiles"])
        self.assertEqual(complete["definitionFiles"], {
            "settings-workspace-logger": ["checkout", "pkg/infra/log/log.go"],
            "server-generated-routes-loader": ["checkout", "pkg/server/wire_gen.go"],
        })
        self.assertEqual((logger["workspace"], logger_modules), ("off", ["pkg/infra/log"]))
        self.assertNotIn("maxInventoryBytes", logger)
        self.assertEqual({query["module"] for query in logger_queries}, {"pkg/infra/log"})

    def test_tailscale_profiles_pin_the_ssh_feature_and_registration(self):
        profiles = {"linux-amd64": ("linux/amd64", True), "linux-arm64": ("linux/arm64", True),
                    "darwin-amd64": ("darwin/amd64", True), "darwin-arm64": ("darwin/arm64", True),
                    "windows-amd64": ("windows/amd64", False), "no-ssh": ("linux/amd64", False)}
        for name, (target, registers_ssh) in profiles.items():
            with self.subTest(profile=name):
                recipe, modules, queries = acceptance_profiles.load_recipe({"corpus": "tailscale"}, name)
                self.assertEqual((recipe["target"], recipe["workspace"], recipe["cgo"], modules), (target, "off", False, ["."]))
                expected_flag = "disabled" if name == "no-ssh" else "enabled"
                self.assertEqual(recipe["definitionFiles"]["ssh-feature-flag"],
                                 ["checkout", f"feature/buildfeatures/feature_ssh_{expected_flag}.go"])
                query_ids = {query["id"] for query in queries}
                self.assertIn("ssh-feature-flag", query_ids)
                self.assertEqual(query_ids & {"atomic-write-test", "atomic-write-windows-test"},
                                 {"atomic-write-windows-test" if name == "windows-amd64" else "atomic-write-test"})
                self.assertEqual(recipe["selection"], "main-modules")
                self.assertEqual(recipe["packageMembership"], {
                    "tailscale.com/feature/condregister": {"directory": "feature/condregister",
                                                           "goFiles": {"maybe_ssh.go": registers_ssh},
                                                           "imports": {"tailscale.com/feature/ssh": registers_ssh}},
                })

    def test_prometheus_profiles_pin_workspace_label_implementations(self):
        profiles = (("string-labels", "stringlabels", []), ("slice-labels", "slicelabels", ["slicelabels"]),
                    ("dedupe-labels", "dedupelabels", ["dedupelabels"]), ("string-labels-without-tests", "stringlabels", []))
        for profile, implementation, tags in profiles:
            with self.subTest(profile=profile):
                recipe, modules, queries = acceptance_profiles.load_recipe({"corpus": "prometheus"}, profile)
                self.assertEqual((recipe["workspace"], recipe["selection"], recipe["cgo"], recipe["tags"], len(modules)),
                                 ("committed", "main-modules", False, tags, 5))
                expected = ["checkout", f"model/labels/labels_{implementation}.go"]
                self.assertEqual(recipe["definitionFiles"]["tsdb-labels-type"], expected)
                self.assertEqual(recipe["definitionFiles"]["prometheus-label-implementation"], expected)
                self.assertEqual(recipe["definitionFiles"]["promql-generated-parser"], ["checkout", "promql/parser/generated_parser.y.go"])
                if profile == "string-labels-without-tests":
                    self.assertFalse(recipe["indexTests"])
                    self.assertNotIn("engine-test-constructor", {query["id"] for query in queries})
                    for frontend in ("indexed", "hybrid"):
                        self.assertEqual(recipe[frontend + "Refusals"], {"engine-test-constructor": "unsupported_index_query"})
                else:
                    self.assertTrue(recipe["indexTests"])
                    self.assertIn("engine-test-constructor", {query["id"] for query in queries})

    def test_suite_selection_cannot_drop_cells_from_the_default_matrix(self):
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)
        complete = acceptance_suite.matrix(catalog, None)
        self.assertEqual({name.split("/")[0] for name in complete}, set(catalog["corpora"]))
        self.assertEqual(len(complete), sum(len(profiles) for profiles in catalog["corpora"].values()))
        self.assertEqual(acceptance_suite.matrix(catalog, ["x-tools-current/tools"]), ["x-tools-current/tools"])
        for invalid in (["x-tools-current/unknown"], ["tailscale/linux-amd64", "tailscale/linux-amd64"]):
            with self.subTest(invalid=invalid), self.assertRaisesRegex(ValueError, "distinct pinned corpus profiles"):
                acceptance_suite.matrix(catalog, invalid)
        exclusions = acceptance_suite.excluded_cells(catalog, complete, acceptance_suite.FRONTENDS)
        self.assertEqual(set(exclusions), {"x-tools-current/tools-without-tests/lsp", "prometheus/string-labels-without-tests/lsp",
                                           "kubernetes/staging-vendor-without-tests/lsp",
                                           "ptah-current/released-without-tests/lsp",
                                           "ptah-current/provider-sdk-without-tests/lsp",
                                           "ptah-current/sqlsyntax-without-tests/lsp"})

    def test_corpus_selection_retains_all_profiles_and_frontends(self):
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)
        expected = sorted(f"x-tools-current/{name}" for name in catalog["corpora"]["x-tools-current"])
        with tempfile.TemporaryDirectory(prefix="acceptance-corpus-") as directory:
            output = Path(directory) / "evidence"
            command = ["--archive", "candidate.zip", "--sha256", "f" * 64, "--output", str(output),
                       "--corpus", "x-tools-current"]
            with patch.object(acceptance_suite, "run_in_workspace", return_value={"status": "PASS"}) as run:
                self.assertEqual(acceptance_suite.main(command), 0)
                _, profiles, frontends, excluded = run.call_args.args
                self.assertEqual(profiles, expected)
                self.assertEqual(frontends, list(acceptance_suite.FRONTENDS))
                self.assertEqual(excluded, acceptance_suite.excluded_cells(catalog, expected, frontends))
                report = acceptance_profiles.load(output / "report.json")
                self.assertEqual(report["corpus"], "x-tools-current")
                self.assertEqual(report["selection"], "corpus")
            for added in (["--frontend", "indexed"], ["--profile", expected[0]]):
                with self.subTest(added=added), patch("sys.stderr"), self.assertRaises(SystemExit) as error:
                    acceptance_suite.main([*command, *added])
                self.assertEqual(error.exception.code, 2)

    def test_suite_setup_failure_reaches_every_required_cell_in_the_host_report(self):
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)
        profiles = acceptance_suite.matrix(catalog, None)
        expected = {f"{profile}/{frontend}" for profile in profiles for frontend in acceptance_suite.FRONTENDS}
        exclusions = acceptance_suite.excluded_cells(catalog, profiles, acceptance_suite.FRONTENDS)
        selected = {key for key in expected if key.startswith("x-tools-current/")}
        with tempfile.TemporaryDirectory(prefix="acceptance-unavailable-archive-") as directory:
            root = Path(directory)
            output = root / "corpus"
            args = ["--archive", str(root / "missing.zip"), "--sha256", "d" * 64, "--output", str(output),
                    "--corpus", "x-tools-current"]
            with patch.object(acceptance_runtime, "host_target", return_value="darwin/arm64"):
                self.assertEqual(acceptance_suite.main(args), 1)
            report = acceptance_profiles.load(output / "report.json")
            self.assertEqual(set(report["cells"]), selected)
            self.assertEqual(report["stage"], "suite")
            self.assertIn("missing.zip", report["reason"])
            aggregate = root / "report.json"
            self.assertEqual(acceptance_suite.host_report(["--revision", "a" * 40, "--output", str(aggregate),
                                                           "--report", str(output / "report.json")]), 1)
            summary = acceptance_profiles.load(aggregate)
            mac = summary["hosts"]["darwin/arm64"]
            self.assertEqual(mac["corpora"]["x-tools-current"]["reason"], report["reason"])
            self.assertEqual({key: mac["cells"][key] for key in selected}, report["cells"])
            for host in summary["hosts"].values():
                self.assertEqual(set(host["cells"]), expected)
                for key, cell in host["cells"].items():
                    if key in exclusions:
                        self.assertEqual(cell, exclusions[key])
                    else:
                        self.assertEqual(cell["status"], "BLOCKED")
                        self.assertTrue(cell["reason"])

    def test_calibration_keeps_only_a_complete_owned_workspace(self):
        profiles = ["x-tools-current/tools"]
        with tempfile.TemporaryDirectory(prefix="acceptance-retained-") as temporary:
            root = Path(temporary).resolve()

            def execute(args, work, selection, frontends, excluded):
                self.assertEqual((selection, frontends, excluded), (profiles, ["indexed"], {}))
                cache = work / "modcache"
                cache.mkdir()
                (cache / "fixture").write_bytes(b"pinned module")
                if args.result != "PASS":
                    cache.chmod(0o500)
                if args.result == "error":
                    raise ValueError("could not prepare profile")
                return {"status": args.result, "baselines": {"profile": {"replayInputs": {"prepared": "modcache"}}}}

            with patch.object(acceptance_suite, "run", side_effect=execute):
                for status in ("PASS", "BLOCKED", "error"):
                    work = root / status
                    args = SimpleNamespace(keep_prepared=work, result=status)
                    with self.subTest(status=status):
                        if status == "error":
                            with self.assertRaisesRegex(ValueError, "could not prepare profile"):
                                acceptance_suite.run_in_workspace(args, profiles, ["indexed"], {})
                        else:
                            result = acceptance_suite.run_in_workspace(args, profiles, ["indexed"], {})
                            self.assertEqual(result.get("preparedWorkspace"), str(work) if status == "PASS" else None)
                            self.assertEqual("replayInputs" in result["baselines"]["profile"], status == "PASS")
                        self.assertEqual(work.exists(), status == "PASS")

                owned = root / "PASS"
                with self.assertRaises(FileExistsError):
                    acceptance_suite.run_in_workspace(SimpleNamespace(keep_prepared=owned), profiles, ["indexed"], {})
                self.assertEqual((owned / "modcache" / "fixture").read_bytes(), b"pinned module")

    def test_calibration_requires_an_exact_clean_archive(self):
        args = SimpleNamespace(archive=Path("fixture.zip"), sha256="a" * 64)
        with (patch.object(acceptance_suite.release, "verify_archive", return_value={"dirty": True}),
              patch.object(acceptance_suite.release, "extract_archive") as extract):
            with self.assertRaisesRegex(ValueError, "exact clean revision"):
                acceptance_suite.run(args, Path("workspace"), ["x-tools-current/tools"], ["indexed"], {})
            extract.assert_not_called()

    def test_go_ethereum_profiles_separate_crypto_and_native_cgo_coverage(self):
        variants = (("pure-go", False, []), ("native-cgo", True, []), ("native-cgo-ckzg", True, ["ckzg"]))
        for name, cgo, tags in variants:
            with self.subTest(profile=name):
                profile, modules, queries = acceptance_profiles.load_recipe({"corpus": "go-ethereum"}, name)
                self.assertEqual((profile["workspace"], modules, profile["cgo"], profile["tags"]), ("off", ["."], cgo, tags))
                self.assertEqual(profile["target"], "host" if cgo else "linux/amd64")
                crypto = ["checkout", f"crypto/recover_{'cgo' if cgo else 'nocgo'}.go"]
                definitions = profile["definitionFiles"]
                for query in ("crypto-ecrecover", "crypto-public-key-recovery", "crypto-verify-signature"):
                    self.assertEqual(definitions[query], crypto)
                self.assertEqual(definitions["kzg-commitment-wrapper"],
                                 ["checkout", f"crypto/kzg4844/kzg4844_ckzg_{'cgo' if tags else 'nocgo'}.go"])
                self.assertEqual(profile["embedFiles"], {"github.com/ethereum/go-ethereum/crypto/kzg4844": ["trusted_setup.json"]})
                query_ids = [query["id"] for query in queries]
                self.assertEqual("secp256k1-cgo-wrapper" in query_ids, cgo)
                indexed = acceptance_suite.expected_probes(query_ids, "indexed", profile)
                if cgo:
                    self.assertEqual(definitions["secp256k1-cgo-wrapper"], ["checkout", "crypto/secp256k1/secp256.go"])
                    self.assertEqual(profile["cgoCompilePackages"], ["crypto", "crypto/kzg4844"])
                    self.assertEqual(indexed, {"profile-admission": {"outcome": "REFUSE", "errorCode": "unsupported_index_profile"}})
                    hybrid = acceptance_suite.expected_probes(query_ids, "hybrid", profile)
                    self.assertEqual(list(hybrid), query_ids)
                    self.assertEqual(hybrid.pop("crypto-ecdsa-dependency"),
                                     {"outcome": "REFUSE", "errorCode": "permission_denied"})
                    self.assertTrue(all(probe == {"outcome": "NATIVE_ONLY", "engine": "native-gopls"} for probe in hybrid.values()))
                else:
                    self.assertEqual(list(indexed), query_ids)
                    self.assertTrue(all(probe == {"outcome": "ACCEPT", "engine": "shared-index"} for probe in indexed.values()))

    def test_pinned_mutation_controls_are_bound_to_qualified_queries(self):
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)
        controls = acceptance_suite.controls_for(acceptance_suite.matrix(catalog, None))
        self.assertIn("x-tools-analysis-type-error", controls)
        self.assertEqual(acceptance_suite.controls_for(["tailscale/linux-amd64"]), {})
        for control in controls.values():
            _, _, queries = acceptance_profiles.load_recipe({"corpus": control["corpus"]}, control["profile"])
            self.assertIn(control["query"], {query["id"] for query in queries})
            if "editPhases" in control:
                self.assertEqual(set(control["editPhases"]), set(acceptance_edits.PHASES))
                self.assertEqual(control["mainModules"], 36)
                for fixture in control["editPhases"].values():
                    self.assertTrue(shared_index_oracle.fixture_asset(fixture, "saved edit"))
            else:
                self.assertEqual(control["indexedError"], "workspace_load_failed")

    def test_saved_edit_reads_the_batch_limit_from_the_indexed_catalog(self):
        def schema(*properties):
            return {"properties": dict.fromkeys(properties, {})}

        tools = [
            {"name": "goplsd_index_definition", "inputSchema": schema("uri", "byteOffset")},
            {"name": "goplsd_index_references", "inputSchema": schema("uri", "byteOffset", "includeDeclaration")},
            {"name": "goplsd_index_batch", "inputSchema": {"properties": {"queries": {"maxItems": 16}}}},
        ]
        listing = {"tools": tools}

        def call(method, params):
            self.assertEqual((method, params), ("tools/list", {}))
            return listing

        peer = SimpleNamespace(call=call)
        trace = acceptance_runtime.Trace()
        trace.started = time.monotonic_ns()
        self.assertEqual(acceptance_edits.batch_limit(peer, {}, trace), 16)
        self.assertEqual([row["operation"] for row in trace.operations], ["tools/list"])
        listing["nextCursor"] = "unexpected-page"
        with self.assertRaisesRegex(ValueError, "tool catalog differs from the admitted profile"):
            acceptance_edits.batch_limit(peer, {}, trace)

    def test_saved_edit_evidence_requires_a_successor_repair_and_store_restore(self):
        name = "kubernetes-staging-live-edits"
        control = acceptance_suite.controls_for(["kubernetes/staging-vendor"])[name]
        api, generated = control["apiQuery"]["id"], control["query"]
        recipe, _, positives = acceptance_profiles.load_recipe({"corpus": control["corpus"]}, control["profile"])
        references = [["checkout", "uses.go", line, 0, line, 8] for line in range(control["expectedReferences"])]
        old = {query["id"]: {operation: [recipe["definitionFiles"].get(query["id"], ["checkout", query["file"]])
                                        + [10, 0, 10, 8]] for operation in query["operations"]} for query in positives}
        old[api] = {"definition": [control["apiDefinitionFile"] + [1, 0, 1, 8]], "references": references}

        def observation(expected, generation):
            return {"answers": expected["answers"], "checkoutSHA256": expected["checkoutSHA256"],
                    "mainModules": 36, "identity": {"contextId": "context", "generation": generation}}

        initial = {"answers": old, "checkoutSHA256": "a" * 64}
        proof = {"oracle": {"baseline": initial}, "phases": {}, "baseline": observation(initial, 1), "warmRepeats": 0,
                 "restart": dict(observation(initial, 1), counters={"storeHits": 26, "storeErrors": 0}),
                 "storeBeforeStop": {"pending": 0, "saved": 26, "failed": 0, "dropped": 0},
                 "control": name, "controlsManifestSHA256": acceptance_control.control_digest(name),
                 "queryCatalogSHA256": scale.manifest_entry_digest(shared_index_oracle.ACCEPTANCE_QUERIES, control["corpus"]),
                 "editPatches": {key: value["sha256"] for key, value in control["editPhases"].items()}}
        for number, phase in enumerate(acceptance_edits.PHASES):
            files = control["editPhases"][phase]["files"]
            answers = deepcopy(old)
            if phase == "api":
                answers[api]["references"][0][-1] += 1
            if phase == "generated":
                answers[generated]["definition"][0][2:] = [11, 0, 11, 8]
            native = {"answers": answers, "checkoutSHA256": str(number + 1) * 64,
                      "changes": [{"path": name, "change": "changed", "allowed": True} for name in files],
                      "diagnostics": {"checkedFiles": files, "errorDiagnostics": 0}}
            proof["oracle"][phase] = native
            proof["phases"][phase] = {"patched": observation(native, number * 2 + 2),
                                       "restored": observation(initial, number * 2 + 3), "typeChecks": 2}
        self.assertTrue(acceptance_control.verify_passing_control(proof, control))
        accepted = {"engineCheck": {"engine": "embedded", "backendProcesses": [], "admission": "accepted",
                                    "candidateSHA256": "c" * 64}}
        engine = dict(proof, arm="shared-engine", mode="indexed", candidateSHA256="c" * 64,
                      residentRuntime=accepted, restartRuntime=accepted)
        self.assertTrue(acceptance_control.verify_passing_control(engine, control))
        self.assertFalse(acceptance_control.verify_passing_control(dict(engine, candidateSHA256="d" * 64), control))
        for field in ("residentRuntime", "restartRuntime"):
            self.assertFalse(acceptance_control.verify_passing_control(dict(engine, **{field: {}}), control))
        omitted = next(query["id"] for query in positives if query["id"] != generated)
        for key in ("oracle", "repaired checkout", "generation", "cache", "fixture", "missing probe", "missing operation", "catalog"):
            with self.subTest(key=key):
                altered = deepcopy(proof)
                if key == "oracle":
                    altered["oracle"]["api"]["diagnostics"]["errorDiagnostics"] = 1
                elif key == "repaired checkout":
                    altered["phases"]["api"]["restored"]["checkoutSHA256"] = "c" * 64
                elif key == "generation":
                    altered["phases"]["leaf"]["patched"]["identity"]["generation"] = 1
                elif key == "cache":
                    altered["restart"]["counters"]["storeHits"] = 0
                elif key == "fixture":
                    altered["editPatches"]["generated"] = "0" * 64
                elif key == "missing probe":
                    altered["oracle"]["api"]["answers"].pop(omitted)
                    altered["phases"]["api"]["patched"]["answers"].pop(omitted, None)
                elif key == "missing operation":
                    altered["oracle"]["leaf"]["answers"][generated].pop("references")
                    altered["phases"]["leaf"]["patched"]["answers"][generated].pop("references", None)
                else:
                    altered["queryCatalogSHA256"] = "0" * 64
                self.assertFalse(acceptance_control.verify_passing_control(altered, control))

    def test_saved_edit_warm_metrics_require_whole_rounds_and_isolate_steady_memory(self):
        calls = [{"operation": "indexed-batch", "round": round_number, "status": "returned",
                  "startMs": 25 * round_number + offset, "elapsedMs": duration}
                 for round_number in range(1, 21) for offset, duration in ((0, 2), (3, round_number))]
        trace = {"operations": calls, "memoryKind": "rssBytes", "resourceSampleLimitReached": False,
                 "ownedProcessSamples": [{"startMs": at, "rssBytes": size, "cpuSeconds": cpu} for at, size, cpu in
                                         [(1, 999, 1), (30, 200, 2), (70, 300, 3), (540, 800, 4)]]}
        observed = acceptance_edits.warm_batch_metrics(trace, 20, 2)
        self.assertEqual(observed, {"rounds": 20, "batchesPerRound": 2, "wireP50Ms": 12.5, "wireP95Ms": 21,
                                    "memoryKind": "rssBytes", "steadyMemoryBytes": 250, "steadySamples": 2,
                                    "peakSampledMemoryBytes": 999, "sampledCPUSeconds": 4})
        self.assertIsNone(acceptance_edits.warm_batch_metrics(trace, 0, 2))
        clipped = dict(trace, resourceSampleLimitReached=True)
        self.assertIsNone(acceptance_edits.warm_batch_metrics(clipped, 20, 2)["steadyMemoryBytes"])
        with self.assertRaisesRegex(ValueError, "warm batch timing is incomplete"):
            acceptance_edits.warm_batch_metrics(dict(trace, operations=calls[:-1]), 20, 2)

    def test_vendor_mutation_must_match_the_frozen_stanza_and_file_digests(self):
        with tempfile.TemporaryDirectory(prefix="acceptance-vendor-mutation-") as temporary:
            root = Path(temporary).resolve()
            path = root / "vendor" / "modules.txt"
            path.parent.mkdir()
            original, invalid = b"header\n## explicit\nrequirement\n", b"header\n## implicit\nrequirement\n"
            path.write_bytes(original)
            replacement = {"file": "vendor/modules.txt", "before": "## explicit\n", "after": "## implicit\n",
                           "originalSHA256": hashlib.sha256(original).hexdigest(),
                           "invalidSHA256": hashlib.sha256(invalid).hexdigest()}
            profile = {"moduleMode": "vendor"}
            self.assertEqual(acceptance_control.vendor_replacement(root, profile, replacement), (path, original, invalid))
            self.assertEqual(path.read_bytes(), original)
            with self.assertRaisesRegex(ValueError, "must occur exactly once"):
                acceptance_control.vendor_replacement(root, profile, dict(replacement, before="absent"))
            with self.assertRaisesRegex(ValueError, "do not match the frozen mutation"):
                acceptance_control.vendor_replacement(root, profile, dict(replacement, invalidSHA256="0" * 64))
            with self.assertRaisesRegex(ValueError, "requires the selected vendor manifest"):
                acceptance_control.vendor_replacement(root, profile, dict(replacement, file="../vendor/modules.txt"))

    def test_passing_vendor_control_requires_live_refusal_and_exact_repair(self):
        name = "kubernetes-vendor-manifest-error"
        control = acceptance_suite.controls_for(["kubernetes/staging-vendor"])[name]
        code, replacement = control["indexedError"], control["replace"]
        answers = {control["query"]: {"definition": [["checkout", "vendor/k8s.io/klog/v2/contextual.go", 1, 0, 1, 3]]}}
        refusal = {"outcome": "REFUSED", "errorCode": code}
        diagnostic = {"method": "private-gopls-check-stderr", "sdkExitCode": 1, "message": control["diagnosticText"]}
        proof = {"control": name, "fixturePatchSHA256": acceptance_control.patch_digest(control),
                 "controlsManifestSHA256": acceptance_control.control_digest(name), "invalidStateCode": code,
                 "nativeDiagnostic": diagnostic, "restoredCheckout": {"beforeSHA256": "a" * 64, "afterSHA256": "a" * 64},
                 "mutationFile": replacement["file"], "originalFileSHA256": replacement["originalSHA256"],
                 "mutatedFileSHA256": replacement["invalidSHA256"], "restoredFileSHA256": replacement["originalSHA256"],
                 "residentRefusal": refusal, "residentAnswers": answers, "oracleAnswers": answers, "restoredAnswers": answers}
        self.assertTrue(acceptance_control.verify_passing_control(proof, control))
        accepted = {"engineCheck": {"engine": "embedded", "backendProcesses": [], "admission": "accepted",
                                    "candidateSHA256": "c" * 64}}
        refused = {"engineCheck": dict(accepted["engineCheck"], admission="refused")}
        engine = dict(proof, arm="shared-engine", mode="indexed", candidateSHA256="c" * 64,
                      residentRuntime=accepted, invalidRuntime=refused, runtime=accepted)
        self.assertTrue(acceptance_control.verify_passing_control(engine, control))
        self.assertFalse(acceptance_control.verify_passing_control(dict(engine, candidateSHA256="d" * 64), control))
        for field, invalid in (("invalidRuntime", accepted), ("runtime", refused), ("residentRuntime", {})):
            self.assertFalse(acceptance_control.verify_passing_control(dict(engine, **{field: invalid}), control))
        for field, altered in (("residentRefusal", {"outcome": "ACCEPTED"}), ("invalidStateCode", "timeout"),
                               ("mutatedFileSHA256", "0" * 64), ("restoredFileSHA256", "0" * 64),
                               ("residentAnswers", {}), ("restoredAnswers", {}),
                               ("nativeDiagnostic", dict(diagnostic, sdkExitCode=0))):
            with self.subTest(field=field):
                self.assertFalse(acceptance_control.verify_passing_control(dict(proof, **{field: altered}), control))
        for wrong in ([], [["checkout", "vendor/other.go", 1, 0, 1, 3]]):
            unsupported = {control["query"]: {"definition": wrong}}
            self.assertFalse(acceptance_control.verify_passing_control(
                dict(proof, residentAnswers=unsupported, oracleAnswers=unsupported, restoredAnswers=unsupported), control))

    def test_recovery_budget_requires_earlier_calibration_and_the_same_host(self):
        identity = {"control": "test-control", "system": {"target": "darwin/arm64"}, "sourceRevision": "a" * 40,
                    "checkoutSHA256": "a" * 64, "originalFileSHA256": "b" * 64}
        candidate = "b" * 64
        started = "2026-01-01T03:00:00Z"
        native = {"status": "PASS", "mode": "calibration", "recoveryIdentity": identity,
                  "recordedAt": "2026-01-01T01:00:00Z", "repairedAttach": {"firstCorrectAfterRestoreMs": 120},
                  "referenceLoadBefore": [0.2, 0.1, 0.1], "referenceLoadAfter": [3.0, 0.8, 0.5],
                  "restoredCheckout": {"beforeSHA256": "a" * 64, "afterSHA256": "a" * 64}, "restoredFileSHA256": "b" * 64}
        with tempfile.TemporaryDirectory(prefix="acceptance-recovery-plan-") as temporary:
            baseline = Path(temporary) / "baseline.json"
            plan = Path(temporary) / "plan.json"
            scale.dump(baseline, native)
            frozen = {"format": 1, "candidateSHA256": candidate, "baselineSHA256": scale.digest(baseline),
                      "frozenAt": "2026-01-01T02:00:00Z", "maxFirstCorrectAfterRestoreMs": 150,
                      "maxReferenceLoad1Before": 2.0}
            scale.dump(plan, frozen)

            def verify(load=(0.5, 0.4, 0.3)):
                return acceptance_control.verify_recovery_plan(plan, baseline, identity, candidate, started, load)

            def engine_replay():
                return acceptance_control.verify_recovery_plan(plan, baseline, identity, candidate, started, [0.5, 0.4, 0.3], engine=True)

            with self.assertRaisesRegex(ValueError, "selected arm"):
                engine_replay()
            scale.dump(plan, dict(frozen, arm="shared-engine"))
            self.assertEqual(engine_replay()["baselineFirstCorrectAfterRestoreMs"], 120)
            with self.assertRaisesRegex(ValueError, "selected arm"):
                verify()
            scale.dump(baseline, dict(native, arm="shared-engine"))
            scale.dump(plan, dict(frozen, arm="shared-engine", baselineSHA256=scale.digest(baseline)))
            with self.assertRaisesRegex(ValueError, "independent oracle"):
                engine_replay()
            scale.dump(baseline, native)
            scale.dump(plan, frozen)
            self.assertEqual(verify()["baselineFirstCorrectAfterRestoreMs"], 120)
            self.assertEqual(verify()["maxFirstCorrectAfterRestoreMs"], 150)
            self.assertEqual(verify()["maxReferenceLoad1Before"], 2.0)
            with self.assertRaisesRegex(ValueError, "recovery candidate starting load1"):
                verify((2.01, 0.1, 0.1))
            scale.dump(baseline, dict(native, referenceLoadBefore=[5.0, 0.1, 0.1]))
            scale.dump(plan, dict(frozen, baselineSHA256=scale.digest(baseline)))
            with self.assertRaisesRegex(ValueError, "recovery calibration starting load1"):
                verify()
            scale.dump(baseline, native)
            for field, value, reason in (("baselineSHA256", "c" * 64, "different candidate or baseline bytes"),
                                         ("candidateSHA256", "c" * 64, "different candidate or baseline bytes"),
                                         ("frozenAt", started, "frozen after calibration and before"),
                                         ("frozenAt", native["recordedAt"], "frozen after calibration and before"),
                                         ("maxFirstCorrectAfterRestoreMs", -1, "nonnegative and finite"),
                                 ("maxReferenceLoad1Before", None, "frozen reference host load1 limit")):
                with self.subTest(field=field, value=value), self.assertRaisesRegex(ValueError, reason):
                    scale.dump(plan, dict(frozen, **{field: value}))
                    verify()
            for wrong in (dict(native, mode="indexed"), dict(native, status="BLOCKED"),
                          dict(native, recoveryIdentity=dict(identity, system={"target": "linux/amd64"}))):
                scale.dump(baseline, wrong)
                scale.dump(plan, dict(frozen, baselineSHA256=scale.digest(baseline)))
                with self.assertRaisesRegex(ValueError, "same control and host"):
                    verify()
            scale.dump(baseline, dict(native, restoredFileSHA256="c" * 64))
            scale.dump(plan, dict(frozen, baselineSHA256=scale.digest(baseline)))
            with self.assertRaisesRegex(ValueError, "did not restore the frozen checkout"):
                verify()

    def test_recovery_duration_is_recomputed_from_the_recorded_restore(self):
        metric = acceptance_control.RECOVERY_METRIC
        trace = {"memoryKind": None, "operations": [{"operation": "definition", "probe": "probe", "status": "returned",
                                                      "round": 0, "startMs": 25, "elapsedMs": 75}]}
        proof = {"repairedAttach": {metric: 110}, "restoredAnswers": {"probe": {}}, "restoreToTraceMs": 10, "runtime": trace}
        self.assertEqual(acceptance_control.verify_recovery_duration(proof, {}), 110)
        with self.assertRaisesRegex(ValueError, "differs from the recorded restore"):
            acceptance_control.verify_recovery_duration(dict(proof, repairedAttach={metric: 100}), {})
        phases = {name: {"restored": {"elapsedAfterRestoreMs": value}} for name, value in (("leaf", 30), ("api", 125))}
        proof = {"mode": "indexed", "phases": phases, "repairedAttach": {metric: 125}}
        self.assertEqual(acceptance_control.verify_recovery_duration(proof, {"editPhases": phases}), 125)
        with self.assertRaisesRegex(ValueError, "differs from the recorded restore"):
            acceptance_control.verify_recovery_duration(dict(proof, repairedAttach={metric: 30}), {"editPhases": phases})

    def test_native_host_runner_keeps_sibling_results_and_stops_between_corpora(self):
        revision, digest, host = "a" * 40, "b" * 64, "darwin/arm64"
        manifest = {"goos": "darwin", "goarch": "arm64", "revision": revision, "dirty": False,
                    "files": {"bin/goplsd": {"sha256": "c" * 64}, "bin/gopls": {"sha256": "d" * 64}}}
        with tempfile.TemporaryDirectory(prefix="acceptance-host-run-") as temporary:
            root = Path(temporary)
            go = root / "go"
            go.write_bytes(b"selected SDK")
            profiles, stop_file = root / "profiles.json", root / "stop"
            scale.dump(profiles, {"corpora": {"bravo": {}, "charlie": {}, "alpha": {}}})
            for stop in (False, True):
                with self.subTest(stop=stop):
                    seen = []
                    output = root / ("stopped" if stop else "complete")
                    args = ["--archive", str(root / "candidate.zip"), "--revision", revision, "--sha256", digest,
                            "--output", str(output), "--stop-file", str(stop_file)]

                    if stop:
                        args.extend(("--timeout", "97"))

                    def run(command):
                        if stop:
                            self.assertEqual(command[command.index("--timeout") + 1], "97")
                        else:
                            self.assertNotIn("--timeout", command)
                        corpus = command[command.index("--corpus") + 1]
                        destination = Path(command[command.index("--output") + 1])
                        self.assertEqual(destination, output / corpus)
                        self.assertEqual(command[command.index("--go") + 1], str(go))
                        self.assertIn("campaign-suite", command)
                        seen.append(corpus)
                        destination.mkdir()
                        status = "FAIL" if corpus == "bravo" else "PASS"
                        scale.dump(destination / "report.json", {"status": status, "host": host, "selection": "corpus",
                                                                  "corpus": corpus, "candidateRevision": revision, "archiveSHA256": digest,
                                                                  "candidateSHA256": "c" * 64, "backendSHA256": "d" * 64,
                                                                  "sdkSHA256": scale.digest(go)})
                        if stop:
                            stop_file.touch()
                        return SimpleNamespace(returncode=0 if status == "PASS" else 1)

                    with (patch.object(acceptance_profiles, "PROFILES", profiles),
                          patch.object(acceptance_runtime, "host_target", return_value=host),
                          patch.object(scale, "resolve_go", return_value=go),
                          patch.object(acceptance_suite.release, "verify_archive", return_value=manifest),
                          patch.object(acceptance_suite.subprocess, "run", side_effect=run)):
                        self.assertEqual(shared_index_oracle.main(["campaign-host-run", *args]), 1)
                    verdict = acceptance_profiles.load(output / "host-run.json")
                    self.assertEqual(verdict["sdkSHA256"], scale.digest(go))
                    self.assertEqual(verdict["candidateSHA256"], "c" * 64)
                    self.assertEqual(verdict["backendSHA256"], "d" * 64)
                    self.assertEqual(seen, ["alpha"] if stop else ["alpha", "bravo", "charlie"])
                    self.assertEqual(verdict["status"], "BLOCKED" if stop else "FAIL")
                    self.assertEqual(verdict["corpora"]["alpha"]["status"], "PASS")
                    self.assertEqual(verdict["corpora"]["bravo"]["status"], "BLOCKED" if stop else "FAIL")
                    self.assertEqual(verdict["corpora"]["charlie"]["status"], "BLOCKED" if stop else "PASS")
                    if stop:
                        self.assertIn("stop file", verdict["corpora"]["bravo"]["reason"])
                        self.assertFalse((output / "bravo").exists())

    def test_native_host_verdict_requires_both_hosts_on_the_same_inputs(self):
        revision = "a" * 40
        digests = {field: {"x-tools-current": value * 64}
                   for field, value in (("sourceManifestSHA256ByCorpus", "b"), ("queryCatalogSHA256ByCorpus", "e"),
                                        ("profileManifestSHA256ByCorpus", "c"))}
        pinned = ["x-tools-current/tools"]
        cells = {f"{pinned[0]}/{frontend}": {"status": "PASS"} for frontend in acceptance_suite.FRONTENDS}
        reports = [{"host": host, "archiveSHA256": "d" * 64, "candidateRevision": revision, "selection": "pinned",
                    "candidateSHA256": "1" * 64, "backendSHA256": "2" * 64, "sdkSHA256": str(index) * 64,
                    "cells": deepcopy(cells), **deepcopy(digests)}
                   for index, host in enumerate(acceptance_suite.CAMPAIGN_HOSTS)]

        def result(observations):
            return acceptance_suite.combine(revision, pinned, observations, digests)["status"]

        self.assertEqual(result(reports), "PASS")
        combined = acceptance_suite.combine(revision, pinned, reports, digests)
        self.assertEqual({field: combined[field] for field in digests}, digests)
        for report in reports:
            for key in ("candidateSHA256", "backendSHA256", "sdkSHA256"):
                self.assertEqual(combined["hosts"][report["host"]][key], report[key])
        for job_result in ("failure", "cancelled", "skipped", "abandoned"):
            with self.subTest(job_result=job_result):
                verdict = acceptance_suite.combine(revision, pinned, reports, digests, matrix_result=job_result)
                self.assertEqual(verdict["status"], "BLOCKED")
                self.assertEqual(verdict["matrixJobResult"], job_result)
                self.assertEqual({row["status"] for row in verdict["hosts"].values()}, {"PASS"})
        self.assertEqual(result(reports[:1]), "BLOCKED")
        self.assertEqual(result([*reports, reports[0]]), "BLOCKED")
        changed = [(field, {"x-tools-current": "f" * 64}) for field in digests]
        for field, wrong in (("candidateRevision", "e" * 40), *changed, ("sourceManifestSHA256ByCorpus", None),
                             ("selection", "partial"), ("cells", {}), ("sdkSHA256", ""), ("backendSHA256", None),
                             ("candidateSHA256", "invalid")):
            with self.subTest(field=field):
                self.assertEqual(result([reports[0], dict(reports[1], **{field: wrong})]), "BLOCKED")
        reports[1]["cells"][f"{pinned[0]}/indexed"] = {"status": "FAIL", "reason": "incorrect definition"}
        self.assertEqual(result(reports), "FAIL")
        self.assertEqual(acceptance_suite.combine(revision, pinned, reports, digests, matrix_result="failure")["status"], "FAIL")

    def test_native_host_verdict_requires_complete_consistent_corpus_reports(self):
        revision = "a" * 40
        digests = {field: {"etcd": first * 64, "x-tools-current": second * 64}
                   for field, first, second in (("sourceManifestSHA256ByCorpus", "1", "b"),
                                                ("queryCatalogSHA256ByCorpus", "2", "c"),
                                                ("profileManifestSHA256ByCorpus", "3", "d"))}
        pinned = ["etcd/committed", "x-tools-current/without-tests", "x-tools-current/tools"]
        excluded_key = "x-tools-current/without-tests/lsp"
        excluded = {excluded_key: {"status": "NOT APPLICABLE", "reason": "the LSP oracle includes tests"}}
        reports = []
        for host in acceptance_suite.CAMPAIGN_HOSTS:
            for corpus, profiles in acceptance_suite.profiles_by_corpus(pinned).items():
                cells = {f"{profile}/{frontend}": {"status": "PASS"} for profile in profiles for frontend in acceptance_suite.FRONTENDS}
                if excluded_key in cells:
                    cells.update(excluded)
                reports.append({"host": host, "corpus": corpus, "selection": "corpus", "candidateRevision": revision,
                                **acceptance_suite.corpus_bindings([corpus], digests), "cells": cells,
                                **{key: "d" * 64 for key in ("archiveSHA256", "backendSHA256", "candidateSHA256", "sdkSHA256")}})

        def result(observations, current=digests):
            return acceptance_suite.combine(revision, pinned, observations, current, excluded)

        self.assertEqual(result(reports)["status"], "PASS")
        # A change to one corpus's configuration blocks only that corpus's reports.
        for field in digests:
            with self.subTest(changed=field):
                verdict = result(reports, dict(digests, **{field: dict(digests[field], etcd="e" * 64)}))
                self.assertEqual(verdict["status"], "BLOCKED")
                for host in verdict["hosts"].values():
                    self.assertEqual(host["corpora"]["etcd"]["status"], "BLOCKED")
                    self.assertEqual(host["corpora"]["x-tools-current"]["status"], "PASS")
        for invalid in (reports[:-1], [*reports, reports[0]]):
            self.assertEqual(result(invalid)["status"], "BLOCKED")
        for field in ("archiveSHA256", "backendSHA256", "candidateSHA256", "sdkSHA256", "candidateRevision", *digests):
            with self.subTest(field=field):
                wrong = {reports[-1]["corpus"]: "e" * 64} if field.endswith("ByCorpus") else "e" * 64
                self.assertEqual(result([*reports[:-1], dict(reports[-1], **{field: wrong})])["status"], "BLOCKED")
        for wrong in (dict(reports[-1], selection="partial"), dict(reports[-1], cells={}),
                      dict(reports[-1], verificationError="invalid corpus replay")):
            self.assertEqual(result([*reports[:-1], wrong])["status"], "BLOCKED")
        failed = deepcopy(reports[0])
        failed["cells"]["etcd/committed/indexed"] = {"status": "FAIL", "reason": "incorrect definition"}
        verdict = result([failed, *reports[1:-1]])
        self.assertEqual(verdict["status"], "FAIL")
        other = acceptance_suite.CAMPAIGN_HOSTS[-1]
        self.assertEqual(verdict["hosts"][other]["corpora"]["x-tools-current"]["status"], "BLOCKED")

    def test_windows_pipe_io_has_a_deadline_and_preserves_owned_descriptors(self):
        reader, writer = os.pipe()
        try:
            written = scale.windows_pipe_io(lambda fd: os.write(fd, b"ready"), writer, time.monotonic() + 2, "pipe timeout")
            self.assertEqual(written, 5)
            self.assertEqual(scale.windows_pipe_io(lambda fd: os.read(fd, 5), reader, time.monotonic() + 2, "pipe timeout"),
                             b"ready")
            with self.assertRaisesRegex(TimeoutError, "pipe timeout"):
                scale.windows_pipe_io(lambda fd: os.read(fd, 1), reader, time.monotonic() + 0.05, "pipe timeout")
        finally:
            os.close(writer)
            os.close(reader)

    def test_trace_records_returned_and_failed_operations(self):
        trace = acceptance_runtime.Trace()
        trace.memory_kind = None
        with trace:
            self.assertEqual(trace.call("definition", len, "named", probe="reference"), 5)
            with self.assertRaises(ValueError):
                trace.call("initialize", int, "invalid")
        runtime = trace.record()
        operations = runtime["operations"]
        self.assertEqual([(row["operation"], row["status"]) for row in operations],
                         [("definition", "returned"), ("initialize", "error")])
        self.assertEqual(operations[0]["probe"], "reference")
        self.assertTrue(all(row["startMs"] >= 0 and row["elapsedMs"] >= 0 for row in operations))
        self.assertEqual(runtime["ownedProcessSamples"], [])

    def test_trace_keeps_sampling_resource_peaks_after_the_evidence_limit(self):
        trace = acceptance_runtime.Trace()
        trace.started = time.monotonic_ns()
        trace.memory_kind = "pssBytes"
        readings = [(1, 10), (2, 20), (3, 10), (4, 20), (5, 120), (6, 30)]
        samples = iter(readings)
        current = None
        remaining = len(readings)

        def cpu():
            nonlocal current, remaining
            current = next(samples)
            remaining -= 1
            return current[0]

        trace.tree = SimpleNamespace(lock=nullcontext(), roots={1: "broker"},
                                     cpu_seconds=cpu, memory_bytes=lambda: current[1])
        trace.stop = SimpleNamespace(is_set=lambda: remaining == 0, wait=lambda _: None)
        with patch.object(acceptance_runtime, "MAX_RESOURCE_SAMPLES", 4):
            trace.sample()
            runtime = trace.record()
        self.assertEqual(len(runtime["ownedProcessSamples"]), 4)
        self.assertEqual(remaining, 0)
        self.assertTrue(runtime["resourceSampleLimitReached"])
        self.assertEqual(acceptance_runtime.metrics(runtime, ()),
                         {"sampledCPUSeconds": 6, "peakSampledMemoryBytes": 120})
        runtime.pop("resourcePeakSamples")
        self.assertEqual(acceptance_runtime.metrics(runtime, ()), {})

    def test_metrics_keep_warm_samples_and_expected_refusals_separate(self):
        cold = {"operation": "definition", "probe": "positive", "status": "returned",
                "round": 0, "startMs": 12, "elapsedMs": 8}
        warm = [dict(cold, round=index + 1, elapsedMs=index + 1) for index in range(20)]
        runtime = {"operations": [cold, dict(cold, probe="refusal", startMs=0, elapsedMs=1), *warm],
                   "memoryKind": "pssBytes", "resourceSampleLimitReached": False,
                   "ownedProcessSamples": [{"cpuSeconds": None, "pssBytes": None}, {"cpuSeconds": 2, "pssBytes": 40}]}
        expected = {"firstCorrectAnswerMs": 20, "warmDefinitionP50Ms": 10.5, "warmDefinitionP95Ms": 19,
                    "sampledCPUSeconds": 2, "peakSampledMemoryBytes": 40}
        self.assertEqual(acceptance_runtime.metrics(runtime, {"positive"}), expected)
        workload = {"positive": {"definition": []}}
        self.assertEqual(acceptance_runtime.navigation_metrics(runtime, workload, 20), expected)
        records = runtime["operations"]
        for incomplete in (records[:-1], records + [records[-1]], [*records[:-1], dict(records[-1], round=21)]):
            with self.assertRaisesRegex(ValueError, "does not cover every navigation round exactly once"):
                acceptance_runtime.navigation_metrics(dict(runtime, operations=incomplete), workload, 20)
        failed = [*records[:-1], dict(records[-1], status="error")]
        with self.assertRaisesRegex(ValueError, "invalid timed operation"):
            acceptance_runtime.navigation_metrics(dict(runtime, operations=failed), workload, 20)

    def test_performance_baseline_matches_profile_and_predates_the_plan(self):
        system = {"target": "darwin/arm64", "filesystem": "apfs", "scratchFilesystem": "apfs", "processor": "Apple"}
        calibration = {"system": system, "cacheStates": acceptance_runtime.CACHE_STATES,
                       "loadBefore": [0.1, 0.1, 0.1], "loadAfter": [0.6, 0.3, 0.1]}
        runtime = {"memoryKind": None, "operations": [{"operation": "definition", "probe": "definition", "status": "returned",
                                                        "round": 0, "startMs": 25, "elapsedMs": 75}]}
        baseline = {"status": "PASS", "corpus": "tailscale", "sourceRevision": "a" * 40, "scopeSHA256": "b" * 64,
                    "analysisTarget": "linux/amd64", "recordedAt": "2026-01-01T10:00:00Z",
                    "tools": {"sdkSHA256": "c" * 64, "backendSHA256": "d" * 64},
                    "metrics": {"firstCorrectAnswerMs": 100}, "runtime": runtime,
                    "calibration": calibration, "queries": ["definition"], "answers": {"definition": {"definition": []}}}
        plan = {"frozenAt": "2026-01-01T11:00:00Z"}
        cell = {"identity": {"corpus": "tailscale", "fixtureRevision": "a" * 40, "scopeSHA256": "b" * 64,
                             "target": "linux/amd64", "cacheStates": acceptance_runtime.CACHE_STATES, **baseline["tools"]},
                "probes": {"definition": {"outcome": "ACCEPT"}},
                "budget": {"max": {"firstCorrectAnswerMs": 150}, "maxReferenceLoad1Before": 2.0}}
        with tempfile.TemporaryDirectory(prefix="acceptance-baseline-") as directory:
            path = Path(directory) / "baseline.json"

            def write(data):
                scale.dump(path, data)
                cell["budget"]["baselineSHA256"] = scale.digest(path)

            write(baseline)
            self.assertEqual(acceptance_cell.verify_baseline(path, plan, cell, system, path, 0), scale.digest(path))
            with self.assertRaisesRegex(ValueError, "does not cover every navigation round"):
                acceptance_cell.verify_baseline(path, plan, cell, system, path, 1)
            for frozen in ("2026-01-01T09:00:00Z", baseline["recordedAt"]):
                with self.subTest(frozen=frozen), self.assertRaisesRegex(ValueError, "calibration did not qualify"):
                    acceptance_cell.verify_baseline(path, {"frozenAt": frozen}, cell, system, path, 0)
            other_oracle = path.with_name("other.json")
            scale.dump(other_oracle, dict(baseline, recordedAt="2026-01-01T09:00:00Z"))
            with self.assertRaisesRegex(ValueError, "must use the frozen calibration oracle"):
                acceptance_cell.verify_baseline(path, plan, cell, system, other_oracle, 0)
            for field, altered in (("target", "linux/amd64"), ("scratchFilesystem", "overlay"), ("processor", "another CPU")):
                with self.subTest(field=field), self.assertRaisesRegex(ValueError, "same reference host configuration"):
                    acceptance_cell.verify_baseline(path, plan, cell, dict(system, **{field: altered}), path, 0)
            for other in (None, dict(calibration, cacheStates={"sqlite": "filled"})):
                write(dict(baseline, calibration=other))
                with self.assertRaisesRegex(ValueError, "same reference host configuration and cache states"):
                    acceptance_cell.verify_baseline(path, plan, cell, system, path, 0)
            write(dict(baseline, calibration=dict(calibration, loadBefore=None)))
            with self.assertRaisesRegex(ValueError, "missing reference host load"):
                acceptance_cell.verify_baseline(path, plan, cell, system, path, 0)
            write(dict(baseline, calibration=dict(calibration, loadBefore=[2.5, 0.3, 0.1])))
            with self.assertRaisesRegex(ValueError, "calibration starting load1"):
                acceptance_cell.verify_baseline(path, plan, cell, system, path, 0)
            write(dict(baseline, queries=["definition", "another-probe"]))
            with self.assertRaisesRegex(ValueError, "calibration did not qualify"):
                acceptance_cell.verify_baseline(path, plan, cell, system, path, 0)
            write(dict(baseline, metrics={"firstCorrectAnswerMs": 1}))
            with self.assertRaisesRegex(ValueError, "summary differs from its raw timing evidence"):
                acceptance_cell.verify_baseline(path, plan, cell, system, path, 0)
            write(baseline)
            cell["budget"]["max"]["warmDefinitionP95Ms"] = 20
            with self.assertRaisesRegex(ValueError, "every frozen performance metric"):
                acceptance_cell.verify_baseline(path, plan, cell, system, path, 0)


if __name__ == "__main__":
    unittest.main()
