"""Exercise both saved navigation formats with real archived oracle inputs and synthetic timing samples."""

import copy
import gzip
import hashlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import engine_corpus_budget
import publish_qualification_evidence as publisher
import test_engine_corpus_budget
import scale
import shared_index_oracle as oracle_driver
import scale_engine_navigation_report as report
import test_release


RESULTS = Path(__file__).resolve().parents[1] / "research/qualification/results"


class NavigationTests(unittest.TestCase):
    def recording(self, mac, corpus="ptah", contexts=10):
        target = "darwin/arm64" if mac else "linux/amd64"
        prefix = "shared-engine-ptah-d37dfdd-linux-amd64"
        fixture = test_release.ReleaseTests("test_engine_bundle_requires_explicit_selection")
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        archive, contents, manifest = fixture.engine_bundle(target)
        manifest["goVersion"] = "go1.27.5"
        test_release.release.write_archive(archive, contents, manifest, 1795910400)
        broker = manifest["files"]["bin/goplsd"]["sha256"]
        backend = RESULTS / (prefix + "-backend.json")
        oracle = fixture.root / "oracle.json"
        oracle.write_bytes(gzip.decompress((RESULTS / (prefix + "-oracle.json.gz")).read_bytes()))
        answers = scale.read_manifest(oracle)
        with gzip.open(RESULTS / (prefix + ".json.gz")) as stream:
            original = json.load(stream)
        if mac:
            # Reuse the public answers with synthetic platform and executable identities.
            backend_fixture = scale.read_manifest(backend)
            backend = fixture.root / "backend.json"
            backend_digest, sdk_digest = "7" * 64, "8" * 64
            backend_fixture.update(goVersion="go version go1.27.5 darwin/arm64", binarySHA256=backend_digest)
            scale.dump(backend, backend_fixture)
            answers["tools"].update(backendExecutableSHA256=backend_digest,
                                    backendManifestSHA256=scale.digest(backend), goExecutableSHA256=sdk_digest)
            original["fixture"]["goExecutableSHA256"] = sdk_digest
            original["host"].update(system="Darwin", architecture="arm64", processor="Apple Silicon", logicalCPUs=18)
            scale.dump(oracle, answers)
        if corpus != "ptah":
            # Bind synthetic answers to the independently frozen probes of this corpus.
            pin = oracle_driver.engine_manifest(corpus)
            protocol = oracle_driver.qualification_protocol(pin)
            source = protocol["corpora"][corpus]
            original["profile"] = dict(protocol["profile"]["environment"])
            if corpus == "kubernetes":
                del original["profile"]["GOWORK"]
            digest = hashlib.sha256(oracle_driver.engine_manifest_bytes(pin)).hexdigest()
            original["fixture"].update(corpus=corpus, revision=source["revision"], manifestSHA256=digest)
            pairs = [{"definition": [[query["file"], 1, 0, 1, 4]], "references": []} for query in source["queries"]]
            answers = dict(corpus=corpus, smoke=False, indexTests=False, tools=answers["tools"],
                           manifestSHA256=digest, variants={"identical": {"answers": pairs}})
            scale.dump(oracle, answers)
        digests = [scale.semantic_digest(result) for result in answers["variants"]["identical"]["answers"]]
        tools = answers["tools"]
        raw = dict(fixture=original["fixture"], host=original["host"], analysisProfile=original["profile"],
                   maxReferenceLoad1Before=1.5, oracleSmoke=False, worktreeState="identical",
                   arms=[report.SHARED, report.ENGINE], observations=[])
        if mac:
            raw.update(platform={"os": "darwin", "architecture": "arm64"}, memoryMetric="physical-footprint",
                       contexts=contexts, clientsPerContext=1, roundsPerContext=8, repetitions=5,
                       sourceScope="saved non-test Go packages",
                       cache=dict(goBuild="empty per observation", goModule="per-observation copy of prepared offline cache",
                                  goplsDisk="empty per observation"),
                       tools=dict(go={"version": "go version go1.27.5 darwin/arm64", "sha256": tools["goExecutableSHA256"]},
                                  backend={"sha256": tools["backendExecutableSHA256"]}, broker={"sha256": broker},
                                  backendManifestSHA256=scale.digest(backend), oracleSHA256=scale.digest(oracle)))
            raw["analysisProfile"]["GOMAXPROCS"] = "4"
        else:
            raw.update(platform=original["platform"], tools=tools, indexTests=False, brokerSHA256=broker,
                       backendManifestSHA256=scale.digest(backend), oracleSHA256=scale.digest(oracle),
                       requestedContexts=[contexts], repeats=5, scenarios=["saved"], variant="identical", smoke=False,
                       limits="extended", samples=dict(warmRoundsPerContext=8, clientsPerWorktree=1,
                                                       warmSchedule="sequential-per-agent"),
                       cache=dict(goBuild="copied prepared fixture cache", goModule="copied offline cache",
                                  goplsDisk="empty per cell"))
        for repeat in range(5):
            for arm in raw["arms"] if repeat % 2 == 0 else raw["arms"][::-1]:
                engine = arm == report.ENGINE
                roots = contexts + 1 if engine else 1
                # Median of the five ratios is .70. Ratio of the medians is .90.
                memory = ([50, 60, 700, 900, 90] if engine else [100, 100, 1000, 1000, 100])[repeat]
                queries = [{"ms": 2, "answerSHA256": digest} for digest in digests]
                sample = {"rootProcessCount": roots, "processCount": roots + 1,
                          "physicalFootprintBytes" if mac else "pssBytes": memory}
                initial = [{"queries" if mac else "pairs": copy.deepcopy(queries),
                            "firstCorrectMs": 110 if engine else 100,
                            "initializeMs": 10, "workspaceReadyMs": 95, "elapsedMs": 140} for _ in range(contexts)]
                row = dict(repeat=repeat, referenceLoadBefore=[1, 2, 3], hostLoadAfter=[2, 3, 4], initial=initial,
                           warm=[[dict(q) for q in queries * 4] for _ in range(contexts)],
                           steady=[dict(sample) for _ in range(5)])
                if engine:
                    row["engine"] = dict(engine="embedded", sessions={"editors": contexts, "opened": 0}, brokerSHA256=broker)
                if mac:
                    row.update(mode=arm, agentClients=contexts, editors=0, verifiedQueryPairs=10 * contexts, attachMs=[140] * contexts,
                               descriptorGuard=dict(validProductSamples=1, minSampledFree=45000, stopFloor=40000,
                                                    peakPerProcessFDs=100),
                               steadyPhysicalFootprintBytes=memory, sampledPeakPhysicalFootprintBytes=memory)
                else:
                    row.update(arm=arm, complete=True, contexts=contexts, scenario="saved",
                               steadyPSSBytes=memory, peakPSSBytes=memory)
                raw["observations"].append(row)
        return raw, (oracle, backend, manifest["revision"], archive, scale.digest(archive))

    def test_digest_identifies_the_navigation_bytes_that_passed(self):
        raw, (oracle, backend, revision, archive, sha) = self.recording(False)
        source = oracle.with_name("navigation.json")
        output = source.with_name("report.json")
        source.write_bytes((json.dumps(raw, indent=1) + "\r\n").encode())
        expected = scale.digest(source)
        qualify = report.qualify

        def publish_next(*args, **kwargs):
            result = qualify(*args, **kwargs)
            other = source.with_suffix(".pending")
            scale.dump(other, {"observations": []})
            other.replace(source)
            return result

        argv = ["report", str(source), "--output", str(output), "--candidate", revision,
                "--archive", str(archive), "--sha256", sha, "--oracle", str(oracle), "--backend-manifest", str(backend)]
        with mock.patch("sys.argv", argv), mock.patch.object(report, "qualify", publish_next):
            self.assertEqual(report.main(), 0)
        self.assertNotEqual(scale.digest(source), expected)
        result = scale.read_manifest(output)
        self.assertEqual(result["cellsCompleted"], 10)
        self.assertEqual(result["observationSHA256"], expected)

    def test_oracle_and_backend_must_match_at_parse_time(self):
        for index in (0, 1):
            # The Darwin fixture creates private copies of both files.
            raw, inputs = self.recording(True)
            path = inputs[index]
            expected = path.read_bytes()
            path.write_bytes(b" \r\n" + expected)
            parse = scale.parse_manifest

            def publish_expected(data, name):
                result = parse(data, name)
                if name == path.name:
                    path.write_bytes(expected)
                return result

            with self.subTest(path=path.name), mock.patch.object(scale, "parse_manifest", publish_expected):
                with self.assertRaisesRegex(ValueError, "must match the frozen"):
                    report.qualify(raw, *inputs)
                self.assertEqual(path.read_bytes(), expected)

    def test_attachment_time_includes_readiness_and_queries(self):
        for mac in (False, True):
            for count in (1, 5, 10):
                raw, inputs = self.recording(mac, contexts=count)
                for row in raw["observations"][:2]:
                    attached = row["initial"][-1]
                    arm = row["mode" if mac else "arm"]
                    for change in (dict(firstCorrectMs=0.1), dict(firstCorrectMs=96), dict(firstCorrectMs=139),
                                   dict(workspaceReadyMs=None), dict(initializeMs=96), dict(initializeMs=False)):
                        with self.subTest(mac=mac, count=count, arm=arm, change=change):
                            with mock.patch.dict(attached, change), self.assertRaisesRegex(ValueError, "admission timing"):
                                report.qualify(raw, *inputs, contexts=count)
                    pair = attached["queries" if mac else "pairs"][-1]
                    with mock.patch.dict(pair), self.assertRaisesRegex(ValueError, "admission timing"):
                        del pair["ms"]
                        report.qualify(raw, *inputs, contexts=count)

    def test_indexed_attachment_only_reports_the_handshake(self):
        for mac in (False, True):
            raw, inputs = self.batch_recording(mac)
            arm = "mode" if mac else "arm"
            attached = next(row["initial"][0] for row in raw["observations"]
                            if row[arm] == report.benchmark.INDEXED_BATCH)
            platform = "darwin" if mac else "Linux"
            for change in (dict(firstCorrectMs=11), dict(workspaceReadyMs=95)):
                with self.subTest(mac=mac, change=change), mock.patch.dict(attached, change):
                    with self.assertRaisesRegex(ValueError, "admission timing"):
                        report.qualify(raw, *inputs, batch_platform=platform)

    def test_independent_gopls_is_a_reference_only(self):
        for mac in (False, True):
            with self.subTest(mac=mac):
                raw, inputs = self.recording(mac)
                # Even a complete set of timings cannot change the denominator.
                raw["arms"] = ["independent-gopls"]
                with self.assertRaisesRegex(ValueError, "requested Ptah"):
                    report.qualify(raw, *inputs)

    def independent(self, pair, mac):
        control = copy.deepcopy(pair)
        control.pop("pairedEngineFootprint", None)
        control["arms"] = ["independent-gopls"]
        key = "mode" if mac else "arm"
        control["observations"] = [row for row in control["observations"] if row[key] == report.SHARED]
        for row in control["observations"]:
            row[key] = "independent-gopls"
            row["attachTreeCPUSeconds" if mac else "attachCPUSeconds"] = 2.5
            row["warmTreeCPUSeconds" if mac else "warmCPUSeconds"] = 0.125
            for sample in row["steady"]:
                sample.update(rootProcessCount=len(row["initial"]), processCount=2 * len(row["initial"]))
        return control

    def test_oversized_independent_reading_is_a_cli_input_error(self):
        for mac in (False, True):
            with self.subTest(mac=mac):
                pair, (oracle, backend, revision, archive, sha) = self.recording(mac)
                control = self.independent(pair, mac)
                key = "attachTreeCPUSeconds" if mac else "attachCPUSeconds"
                control["observations"][-1][key] = 10**400
                source = oracle.with_name("pair.json")
                independent = oracle.with_name("control.json")
                output = oracle.with_name("report.json")
                scale.dump(source, pair)
                scale.dump(independent, control)
                argv = ["report", str(source), "--output", str(output), "--candidate", revision,
                        "--archive", str(archive), "--sha256", sha, "--oracle", str(oracle),
                        "--backend-manifest", str(backend), "--independent-control", str(independent)]
                with mock.patch("sys.argv", argv), mock.patch("sys.stderr", new_callable=io.StringIO) as stderr:
                    with self.assertRaises(SystemExit) as exc:
                        report.main()
                self.assertEqual(exc.exception.code, 2)
                self.assertIn("error:", stderr.getvalue())
                self.assertFalse(output.exists())

    def test_check_independent_without_changing_the_comparison(self):
        for mac in (False, True):
            for count in (1, 5, 10):
                with self.subTest(mac=mac, count=count), tempfile.TemporaryDirectory() as tmp:
                    pair, inputs = self.recording(mac, contexts=count)
                    if mac:
                        pair["pairedEngineFootprint"] = {"derived": True}
                    original = report.qualify(pair, *inputs, contexts=count)
                    path = Path(tmp) / "control.json"
                    scale.dump(path, self.independent(pair, mac))
                    checked = report.qualify(pair, *inputs, contexts=count, independent=path)
                    control = checked.pop("independentControl")
                    self.assertEqual(checked, original)
                    self.assertEqual(control["observationSHA256"], scale.digest(path))
                    self.assertEqual(control["medianSteadyBytes"], 100)
                    self.assertEqual([x["repeat"] for x in control["observations"]], list(range(5)))
                    for row in control["observations"]:
                        self.assertEqual(row["firstCorrectMs"], [100] * count)
                        self.assertEqual(row["attachCPUSeconds"], 2.5)
                        self.assertEqual(row["warmCPUSeconds"], 0.125)

    def test_published_controls_have_separate_source_digests(self):
        for mac in (False, True):
            with self.subTest(mac=mac), tempfile.TemporaryDirectory() as tmp:
                pair, inputs = self.recording(mac)
                expected = report.qualify(pair, *inputs)
                source, path = Path(tmp) / "raw.json", Path(tmp) / "control.json"
                scale.dump(source, pair)
                published = publisher.publish(source)
                scale.dump(source, self.independent(pair, mac))
                control = publisher.publish(source)
                self.assertNotEqual(control["publication"]["sourceSHA256"], published["publication"]["sourceSHA256"])
                publisher.write(control, path)
                summary = report.qualify(published, *inputs, independent=path)
                self.assertEqual(summary.pop("independentControl")["observationSHA256"], scale.digest(path))
                self.assertEqual(summary, expected)

                for change in ({"sourceSHA256": "bad"}, {"redactedFields": ["unexpected"]}):
                    bad = copy.deepcopy(control)
                    bad["publication"].update(change)
                    publisher.write(bad, path)
                    with self.assertRaises(ValueError):
                        report.qualify(published, *inputs, independent=path)
                publisher.write(control, path)
                with self.assertRaises(ValueError):
                    report.qualify(pair, *inputs, independent=path)

    def test_control_cannot_rescue_a_failed_gate_or_pair_with_a_batch(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "control.json"
            pair, inputs = self.recording(False)
            scale.dump(path, self.independent(pair, False))
            for row in pair["observations"]:
                if row["arm"] == report.ENGINE:
                    row["initial"][0]["firstCorrectMs"] = 120
            result = report.qualify(pair, *inputs, independent=path)
            self.assertEqual(result["status"], "FAIL")
            self.assertEqual(result["firstCorrectMsByAttachment"][0]["medianRatio"], 1.2)
            batch, inputs = self.batch_recording(False)
            with self.assertRaisesRegex(ValueError, "saved editor comparison"):
                report.qualify(batch, *inputs, batch_platform="Linux", independent=path)

    def test_independent_inputs_timing_and_processes(self):
        for mac in (False, True):
            pair, inputs = self.recording(mac)
            with tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp) / "control.json"
                for flaw, change in (
                    ("other host", lambda c, r: c["host"].update(memoryBytes=1)),
                    ("other cache", lambda c, r: c["cache"].update(goBuild="other")),
                    ("other tools", lambda c, r: c["tools"].update(unrelated="mismatch")),
                    ("other cohort", lambda c, r: c.update(worktreeState="diverged")),
                    ("changed type", lambda c, r: c["host"].update(logicalCPUs=float(c["host"]["logicalCPUs"]))),
                    ("preflight", lambda c, r: r.update(referenceLoadBefore=[999, 2, 1])),
                    ("failed", lambda c, r: r.update(failure="incomplete")),
                    ("wrong role", lambda c, r: r.update({"mode" if mac else "arm": report.SHARED})),
                    ("false broker", lambda c, r: r.update(engine={})),
                    ("wrong server count", lambda c, r: r["steady"][-1].update(rootProcessCount=1)),
                    ("bad CPU", lambda c, r: r.update({"attachTreeCPUSeconds" if mac else "attachCPUSeconds": True})),
                    ("wrong answer", lambda c, r: r["warm"][-1][-1].update(answerSHA256="0" * 64)),
                    ("premature answer", lambda c, r: r["initial"][-1].update(firstCorrectMs=1)),
                    ("missing run", lambda c, r: c["observations"].pop()),
                    ("out of order", lambda c, r: r.update(repeat=3)),
                    ("incomplete memory", lambda c, r: r["steady"].pop()),
                ):
                    with self.subTest(mac=mac, flaw=flaw):
                        data = self.independent(pair, mac)
                        change(data, data["observations"][-1])
                        scale.dump(path, data)
                        with self.assertRaises(ValueError):
                            report.qualify(pair, *inputs, independent=path)

    def test_attachment_controls_do_not_substitute_for_ten_worktrees(self):
        for mac in (False, True):
            for contexts in (1, 5):
                with self.subTest(mac=mac, contexts=contexts):
                    raw, inputs = self.recording(mac, contexts=contexts)
                    summary = report.qualify(raw, *inputs, contexts=contexts)
                    self.assertEqual(summary["status"], "PASS")
                    self.assertEqual(summary["contexts"], contexts)
                    self.assertEqual(summary["steadyMemoryComparison"]["medianRatio"], .70)
                    self.assertEqual(len(summary["firstCorrectMsByAttachment"]), contexts)
                    self.assertNotIn("steadyMemoryGate", summary)
                    with self.assertRaisesRegex(ValueError, "requested Ptah"):
                        report.qualify(raw, *inputs)
                    raw["observations"].pop()
                    self.assertEqual(report.qualify(raw, *inputs, contexts=contexts)["status"], "BLOCKED")

    def batch_recording(self, mac=True, corpus="ptah"):
        raw, inputs = self.recording(mac, corpus)
        batch = report.benchmark.INDEXED_BATCH
        raw.update(engineBatch=True, arms=[report.SHARED, batch], worktreeState="diverged",
                   divergedChanges=oracle_driver.diverged_changes(corpus, 10))
        if mac:
            raw["cache"]["goBuild"] = "per-observation copy of prepared cache"
        key = "mode" if mac else "arm"
        for row in raw["observations"]:
            if row[key] == report.ENGINE:
                for attached in row["initial"]:
                    attached["workspaceReadyMs"] = None
                row[key] = batch
                row["engine"]["sessions"]["editors"] = 0
                row["service"] = dict(indexedContexts=10, mcpClients=10, editorSessions=0,
                                      nativeSessions=0, nativeBackends=0)
            for client in row["warm"]:
                for sample in client:
                    sample["ms"] = 110 if row[key] == batch else 100
        return raw, inputs

    def single_recording(self, mac, single, corpus="ptah"):
        raw, inputs = self.batch_recording(mac, corpus)
        raw.pop("engineBatch")
        raw.update(engineSingle=single.storage, arms=[report.SHARED, report.benchmark.INDEXED])
        schedule = raw if mac else raw["samples"]
        schedule.update(operation=single.operation, warmSchedule="simultaneous-per-agent")
        schedule["roundsPerContext" if mac else "warmRoundsPerContext"] = single.rounds
        answers = scale.read_manifest(inputs[0])["variants"]["identical"]["answers"]
        digests = [scale.semantic_digest(result[single.operation]) for result in answers]
        for row in raw["observations"]:
            key = "mode" if mac else "arm"
            baseline = row[key] == report.SHARED
            if not baseline:
                row[key] = report.benchmark.INDEXED
                if single.storage == "default":
                    row["service"].update(artifactStore=dict(saved=10, pending=0, dropped=0, failed=0, graphsFailed=0),
                                          storeErrors=0)
            if mac:
                row.update(verifiedQueryPairs=20, verifiedOperations=10 * single.rounds)
            ms = 600 if baseline else 300
            for initial in row["initial"]:
                initial["operationDigests"] = [{single.operation: digest} for digest in digests]
            row["warm"] = [[dict(ms=ms, operationMs={single.operation: ms}, probeIndex=i % 2,
                                 operation=single.operation, answerSHA256=digests[i % 2])
                            for i in range(single.rounds)] for _ in range(10)]
        return raw, inputs

    def test_indexed_x_tools_has_its_own_oracle_and_never_grades_ptah(self):
        for mac, platform in ((True, "darwin"), (False, "Linux")):
            with self.subTest(platform=platform):
                raw, inputs = self.batch_recording(mac, "x-tools")
                result = report.qualify(raw, *inputs, batch_platform=platform, indexed_corpus="x-tools")
                self.assertEqual(result["status"], "PASS")
                self.assertEqual(result["fixture"]["corpus"], "x-tools")
                self.assertEqual(len(result["trials"]), 5)
                self.assertEqual(result["pairedWarmBatch"]["p95"]["medianRatio"], 1.10)
                with self.assertRaisesRegex(ValueError, "indexed corpus"):
                    report.qualify(raw, *inputs, batch_platform=platform)
                with self.assertRaises(ValueError):
                    report.indexed.paired_warm_batch(raw)
                wrong = copy.deepcopy(raw)
                wrong["fixture"]["revision"] = "0" * 40
                with self.assertRaises(ValueError):
                    report.indexed.paired_warm_batch(wrong, corpus="x-tools")
                with self.assertRaises(ValueError):
                    report.qualify(wrong, *inputs, batch_platform=platform, indexed_corpus="x-tools")
                raw["observations"][0]["warm"][0][0]["answerSHA256"] = "0" * 64
                with self.assertRaises(ValueError):
                    report.qualify(raw, *inputs, batch_platform=platform, indexed_corpus="x-tools")

    def test_indexed_single_requires_the_selected_corpus_and_store(self):
        for mac in (False, True):
            for single in (report.Single("default", "references", 8), report.Single("off", "definition", 1)):
                with self.subTest(mac=mac, single=single):
                    raw, inputs = self.single_recording(mac, single, "x-tools")
                    result = report.qualify(raw, *inputs, single=single, indexed_corpus="x-tools")
                    self.assertEqual(result["status"], "PASS")
                    self.assertEqual(result["singleOperation"]["pooledMs"]["indexed-mcp"]["p95"], 300)
                    with self.assertRaisesRegex(ValueError, "indexed corpus"):
                        report.qualify(raw, *inputs, single=single)
                    wrong = single._replace(storage="off" if single.storage == "default" else "default")
                    with self.assertRaisesRegex(ValueError, "protocol"):
                        report.qualify(raw, *inputs, single=wrong, indexed_corpus="x-tools")
                    for corpus in ("ptah", "tailscale"):
                        raw, inputs = self.single_recording(mac, single, corpus)
                        with self.assertRaisesRegex(ValueError, "indexed corpus"):
                            report.qualify(raw, *inputs, single=single, indexed_corpus="x-tools")
        raw, inputs = self.recording(False, "x-tools")
        with self.assertRaisesRegex(ValueError, "indexed corpus"):
            report.qualify(raw, *inputs, indexed_corpus="x-tools")

    def test_single_gate_pools_all_five_rounds_and_retains_paired_ratios(self):
        for mac, single in ((True, report.Single("default", "definition", 8)),
                            (False, report.Single("off", "references", 1))):
            with self.subTest(mac=mac):
                raw, inputs = self.single_recording(mac, single)
                if not mac:
                    raw.update(worktreeState="identical", divergedChanges={})
                first = [q for client in raw["observations"][1]["warm"] for q in client]
                count = 50 * single.rounds
                for i in range(count // 20 + 1):
                    if i == count // 20:
                        result = report.qualify(raw, *inputs, single=single)
                        self.assertEqual(result["status"], "PASS")
                        self.assertNotIn("pairedWarmBatch", result)
                        self.assertNotIn("steadyMemoryGate", result)
                        gate = result["singleOperation"]
                        self.assertEqual(gate["verified"], {arm: count for arm in raw["arms"]})
                        self.assertEqual(gate["pooledMs"][report.benchmark.INDEXED]["p95"], 300)
                        self.assertEqual(gate["pooledMs"][report.SHARED]["p95"], 600)
                    first[i].update(ms=301, operationMs={single.operation: 301})
                result = report.qualify(raw, *inputs, single=single)
                self.assertEqual(result["status"], "FAIL")
                self.assertEqual([trial["operationRatios"]["p95"] for trial in result["trials"]], [301 / 600] + [.5] * 4)
                self.assertEqual(result["singleOperation"]["pooledMs"][report.benchmark.INDEXED]["p95"], 301)

    def test_single_gate_requires_the_selected_operation_concurrency_and_store(self):
        single = report.Single("default", "references", 8)
        raw, inputs = self.single_recording(True, single)
        for wrong in (None, single._replace(storage="off"), single._replace(operation="definition"),
                      single._replace(rounds=1)):
            with self.subTest(wrong=wrong), self.assertRaises(ValueError):
                report.qualify(raw, *inputs, single=wrong)
        with self.assertRaises(ValueError):
            report.qualify(raw, *inputs, batch_platform="darwin")
        with self.assertRaises(ValueError):
            report.indexed.paired_warm_batch(raw)
        for case in ("batch", "serial", "order", "operation", "short", "verified", "forged", "nan", "disagree",
                     "zero", "no-store", "failed", "unavailable", "pending", "dropped", "empty", "store-error", "identity",
                     "sessions", "baseline"):
            data = copy.deepcopy(raw)
            row = data["observations"][1]
            sample = row["warm"][0][0]
            if case == "batch":
                data["engineBatch"] = True
            elif case == "serial":
                data["warmSchedule"] = "sequential-per-agent"
            elif case == "order":
                row["warm"][0].reverse()
            elif case == "operation":
                sample["operation"] = "definition"
            elif case == "short":
                row["warm"][0].pop()
            elif case == "verified":
                row["verifiedOperations"] -= 1
            elif case == "forged":
                row["initial"][0]["operationDigests"][0]["references"] = "f" * 64
                for item in row["warm"][0][::2]:
                    item["answerSHA256"] = "f" * 64
            elif case in ("nan", "zero"):
                ms = float("nan") if case == "nan" else 0
                sample.update(ms=ms, operationMs={"references": ms})
            elif case == "disagree":
                sample["operationMs"]["references"] += 1
            elif case == "no-store":
                row["service"].pop("artifactStore")
            elif case == "unavailable":
                row["service"]["artifactStoreUnavailable"] = "disk full"
            elif case == "empty":
                row["service"]["artifactStore"]["saved"] = 0
            elif case in ("failed", "pending", "dropped"):
                row["service"]["artifactStore"][case] = 1
            elif case == "store-error":
                row["service"]["storeErrors"] = 1
            elif case == "identity":
                row["engine"]["brokerSHA256"] = "b" * 64
            elif case == "sessions":
                row["engine"]["sessions"]["opened"] = 1
            elif case == "baseline":
                data["observations"][0]["steady"][0]["rootProcessCount"] = 2
            with self.subTest(case=case), self.assertRaises(ValueError):
                report.qualify(data, *inputs, single=single)

    def test_single_gate_does_not_pool_incomplete_or_failed_trials(self):
        single = report.Single("off", "definition", 1)
        raw, inputs = self.single_recording(False, single)
        raw["observations"][-1].update(failurePhase="reference-preflight", failure="cache unavailable")
        for status in ("BLOCKED", "FAIL"):
            result = report.qualify(raw, *inputs, single=single)
            self.assertEqual(result["status"], status)
            self.assertEqual(result["singleOperation"]["status"], status)
            self.assertNotIn("pooledMs", result["singleOperation"])
            self.assertNotIn("operationRatios", result["trials"][-1])
            raw["observations"][1].update(failure="refused")

    def test_linux_batch_cannot_substitute_for_the_mac_gate(self):
        raw, inputs = self.batch_recording(mac=False)
        with self.assertRaisesRegex(ValueError, "platform"):
            report.qualify(raw, *inputs, batch_platform="darwin")
        for state in ("diverged", "identical"):
            raw["worktreeState"] = state
            if state == "identical":
                raw.pop("divergedChanges")
            result = report.qualify(raw, *inputs, batch_platform="Linux")
            self.assertEqual(result["status"], "PASS")
            self.assertEqual(result["batchTarget"], "linux/amd64")
            self.assertEqual(len(result["pairedWarmBatch"]["pairs"]), 5)
        for key, value in (("engineBatch", False), ("smoke", True), ("serviceRequestTimeoutSeconds", 900)):
            with self.subTest(key=key), self.assertRaises(ValueError):
                report.qualify(dict(raw, **{key: value}), *inputs, batch_platform="Linux")
        for key, value in (("artifactStore", {}), ("nativeSessions", 1), ("indexedContexts", 9)):
            with self.subTest(key=key), self.assertRaises(ValueError):
                data = copy.deepcopy(raw)
                data["observations"][1]["service"][key] = value
                report.qualify(data, *inputs, batch_platform="Linux")
        raw["observations"][1]["engine"]["brokerSHA256"] = "a" * 64
        with self.assertRaisesRegex(ValueError, "measured broker"):
            report.qualify(raw, *inputs, batch_platform="Linux")
        raw, inputs = self.batch_recording()
        with self.assertRaisesRegex(ValueError, "platform"):
            report.qualify(raw, *inputs, batch_platform="Linux")

    def test_batch_gate_is_separate_from_lsp_and_retains_all_five_ratios(self):
        raw, inputs = self.batch_recording()
        with self.assertRaisesRegex(ValueError, "protocol"):
            report.qualify(raw, *inputs)
        result = report.qualify(raw, *inputs, batch_platform="darwin")
        self.assertEqual(result["batchTarget"], "darwin/arm64")
        self.assertEqual(result["status"], "PASS")
        self.assertNotIn("steadyMemoryGate", result)
        self.assertNotIn("firstCorrectMsByAttachment", result)
        self.assertEqual(result["pairedWarmBatch"]["p50"]["medianRatio"], 1.10)
        for row in raw["observations"]:
            if row["mode"] != report.SHARED:
                for client in row["warm"]:
                    for sample in client:
                        sample["ms"] = 111 if row["repeat"] < 3 else 109
        result = report.qualify(raw, *inputs, batch_platform="darwin")
        self.assertEqual(result["status"], "FAIL")
        paired = result["pairedWarmBatch"]
        self.assertEqual([pair["ratios"]["p50"] for pair in paired["pairs"]], [1.11] * 3 + [1.09] * 2)
        self.assertEqual(paired["p95"]["status"], "FAIL")
        raw["observations"].pop()
        partial = report.qualify(raw, *inputs, batch_platform="darwin")
        self.assertEqual(partial["status"], "BLOCKED")
        self.assertIsNone(partial["pairedWarmBatch"]["p50"]["medianRatio"])
        raw["observations"][0]["failure"] = "incorrect answer"
        self.assertEqual(report.qualify(raw, *inputs, batch_platform="darwin")["status"], "FAIL")

    def test_batch_gate_checks_host_archive_topology_and_independent_oracle(self):
        raw, inputs = self.batch_recording()
        for case in ("host", "load", "cache", "absent", "hash", "sessions", "store", "launcher", "answer", "clients",
                     "process", "baseline"):
            with self.subTest(case=case):
                data = copy.deepcopy(raw)
                row = data["observations"][1]
                if case == "host":
                    data["host"]["logicalCPUs"] = 11
                elif case == "load":
                    row["referenceLoadBefore"][0] = 30
                elif case == "cache":
                    data["cache"]["goBuild"] = "empty per observation"
                elif case == "absent":
                    row.pop("engine")
                elif case == "hash":
                    row["engine"]["brokerSHA256"] = "a" * 64
                elif case == "sessions":
                    row["engine"]["sessions"]["opened"] = 1
                elif case == "store":
                    row["service"]["artifactStore"] = {}
                elif case == "launcher":
                    row["steady"][0]["rootProcessCount"] = 10
                elif case == "process":
                    row["steady"][0]["processCount"] = float("nan")
                elif case == "baseline":
                    data["observations"][0]["steady"][0]["rootProcessCount"] = True
                elif case == "clients":
                    row["service"]["mcpClients"] = 9
                else:
                    # Even a consistently wrong answer across both arms must be rejected.
                    for observed in data["observations"]:
                        for client in observed["warm"]:
                            for sample in client:
                                sample["answerSHA256"] = "9" * 64
                with self.assertRaises(ValueError):
                    report.qualify(data, *inputs, batch_platform="darwin")

    def test_paired_memory_and_latency_at_each_attachment(self):
        for mac in (False, True):
            with self.subTest(mac=mac):
                raw, inputs = self.recording(mac)
                result = report.qualify(raw, *inputs)
                self.assertEqual(result["status"], "PASS")
                self.assertEqual(result["steadyMemoryGate"]["medianRatio"], .70)
                self.assertEqual(result["firstCorrectMsByAttachment"][9]["medianRatio"], 1.10)
                self.assertEqual(result["archiveSHA256"], inputs[-1])
                for row in raw["observations"]:
                    if row.get("engine"):
                        row["initial"][-1]["firstCorrectMs"] = 111
                result = report.qualify(raw, *inputs)
                self.assertEqual(result["status"], "FAIL")
                self.assertEqual([gate["status"] for gate in result["firstCorrectMsByAttachment"]], ["PASS"] * 9 + ["FAIL"])

    def test_each_corpus_requires_its_own_edits_and_correct_worktree_order(self):
        for mac in (False, True):
            for corpus, other in (("x-tools", "ptah"), ("ptah", "x-tools")):
                with self.subTest(mac=mac, corpus=corpus):
                    raw, inputs = self.recording(mac, corpus)
                    self.assertEqual(report.qualify(raw, *inputs)["status"], "PASS")
                    raw["divergedChanges"] = oracle_driver.diverged_changes(corpus, 10)
                    with self.assertRaisesRegex(ValueError, "unexpected worktree edits"):
                        report.qualify(raw, *inputs)
                    raw["worktreeState"] = "diverged"
                    result = report.qualify(raw, *inputs)
                    self.assertEqual(result["status"], "PASS")
                    self.assertEqual(result["fixture"]["corpus"], corpus)
                    self.assertEqual(result["divergedChanges"], raw["divergedChanges"])
                    raw["divergedChanges"]["patchesSHA256"].reverse()
                    with self.assertRaisesRegex(ValueError, "diverged worktree evidence"):
                        report.qualify(raw, *inputs)
                    raw["divergedChanges"] = oracle_driver.diverged_changes(other, 10)
                    with self.assertRaisesRegex(ValueError, "diverged worktree evidence"):
                        report.qualify(raw, *inputs)

    def test_new_corpus_needs_its_own_frozen_budget(self):
        for mac in (False, True):
            platform = "darwin-arm64" if mac else "linux-amd64"
            for corpus in engine_corpus_budget.NEW_CORPORA:
                with self.subTest(mac=mac, corpus=corpus), tempfile.TemporaryDirectory() as directory:
                    budgets = Path(directory) / "engine-budgets"
                    budgets.mkdir()
                    raw, inputs = self.recording(mac, corpus)
                    wrong = dict(raw["analysisProfile"])
                    if corpus == "kubernetes":
                        wrong["GOWORK"] = "off"
                    else:
                        del wrong["GOWORK"]
                    with self.assertRaisesRegex(ValueError, "frozen " + corpus):
                        report.qualify(dict(raw, analysisProfile=wrong), *inputs)
                    with mock.patch.object(engine_corpus_budget, "BUDGETS", budgets):
                        result = report.qualify(raw, *inputs)
                        self.assertEqual(result["status"], "BLOCKED")
                        self.assertEqual(result["corpusBudget"]["status"], "BLOCKED")
                        self.assertEqual(result["steadyMemoryGate"]["medianRatio"], .70)
                        self.assertIsNone(result["steadyMemoryGate"]["maxRatio"])
                        other = "linux-amd64" if mac else "darwin-arm64"
                        scale.dump(budgets / f"{corpus}-{other}.json", {})
                        self.assertEqual(report.qualify(raw, *inputs)["status"], "BLOCKED")
                        path = test_engine_corpus_budget.write_test_budget(budgets, report.measurement_inputs(raw, mac))
                        result = report.qualify(raw, *inputs)
                        self.assertEqual(result["status"], "PASS")
                        self.assertEqual(result["corpusBudget"]["sha256"], scale.digest(path))
                        self.assertEqual(result["steadyMemoryGate"]["maxRatio"], .70)
                        other_inputs = dict(report.measurement_inputs(raw, mac), oracleSHA256="0" * 64)
                        test_engine_corpus_budget.write_test_budget(budgets, other_inputs)
                        with self.assertRaisesRegex(ValueError, "candidate inputs differ"):
                            report.qualify(raw, *inputs)

    def test_exited_child_retry_requires_a_missing_first_read_and_the_same_roots(self):
        raw, inputs = self.recording(False)
        cell = raw["observations"][0]
        sample = cell["steady"][0]
        prior = dict(cpuSeconds=None, descriptors=None, processCount=2,
                     rootProcessCount=sample["rootProcessCount"], pssBytes=None)
        sample["exitedChildAttempt"] = prior
        self.assertEqual(report.qualify(raw, *inputs)["status"], "PASS")
        for change in (dict(pssBytes=200), dict(descriptors=12), dict(rootProcessCount=2),
                       dict(processCount=0), dict(exitedChildAttempt=prior.copy())):
            with self.subTest(change=change), mock.patch.dict(prior, change):
                with self.assertRaisesRegex(ValueError, "exited child"):
                    report.qualify(raw, *inputs)
        sample.update(pssBytes=None, descriptors=None)
        cell["steadyPSSBytes"] = None
        self.assertEqual(report.qualify(raw, *inputs)["status"], "BLOCKED")

    def test_missing_pss_keeps_the_first_answers_and_all_pairs(self):
        for arm in (report.SHARED, report.ENGINE):
            for contexts in (1, 5, 10):
                with self.subTest(arm=arm, contexts=contexts):
                    raw, inputs = self.recording(False, contexts=contexts)
                    row = next(r for r in raw["observations"] if r["repeat"] == 1 and r["arm"] == arm)
                    row["steady"][1].update(pssBytes=None, descriptors=None)
                    row["steadyPSSBytes"] = None
                    result = report.qualify(raw, *inputs, contexts=contexts)
                    self.assertEqual(result["status"], "BLOCKED")
                    self.assertEqual(result["cellsCompleted"], 9)
                    self.assertEqual(result["blockedCells"], [
                        {"arm": arm, "repeat": 1, "reason": "missing Linux process-tree PSS",
                         "missingSampleIndexes": [1]}])
                    memory = result["steadyMemoryGate" if contexts == 10 else "steadyMemoryComparison"]
                    self.assertIsNone(memory["medianRatio"])
                    self.assertEqual([p["repeat"] for p in memory["pairs"] if p["ratio"] is None], [1])
                    self.assertEqual(len(memory["pairs"]), 5)
                    for timing in result["firstCorrectMsByAttachment"]:
                        self.assertIsNotNone(timing["medianRatio"])
                    if contexts == 10:
                        for measured in raw["observations"]:
                            if measured["arm"] == report.ENGINE:
                                measured["initial"][0]["firstCorrectMs"] = 120
                        failed = report.qualify(raw, *inputs)
                        self.assertEqual(failed["firstCorrectMsByAttachment"][0]["status"], "FAIL")
                        self.assertEqual(failed["status"], "FAIL")
                    else:
                        raw["observations"][0]["complete"] = False
                        self.assertEqual(report.qualify(raw, *inputs, contexts=contexts)["status"], "FAIL")

    def test_missing_pss_blocks_indexed_comparisons(self):
        single = report.Single("off", "definition", 1)
        for batch in (False, True):
            with self.subTest(batch=batch):
                if batch:
                    raw, inputs = self.batch_recording(mac=False)
                    options = dict(batch_platform="Linux")
                else:
                    raw, inputs = self.single_recording(False, single)
                    options = dict(single=single)
                row = raw["observations"][-1]
                for sample in row["steady"]:
                    sample.update(pssBytes=None, descriptors=None)
                row.update(steadyPSSBytes=None, peakPSSBytes=None)
                result = report.qualify(raw, *inputs, **options)
                self.assertEqual(result["status"], "BLOCKED")
                self.assertEqual(result["blockedCells"][0]["missingSampleIndexes"], list(range(5)))
                if batch:
                    self.assertIsNone(result["pairedWarmBatch"]["p95"]["medianRatio"])
                else:
                    self.assertNotIn("pooledMs", result["singleOperation"])

    def test_missing_pss_still_requires_consistent_evidence(self):
        for case in ("median", "peak", "sample", "topology", "descriptors", "missing counter", "mac"):
            with self.subTest(case=case):
                raw, inputs = self.recording(case == "mac")
                row = raw["observations"][0]
                if case == "mac":
                    row["steady"][1].update(physicalFootprintBytes=None, descriptors=None)
                    row["steadyPhysicalFootprintBytes"] = None
                else:
                    row["steady"][1].update(pssBytes=None, descriptors=None)
                    if case != "median":
                        row["steadyPSSBytes"] = None
                    if case == "peak":
                        row["peakPSSBytes"] = 1
                    if case == "sample":
                        row["steady"][0]["pssBytes"] = 0
                    if case == "topology":
                        row["steady"][1]["rootProcessCount"] = 0
                    if case == "descriptors":
                        row["steady"][1]["descriptors"] = 12
                    if case == "missing counter":
                        del row["steady"][1]["descriptors"]
                with self.assertRaises(ValueError):
                    report.qualify(raw, *inputs)

    def test_incomplete_or_failed_run_cannot_pass(self):
        raw, inputs = self.recording(False)
        raw["observations"][-1] = dict(repeat=4, arm=report.ENGINE, complete=False, failurePhase="reference-preflight",
                                        failure="load too high")
        blocked = report.qualify(raw, *inputs)
        self.assertEqual(blocked["status"], "BLOCKED")
        self.assertEqual(blocked["blockedCells"][0]["reason"], "load too high")
        raw["observations"].pop()
        result = report.qualify(raw, *inputs)
        self.assertEqual(result["status"], "BLOCKED")
        self.assertIsNone(result["steadyMemoryGate"]["medianRatio"])
        self.assertEqual(len(result["steadyMemoryGate"]["pairs"]), 5)
        raw["observations"][0]["complete"] = False
        self.assertEqual(report.qualify(raw, *inputs)["status"], "FAIL")

    def test_reject_incomparable_or_unverified_cells(self):
        for mac in (False, True):
            original, inputs = self.recording(mac)
            for case in ("order", "load", "cache", "oracle", "session", "candidate", "profile", "samples", "baseline",
                         "median", "first", "host", "scope", "zero", "diverged"):
                with self.subTest(mac=mac, case=case):
                    raw = copy.deepcopy(original)
                    baseline, engine = raw["observations"][:2]
                    if case == "order":
                        raw["observations"].reverse()
                    elif case == "load":
                        baseline["referenceLoadBefore"][0] = 2
                    elif case == "cache":
                        raw["cache"]["goBuild"] = "shared prepared fixture cache"
                    elif case == "oracle":
                        engine["warm"][0][0]["answerSHA256"] = "0" * 64
                    elif case == "session":
                        engine["engine"]["sessions"]["editors"] = 9
                    elif case == "candidate":
                        engine["engine"]["brokerSHA256"] = "a" * 64
                    elif case == "profile":
                        raw["analysisProfile"]["CGO_ENABLED"] = "1"
                    elif case == "samples":
                        baseline["steady"].pop()
                    elif case == "baseline":
                        baseline["steady"][0]["rootProcessCount"] = 0
                    elif case == "median":
                        baseline["steadyPhysicalFootprintBytes" if mac else "steadyPSSBytes"] = 1
                    elif case == "first":
                        engine["initial"][0]["firstCorrectMs"] = 141
                    elif case == "host":
                        raw["host"]["architecture"] = "other"
                    elif case == "scope":
                        raw["contexts" if mac else "requestedContexts"] = 1 if mac else [1]
                    elif case == "zero":
                        baseline["steady"][0]["physicalFootprintBytes" if mac else "pssBytes"] = 0
                    else:
                        raw["worktreeState"] = "diverged"
                    with self.assertRaises(ValueError):
                        report.qualify(raw, *inputs)
