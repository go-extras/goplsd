"""Regressions for the acceptance checkout guard and tool catalog check."""

import contextlib
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest

import acceptance_guard as guard


class CheckoutGuardTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name) / "checkout"
        for name, text in {"go.mod": "module example.test\n", "main.go": "package main\n",
                           "vendor/dep/dep.go": "package dep\n", "pkg/a.go": "package pkg\n",
                           ".git/HEAD": "ref: refs/heads/main\n"}.items():
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)

    def tearDown(self):
        self.temporary.cleanup()

    def compare(self, before, *allow):
        return guard.compare_checkouts(before, guard.snapshot_checkout(self.root), allow)

    def test_an_unchanged_checkout_passes_and_skips_git_metadata(self):
        before = guard.snapshot_checkout(self.root)
        self.assertNotIn(".git/HEAD", before["entries"])
        (self.root / ".git/HEAD").write_text("ref: refs/heads/other\n")
        result = self.compare(before)
        self.assertEqual(result["status"], "PASS")
        self.assertEqual(result["changes"], [])

    def test_every_unallowed_change_fails(self):
        before = guard.snapshot_checkout(self.root)
        (self.root / "main.go").write_text("package main\n\nfunc main() {}\n")
        (self.root / "pkg/a.go").unlink()
        (self.root / "new.go").write_text("package main\n")
        result = self.compare(before)
        self.assertEqual(result["status"], "FAIL")
        self.assertEqual({(change["path"], change["change"]) for change in result["changes"]},
                         {("main.go", "changed"), ("pkg/a.go", "removed"), ("new.go", "added")})
        self.assertEqual(result["violations"], 3)

    def test_named_harness_mutations_are_allowed(self):
        before = guard.snapshot_checkout(self.root)
        (self.root / "main.go").write_text("package main // harness edit\n")
        (self.root / "pkg/b.go").write_text("package pkg\n")
        result = self.compare(before, "main.go", "pkg/")
        self.assertEqual(result["status"], "PASS")
        self.assertTrue(all(change["allowed"] for change in result["changes"]))

    def test_protected_files_need_an_exact_allowance(self):
        before = guard.snapshot_checkout(self.root)
        (self.root / "go.mod").write_text("module example.test\n\ngo 1.27\n")
        (self.root / "vendor/dep/dep.go").write_text("package dep // changed\n")
        result = self.compare(before, "./", "vendor/")
        self.assertEqual(result["status"], "FAIL")
        self.assertTrue(all(change["protected"] and not change["allowed"] for change in result["changes"]))
        self.assertEqual(self.compare(before, "go.mod", "vendor/dep/dep.go")["status"], "PASS")

    @unittest.skipIf(sys.platform == "win32", "Windows does not expose a POSIX executable permission bit")
    def test_executable_bit_changes_are_changes(self):
        before = guard.snapshot_checkout(self.root)
        os.chmod(self.root / "main.go", 0o755)
        self.assertEqual(self.compare(before)["changes"], [
            {"path": "main.go", "change": "changed", "protected": False, "allowed": False}])

    def test_replacing_a_file_with_a_directory_is_a_change(self):
        before = guard.snapshot_checkout(self.root)
        path = self.root / "main.go"
        path.unlink()
        path.mkdir()
        self.assertEqual(self.compare(before)["changes"], [
            {"path": "main.go", "change": "removed", "protected": False, "allowed": False}])

    @unittest.skipIf(sys.platform == "win32", "symlinks need privileges on Windows")
    def test_symlinks_are_recorded_by_target_and_not_followed(self):
        outside = Path(self.temporary.name) / "outside"
        outside.mkdir()
        (outside / "secret.go").write_text("package outside\n")
        os.symlink(outside, self.root / "linked")
        os.symlink("main.go", self.root / "alias.go")
        before = guard.snapshot_checkout(self.root)
        self.assertEqual(before["entries"]["linked"], {"type": "symlink", "target": str(outside)})
        self.assertEqual(before["entries"]["alias.go"], {"type": "symlink", "target": "main.go"})
        self.assertFalse(any(path.startswith("linked/") for path in before["entries"]))
        (outside / "secret.go").write_text("package outside // changed\n")
        self.assertEqual(self.compare(before)["status"], "PASS")
        os.remove(self.root / "alias.go")
        os.symlink("pkg/a.go", self.root / "alias.go")
        self.assertEqual(self.compare(before)["status"], "FAIL")

    def test_manifests_do_not_record_the_absolute_checkout_path(self):
        manifest = guard.snapshot_checkout(self.root)
        self.assertNotIn(str(self.root), json.dumps(manifest))

    def test_read_only_checkout_reports_an_ignored_file_change(self):
        path = self.root / "ignored"
        path.write_text("first")
        (self.root / ".gitignore").write_text("ignored\n")
        with self.assertRaisesRegex(guard.EvidenceError, "changed 1 checkout files:.*ignored"):
            with guard.read_only_checkout(self.root):
                path.write_text("second")

    def test_compare_rejects_a_modified_checkout_manifest(self):
        before = guard.snapshot_checkout(self.root)
        after = guard.snapshot_checkout(self.root)
        after["entries"].pop("go.mod")
        with self.assertRaisesRegex(guard.EvidenceError, "digest does not match"):
            guard.compare_checkouts(before, after)

    def test_allowances_must_stay_inside_the_checkout(self):
        before = guard.snapshot_checkout(self.root)
        for allowance in ("/etc/passwd", "../other", ""):
            with self.subTest(allowance=allowance), self.assertRaises(guard.EvidenceError):
                guard.compare_checkouts(before, before, [allowance])


class CatalogTests(unittest.TestCase):
    def setUp(self):
        self.catalog = guard.native_catalog()

    def listed(self, *names, change=None):
        tools = []
        for name in names:
            tool = json.loads(json.dumps(self.catalog.get(name, {"name": name, "inputSchema": {"type": "object"}})))
            if name == change:
                tool["inputSchema"] = dict(tool.get("inputSchema", {}), additionalProperties=True)
            tools.append(tool)
        return {"tools": tools}

    def hybrid(self, index_available=False, settings=None):
        return sorted(guard.expected_tools("hybrid", self.catalog, settings, index_available))

    def test_hybrid_defaults_come_from_the_go_source_and_the_captured_catalog(self):
        defaults = guard.default_hybrid_tools()
        self.assertTrue(defaults)
        self.assertLessEqual(set(defaults), set(self.catalog))
        result = guard.check_catalog(self.listed(*self.hybrid(True)), "hybrid", self.catalog, index_available=True)
        self.assertEqual(result["status"], "PASS")
        self.assertIn("goplsd_index_batch", result["tools"])

    def test_profile_settings_select_native_tools(self):
        settings = {"go_context": True, "go_search": False}
        names = self.hybrid(settings=settings)
        self.assertIn("go_context", names)
        self.assertNotIn("go_search", names)
        self.assertEqual(guard.check_catalog(self.listed(*names), "hybrid", self.catalog, settings)["status"], "PASS")
        with self.assertRaises(guard.EvidenceError):
            guard.expected_tools("hybrid", self.catalog, {"go_unaudited": True})

    def test_tools_of_the_embedded_engine_are_optional(self):
        engine = guard.native_catalog(guard.ENGINE_CATALOG)
        self.assertFalse(set(engine) & set(self.catalog))
        overrides = guard.native_catalog(guard.ENGINE_OVERRIDES)
        self.assertLessEqual(set(overrides), set(self.catalog))
        plain = self.listed(*self.hybrid())
        observed = {"tools": [dict(overrides.get(tool["name"], tool)) for tool in plain["tools"]]}
        changed = [{"problem": "schema differs from the captured catalog", "tools": sorted(overrides)}]
        # The schemas must belong to the backend that offers the other tools.
        self.assertEqual(guard.check_catalog(observed, "hybrid", self.catalog)["problems"], changed)
        self.assertEqual(guard.check_catalog(observed, "hybrid", self.catalog, dict.fromkeys(engine, False))["status"], "PASS")
        plain["tools"] += engine.values()
        self.assertEqual(guard.check_catalog(plain, "hybrid", self.catalog)["problems"], changed)
        observed["tools"] += [dict(tool) for tool in engine.values()]
        self.assertEqual(guard.check_catalog(observed, "hybrid", self.catalog)["status"], "PASS")
        off = dict.fromkeys(engine, False)
        self.assertEqual(guard.check_catalog(observed, "hybrid", self.catalog, off)["problems"],
                         [{"problem": "unexpected", "tools": sorted(engine)}])
        self.assertEqual(guard.check_catalog(self.listed(*self.hybrid()), "hybrid", self.catalog, off)["status"], "PASS")
        self.assertEqual(guard.check_catalog(self.listed(*self.hybrid()), "hybrid", self.catalog, dict.fromkeys(engine, True))["problems"],
                         [{"problem": "missing", "tools": sorted(engine)}])
        observed["tools"][-1]["inputSchema"] = {}
        self.assertEqual(guard.check_catalog(observed, "hybrid", self.catalog)["problems"],
                         [{"problem": "schema differs from the captured catalog", "tools": [observed["tools"][-1]["name"]]}])
        native = {"tools": [*{**self.catalog, **overrides}.values(), *engine.values()]}
        for expected in (None, set(self.catalog) | set(engine)):
            result = guard.check_catalog(native, "native", self.catalog, expected_names=expected)
            self.assertEqual(result["problems"], [])
        self.assertEqual(guard.check_catalog(native, "native", self.catalog, expected_names=set(self.catalog))["problems"],
                         [{"problem": "unexpected", "tools": sorted(engine)}])
        self.assertEqual(guard.check_catalog(native, "indexed", self.catalog)["status"], "FAIL")

    def test_missing_unexpected_and_drifted_tools_fail(self):
        names = self.hybrid()
        cases = {
            "missing": self.listed(*names[1:]),
            "unexpected": self.listed(*names, "go_context"),
            "schema differs from the captured catalog": self.listed(*names, change="go_search"),
            "duplicate": self.listed(*names, names[0]),
        }
        for problem, observed in cases.items():
            with self.subTest(problem=problem):
                result = guard.check_catalog(observed, "hybrid", self.catalog)
                self.assertEqual(result["status"], "FAIL")
                self.assertIn(problem, [entry["problem"] for entry in result["problems"]])

    def test_indexed_mode_lists_exactly_the_index_tools(self):
        self.assertEqual(guard.check_catalog(self.listed(*guard.INDEXED_TOOLS), "indexed", self.catalog)["status"], "PASS")
        self.assertEqual(guard.check_catalog(self.listed("goplsd_index_definition"), "indexed", self.catalog)["status"], "FAIL")

    def test_native_mode_keeps_captured_names_and_schemas(self):
        self.assertEqual(guard.check_catalog(self.listed("go_workspace", "go_search"), "native", self.catalog)["status"], "PASS")
        for observed, problem in ((self.listed("go_workspace", "goplsd_definition"), "goplsd tool in the native catalog"),
                                  (self.listed("go_workspace", "go_unaudited"), "outside the captured catalog"),
                                  (self.listed("go_workspace", change="go_workspace"), "schema differs from the captured catalog"),
                                  ({"tools": []}, "empty catalog")):
            with self.subTest(problem=problem):
                result = guard.check_catalog(observed, "native", self.catalog)
                self.assertIn(problem, [entry["problem"] for entry in result["problems"]])
        exact = guard.check_catalog(self.listed("go_workspace"), "native", self.catalog, expected_names=["go_workspace", "go_search"])
        self.assertEqual(exact["problems"], [{"problem": "missing", "tools": ["go_search"]}])

    def test_malformed_catalogs_are_invalid(self):
        for observed in ({}, {"tools": [{"inputSchema": {}}]}, []):
            with self.subTest(observed=observed), self.assertRaises(guard.EvidenceError):
                guard.check_catalog(observed, "native", self.catalog)


ANCHOR_DIRECTORY = Path(__file__).resolve().parent.parent / "research/qualification/acceptance-anchors"


class CommandTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.directory = Path(self.temporary.name)

    def tearDown(self):
        self.temporary.cleanup()

    def write(self, name, value):
        path = self.directory / name
        path.write_text(json.dumps(value))
        return str(path)

    def main(self, *args):
        output, errors = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
            code = guard.main(list(args))
        return code, output.getvalue(), errors.getvalue()


    def test_catalog_check_reads_profile_settings(self):
        catalog = guard.native_catalog()
        names = sorted(guard.expected_tools("hybrid", catalog, {"go_context": True}))
        observed = self.write("tools.json", {"tools": [catalog.get(name, {"name": name}) for name in names]})
        settings = self.write("settings.json", {"go_context": True})
        self.assertEqual(self.main("catalog-check", observed, "--mode", "hybrid", "--mcp-tools", settings)[0], guard.EXIT_PASS)
        self.assertEqual(self.main("catalog-check", observed, "--mode", "hybrid")[0], guard.EXIT_FAIL)
        invalid = self.write("invalid.json", {"go_context": "yes"})
        self.assertEqual(self.main("catalog-check", observed, "--mode", "hybrid", "--mcp-tools", invalid)[0], guard.EXIT_INVALID)

    def test_checkout_commands_round_trip(self):
        checkout = self.directory / "checkout"
        checkout.mkdir()
        (checkout / "main.go").write_text("package main\n")
        before = str(self.directory / "before.json")
        self.assertEqual(self.main("checkout-snapshot", str(checkout), "--output", before)[0], guard.EXIT_PASS)
        (checkout / "main.go").write_text("package main // edit\n")
        after = str(self.directory / "after.json")
        self.main("checkout-snapshot", str(checkout), "--output", after)
        self.assertEqual(self.main("checkout-compare", before, after)[0], guard.EXIT_FAIL)
        self.assertEqual(self.main("checkout-compare", before, after, "--allow", "main.go")[0], guard.EXIT_PASS)


if __name__ == "__main__":
    unittest.main()
