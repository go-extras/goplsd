"""Focused regressions for the production 10-to-11 CPU evidence path."""

from contextlib import nullcontext
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import engine_corpus_budget
import test_engine_corpus_budget
import scale_indexed_boundary as boundary
import scale_indexed_boundary_report as report
import steady_admission
import test_release


class BoundaryReportTests(unittest.TestCase):
    def package(self):
        fixture = test_release.ReleaseTests("test_engine_bundle_requires_explicit_selection")
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        archive, contents, manifest = fixture.engine_bundle("linux/amd64")
        manifest["goVersion"] = "go1.27.5"
        report.release.write_archive(archive, contents, manifest, 1795910400)
        return archive, contents, manifest

    def test_standalone_candidate_requires_the_exact_archive_and_host(self):
        archive, contents, manifest = self.package()
        sha256 = report.release.digest(archive)
        revision = manifest["revision"]
        broker = manifest["files"]["bin/goplsd"]["sha256"]
        raw = {"broker": {"build": "", "sha256": broker}, "tools": {"goVersion": manifest["goVersion"]},
               "platform": {"os": "Linux", "arch": "x86_64"}}
        with self.assertRaisesRegex(ValueError, "both its archive and SHA-256"):
            report.verify_broker(raw, revision, archive, None)
        with self.assertRaisesRegex(ValueError, "Archive SHA-256"):
            report.verify_broker(raw, revision, archive, "0" * 64)
        with self.assertRaisesRegex(ValueError, "clean candidate"):
            report.verify_broker(raw, "0" * 40, archive, sha256)
        for record, changes in (("tools", {"goVersion": "go1.27.4"}), ("platform", {"arch": "aarch64"}),
                                ("broker", {"sha256": "0" * 64})):
            with self.subTest(record=record), patch.dict(raw[record], changes):
                with self.assertRaisesRegex(ValueError, "clean candidate"):
                    report.verify_broker(raw, revision, archive, sha256)
        report.release.write_archive(archive, contents, dict(manifest, dirty=True), 1795910400)
        with self.assertRaisesRegex(ValueError, "clean candidate"):
            report.verify_broker(raw, revision, archive, report.release.digest(archive))

    def test_qualification_binds_artifacts_and_preserves_partial_verdicts(self):
        for corpus in ("ptah", "x-tools"):
            with self.subTest(corpus=corpus):
                self.check_qualification(corpus)
        for corpus in engine_corpus_budget.NEW_CORPORA:
            with self.subTest(corpus=corpus), tempfile.TemporaryDirectory() as directory:
                budgets = Path(directory) / "engine-budgets"
                budgets.mkdir()
                with patch.object(engine_corpus_budget, "BUDGETS", budgets):
                    self.check_qualification(corpus)

    def test_new_corpus_without_a_budget_blocks_its_gates(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(engine_corpus_budget, "BUDGETS", Path(directory)):
            limits, budget = engine_corpus_budget.frozen_limits("tailscale", {"os": "Linux", "arch": "x86_64"})
        self.assertIsNone(limits)
        self.assertEqual(budget["status"], "BLOCKED")
        self.assertEqual(report.gate({"medianRatio": 0.1}, None)["status"], "BLOCKED")

    def test_reference_load_gate_requires_a_frozen_limit_and_observations(self):
        rows = [{"complete": True, "arm": boundary.benchmark.SHARED, "referenceLoadBefore": [4, 5, 6]}]
        self.assertEqual(report.reference_load_gate({}, rows, 1)["status"], "BLOCKED")
        raw = {"maxReferenceLoad1Before": 4.5}
        self.assertEqual(report.reference_load_gate(raw, rows, 2)["status"], "BLOCKED")
        self.assertEqual(report.reference_load_gate(raw, rows, 1)["status"], "PASS")
        rows[0]["referenceLoadBefore"] = [5, 5, 6]
        with self.assertRaisesRegex(ValueError, "exceeds the frozen limit"):
            report.reference_load_gate(raw, rows, 1)
        del rows[0]["referenceLoadBefore"]
        with self.assertRaisesRegex(ValueError, "missing reference host load"):
            report.reference_load_gate(raw, rows, 1)

    def test_attached_saves_have_separate_evidence(self):
        with patch.object(engine_corpus_budget, "frozen_limits", side_effect=AssertionError("admission only")):
            for corpus in ("x-tools", "tailscale", "kubernetes"):
                with self.subTest(corpus=corpus):
                    self.check_qualification(corpus, attached=True)

    def verify_saves(self, raw, oracle, backend, source, candidate, package, state, samples):
        edits = boundary.attached_worktree
        path = oracle.with_name("editor.json")
        selections = {s: boundary.scale.semantic_digest(s) for s in edits.STATES}
        plan = dict(format=1, fixture=raw["fixture"], tools=raw["tools"], oracleSHA256=raw["oracleSHA256"],
                    file=edits.changed_file(source).as_posix(), selectionSHA256=selections,
                    positions=[{"line": i, "character": 0} for i in (0, 1)],
                    sourceSHA256={s: str(i) * 64 for i, s in enumerate(edits.STATES)},
                    affectedPackages={"body": ["p"], "api": ["p", "q"]})
        boundary.scale.dump(path, plan)
        raw.update(format=3, scenarios=list(edits.CASES), settleSeconds=1, saveOnController=True,
                   editOracleSHA256=boundary.scale.digest(path), editHarnessSHA256="a" * 64,
                   maxReferenceLoad1Before=1.5)

        def reply(key):
            return {"selectionSHA256": selections[key], "pairs": samples(len(source["queries"])),
                    "selectionMs": 10, "firstCorrectMs": 12, "elapsedMs": 20}

        rows = [r for r in raw["observations"] if r["scenario"] != "identical"]
        raw["observations"] = rows
        for row in rows:
            case = row["scenario"]
            row.update(attached=reply("identical"), referenceLoadBefore=[1, 2, 3])
            if row["serviceBefore"]:
                row.update(serviceBefore=state(11), serviceAfter=state(11))
            row["boundary"]["added"] = None
            if case == "ten-only":
                row["scenario"] = edits.CONTROL
            else:
                row["scenario"] = "attached-" + case
                row["boundary"]["saved"] = reply(case)

        def check(**updates):
            return report.qualify(raw, oracle, backend, candidate,
                                  **dict(package, edit_oracle=path, **updates))

        verdict = check()
        self.assertEqual(verdict["status"], "PASS")
        self.assertEqual(verdict["cellsCompleted"], 30)
        self.assertNotIn("corpusBudget", verdict)
        self.assertEqual(verdict["workload"], "attached-edits")
        self.assertEqual(verdict["incrementalCPUGates"], {})
        self.assertEqual(verdict["firstCorrectAnswerGates"], {})
        self.assertEqual(verdict["affectedPackages"], plan["affectedPackages"])
        self.assertEqual(len(verdict["editComparisons"]), 10)
        values = verdict["editComparisons"][0]["cells"][raw["arms"][0]]
        self.assertEqual(values, dict(idleCPUSeconds=1, saveCPUSeconds=4, incrementalCPUSeconds=3,
                                      firstCorrectMs=12))
        # A noisy control produces a signed difference, never a speedup.
        with patch.dict(rows[0]["boundary"], cpuAfterSeconds=19, cpuSeconds=9):
            self.assertEqual(check()["editComparisons"][0]["cells"][raw["arms"][0]]["incrementalCPUSeconds"], -5)
        with patch.dict(raw, observations=rows[:-1]):
            self.assertEqual(check()["status"], "BLOCKED")
        with patch.dict(rows[0], complete=False, failure="lost session"):
            failed = check()
            self.assertEqual(failed["status"], "FAIL")
            self.assertIsNone(failed["editComparisons"][0]["cells"][raw["arms"][0]]["incrementalCPUSeconds"])

        with self.assertRaisesRegex(ValueError, "standalone archive"):
            report.qualify(raw, oracle, backend, candidate, edit_oracle=path)
        with self.assertRaisesRegex(ValueError, "running broker"):
            report.qualify(raw, oracle, backend, candidate, **package)
        for obj, change in (
            (raw, dict(editOracleSHA256="f" * 64)),
            (raw, dict(settleSeconds=2)),
            (raw, dict(saveOnController=False)),
            (raw, dict(observations=rows[:1] + rows)),
            (rows[0], dict(serviceBefore=state(10))),
            (rows[2]["serviceAfter"], dict(brokerSHA256="a" * 64)),
            (rows[3], dict(referenceLoadBefore=[2, 1, 1])),
            (rows[0]["boundary"], dict(saved=reply("body"))),
            (rows[1]["boundary"], dict(added=reply("body"))),
            (rows[1]["attached"], dict(selectionSHA256=selections["body"])),
            (rows[1]["boundary"]["saved"], dict(selectionSHA256=selections["identical"])),
            (rows[1]["boundary"]["saved"], dict(firstCorrectMs=1)),
            (rows[1]["boundary"]["saved"], dict(elapsedMs=1800)),
            (rows[4]["boundary"]["saved"]["pairs"][0], dict(answerSHA256="f" * 64)),
            (rows[4]["boundary"]["background"][1], dict(answerSHA256="f" * 64)),
        ):
            with self.subTest(field=next(iter(change))), patch.dict(obj, change), self.assertRaises(ValueError):
                check()

    def check_qualification(self, corpus, *, attached=False):
        archive, _, manifest = self.package()
        candidate = manifest["revision"]
        broker = manifest["files"]["bin/goplsd"]["sha256"]
        package = {"archive": archive, "sha256": report.release.digest(archive)}

        def state(clients):
            work = dict.fromkeys(steady_admission.COUNTERS, clients)
            work.update(dict.fromkeys(steady_admission.GAUGES, 20 - clients))
            return {"engine": "embedded", "sessions": {"editors": clients, "opened": 0},
                    "brokerSHA256": broker, "work": work, "epoch": 7}

        engine, shared = boundary.benchmark.ENGINE, boundary.benchmark.SHARED
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            manifest_path = path / "overlay.json"
            manifest_path.write_bytes(boundary.oracle.engine_manifest_bytes(boundary.oracle.engine_manifest(corpus)))
            pin = boundary.scale.read_manifest(manifest_path)
            with patch.object(boundary.oracle, "MANIFEST", manifest_path):
                protocol = boundary.oracle.manifest()
            source = protocol["corpora"][corpus]
            backend = path / "backend.json"
            backend.write_text(json.dumps(dict(pin["qualification"]["backendManifest"], format=1,
                                              binarySHA256="7" * 64, goVersion="go version go1.27.5 darwin/arm64")))
            tools = {"goVersion": "go1.27.5", "goExecutableSHA256": "8" * 64, "backendExecutableSHA256": "7" * 64,
                     "backendManifestSHA256": boundary.scale.digest(backend)}
            oracle = path / "oracle.json"
            fixture = {"corpus": corpus, "manifestSHA256": boundary.scale.digest(manifest_path),
                       "revision": source["revision"], "goExecutableSHA256": "8" * 64}
            answers = [{"definition": [[query["file"], 1, 0, 1, 2]], "references": []}
                       for query in source["queries"]]
            variants = {case: {"answers": answers.copy()} for case in report.ENGINE_CPU_LIMITS}

            def write_oracle(target):
                boundary.scale.dump(target, dict(fixture, smoke=False, indexTests=False, tools=tools, variants=variants))
                return boundary.scale.digest(target)

            comparison = protocol["comparison"]
            pairs = [{"ms": 1, "answerSHA256": boundary.scale.semantic_digest(answer)} for answer in answers]

            def samples(count):
                # Mutating one observation must leave every other measurement intact.
                return [dict(pairs[i % len(pairs)]) for i in range(count)]

            arms = [(engine, (1, 2, 4, 5)), (shared, (1, 5, 5, 5))]
            rows = [
                {"repeat": repeat, "arm": arm, "scenario": scenario, "complete": True,
                 "serviceBefore": state(10) if arm == engine else None,
                 "serviceAfter": state(10 if scenario == "ten-only" else 11) if arm == engine else None,
                 "initial": [{"pairs": samples(len(pairs)), "scheduledOffsetMs": i * 11000}
                             for i in range(comparison["initialWorktrees"])],
                 "warm": [samples(comparison["warmRoundsPerWorktree"]) for _ in range(comparison["initialWorktrees"])],
                 "boundary": {"cpuBeforeSeconds": 10, "cpuAfterSeconds": 10 + value, "cpuSeconds": value,
                              "elapsedMs": 1400,
                              "background": [dict(pairs[0]) for _ in range(comparison["initialWorktrees"])],
                              "added": {"initializeMs": 10, "workspaceReadyMs": 900, "elapsedMs": 1250,
                                        "firstCorrectMs": 1100 if arm == engine else 1000, "pairs": samples(len(pairs))}
                              if scenario != "ten-only" else None}}
                for repeat in range(5)
                for arm, values in (arms if repeat % 2 == 0 else reversed(arms))
                for scenario, value in zip(boundary.SCENARIOS, values, strict=True)
            ]
            raw = {
                "format": 2, "platform": {"os": "Linux", "arch": "x86_64"},
                "fixture": fixture, "oracleSHA256": write_oracle(oracle), "oracleSmoke": False,
                "indexTests": False, "profile": protocol["profile"]["environment"], "tools": tools,
                "backendManifestSHA256": tools["backendManifestSHA256"], "host": {"system": "Linux"},
                "broker": {"build": f"\tbuild\tvcs.revision={candidate}\n\tbuild\tvcs.modified=false", "sha256": broker},
                "harnessSHA256": "harness", "arms": [engine, shared], "scenarios": list(boundary.SCENARIOS),
                "repeats": 5, "initialContexts": 10, "backgroundPairs": 10, "observations": rows,
                "cacheState": "per-cell copy of prepared Go caches; fresh gopls analysis cache",
                **{field: comparison[field] for field in (
                    "queryWorkers", "warmRoundsPerWorktree", "scheduledInitialAdmissionSpacingSeconds",
                )},
            }
            workspace = corpus == "kubernetes"
            raw["workspace"] = workspace
            raw["profile"] = dict(raw["profile"])
            if workspace:
                del raw["profile"]["GOWORK"]
            if attached:
                return self.verify_saves(raw, oracle, backend, source, candidate, package, state, samples)
            with patch.dict(raw, workspace=not workspace), self.assertRaisesRegex(ValueError, "workspace"):
                report.qualify(raw, oracle, backend, candidate)
            if workspace:
                with patch.dict(raw["profile"], GOWORK="off"), self.assertRaisesRegex(ValueError, "frozen kubernetes"):
                    report.qualify(raw, oracle, backend, candidate)
            if corpus in engine_corpus_budget.NEW_CORPORA:
                test_engine_corpus_budget.write_test_budget(engine_corpus_budget.BUDGETS, dict(raw, oracleSHA256="0" * 64))
                with self.assertRaisesRegex(ValueError, "candidate inputs differ"):
                    report.qualify(raw, oracle, backend, candidate)
                test_engine_corpus_budget.write_test_budget(engine_corpus_budget.BUDGETS, raw)
            with patch.object(boundary.oracle, "MANIFEST", path / "absent.json"):
                verdict = report.qualify(raw, oracle, backend, candidate)
            self.assertEqual(verdict["cellsCompleted"], 40)
            self.assertEqual({name: row["status"] for name, row in verdict["incrementalCPUGates"].items()},
                             {"identical": "PASS", "body": "FAIL", "api": "PASS"})
            self.assertEqual(verdict["oracleAnswerGate"]["status"], "PASS")
            self.assertEqual(verdict["firstCorrectAnswerGates"]["api"]["medianRatio"], 1.1)
            self.assertEqual(verdict["firstCorrectAnswerGates"]["api"]["status"], "PASS")
            samples = verdict["engineWork"]
            self.assertEqual([(item["repeat"], item["scenario"]) for item in samples],
                             [(row["repeat"], row["scenario"]) for row in rows if row["arm"] == engine])
            for item in samples:
                step = int(item["scenario"] != "ten-only")
                self.assertEqual(item["delta"], dict.fromkeys(steady_admission.COUNTERS, step))
                self.assertEqual(item["gaugesBefore"], dict.fromkeys(steady_admission.GAUGES, 10))
                self.assertEqual(item["gaugesAfter"], dict.fromkeys(steady_admission.GAUGES, 10 - step))

            # Controls contribute to the subtracted CPU just as the added worktrees do.
            for index in (0, 1, 4, 5):
                window = rows[index]["boundary"]
                for change in (dict(cpuSeconds=2.5), dict(cpuBeforeSeconds=True), dict(cpuAfterSeconds=float("inf")),
                               dict(cpuBeforeSeconds=-1), dict(cpuAfterSeconds=9, cpuSeconds=-1)):
                    with self.subTest(index=index, change=change), patch.dict(window, change):
                        with self.assertRaisesRegex(ValueError, "CPU reading"):
                            report.qualify(raw, oracle, backend, candidate)
                with patch.dict(window):
                    del window["cpuAfterSeconds"]
                    with self.assertRaisesRegex(ValueError, "CPU reading"):
                        report.qualify(raw, oracle, backend, candidate)
                with patch.dict(window["background"][0], ms=1500):
                    with self.assertRaisesRegex(ValueError, "background"):
                        report.qualify(raw, oracle, backend, candidate)
                added = window["added"]
                if added is None:
                    continue
                for change in (dict(firstCorrectMs=0.001), dict(firstCorrectMs=900.5), dict(firstCorrectMs=1250),
                               dict(initializeMs=901), dict(workspaceReadyMs=None), dict(elapsedMs=1401),
                               dict(elapsedMs=999), dict(firstCorrectMs=True)):
                    with self.subTest(index=index, change=change), patch.dict(added, change):
                        with self.assertRaisesRegex(ValueError, "admission timing"):
                            report.qualify(raw, oracle, backend, candidate)
                with patch.dict(added["pairs"][-1], ms=-1):
                    with self.assertRaisesRegex(ValueError, "admission timing"):
                        report.qualify(raw, oracle, backend, candidate)
            with patch.dict(rows[1], complete=False, boundary=None):
                incomplete = report.qualify(raw, oracle, backend, candidate)
                self.assertEqual(incomplete["incrementalCPUGates"]["identical"]["status"], "BLOCKED")
            with patch.dict(raw["broker"], build=""):
                with self.assertRaisesRegex(ValueError, "specified clean revision"):
                    report.qualify(raw, oracle, backend, candidate)
                bound = report.qualify(raw, oracle, backend, candidate, **package)
                self.assertEqual(bound["archiveSHA256"], package["sha256"])
                self.assertEqual(bound["forkModules"], manifest["engine"]["modules"])
                self.assertEqual(bound["incrementalCPUGates"], verdict["incrementalCPUGates"])
                with patch.dict(raw, format=1), self.assertRaisesRegex(ValueError, "running broker digests"):
                    report.qualify(raw, oracle, backend, candidate, **package)
                for field in ("serviceBefore", "serviceAfter"):
                    with self.subTest(field=field), patch.dict(rows[1][field], brokerSHA256="0" * 64):
                        with self.assertRaisesRegex(ValueError, "identify the measured broker"):
                            report.qualify(raw, oracle, backend, candidate, **package)
                with patch.dict(rows[1]["serviceAfter"]["sessions"], editors=10):
                    with self.assertRaisesRegex(ValueError, "unexpected session count"):
                        report.qualify(raw, oracle, backend, candidate, **package)
            rows[1]["boundary"]["background"][0] = {"answerSHA256": "wrong"}
            with self.assertRaisesRegex(ValueError, "match the oracle query schedule"):
                report.qualify(raw, oracle, backend, candidate)
            rows[1]["boundary"]["background"][0] = dict(pairs[0])
            with patch.dict(rows[0], complete=1):
                with self.assertRaisesRegex(ValueError, "boolean completion status"):
                    report.qualify(raw, oracle, backend, candidate)
            with patch.dict(rows[0]["initial"][2], scheduledOffsetMs=0):
                with self.assertRaisesRegex(ValueError, "admission spacing"):
                    report.qualify(raw, oracle, backend, candidate)
            other = path / "other.json"
            historical = boundary.oracle.ENGINE_MANIFEST.with_name("open-corpus.json")
            for field, value in (("revision", "0" * 40), ("manifestSHA256", boundary.scale.digest(historical))):
                with self.subTest(field=field), patch.dict(fixture, {field: value}):
                    with patch.dict(raw, oracleSHA256=write_oracle(other)):
                        with self.assertRaisesRegex(ValueError, "must match the frozen"):
                            report.qualify(raw, other, backend, candidate)
            with patch.dict(fixture, corpus="small"), self.assertRaisesRegex(ValueError, "frozen engine corpus"):
                report.qualify(raw, oracle, backend, candidate)
            # Even a matching oracle digest cannot certify a shortened workload.
            for missing in (answers[:1], [answers[0], {"definition": []}]):
                with patch.dict(variants["body"], answers=missing):
                    with patch.dict(raw, oracleSHA256=write_oracle(other)):
                        with self.assertRaisesRegex(ValueError, "every frozen query"):
                            report.qualify(raw, other, backend, candidate)
            with patch.dict(raw, observations=rows[:8] + rows[12:16] + rows[8:12] + rows[16:]):
                with self.assertRaisesRegex(ValueError, "out-of-order cells"):
                    report.qualify(raw, oracle, backend, candidate)
            rows.pop()
            partial = report.qualify(raw, oracle, backend, candidate)
            self.assertEqual(partial["oracleAnswerGate"]["status"], "BLOCKED")
            self.assertEqual(partial["firstCorrectAnswerGates"]["api"]["status"], "BLOCKED")
            self.assertEqual(partial["incrementalCPUGates"]["api"]["status"], "BLOCKED")
            self.assertEqual(len(partial["incrementalCPUGates"]["api"]["pairs"]), 5)
            with self.assertRaisesRegex(ValueError, "specified clean revision"):
                report.qualify(raw, oracle, backend, "b" * 40)
            backend.write_text(backend.read_text() + "\n")
            with self.assertRaisesRegex(ValueError, "must match the frozen"):
                report.qualify(raw, oracle, backend, candidate)

    def test_frozen_cell_seeds_private_caches_and_verifies_each_warm_round(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            args = SimpleNamespace(
                go="go", backend="gopls", prepared=root, runtime_parent=root, settle_seconds=0,
                max_reference_load1=4.5,
                experimental_artifact_store=False, frozen_comparison={
                    "queryWorkers": 1, "warmRoundsPerWorktree": 3, "scheduledInitialAdmissionSpacingSeconds": 11,
                },
            )
            env = {"GOCACHE": "private-go", "GOMODCACHE": "private-mod"}
            with (
                patch.object(boundary.oracle, "environment", return_value=env),
                patch.object(boundary.shared, "seed_caches") as seed,
                patch.object(boundary.benchmark, "reference_start", return_value=[4, 5, 6]) as ready,
                patch.object(boundary, "Tree", return_value=nullcontext(Mock(darwin=False))),
                patch.object(boundary.benchmark, "product", return_value=nullcontext()),
                patch.object(boundary, "initialize_client", side_effect=[("first", {}), ("second", {})]),
                patch.object(boundary.benchmark, "observe_query", side_effect=lambda client, probe: [client, probe]),
                patch.object(boundary, "boundary", return_value={"cpuSeconds": 2}),
                patch.object(boundary.time, "sleep"),
            ):
                row = boundary.execute_cell(args, boundary.benchmark.SHARED, "ten-only", [[1, 2], [3, 4]], None)
            seed.assert_called_once()
            self.assertEqual(seed.call_args.args[0], root)
            self.assertNotEqual(seed.call_args.args[1], root)
            ready.assert_called_once_with(args, env, boundary.benchmark.SHARED)
            self.assertEqual(row["referenceLoadBefore"], [4, 5, 6])
            self.assertEqual(env, {"GOCACHE": "private-go", "GOMODCACHE": "private-mod"})
            self.assertEqual([entry["scheduledOffsetMs"] for entry in row["initial"]], [0, 11000])
            self.assertEqual(row["warm"], [
                [["first", 1], ["first", 2], ["first", 1]],
                [["second", 3], ["second", 4], ["second", 3]],
            ])

    def test_darwin_pressure_records_the_cell_and_stops_later_observations(self):
        guard = {"stopReason": "system descriptor pressure", "minSampledFree": 3}

        def pressure():
            raise boundary.scale.ResourceGuardStop(guard)

        darwin = SimpleNamespace(product_guard=lambda *_args: nullcontext((guard, pressure)))

        def guarded_cell(*_args):
            tree = SimpleNamespace(darwin=True, tree=Mock())
            with boundary.resource_guard(tree, "gopls") as (_guard, start):
                start()

        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            fixture = {"corpus": "ptah", "manifestSHA256": "fixture"}
            oracle_path = base / "oracle.json"
            oracle_path.write_text(json.dumps({
                **fixture, "tools": {}, "variants": {"identical": {}, "body": {}, "api": {}},
            }), encoding="utf-8")
            args = SimpleNamespace(
                corpus="ptah", prepared=base, oracle=oracle_path, output=base / "boundary.json",
                go="go", broker="goplsd", backend="gopls", manifest=base / "manifest.json",
                repeats=1, settle_seconds=1, arms=list(boundary.ARMS), scenarios=["ten-only", "identical"],
                experimental_artifact_store=False, resume=False,
            )
            with (
                patch.dict(sys.modules, {"scale_agent_worktrees_darwin": darwin}),
                patch.object(boundary.oracle, "verify_prepared", return_value=fixture),
                patch.object(boundary.oracle, "validate_tools", return_value={}),
                patch.object(boundary.oracle, "query_fixture", return_value={}),
                patch.object(boundary.shared, "probes", return_value=[]),
                patch.object(boundary, "tool_record", return_value={}),
                patch.object(boundary.scale, "digest", return_value="digest"),
                patch.object(boundary, "execute_cell", side_effect=guarded_cell) as cell,
            ):
                self.assertFalse(boundary.evaluate(args))
            cell.assert_called_once()
            self.assertEqual(json.loads(args.output.read_text(encoding="utf-8"))["observations"], [{
                "arm": boundary.ARMS[0], "scenario": "ten-only", "repeat": 0, "complete": False,
                "failurePhase": "resource-guard", "failure": guard["stopReason"], "descriptorGuard": guard,
            }])

    def test_darwin_store_drain_preserves_the_timed_boundary(self):
        saving = {"saved": 1, "pending": 2, "failed": 0, "dropped": 0}
        settled = {**saving, "saved": 3, "pending": 0}
        service = {"artifactStore": saving, "indexedContexts": 0, "nativeBackends": 0,
                   "nativeSessions": 0, "editorSessions": 0}
        measured = {"cpuSeconds": 2}
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            args = SimpleNamespace(
                go="go", backend="gopls", prepared=base, runtime_parent=base, settle_seconds=0,
                experimental_artifact_store=True,
            )
            with (
                patch.object(boundary.oracle, "environment", return_value={}),
                patch.object(boundary, "Tree", return_value=nullcontext(Mock())),
                patch.object(boundary, "resource_guard",
                             return_value=nullcontext(({"validProductSamples": 1}, Mock()))),
                patch.object(boundary.benchmark, "product", return_value=nullcontext()),
                patch.object(boundary.benchmark, "service_state", return_value=service) as status,
                patch.object(boundary, "boundary", return_value=measured) as measure,
                patch.object(boundary.benchmark, "wait_for_saves") as drain,
            ):
                def finish(*_args):
                    measure.assert_called_once()
                    self.assertEqual(status.call_count, 2)
                    return settled

                drain.side_effect = finish
                row = boundary.execute_cell(args, boundary.benchmark.INDEXED, "ten-only", [], None)
                drain.side_effect = TimeoutError("the artifact store did not finish saving")
                failed = boundary.execute_cell(args, boundary.benchmark.INDEXED, "ten-only", [], None)
            self.assertTrue(row["complete"])
            self.assertEqual(row["serviceAfter"]["artifactStore"], saving)
            self.assertEqual(row["artifactStoreFinal"], settled)
            self.assertFalse(failed["complete"])
            self.assertEqual(failed["failurePhase"], "store-writer-settle")
            self.assertEqual(failed["boundary"], measured)
            self.assertEqual(failed["serviceAfter"]["artifactStore"], saving)

    def test_shared_helpers_accept_the_boundary_cli_default_scope(self):
        benchmark = boundary.benchmark
        for options in ({}, {"index_tests": True}):
            include_tests = options.get("index_tests", False)
            with self.subTest(include_tests=include_tests), tempfile.TemporaryDirectory() as directory:
                runtime = Path(directory)
                root = runtime / "repository"
                args = SimpleNamespace(trace_log=None, **options)
                with (
                    patch.object(benchmark.scale_request_path, "serve",
                                 return_value=nullcontext(SimpleNamespace(pid=123))),
                    patch.object(benchmark.scale_request_path, "control"),
                ):
                    with benchmark.product(args, {}, runtime, benchmark.INDEXED, Mock(), root):
                        config = json.loads((runtime / "project.json").read_text(encoding="utf-8"))
                        self.assertEqual(config["profiles"]["default"].get("indexTests", False), include_tests)

                with patch.object(benchmark.scale, "lsp", return_value=nullcontext(Mock())):
                    with benchmark.agent(args, {}, runtime, benchmark.SHARED, root, Mock()) as client:
                        self.assertEqual(client.include_tests, include_tests)

    @patch.object(boundary.scale, "digest", return_value="digest")
    @patch.object(boundary.scale, "run", return_value="/private/build/goplsd: go1.27.4\n\tpath\tgithub.com/go-extras/goplsd/cmd/goplsd\n\tbuild\tvcs.revision=abc")
    def test_tool_record_omits_local_executable_path(self, _run, _digest):
        record = boundary.tool_record("go", "/private/build/goplsd")
        self.assertEqual(record["sha256"], "digest")
        self.assertNotIn("/private/build", record["build"])
        self.assertIn("vcs.revision=abc", record["build"])

    def test_summary_uses_only_complete_cells_and_keeps_ten_only(self):
        rows = []
        values = {
            "indexed-mcp": {"ten-only": (1, 3), "identical": (2, 4), "body": (3, 5), "api": (4, 6)},
            "shared-gopls": {"ten-only": (2, 4), "identical": (8, 12), "body": (10, 14), "api": (12, 16)},
        }
        for arm, scenarios in values.items():
            for scenario, samples in scenarios.items():
                rows.extend({
                    "arm": arm,
                    "scenario": scenario,
                    "repeat": repeat,
                    "complete": True,
                    "boundary": {"cpuSeconds": sample},
                } for repeat, sample in enumerate(samples))
                rows.append({
                    "arm": arm,
                    "scenario": scenario,
                    "repeat": 3,
                    "complete": False,
                    "boundary": {"cpuSeconds": 0},
                })

        rows.append({
            "arm": "indexed-mcp",
            "scenario": "identical",
            "repeat": 4,
            "complete": True,
            "boundary": {"cpuSeconds": None},
        })

        summary = boundary.summarize(rows)

        self.assertEqual(summary["indexed-mcp"]["ten-only"]["medianCPUSeconds"], 2)
        self.assertEqual(summary["shared-gopls"]["ten-only"]["rangeCPUSeconds"], [2, 4])
        self.assertEqual(summary["ratios"], {"identical": 0.3, "body": 1 / 3, "api": 5 / 14})
        self.assertEqual(summary["indexed-mcp"]["identical"]["incrementalCPUSeconds"], {
            "n": 2, "median": 1, "range": [1, 1],
        })
        self.assertEqual(summary["incrementalRatios"], {
            "identical": 1 / 7, "body": 2 / 9, "api": 3 / 11,
        })

    def test_report_rejects_an_incomplete_cohort(self):
        raw = {
            "repeats": 1,
            "arms": ["indexed-mcp"],
            "scenarios": ["ten-only"],
            "observations": [],
        }
        with self.assertRaisesRegex(ValueError, "incomplete"):
            report.summarize(raw)

    def test_report_rejects_cells_outside_the_declared_matrix(self):
        raw = {
            "repeats": 1,
            "arms": ["indexed-mcp"],
            "scenarios": ["ten-only"],
            "observations": [{
                "repeat": 1,
                "arm": "indexed-mcp",
                "scenario": "ten-only",
                "complete": True,
            }],
        }
        with self.assertRaisesRegex(ValueError, "declared cells"):
            report.summarize(raw)

    def test_summary_retains_negative_paired_cpu_without_emitting_a_ratio(self):
        rows = []
        for arm, baseline, added in (
            ("indexed-mcp", 2.0, 1.5),
            ("shared-gopls", 2.0, 3.0),
        ):
            for scenario, value in (("ten-only", baseline), ("identical", added)):
                rows.append({
                    "arm": arm,
                    "scenario": scenario,
                    "repeat": 0,
                    "complete": True,
                    "boundary": {"cpuSeconds": value},
                })

        summary = boundary.summarize(rows)

        self.assertEqual(
            summary["indexed-mcp"]["identical"]["incrementalCPUSeconds"]["median"],
            -0.5,
        )
        self.assertIsNone(summary["incrementalRatios"]["identical"])

    def test_engine_boundary_checks_session_counts_around_the_measurement(self):
        engine = boundary.benchmark.ENGINE
        digest = "d" * 64
        identity = "embedded:github.com/go-extras/golang-tools/gopls@v0.24.0-goplsd.14:go1.27.5:sha256:" + digest
        before = {"engine": "embedded", "sessions": {"editors": 10, "opened": 0}, "work": {"checks": 2}}
        after = {"engine": "embedded", "sessions": {"editors": 11, "opened": 0}, "work": {"checks": 3}}
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            args = SimpleNamespace(go="go", backend="gopls", prepared=base, runtime_parent=base, settle_seconds=0,
                                   broker_sha256=digest)
            with (
                patch.object(boundary.oracle, "environment", return_value={}),
                patch.object(boundary, "Tree", return_value=nullcontext(Mock())),
                patch.object(boundary, "resource_guard", return_value=nullcontext((None, None))),
                patch.object(boundary.benchmark, "product", return_value=nullcontext()),
                patch.object(boundary, "initialize_client", return_value=(Mock(), {})),
                patch.object(boundary, "boundary", return_value={"cpuSeconds": 2}),
                patch.object(boundary.benchmark.scale_request_path, "control",
                             side_effect=[{"backendProcesses": state, "backend": identity}
                                          for state in (before, after, before, before, before)]),
            ):
                row = boundary.execute_cell(args, engine, "identical", [None] * 10, object())
                self.assertEqual((row["complete"], row["serviceBefore"], row["serviceAfter"]),
                                 (True, dict(before, brokerSHA256=digest), dict(after, brokerSHA256=digest)))
                with self.assertRaisesRegex(ValueError, "unexpected session count"):
                    boundary.execute_cell(args, engine, "identical", [None] * 10, object())
                args.broker_sha256 = "e" * 64
                with self.assertRaisesRegex(ValueError, "running engine differs"):
                    boundary.service_state(args, None, None, engine, 10)
        with patch.object(boundary.benchmark.scale_request_path, "control", return_value={"backendProcesses": [{"pid": 42}]}):
            with self.assertRaisesRegex(ValueError, "did not use the embedded engine"):
                boundary.service_state(args, None, None, engine, 10)

    def test_median_engine_ratio_pairs_against_both_ten_only_controls(self):
        rows = []
        engine, shared = boundary.benchmark.ENGINE, boundary.benchmark.SHARED
        for repeat, cpu in enumerate([(10, 11, 6, 8), (2, 3, 10, 14), (3, 8, 1, 21)]):
            for value, arm, case in zip(cpu, [engine, engine, shared, shared], ["ten-only", "body"] * 2, strict=True):
                rows.append({"repeat": repeat, "arm": arm, "scenario": case, "complete": True,
                             "boundary": {"cpuSeconds": value}})
        result = boundary.summarize(rows)["engineIncrementalCPU"]["body"]
        self.assertEqual(result["medianRatio"], .25)
        self.assertEqual([pair["ratio"] for pair in result["pairs"]], [.5, .25, .25])
        self.assertIsNone(boundary.summarize(rows, 4)["engineIncrementalCPU"]["body"]["medianRatio"])
        rows[-1]["boundary"]["cpuSeconds"] = 0
        result = boundary.summarize(rows)["engineIncrementalCPU"]["body"]
        self.assertEqual(result["pairs"][-1]["sharedGoplsCPUSeconds"], -1)
        self.assertIsNone(result["medianRatio"])

    def test_schema2_store_reports_total_and_incremental_cpu_separately(self):
        reducer = Path(__file__).resolve().parents[1] / "research/qualification/store_44_gates.py"
        values = {
            "off": {"indexed-mcp": (2, 10, 7), "shared-gopls": (95, 100, 120)},
            "on": {"indexed-mcp": (2, 10, 7)},
        }
        with tempfile.TemporaryDirectory() as directory:
            for mode, arms in values.items():
                observations = [
                    {"arm": arm, "scenario": scenario, "complete": True,
                     "boundary": {"cpuSeconds": seconds}}
                    for arm, timings in arms.items()
                    for scenario, seconds in zip(("ten-only", "identical", "body"), timings, strict=True)
                ]
                raw = {"platform": {"os": "Linux", "arch": "x86_64"},
                       "experimentalArtifactStore": mode == "on", "observations": observations}
                for repeat in range(1, 6):
                    path = Path(directory) / f"store-s2-boundary-{mode}-{repeat}-ptah-linux-amd64.json"
                    path.write_text(json.dumps(raw), encoding="utf-8")
            data = json.loads(subprocess.check_output([sys.executable, reducer, directory]))["boundary"]

        self.assertEqual(data["identical"]["sharedRatio"], 0.1)
        self.assertTrue(data["identical"]["frozenGate"])
        self.assertFalse(data["identical"]["incrementalGate"])
        self.assertEqual(data["identical"]["incrementalSharedRatio"], 1.6)
        self.assertEqual(data["identical"]["incrementalPairedSharedRatio"], 1.6)
        self.assertEqual(data["body"]["incrementalSharedRatio"], 0.2)
        self.assertTrue(data["body"]["frozenGate"])
        self.assertTrue(data["body"]["incrementalGate"])

    def test_initial_cpu_failure_releases_queued_work(self):
        class FailingTree:
            @staticmethod
            def cpu_seconds():
                raise RuntimeError("sample failed")

        begin = threading.Event()
        with self.assertRaisesRegex(RuntimeError, "sample failed"):
            boundary.begin_boundary(begin, FailingTree())
        self.assertTrue(begin.is_set())

    def test_cpu_change_rejects_missing_nonfinite_and_decreasing_samples(self):
        self.assertIsNone(boundary.cpu_change(None, 2))
        self.assertIsNone(boundary.cpu_change(1, float("nan")))
        self.assertIsNone(boundary.cpu_change(2, 1))
        self.assertEqual(boundary.cpu_change(1.25, 2), 0.75)


if __name__ == "__main__":
    unittest.main()
