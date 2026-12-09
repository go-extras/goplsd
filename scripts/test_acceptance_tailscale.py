"""Regressions for the Tailscale platform and feature-profile driver."""

from datetime import datetime, timedelta, timezone
import json
import math
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

import acceptance_guard as guard
import acceptance_tailscale as tailscale
import scale


def span(path, line, root="checkout"):
    return [root, path, line, 5, line, 9]


def answers(platform, feature, extra=()):
    return {tailscale.PLATFORM_QUERY: {"definition": [span(platform, 10)]},
            tailscale.FEATURE_QUERY: {"definition": [span(feature, 4)]},
            tailscale.SDK_QUERY: {"definition": [span("os/stat.go", 12, root="sdk")]}, **dict(extra)}


def recipes():
    return {name: tailscale.expected_recipe(name) for name in tailscale.PROFILES}


def observed_selection(wrong=None):
    rows = {}
    for name, recipe in recipes().items():
        files = recipe["definitionFiles"]
        expected = answers(files[tailscale.PLATFORM_QUERY][1], files[tailscale.FEATURE_QUERY][1])
        product = answers(tailscale.PLATFORM_FILES[False], files[tailscale.FEATURE_QUERY][1]) if name == wrong \
            else expected
        rows[name] = {"oracle": expected, "product": product}
    return rows


class CatalogTests(unittest.TestCase):
    def test_the_pinned_catalogs_hold_every_profile_of_the_story(self):
        found = tailscale.check_catalog()
        self.assertEqual(set(found), set(tailscale.PROFILES))
        self.assertEqual(found["windows-amd64"]["definitionFiles"][tailscale.PLATFORM_QUERY][1],
                         tailscale.PLATFORM_FILES[True])
        self.assertEqual(found[tailscale.OMIT_SSH]["tags"], ["ts_omit_ssh"])

    def test_recipes_separate_platform_and_feature_files(self):
        windows, omit, linux = (tailscale.expected_recipe(name) for name in ("windows-amd64", "no-ssh", "linux-arm64"))
        self.assertEqual(windows["definitionFiles"][tailscale.PLATFORM_QUERY][1], tailscale.PLATFORM_FILES[True])
        self.assertEqual(windows["definitionFiles"][tailscale.FEATURE_QUERY][1], tailscale.FEATURE_FILES[True])
        self.assertFalse(windows["packageMembership"][tailscale.CONDREGISTER]["goFiles"][tailscale.MAYBE_SSH])
        self.assertEqual(omit["target"], "linux/amd64")
        self.assertEqual(omit["definitionFiles"][tailscale.FEATURE_QUERY][1], tailscale.FEATURE_FILES[False])
        self.assertFalse(omit["packageMembership"][tailscale.CONDREGISTER]["imports"][tailscale.SSH_IMPORT])
        self.assertTrue(linux["packageMembership"][tailscale.CONDREGISTER]["goFiles"][tailscale.MAYBE_SSH])
        self.assertEqual(linux["definitionFiles"][tailscale.PLATFORM_QUERY][1], tailscale.PLATFORM_FILES[False])

    def test_the_remedy_names_the_profile_and_the_native_preflight(self):
        text = tailscale.remedy("darwin-arm64")
        self.assertIn("--profile darwin-arm64", text)
        self.assertIn("--native-preflight", text)


class SelectionTests(unittest.TestCase):
    def test_definition_file_needs_one_path(self):
        self.assertEqual(tailscale.definition_file(answers("a.go", "b.go"), tailscale.PLATFORM_QUERY),
                         ["checkout", "a.go"])
        mixed = {tailscale.PLATFORM_QUERY: {"definition": [span("a.go", 1), span("b.go", 2)]}}
        self.assertIsNone(tailscale.definition_file(mixed, tailscale.PLATFORM_QUERY))
        self.assertIsNone(tailscale.definition_file({}, tailscale.PLATFORM_QUERY))

    def test_every_profile_must_resolve_its_own_file(self):
        self.assertEqual(tailscale.selection_verdict(observed_selection(), recipes(), tailscale.PLATFORM_QUERY),
                         ("PASS", None))
        status, reason = tailscale.selection_verdict(observed_selection("windows-amd64"), recipes(),
                                                     tailscale.PLATFORM_QUERY)
        self.assertEqual(status, "FAIL")
        self.assertIn("windows-amd64", reason)

    def test_a_wrong_oracle_or_a_missing_profile_blocks(self):
        rows = observed_selection()
        rows["windows-amd64"]["oracle"] = rows["linux-amd64"]["oracle"]
        self.assertEqual(tailscale.selection_verdict(rows, recipes(), tailscale.PLATFORM_QUERY)[0], "BLOCKED")
        rows = observed_selection()
        del rows["darwin-amd64"]
        status, reason = tailscale.selection_verdict(rows, recipes(), tailscale.PLATFORM_QUERY)
        self.assertEqual(status, "BLOCKED")
        self.assertIn("darwin-amd64", reason)

    def test_membership_needs_both_probes_and_the_oracle(self):
        wanted = recipes()
        rows = {name: {"oracle": recipe["packageMembership"], "profile": recipe["packageMembership"]}
                for name, recipe in wanted.items()}
        self.assertEqual(tailscale.membership_verdict(rows, wanted), ("PASS", None))
        wrong = dict(rows, **{"no-ssh": {"oracle": wanted["no-ssh"]["packageMembership"],
                                         "profile": wanted["linux-amd64"]["packageMembership"]}})
        self.assertEqual(tailscale.membership_verdict(wrong, wanted)[0], "FAIL")
        stale = dict(rows, **{"no-ssh": {"oracle": None, "profile": wanted["no-ssh"]["packageMembership"]}})
        self.assertEqual(tailscale.membership_verdict(stale, wanted)[0], "BLOCKED")
        positive = {name: row for name, row in rows.items() if name.startswith(("linux", "darwin"))}
        self.assertEqual(tailscale.membership_verdict(positive, wanted)[0], "BLOCKED")

    def test_combine_prefers_failure_then_blocking(self):
        self.assertEqual(tailscale.combine(("PASS", None), ("BLOCKED", "b"), ("FAIL", "f")), ("FAIL", "f"))
        self.assertEqual(tailscale.combine(("PASS", None), ("BLOCKED", "b")), ("BLOCKED", "b"))
        self.assertEqual(tailscale.combine(("PASS", None), ("PASS", None)), ("PASS", None))


class IsolationTests(unittest.TestCase):
    def test_one_profile_may_keep_its_key_across_checkouts(self):
        contexts = {"repository/linux-amd64": {"profile": "linux-amd64", "profileKey": "k1", "contextId": "c1"},
                    "linux/linux-amd64": {"profile": "linux-amd64", "profileKey": "k1", "contextId": "c2"},
                    "repository/no-ssh": {"profile": "no-ssh", "profileKey": "k2", "contextId": "c3"}}
        self.assertIsNone(tailscale.isolation_problem(contexts))

    def test_distinct_profiles_or_checkouts_never_share(self):
        shared_key = {"a/linux-amd64": {"profile": "linux-amd64", "profileKey": "k", "contextId": "c1"},
                      "a/no-ssh": {"profile": "no-ssh", "profileKey": "k", "contextId": "c2"}}
        self.assertIn("profile key", tailscale.isolation_problem(shared_key))
        shared_context = {"a/linux-amd64": {"profile": "linux-amd64", "profileKey": "k", "contextId": "c"},
                          "b/linux-amd64": {"profile": "linux-amd64", "profileKey": "k", "contextId": "c"}}
        self.assertIn("context", tailscale.isolation_problem(shared_context))


class OutcomeTests(unittest.TestCase):
    def test_a_refusal_needs_the_typed_code_without_fallback(self):
        code = tailscale.UNSUPPORTED["errorCode"]
        self.assertEqual(tailscale.refusal_verdict({"outcome": "REFUSED", "errorCode": code, "fallback": False}, code),
                         ("PASS", None))
        for row in ({"outcome": "REFUSED", "errorCode": "not_ready", "fallback": False},
                    {"outcome": "REFUSED", "errorCode": code, "fallback": True},
                    {"outcome": "ACCEPTED", "errorCode": None, "fallback": False},
                    {"outcome": "REFUSED", "errorCode": None, "fallback": False}, None):
            self.assertEqual(tailscale.refusal_verdict(row, code)[0], "FAIL", row)

    def test_an_existing_connection_follows_or_retires(self):
        expected = answers("a.go", "b.go")
        self.assertEqual(tailscale.retired_verdict({"kind": "ok", "answers": expected}, expected), ("PASS", None))
        self.assertEqual(tailscale.retired_verdict({"kind": "ok", "answers": expected}, expected, allow_answer=False)[0],
                         "FAIL")
        self.assertEqual(tailscale.retired_verdict({"kind": "ok", "answers": {}}, expected)[0], "FAIL")
        self.assertEqual(tailscale.retired_verdict({"kind": "error", "code": "stale_generation"}, expected),
                         ("PASS", None))
        self.assertEqual(tailscale.retired_verdict({"kind": "error", "code": "backend_failure"}, expected)[0], "FAIL")

    def test_diagnostics_separate_the_edited_build(self):
        oracle = {"edited": {"marker": True}}
        observed = {"edited": {"marker": True}, "bystander": {"marker": False}, "otherCheckout": {"marker": False},
                    "restored": {"marker": False}}
        self.assertEqual(tailscale.diagnostics_verdict(observed, oracle), ("PASS", None))
        self.assertEqual(tailscale.diagnostics_verdict(dict(observed, bystander={"marker": True}), oracle)[0], "FAIL")
        self.assertEqual(tailscale.diagnostics_verdict(dict(observed, edited={"marker": False}), oracle)[0], "FAIL")
        self.assertEqual(tailscale.diagnostics_verdict({"edited": {"marker": True}}, oracle)[0], "BLOCKED")
        self.assertEqual(tailscale.diagnostics_verdict(observed, {"edited": {"marker": False}})[0], "BLOCKED")


class PerformanceTests(unittest.TestCase):
    started = datetime(2026, 12, 1, tzinfo=timezone.utc)

    def budget(self, **changes):
        value = {"format": 1, "candidateSHA256": "abc", "frozenAt": (self.started - timedelta(hours=1)).isoformat(),
                 "max": {"firstCorrectAnswerMs": 1000, "recoveryMs": 500}}
        return dict(value, **changes)

    def test_without_a_frozen_budget_performance_is_blocked(self):
        self.assertEqual(tailscale.performance_verdict({}, None, "abc", self.started)[0], "BLOCKED")
        late = self.budget(frozenAt=(self.started + timedelta(seconds=1)).isoformat())
        self.assertEqual(tailscale.performance_verdict({}, late, "abc", self.started)[0], "BLOCKED")
        self.assertEqual(tailscale.performance_verdict({}, self.budget(), "other", self.started)[0], "BLOCKED")
        naive = self.budget(frozenAt="2026-11-30T00:00:00")
        self.assertEqual(tailscale.performance_verdict({}, naive, "abc", self.started)[0], "BLOCKED")
        unknown = self.budget(max={"wallMs": 1})
        self.assertEqual(tailscale.performance_verdict({}, unknown, "abc", self.started)[0], "BLOCKED")

    def test_measurements_are_judged_against_the_budget(self):
        measured = {"firstCorrectAnswerMs": 900, "recoveryMs": 400}
        self.assertEqual(tailscale.performance_verdict(measured, self.budget(), "abc", self.started), ("PASS", None))
        status, reason = tailscale.performance_verdict(dict(measured, recoveryMs=501), self.budget(), "abc",
                                                       self.started)
        self.assertEqual((status, reason), ("FAIL", "performance limit exceeded: recoveryMs"))
        self.assertEqual(tailscale.performance_verdict({"firstCorrectAnswerMs": 1}, self.budget(), "abc",
                                                       self.started)[0], "BLOCKED")

    def test_worst_metrics_ignore_missing_values(self):
        rows = [{"firstCorrectAnswerMs": 10, "recoveryMs": None}, {"firstCorrectAnswerMs": 30},
                {"recoveryMs": 7, "peakSampledMemoryBytes": math.nan}]
        self.assertEqual(tailscale.worst_metrics(rows), {"firstCorrectAnswerMs": 30, "recoveryMs": 7})

    def test_steady_memory_starts_at_the_first_warm_round(self):
        recorded = {"memoryKind": "pssBytes", "resourceSampleLimitReached": False,
                    "operations": [{"round": 0, "startMs": 0}, {"round": 1, "startMs": 100}],
                    "ownedProcessSamples": [{"startMs": 50, "pssBytes": 900}, {"startMs": 100, "pssBytes": 10},
                                            {"startMs": 200, "pssBytes": 30}, {"startMs": 300, "pssBytes": None}]}
        self.assertEqual(tailscale.steady_memory(recorded), 20)
        self.assertIsNone(tailscale.steady_memory(dict(recorded, resourceSampleLimitReached=True)))
        self.assertIsNone(tailscale.steady_memory(dict(recorded, operations=[{"round": 0, "startMs": 0}])))


class SDKTests(unittest.TestCase):
    def evidence(self, **changes):
        value = {"resolved": {"path": "/sdk/bin/go", "sha256": "s", "version": "go1.27.4"},
                 "profileVersions": {"linux-amd64": "go1.27.4"}, "pinnedVersions": {"linux-amd64": "go1.27.4"},
                 "toolchainModules": {"before": {"linux-amd64": []}, "after": {"linux-amd64": []}},
                 "sdkSHA256After": "s", "serviceEnvironment": {"GOTOOLCHAIN": "local", "GOPROXY": "off"},
                 "doctor": {"linux-amd64": {"goVersions": ["go1.27.4"], "goPaths": ["/sdk/bin/go"], "expected": None},
                            tailscale.ALTERNATE_SDK: {"goVersions": ["go1.27.3"], "goPaths": ["/other/bin/go"],
                                                      "expected": {"version": "go1.27.3", "path": "/other/bin/go"}}}}
        return dict(value, **changes)

    def test_the_verified_sdk_answers_every_profile(self):
        self.assertEqual(tailscale.sdk_verdict(self.evidence()), ("PASS", None))

    def test_a_switched_or_downloaded_toolchain_fails(self):
        downloaded = self.evidence(toolchainModules={"before": {"linux-amd64": []},
                                                     "after": {"linux-amd64": ["toolchain@v0.0.1"]}})
        self.assertEqual(tailscale.sdk_verdict(downloaded)[0], "FAIL")
        other = self.evidence(doctor={"linux-amd64": {"goVersions": ["go1.28.0"], "goPaths": ["/sdk/bin/go"]}})
        self.assertEqual(tailscale.sdk_verdict(other)[0], "FAIL")

    def test_missing_sdk_evidence_blocks(self):
        for evidence in (self.evidence(doctor={}),
                         self.evidence(doctor={"linux-amd64": {"error": "unknown command"}}),
                         self.evidence(pinnedVersions={"linux-amd64": "go1.27.3"}),
                         self.evidence(serviceEnvironment={"GOTOOLCHAIN": "auto", "GOPROXY": "off"}),
                         self.evidence(toolchainModules={"before": {"linux-amd64": ["toolchain"]}}),
                         self.evidence(sdkSHA256After=None)):
            self.assertEqual(tailscale.sdk_verdict(evidence)[0], "BLOCKED", evidence)

    def test_doctor_values_are_collected_from_nested_reports(self):
        report = {"profile": {"goPath": "/a", "nested": [{"goPath": "/b"}, {"goPath": ""}]}, "goPath": None}
        self.assertEqual(sorted(tailscale.doctor_values(report, "goPath")), ["/a", "/b"])

    def test_toolchain_modules_are_found_in_either_cache_layout(self):
        with tempfile.TemporaryDirectory() as directory:
            cache = Path(directory)
            self.assertEqual(tailscale.toolchain_modules(cache), [])
            (cache / "golang.org" / "toolchain@v0.0.1-go1.28.0.linux-amd64").mkdir(parents=True)
            (cache / "cache" / "download" / "golang.org" / "toolchain").mkdir(parents=True)
            (cache / "golang.org" / "x").mkdir()
            self.assertEqual(tailscale.toolchain_modules(cache), ["toolchain@v0.0.1-go1.28.0.linux-amd64", "toolchain"])


class ReductionTests(unittest.TestCase):
    def test_no_evidence_is_never_a_pass(self):
        status, criteria = tailscale.reduce_cells({})
        self.assertEqual(status, "BLOCKED")
        self.assertTrue(all(row["status"] == "BLOCKED" for row in criteria.values()))
        cells = {cell: {"status": "PASS", "evidence": {"x": 1}} for cell in tailscale.CELLS}
        cells["sdk"] = {"status": "PASS", "evidence": {}}
        status, criteria = tailscale.reduce_cells(cells)
        self.assertEqual(status, "BLOCKED")
        self.assertEqual(criteria["verifiedSDK"]["blocked"], ["sdk"])
        self.assertEqual(criteria["platformAndFeatureMembership"]["status"], "PASS")

    def test_every_cell_decides_some_criterion_and_a_failure_wins(self):
        named = {cell for cells in tailscale.CRITERIA.values() for cell in cells}
        self.assertEqual(named, set(tailscale.CELLS))
        cells = {cell: {"status": "PASS", "evidence": {"x": 1}} for cell in tailscale.CELLS}
        self.assertEqual(tailscale.reduce_cells(cells)[0], "PASS")
        cells["platformEdit"] = {"status": "FAIL", "reason": "wrong answer"}
        cells["alternateSDK"] = {"status": "BLOCKED", "reason": "no second SDK"}
        status, criteria = tailscale.reduce_cells(cells)
        self.assertEqual(status, "FAIL")
        self.assertEqual(criteria["oracleAgreement"]["failed"], ["platformEdit"])
        self.assertEqual(criteria["noCrossIdentityCache"]["status"], "BLOCKED")
        self.assertEqual(tailscale.cell_status({"status": "SKIPPED", "evidence": {"x": 1}}), "BLOCKED")


class EditTests(unittest.TestCase):
    def test_answers_move_only_in_the_edited_file(self):
        moved = tailscale.shift_answers({"q": {"definition": [span("a.go", 3), span("a.go", 1), span("b.go", 5)]}},
                                        "a.go", 2)
        self.assertEqual(moved, {"q": {"definition": [span("a.go", 1), span("a.go", 4), span("b.go", 5)]}})
        sdk = {"q": {"references": [["sdk", "a.go", 4, 0, 4, 1]]}}
        self.assertEqual(tailscale.shift_answers(sdk, "a.go", 0), sdk)

    def test_a_line_is_inserted_after_one_whole_anchor_line(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "atomicfile_windows.go"
            path.write_bytes(b"//go:build windows\n\npackage atomicfile\n\nfunc f() {}\n")
            original, line = tailscale.insert_line(path, tailscale.PACKAGE_LINE, tailscale.COMMENT_LINE)
            self.assertEqual(line, 3)
            self.assertEqual(path.read_bytes().splitlines()[line], tailscale.COMMENT_LINE.rstrip(b"\n"))
            path.write_bytes(original)
            for content in (b"package atomicfile\npackage atomicfile\n", b"xpackage atomicfile\n", b"package x\n"):
                path.write_bytes(content)
                with self.assertRaises(tailscale.Blocked):
                    tailscale.insert_line(path, tailscale.PACKAGE_LINE, tailscale.COMMENT_LINE)
                self.assertEqual(path.read_bytes(), content)


class ParsingTests(unittest.TestCase):
    def base(self):
        return ["--prepared", "p", "--scope", "s", "--oracle", "o", "--broker", "/bin/sh", "--backend", "/bin/sh",
                "--backend-manifest", "m", "--output", "out", "--log-dir", "logs"]

    def test_scopes_and_oracles_pair_up(self):
        args = tailscale.parse_args(self.base() + ["--scope", "s2", "--oracle", "o2"])
        self.assertEqual([str(path) for path in args.scope], ["s", "s2"])
        self.assertEqual(args.warm_repeats, 5)
        with self.assertRaises(SystemExit), open(os.devnull, "w") as sink, \
                mock.patch("sys.stderr", sink):
            tailscale.parse_args(self.base() + ["--scope", "s2"])
        with self.assertRaises(SystemExit), open(os.devnull, "w") as sink, \
                mock.patch("sys.stderr", sink):
            tailscale.parse_args(self.base() + ["--warm-repeats", "21"])

    def test_failure_codes_are_typed(self):
        self.assertEqual(tailscale.failure_code(scale.RPCError("tools/call", -32000, {"code": "not_ready"})),
                         "not_ready")
        self.assertEqual(tailscale.failure_code(ValueError("indexed query failed: stale_generation")),
                         "stale_generation")
        self.assertEqual(tailscale.failure_code(ValueError("changed index generation 4")), "not_ready")
        self.assertIsNone(tailscale.failure_code(ValueError("wrong answer")))
        self.assertEqual(tailscale.stderr_code("exit 1: unsupported_index_profile: freebsd/amd64"),
                         "unsupported_index_profile")
        self.assertIsNone(tailscale.stderr_code("exit 1"))

    def test_registered_settings_keep_the_profile_module_cache(self):
        spec = {"target": "windows/amd64", "indexTests": True, "tags": ["ts_omit_ssh"], "moduleMode": "readonly"}
        value = tailscale.settings(spec, Path("/sdk/bin/go"), Path("/cache/windows"), {"GOAMD64": "v3"})
        self.assertEqual((value["goos"], value["goarch"], value["go"]), ("windows", "amd64", "/sdk/bin/go"))
        self.assertEqual(value["env"], {"GOMODCACHE": "/cache/windows", "GOAMD64": "v3"})
        self.assertEqual(value["buildFlags"], ["-mod=readonly"])
        self.assertEqual(value["tags"], ["ts_omit_ssh"])


@unittest.skipIf(shutil.which("go") is None, "requires go")
class MainTests(unittest.TestCase):
    def test_another_source_is_blocked_before_any_agent(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            prepared = work / "prepared"
            (prepared / "repository").mkdir(parents=True)
            (prepared / "source.json").write_text('{"corpus": "tailscale", "revision": "other"}\n')
            (work / "manifest.json").write_text("{}\n")
            output = work / "result.json"
            code = tailscale.main(["--prepared", str(prepared), "--scope", "s", "--oracle", "o",
                                   "--broker", "/bin/sh", "--backend", "/bin/sh",
                                   "--backend-manifest", str(work / "manifest.json"), "--go", "go",
                                   "--output", str(output), "--log-dir", str(work / "logs")])
            result = json.loads(output.read_text())
        self.assertEqual(code, 1)
        self.assertEqual(result["status"], "BLOCKED")
        self.assertIn("pinned Tailscale revision", result["reason"])
        self.assertEqual(result["cells"], {})
        self.assertTrue(all(row["status"] == "BLOCKED" for row in result["criteria"].values()))


FILES = {
    "go.mod": "module example.com/fixture\n\ngo 1.22\n",
    "atomicfile/atomicfile.go": "package atomicfile\n\nfunc Write() error { return rename() }\n",
    "atomicfile/atomicfile_windows.go": "package atomicfile\n\nfunc rename() error { return nil }\n",
    "atomicfile/atomicfile_notwindows.go": "//go:build !windows\n\npackage atomicfile\n\n"
                                           "func rename() error { return nil }\n",
    "feature/feature_ssh_enabled.go": "//go:build !ts_omit_ssh\n\npackage feature\n\nconst SSH = true\n",
    "feature/feature_ssh_disabled.go": "//go:build ts_omit_ssh\n\npackage feature\n\nconst SSH = false\n",
}


def write_module(root, extra=None):
    for relative, content in dict(FILES, **(extra or {})).items():
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content)


@unittest.skipIf(shutil.which("go") is None, "requires go")
class NativeFixtureTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.root = self.work / "module"
        write_module(self.root)
        self.go = scale.resolve_go(scale.absolute_program("go"))
        self.env = dict(scale.environment(self.work, self.go, offline=True), GOFLAGS="-mod=readonly", GOWORK="off")
        Path(self.env["GOMODCACHE"]).mkdir()

    def target(self, goos, goarch, **extra):
        return dict(self.env, GOOS=goos, GOARCH=goarch, **extra)

    def test_every_target_and_tag_set_passes_the_offline_preflight(self):
        for goos, goarch, tags in (("linux", "amd64", []), ("windows", "amd64", []), ("darwin", "arm64", []),
                                   ("linux", "amd64", ["ts_omit_ssh"])):
            row = tailscale.native_preflight(self.go, self.root, self.target(goos, goarch), tags, 120)
            self.assertEqual(row, {"status": "PASS", "packages": 2}, (goos, goarch, tags))

    def test_a_missing_module_blocks_before_any_agent(self):
        write_module(self.root, {"go.mod": FILES["go.mod"] + "\nrequire example.com/absent v1.0.0\n",
                                 "feature/use.go": 'package feature\n\nimport _ "example.com/absent"\n'})
        row = tailscale.native_preflight(self.go, self.root, self.target("windows", "amd64"), [], 120)
        self.assertEqual(row["status"], "BLOCKED")
        self.assertTrue(row["reason"])

    def profile(self, goos, goarch):
        env = self.target(goos, goarch, GOCACHE=str(self.work / "base-build"))
        fixed = {"sdk": scale.run(self.go, "env", "GOROOT", env=env), "modcache": env["GOMODCACHE"]}
        packages = tailscale.oracle_test_scope.graph(self.go, self.root, env, ["./..."], [], 120, tests=True)
        files = tailscale.oracle_test_scope.Scope({"checkout": self.root}, fixed).selected_sources(packages, True)
        return SimpleNamespace(name=f"{goos}-{goarch}", env=env, patterns=["./..."], fixed=fixed, files=files,
                               spec={"tags": [], "indexTests": True})

    def test_a_feature_level_reuses_the_oracle_only_with_the_same_selection(self):
        args = SimpleNamespace(go=self.go, timeout=120)
        profile = self.profile("linux", "amd64")
        self.assertIn(("checkout", "atomicfile/atomicfile_notwindows.go"), profile.files)
        same = tailscale.feature_level(args, profile, self.root, "GOAMD64", "v3", self.work / "same")
        self.assertTrue(same["sameSelection"], same)
        self.assertEqual(same["sdkDefault"], "v1")
        write_module(self.root, {"atomicfile/fast_v3.go": "//go:build amd64.v3\n\npackage atomicfile\n"})
        other = tailscale.feature_level(args, profile, self.root, "GOAMD64", "v3", self.work / "other")
        self.assertFalse(other["sameSelection"])
        self.assertIn("own oracle", other["reason"])
        arm = self.profile("linux", "arm64")
        invalid = tailscale.feature_level(args, arm, self.root, "GOARM64", "v7", self.work / "invalid")
        self.assertFalse(invalid["sameSelection"])
        self.assertIn("cannot be listed", invalid["reason"])


GIT_ENV = {"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.invalid", "GIT_COMMITTER_NAME": "t",
           "GIT_COMMITTER_EMAIL": "t@example.invalid"}


@unittest.skipIf(shutil.which("git") is None, "requires git")
class WorktreeTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.work = Path(directory.name).resolve()
        self.repository = self.work / "repository"
        write_module(self.repository)
        self.env = tailscale.git_environment()
        self.git("init", "--quiet")
        self.git("add", "--all")
        self.git("commit", "--quiet", "-m", "fixture")
        self.head = self.git("rev-parse", "HEAD")

    def git(self, *words):
        return subprocess.run(["git", "-C", str(self.repository), *words], env=dict(self.env, **GIT_ENV), check=True,
                              capture_output=True, text=True).stdout.strip()

    def test_a_clean_checkout_uses_the_pinned_revision(self):
        self.assertEqual(tailscale.base_commit(self.repository, self.head, self.env, 60), self.head)
        with self.assertRaises(tailscale.Blocked):
            tailscale.base_commit(self.repository, "0" * 40, self.env, 60)

    def test_staged_and_untracked_bytes_reach_the_worktrees_without_touching_the_checkout(self):
        (self.repository / "atomicfile" / "atomicfile.go").write_text("package atomicfile\n\n// patched\n")
        self.git("add", "atomicfile/atomicfile.go")
        (self.repository / "notes.go").write_text("package fixture\n")
        status = self.git("status", "--porcelain")
        index = (self.repository / ".git" / "index").read_bytes()
        before = guard.snapshot_checkout(self.repository)
        base = tailscale.base_commit(self.repository, self.head, self.env, 60)
        self.assertNotEqual(base, self.head)
        self.assertEqual(self.git("status", "--porcelain"), status)
        self.assertEqual((self.repository / ".git" / "index").read_bytes(), index)
        self.assertEqual(self.git("rev-parse", "HEAD"), self.head)
        with tailscale.worktrees(self.repository, base, ["linux", "windows"], self.work / "trees", self.env,
                                 60) as trees:
            self.assertEqual(set(trees), {"linux", "windows"})
            for root in trees.values():
                self.assertEqual(guard.snapshot_checkout(root)["sha256"], before["sha256"])
        self.assertEqual(list((self.work / "trees").iterdir()), [])
        self.assertEqual(len(self.git("worktree", "list", "--porcelain").split("\n\n")), 1)
        self.assertEqual(guard.snapshot_checkout(self.repository)["sha256"], before["sha256"])

    def test_worktrees_are_removed_when_the_story_fails(self):
        with self.assertRaises(RuntimeError):
            with tailscale.worktrees(self.repository, self.head, ["linux"], self.work / "trees", self.env, 60):
                raise RuntimeError("story failed")
        self.assertEqual(list((self.work / "trees").iterdir()), [])
        self.assertEqual(len(self.git("worktree", "list", "--porcelain").split("\n\n")), 1)


if __name__ == "__main__":
    unittest.main()
