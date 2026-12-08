"""Exercise the acceptance stages against owned Git and Go fixtures."""

import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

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
        self.assertEqual([fixture["issue"] for fixture in fixtures], list(range(241, 251)))
        self.assertEqual(len({fixture["id"] for fixture in fixtures}), 10)
        for fixture in fixtures:
            self.assertRegex(fixture["revision"], r"^[0-9a-f]{40}$")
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
            (repo / "source.go").write_text("package source\n", encoding="utf-8")
            (repo / "LICENSE").write_text("MIT License\n", encoding="utf-8")
            scale.git(repo, "init", "-q", "--object-format=sha1", env=env)
            scale.git(repo, "add", ".", env=env)
            scale.git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm",
                      "Test acceptance source", env=env)
            revision = scale.git(repo, "rev-parse", "HEAD", env=env)
            fixture = {"id": "fixture", "repository": "https://example.invalid/repository.git", "revision": revision,
                       "rootModule": {"gitBlob": scale.git(repo, "rev-parse", "HEAD:go.mod", env=env)},
                       "licenseFiles": [{"path": "LICENSE", "gitBlob": scale.git(repo, "rev-parse", "HEAD:LICENSE", env=env)}]}
            manifest = root / "sources.json"
            output = root / "prepared"
            args = ["prepare-source", "fixture", "--prepared", str(output), "--source", str(repo), "--go", str(go)]
            with patch.object(shared_index_oracle, "ACCEPTANCE_SOURCES", manifest):
                scale.dump(manifest, {"format": 1, "corpora": [fixture]})
                self.assertEqual(shared_index_oracle.main(args), 0)
                prepared = json.loads((output / "source.json").read_text(encoding="utf-8"))
                self.assertEqual(prepared["revision"], revision)
                self.assertEqual(prepared["trackedGoFiles"], 1)
                self.assertEqual(prepared["trackedFiles"], 3)

                fixture["rootModule"]["gitBlob"] = "0" * 40
                scale.dump(manifest, {"format": 1, "corpora": [fixture]})
                with self.assertRaisesRegex(ValueError, "does not match the pinned go.mod"):
                    shared_index_oracle.main(args + ["--prepared", str(root / "rejected")])
                self.assertFalse((root / "rejected").exists())
                self.assertTrue((output / "source.json").is_file())


if __name__ == "__main__":
    unittest.main()
