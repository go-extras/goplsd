"""Regressions for the Grafana workspace, noise and scope driver."""

from collections import Counter
from contextlib import redirect_stderr
from datetime import datetime, timedelta, timezone
import io
from pathlib import Path
import sys
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest import mock

import acceptance_grafana as grafana


def span(path, line, column=5, root="checkout", width=6):
    return [root, path, line, column, line, column + width]


def answers():
    """A small oracle record with the shape of the Grafana catalog's edited probes; navigation sorts every span list."""
    new_cfg = span(grafana.SETTINGS_FILE, 40)
    log_new = span(grafana.LOG_FILE, 90, width=3)
    record = {grafana.ROOT_QUERY: {"definition": [new_cfg], "references": [span("pkg/cmd/server.go", 12), new_cfg,
                                                                           span(grafana.SETTINGS_FILE, 80)]},
              "settings-test-constructor": {"definition": [new_cfg], "references": [new_cfg]},
              "settings-config-type": {"definition": [span(grafana.SETTINGS_FILE, 20)],
                                       "references": [span(grafana.SETTINGS_FILE, 20),
                                                      span(grafana.SETTINGS_FILE, 41)]},
              grafana.LOG_QUERY: {"definition": [log_new], "references": [log_new, span("pkg/api/api.go", 7, width=3)]},
              grafana.CROSS_MODULE_QUERY: {"definition": [log_new]}}
    return {query: {operation: sorted(spans) for operation, spans in operations.items()}
            for query, operations in record.items()}


def counters(**values):
    return dict({"storeHits": 0, "storeMisses": 0, "storeErrors": 0, "typeChecks": 10}, **values)


def modules():
    return grafana.check_catalog()[1]


def spec(name, repository, **changes):
    """The scope.json that preparation writes for one profile over repository."""
    workspace = name in grafana.WORKSPACE_PROFILES
    root = repository if workspace else repository / grafana.LOGGER_ROOT
    roots = {"checkout": str(root)} if workspace else {"checkout": str(root), "repository": str(repository)}
    patterns = grafana.profiles.package_patterns({Path(module) for module in modules()}) if workspace else ["./..."]
    row = {"profileID": name, "target": grafana.TARGET, "tags": [], "cgo": False, "moduleMode": "readonly",
           "indexTests": True, "directoryFilters": list(grafana.FILTERS[name]),
           "original": {"roots": roots, "workspace": str(repository / "go.work") if workspace else "off",
                        "patterns": patterns}}
    if grafana.INVENTORY_LIMITS[name] is not None:
        row["maxInventoryBytes"] = grafana.INVENTORY_LIMITS[name]
    row.update(changes)
    return row


class CatalogTests(unittest.TestCase):
    def test_the_pinned_catalogs_hold_three_profiles_over_44_modules(self):
        recipes, listed = grafana.check_catalog()
        self.assertEqual(set(recipes), set(grafana.PROFILES))
        self.assertEqual(len(listed), grafana.MODULE_COUNT)
        self.assertIn(grafana.LOGGER_ROOT, listed)
        self.assertEqual(recipes[grafana.FILTERED]["directoryFilters"], ["-" + grafana.EXCLUDED])
        self.assertEqual(recipes[grafana.LOGGER]["root"], grafana.LOGGER_ROOT)

    def test_the_driver_paths_stay_below_the_declared_directories(self):
        for relative in (grafana.NOISE_DIRECTORY, grafana.FIXTURE_DIRECTORY):
            self.assertTrue(relative.startswith(grafana.EXCLUDED + "/"))
        self.assertFalse(grafana.CONSUMER_DIRECTORY.startswith(grafana.EXCLUDED))
        self.assertEqual(grafana.REINCLUDED, ["-" + grafana.EXCLUDED, "+" + grafana.FIXTURE_DIRECTORY])

    def test_a_frontend_directory_with_go_source_blocks(self):
        with tempfile.TemporaryDirectory() as directory:
            repository = Path(directory)
            features = repository / grafana.EXCLUDED
            features.mkdir(parents=True)
            (features / "app.tsx").write_text("x")
            self.assertEqual(grafana.frontend_directory(repository)["typeScriptFiles"], 1)
            (features / "stray.go").write_text("package stray\n")
            with self.assertRaises(grafana.Blocked):
                grafana.frontend_directory(repository)


class NoisePlanTests(unittest.TestCase):
    def test_the_plan_is_frozen_and_holds_every_kind(self):
        plan = grafana.noise_plan()
        self.assertEqual(len(plan), grafana.NOISE_EVENTS)
        self.assertEqual(plan, grafana.noise_plan())
        summary = grafana.plan_summary(plan, 20)
        self.assertEqual(summary["sha256"], grafana.plan_summary(grafana.noise_plan(), 20)["sha256"])
        self.assertTrue(all(summary["kinds"][kind] > 0 for kind in grafana.NOISE_KINDS))
        self.assertTrue(all(not event["name"].endswith(".go") for event in plan))
        self.assertLess(grafana.ROOT_EVENT, grafana.LOG_EVENT)
        self.assertLess(grafana.LOG_EVENT, grafana.NOISE_EVENTS)

    def test_a_replay_respects_the_file_limit_and_leaves_nothing(self):
        with tempfile.TemporaryDirectory() as directory:
            target = Path(directory)
            most = 0
            for event in grafana.noise_plan():
                grafana.apply_noise(target, event)
                most = max(most, sum(1 for _ in target.iterdir()))
            self.assertLessEqual(most, grafana.NOISE_FILES)
            self.assertEqual(list(target.iterdir()), [])

    def test_small_plans_end_with_exact_counts(self):
        for events in (2, 3, 7, 50):
            plan = grafana.noise_plan(seed=events, events=events, limit=4)
            self.assertEqual(len(plan), events)
            live = Counter()
            for event in plan:
                if event["kind"] == "create":
                    live[event["name"]] += 1
                elif event["kind"] == "rename":
                    live[event["name"]] -= 1
                    live[event["target"]] += 1
                elif event["kind"] == "delete":
                    live[event["name"]] -= 1
            self.assertFalse(+live)


class BurstTests(unittest.TestCase):
    def test_a_burst_holds_for_the_caller_and_removes_its_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            target = Path(directory) / "noise"
            seen = {}
            with grafana.Burst(target, grafana.noise_plan(), 0, holds=(300, 600), timeout=30) as burst:
                for index in (300, 600):
                    burst.hold(index)
                    seen[index] = burst.applied
                    burst.resume(index)
            self.assertEqual(seen, {300: 300, 600: 600})
            self.assertEqual(burst.applied, grafana.NOISE_EVENTS)
            self.assertIsNone(burst.error)
            self.assertFalse(target.exists())
            self.assertEqual(set(burst.record()["heldMs"]), {"300", "600"})

    def test_an_error_in_the_caller_stops_the_burst_and_cleans_up(self):
        with tempfile.TemporaryDirectory() as directory:
            target = Path(directory) / "noise"
            with self.assertRaises(RuntimeError):
                with grafana.Burst(target, grafana.noise_plan(), 0.01, holds=(300,), timeout=30) as burst:
                    burst.hold(300)
                    raise RuntimeError("caller failed")
            self.assertLess(burst.applied, grafana.NOISE_EVENTS)
            self.assertFalse(target.exists())

    def test_an_existing_directory_blocks(self):
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(grafana.Blocked):
                with grafana.Burst(Path(directory), [], 0):
                    pass

    def test_a_hold_after_the_end_blocks(self):
        with tempfile.TemporaryDirectory() as directory:
            plan = grafana.noise_plan(events=10, limit=3)
            burst = grafana.Burst(Path(directory) / "noise", plan, 0, holds=(20,), timeout=5)
            with self.assertRaises(grafana.Blocked), burst:
                burst.thread.join()
                burst.hold(20)


class EditTests(unittest.TestCase):
    def test_a_declaration_goes_before_the_function_line(self):
        original = b"package setting\n\n// NewCfg makes one.\nfunc NewCfg() *Cfg {\n\treturn nil\n}\n"
        data, column = grafana.insert_declaration(original, 3, grafana.ROOT_NAME, "NewCfg", "setting.go")
        lines = data.decode().split("\n")
        self.assertEqual(lines[3], f"var {grafana.ROOT_NAME} = NewCfg")
        self.assertEqual(lines[3][column:column + len("NewCfg")], "NewCfg")
        self.assertEqual(lines[4], "func NewCfg() *Cfg {")
        with self.assertRaises(grafana.Blocked):
            grafana.insert_declaration(original, 2, grafana.ROOT_NAME, "NewCfg", "setting.go")

    def test_an_edit_shifts_answers_and_adds_one_reference_to_its_declaration(self):
        edited = grafana.edited_answers(answers(), grafana.SETTINGS_FILE, 40, 28, "NewCfg", grafana.ROOT_QUERY)
        added = ["checkout", grafana.SETTINGS_FILE, 40, 28, 40, 34]
        self.assertEqual(edited[grafana.ROOT_QUERY]["definition"], [span(grafana.SETTINGS_FILE, 41)])
        self.assertIn(added, edited[grafana.ROOT_QUERY]["references"])
        self.assertIn(span(grafana.SETTINGS_FILE, 81), edited[grafana.ROOT_QUERY]["references"])
        self.assertIn(span("pkg/cmd/server.go", 12), edited[grafana.ROOT_QUERY]["references"])
        # The test probe resolves to the same declaration, so it sees the new reference too.
        self.assertIn(added, edited["settings-test-constructor"]["references"])
        # Another declaration in the file only moves.
        self.assertEqual(edited["settings-config-type"]["references"],
                         [span(grafana.SETTINGS_FILE, 20), span(grafana.SETTINGS_FILE, 42)])
        self.assertEqual(edited[grafana.LOG_QUERY], answers()[grafana.LOG_QUERY])

    def test_the_cross_module_probe_follows_the_logger_edit_without_references(self):
        edited = grafana.edited_answers(answers(), grafana.LOG_FILE, 90, 27, "New", grafana.LOG_QUERY)
        self.assertEqual(edited[grafana.CROSS_MODULE_QUERY], {"definition": [span(grafana.LOG_FILE, 91, width=3)]})
        self.assertEqual(len(edited[grafana.LOG_QUERY]["references"]), 3)

    def test_fixture_spans_name_the_calls_in_the_fixture_source(self):
        lines = grafana.fixture_source(2).decode().split("\n")
        spans = grafana.fixture_spans(2)
        self.assertEqual(len(spans), 2)
        for root, relative, line, column, end_line, end_column in spans:
            self.assertEqual((root, relative, line), ("checkout", grafana.FIXTURE_FILE, end_line))
            self.assertEqual(lines[line][column:end_column], "New")
        record = grafana.with_references(answers(), grafana.LOG_QUERY, spans)
        self.assertEqual(len(record[grafana.LOG_QUERY]["references"]), 4)
        self.assertNotIn("references", record[grafana.CROSS_MODULE_QUERY])

    def test_an_atomic_write_leaves_no_temporary_file(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "wire_gen.go"
            path.write_bytes(b"old")
            grafana.atomic_write(path, b"new")
            self.assertEqual(path.read_bytes(), b"new")
            self.assertEqual([item.name for item in Path(directory).iterdir()], ["wire_gen.go"])


class ScopeTests(unittest.TestCase):
    def test_only_the_pinned_scopes_bind(self):
        with tempfile.TemporaryDirectory() as directory:
            repository = Path(directory).resolve()
            (repository / grafana.LOGGER_ROOT).mkdir(parents=True)
            listed = modules()
            for name in grafana.PROFILES:
                self.assertIsNone(grafana.scope_problem(name, spec(name, repository), repository, listed), name)
            changes = {grafana.COMMITTED: {"directoryFilters": ["-" + grafana.EXCLUDED]},
                       grafana.FILTERED: {"maxInventoryBytes": None},
                       grafana.LOGGER: {"tags": ["integration"]}}
            for name, change in changes.items():
                self.assertIsNotNone(grafana.scope_problem(name, spec(name, repository, **change), repository, listed))
            narrowed = spec(grafana.COMMITTED, repository)
            narrowed["original"]["patterns"] = ["./..."]
            self.assertIn("packages", grafana.scope_problem(grafana.COMMITTED, narrowed, repository, listed))
            elsewhere = spec(grafana.FILTERED, repository)
            elsewhere["original"]["workspace"] = "off"
            self.assertIn("go.work", grafana.scope_problem(grafana.FILTERED, elsewhere, repository, listed))
            moved = spec(grafana.LOGGER, repository)
            moved["original"]["roots"]["checkout"] = str(repository)
            self.assertIn("roots", grafana.scope_problem(grafana.LOGGER, moved, repository, listed))

    def test_the_filter_may_drop_only_files_below_the_excluded_directory(self):
        def profile(files, record=None):
            return SimpleNamespace(files=set(files), expected=record or answers(),
                                   spec={"original": {"patterns": ["./..."]}})

        kept = {("checkout", "pkg/setting/setting.go"), ("modcache", "gopkg.in/ini.v1/ini.go")}
        below = ("checkout", grafana.EXCLUDED + "/x.go")
        self.assertEqual(grafana.filter_scope({grafana.COMMITTED: profile(kept)}), {"compared": False})
        row = grafana.filter_scope({grafana.COMMITTED: profile({*kept, below}), grafana.FILTERED: profile(kept)})
        self.assertNotIn("problem", row)
        self.assertEqual(row["removedBelowFilter"], 1)
        row = grafana.filter_scope({grafana.COMMITTED: profile(kept),
                                    grafana.FILTERED: profile({("checkout", "pkg/setting/setting.go")})})
        self.assertIn("modcache:gopkg.in/ini.v1/ini.go", row["problem"])
        other = dict(answers(), **{grafana.LOG_QUERY: {"definition": [span(grafana.LOG_FILE, 9)]}})
        row = grafana.filter_scope({grafana.COMMITTED: profile(kept), grafana.FILTERED: profile(kept, other)})
        self.assertIn("answers differently", row["problem"])


class VerdictTests(unittest.TestCase):
    def test_noise_alone_may_not_type_check(self):
        self.assertEqual(grafana.noise_verdict(counters(), counters(storeHits=4)), ("PASS", None))
        self.assertEqual(grafana.noise_verdict(counters(), counters(typeChecks=12))[0], "FAIL")
        self.assertEqual(grafana.noise_verdict(counters(), counters(storeErrors=1))[0], "FAIL")
        self.assertEqual(grafana.noise_verdict(None, counters())[0], "BLOCKED")

    def test_the_overhead_is_recorded_per_counter(self):
        before = {"context": {"observedUpdates": 2, "indexedInventoryScans": 1}, "manager": {"watcherFailures": 0},
                  "index": {"metadataJobs": 5, "typeChecks": 9}}
        after = {"context": {"observedUpdates": 3, "checkoutWakeups": 1000, "indexedInventoryScans": 4},
                 "manager": {"watcherFailures": 0},
                 "index": {"metadataJobs": 6, "typeChecks": 9}}
        row = grafana.overhead_difference(before, after)
        self.assertEqual((row["watcherWakeups"], row["publishedUpdatesAfterWakeup"], row["inventoryScans"]["context"],
                          row["packageLoads"], row["typeChecks"]), (1000, 1, 3, 1, 0))

    def test_settling_needs_every_context_and_request_gone(self):
        idle = {key: 0 for key in grafana.SETTLED_FIELDS}
        detached = dict(idle, contexts=7, backends=2)
        self.assertEqual(grafana.settle_verdict(detached, dict(idle, backends=2)), ("PASS", None))
        self.assertEqual(grafana.settle_verdict(detached, dict(idle, contexts=1, backends=0))[0], "FAIL")
        self.assertEqual(grafana.settle_verdict(detached, dict(idle, backends=3))[0], "FAIL")
        self.assertEqual(grafana.settle_verdict(detached, dict(idle, pending=None, backends=0))[0], "BLOCKED")

    def test_valid_edits_must_have_clean_document_diagnostics(self):
        clean = {"committed": {"clean": True}, "logger": {"clean": True}}
        observed = {"root": {"clean": True}, "log": {"clean": True}}
        self.assertEqual(grafana.edit_diagnostics_verdict(observed, clean), ("PASS", None))
        self.assertEqual(grafana.edit_diagnostics_verdict(dict(observed, log={"clean": False}), clean)[0], "FAIL")
        self.assertEqual(grafana.edit_diagnostics_verdict({"root": {"clean": True}}, clean)[0], "BLOCKED")
        self.assertEqual(grafana.edit_diagnostics_verdict(observed, {"committed": {"clean": False}})[0], "BLOCKED")
        self.assertEqual(grafana.edit_diagnostics_verdict(observed, {})[0], "BLOCKED")

    def test_document_diagnostics_require_full_report_and_record_error_marker(self):
        root = Path.cwd()
        cases = [
            ({"kind": "full", "items": []}, (True, False)),
            ({"kind": "", "items": []}, (True, False)),
            ({"kind": "full", "items": [{"severity": 1, "message": "undefined: missing"}]}, (False, True)),
            ({"kind": "full", "items": [{"severity": 2, "message": "missing"}]}, (True, False)),
            ({"kind": "full"}, None),
            ({"kind": "unchanged", "items": []}, None),
            ({"kind": "full", "items": [{}]}, None),
        ]
        for report, expected in cases:
            with self.subTest(report=report):
                peer = mock.Mock()
                peer.call.return_value = report
                if expected is None:
                    with self.assertRaises(ValueError):
                        grafana.document_diagnostics(peer, root, "probe.go", "missing")
                else:
                    row = grafana.document_diagnostics(peer, root, "probe.go", "missing")
                    self.assertEqual((row["clean"], row["marker"]), expected)
                peer.call.assert_called_once_with("textDocument/diagnostic",
                                                  {"textDocument": {"uri": (root / "probe.go").as_uri()}})

    def test_each_removal_reports_the_missing_declaration_until_restored(self):
        states = {"missing": {"marker": True}, "restored": {"marker": False}}
        case = {"diagnostics": {"missing": {"marker": True}, "restored": {"marker": False}}}
        self.assertEqual(grafana.generated_verdict({"renamed": case, "deleted": case}, states), ("PASS", None))
        stale = {"diagnostics": {"missing": {"marker": True}, "restored": {"marker": True}}}
        status, reason = grafana.generated_verdict({"renamed": case, "deleted": stale}, states)
        self.assertEqual(status, "FAIL")
        self.assertTrue(reason.startswith("deleted"))
        self.assertEqual(grafana.generated_verdict({"renamed": case}, states)[0], "BLOCKED")


class RegistrationTests(unittest.TestCase):
    def story(self):
        story = grafana.Story.__new__(grafana.Story)
        story.args, story.repository = SimpleNamespace(go=Path("/sdk/bin/go")), Path("/repo")
        story.bound = {name: SimpleNamespace(spec=spec(name, Path("/repo")), cache=Path("/cache"))
                       for name in grafana.PROFILES}
        return story

    def test_workspaces_find_their_own_go_work_and_the_logger_turns_it_off(self):
        registered = self.story().registration()
        profiles = registered["profiles"]
        self.assertEqual(registered["defaultProfile"], grafana.COMMITTED)
        self.assertEqual(registered["directoryFilters"], [])
        self.assertEqual({name: row["gowork"] for name, row in profiles.items()},
                         {grafana.COMMITTED: "", grafana.FILTERED: "", grafana.LOGGER: "off"})
        self.assertNotIn("settings", profiles[grafana.COMMITTED])
        self.assertEqual(profiles[grafana.FILTERED]["settings"]["directoryFilters"], ["-" + grafana.EXCLUDED])

    def test_the_update_includes_the_fixture_directory_again(self):
        profiles = self.story().registration(reincluded=True)["profiles"]
        self.assertEqual(profiles[grafana.FILTERED]["settings"]["directoryFilters"], grafana.REINCLUDED)
        self.assertNotIn("settings", profiles[grafana.COMMITTED])

    def test_a_logger_view_starts_at_its_module_root(self):
        with tempfile.TemporaryDirectory() as directory:
            repository = Path(directory).resolve()
            tree = repository / "trees" / "edits"
            for checkout in (repository, tree):
                (checkout / grafana.LOGGER_ROOT).mkdir(parents=True)
                for relative in (grafana.LOG_FILE, grafana.SETTINGS_FILE):
                    (checkout / relative).parent.mkdir(parents=True, exist_ok=True)
                    (checkout / relative).write_text("package x\n")
            outside = Path(tempfile.mkdtemp(dir=directory, prefix="sdk-")), Path(tempfile.mkdtemp(prefix="cache-"))
            self.addCleanup(outside[1].rmdir)
            story = grafana.Story.__new__(grafana.Story)
            story.repository, story.trees, story.scopes = repository, {grafana.EDITS: tree}, {}
            fixed = {"sdk": outside[0], "modcache": outside[1]}
            story.bound = {name: SimpleNamespace(name=name, relativeRoot=grafana.ROOTS[name], fixed=fixed, aliases={},
                                                 files=set(), profile={}, queries=[], expected={})
                           for name in grafana.PROFILES}
            logger = story.view(grafana.EDITS, grafana.LOGGER)
            self.assertEqual(str(logger.root), str(tree / grafana.LOGGER_ROOT))
            self.assertEqual(logger.scope.identify(tree / grafana.LOG_FILE), ("checkout", "log.go"))
            self.assertEqual(logger.scope.identify(tree / grafana.SETTINGS_FILE), ("repository", grafana.SETTINGS_FILE))
            workspace = story.view(grafana.REPOSITORY, grafana.COMMITTED)
            self.assertEqual(str(workspace.root), str(repository))
            self.assertEqual(workspace.label, f"{grafana.REPOSITORY}/{grafana.COMMITTED}")


class PerformanceTests(unittest.TestCase):
    def test_every_profile_and_the_edit_recovery_are_budgeted(self):
        metrics = {"firstCorrectAnswerMs": 90, "warmDefinitionP95Ms": 5, "warmReferencesP95Ms": 6,
                   "peakSampledMemoryBytes": 900}
        rows = {name: {"metrics": dict(metrics)} for name in grafana.PROFILES}
        measured, missing = grafana.worst_metrics(rows, {})
        self.assertEqual(missing, ["noiseEdits.recoveryMs"])
        values = grafana.calibrated_values({"navigation": rows, "recovery": {"noiseEdits": {"recoveryMs": 4}}})
        self.assertEqual(set(values), set(grafana.BUDGET_METRICS))
        budget = {"format": 1, "candidateSHA256": "c",
                  "frozenAt": (datetime.now(timezone.utc) - timedelta(hours=1)).isoformat(),
                  "max": {key: value * 2 for key, value in values.items()}}
        self.assertEqual(grafana.performance_verdict(values, budget, "c", datetime.now(timezone.utc)), ("PASS", None))
        plan = grafana.plan_summary(grafana.noise_plan(), 50)
        bound = dict(budget, noisePlan=plan)
        self.assertEqual(grafana.performance_verdict(values, bound, "c", datetime.now(timezone.utc), plan=plan)[0],
                         "PASS")
        for mismatch in (dict(plan, intervalMs=20), dict(plan, sha256="different")):
            self.assertEqual(grafana.performance_verdict(values, bound, "c", datetime.now(timezone.utc),
                                                         plan=mismatch)[0], "BLOCKED")
        self.assertEqual(grafana.performance_verdict(values, None, "c", datetime.now(timezone.utc))[0], "BLOCKED")
        with self.assertRaises(grafana.Blocked):
            grafana.calibrated_values({"navigation": {grafana.COMMITTED: rows[grafana.COMMITTED]}})

    def test_the_default_rounds_give_the_logger_a_references_p95(self):
        queries = [{"operations": ["definition", "references"]}, {"operations": ["definition"]}]
        bound = {grafana.LOGGER: SimpleNamespace(queries=queries)}
        repeats = grafana.parse_args(ParsingTests.common + ["--log-dir", "/logs"]).warm_repeats
        self.assertIsNone(grafana.prometheus.warm_samples_problem(bound, repeats, grafana.BUDGETED_PROFILES))
        self.assertIsNotNone(grafana.prometheus.warm_samples_problem(bound, 5, grafana.BUDGETED_PROFILES))


class ReductionTests(unittest.TestCase):
    def test_every_cell_decides_some_criterion_and_no_evidence_blocks(self):
        decided = {cell for cells in grafana.CRITERIA.values() for cell in cells}
        self.assertEqual(decided, set(grafana.CELLS))
        self.assertEqual(grafana.reduce_cells({})[0], "BLOCKED")
        cells = {name: {"status": "PASS", "evidence": {"x": 1}} for name in grafana.CELLS}
        self.assertEqual(grafana.reduce_cells(cells)[0], "PASS")
        cells["noiseFiltered"] = {"status": "FAIL", "reason": "type-checked"}
        status, criteria = grafana.reduce_cells(cells)
        self.assertEqual(status, "FAIL")
        self.assertEqual(criteria["noiseWithoutTypeChecks"]["failed"], ["noiseFiltered"])
        self.assertEqual(criteria["excludedScope"]["status"], "PASS")

    def test_refusals_are_counted_from_both_refusing_cells(self):
        refused = {"outcome": "REFUSED", "errorCode": grafana.LOAD_FAILURE, "fallback": False}
        cells = {"generatedFile": {"evidence": {"cases": {"renamed": {"refusals": {"new": refused}},
                                                          "deleted": {"refusals": {"new": refused}}}}},
                 "excludedFixture": {"evidence": {"steps": {"consumer": {"refusals": {"hybrid": refused}}}}}}
        concurrent = {grafana.LOGGER: {"probes": {"accepted": 4}}}
        counts = grafana.probe_counts(cells, concurrent)
        self.assertEqual((counts["refused"], counts["fallbacks"]), (3, 0))
        self.assertEqual(counts["acceptedByProfile"], {grafana.LOGGER: 4})


class ParsingTests(unittest.TestCase):
    common = ["--prepared", "/prepared", "--scope", "/s.json", "--oracle", "/o.json", "--broker", sys.executable,
              "--backend", sys.executable, "--backend-manifest", "/m.json", "--output", "/out.json"]

    def test_a_candidate_run_needs_a_log_directory(self):
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            grafana.parse_args(self.common)
        args = grafana.parse_args([*self.common, "--log-dir", "/logs"])
        self.assertEqual(args.log_dir, Path("/logs"))
        self.assertEqual((args.warm_repeats, args.idle_ttl, args.noise_interval_ms), (20, 300, 50))

    def test_a_calibration_takes_no_budget_and_a_new_budget_file(self):
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            grafana.parse_args([*self.common, "--calibrate", "--budget", "/b.json", "--budget-output", "/new.json"])
        args = grafana.parse_args([*self.common, "--calibrate", "--budget-output", "/new.json"])
        self.assertTrue(args.calibrate)

    def test_bounds_are_checked(self):
        for extra in (["--idle-ttl", "0"], ["--noise-interval-ms", "0"], ["--warm-repeats", "21"]):
            with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                grafana.parse_args([*self.common, "--log-dir", "/logs", *extra])

    def test_analysis_sdk_cannot_be_a_result_destination(self):
        with tempfile.TemporaryDirectory() as directory:
            sdk = Path(directory) / "go"
            sdk.write_bytes(b"executable")
            base = [*self.common[:-2], "--output", str(sdk)]
            for mode in (["--log-dir", "/logs"], ["--calibrate", "--budget-output", "/budget"]):
                with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    grafana.parse_args([*base, *mode, "--go", str(sdk)])
                with mock.patch.object(grafana.scale, "resolve_go", return_value=sdk), redirect_stderr(io.StringIO()):
                    self.assertEqual(grafana.main([*base, *mode, "--go", sys.executable]), 2)
                self.assertEqual(sdk.read_bytes(), b"executable")


class ThreadTests(unittest.TestCase):
    def test_a_replay_answer_after_the_burst_cannot_count_as_in_burst(self):
        story = grafana.Story.__new__(grafana.Story)
        story.args, story.daemon = SimpleNamespace(timeout=10), SimpleNamespace(pid=1)
        view = SimpleNamespace(label="view", expected={})
        for answered, expected in ((2, 1), (4, 0)):
            burst = SimpleNamespace(started=0, ended=None, done=threading.Event())

            def read(view, trace):
                burst.ended = 3
                burst.done.set()
                return {}, {"identity": {}}

            story.read = read
            trace = mock.MagicMock(operations=[], round=0)
            trace.__enter__.return_value = trace
            trace.record.return_value = {"operations": []}
            with mock.patch.object(grafana.time, "monotonic", side_effect=[0, 1, answered, answered]), \
                    mock.patch.object(grafana.runtime, "Trace", return_value=trace):
                row = story.replay(view, lambda passes: burst.done.is_set(), burst=burst)
            self.assertEqual((row["passes"], row["inBurstPasses"]), (1, expected))

    def test_post_burst_uses_the_burst_end_for_both_checks(self):
        story = grafana.Story.__new__(grafana.Story)
        story.args = SimpleNamespace(timeout=10)
        story.control = mock.Mock(return_value={"manager": {"active": 0}})
        story.await_answers = mock.Mock(return_value={"elapsedMs": 9500, "retries": [], "context": {}})
        view, burst = SimpleNamespace(expected={}), SimpleNamespace(ended=5)
        with mock.patch.object(grafana.time, "monotonic", side_effect=[14, 14]):
            row = story.post_burst(view, burst)
        self.assertEqual((row["drainedMs"], row["answeredMs"]), (9000, 9500))
        story.await_answers.assert_called_once_with(view, {}, deadline=15, since=5)
        with mock.patch.object(grafana.time, "monotonic", return_value=15), \
                self.assertRaises(grafana.navigation.CandidateFailure):
            story.post_burst(view, burst)

    def test_saved_step_times_the_answer_from_the_save_and_before_the_next_hold(self):
        story = grafana.Story.__new__(grafana.Story)
        first = {"contextId": "context", "generation": 1}
        second = dict(first, generation=2)
        story.await_answers = mock.Mock(return_value={"elapsedMs": 3100, "context": {"identity": second}})
        view, burst = SimpleNamespace(label="view"), SimpleNamespace(held_at={600: 13}, ended=20)
        row = story.saved_step(burst, [(view, {}, "successor")], {"view": first}, saved=10, next_hold=600)
        self.assertFalse(row["view"]["duringBurst"])
        story.await_answers.assert_called_once_with(view, {}, successor=first, same_context=None, since=10,
                                                    read=story.batch_answers)

    def test_a_burst_thread_never_outlives_its_block(self):
        with tempfile.TemporaryDirectory() as directory:
            before = threading.active_count()
            with grafana.Burst(Path(directory) / "noise", grafana.noise_plan(events=20, limit=4), 0):
                pass
            self.assertEqual(threading.active_count(), before)


if __name__ == "__main__":
    unittest.main()
