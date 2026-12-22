"""Replay the frozen steady workload using synthetic observations only."""

import copy
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import scale
import scale_steady_mix as mix
import scale_steady_mix_report as report
import steady_mix
import test_release


REVISION = "a" * 40
GO_TOOLS = {"compile": "d" * 64, "asm": "e" * 64, "link": "f" * 64}
CACHES = dict(module="prepared", analysis="fresh", sqlite="off", goBuildSHA256="1" * 64, goModuleSHA256="2" * 64)


def prepare(directory):
    workload = scale.read_manifest(mix.oracle.BASE_MANIFEST.parents[1] / "qualification/steady-mix/ptah.json")
    frozen = steady_mix.schedule(workload, 123, 10, 10)
    path = directory / "expectations.json"
    expectation = dict(format=1, corpus="ptah", profile=workload["profile"], indexEligible=True,
                       oracleCatalog=mix.default_catalog(), cacheState=dict(CACHES),
                       revision=workload["sources"]["revision"], maxReferenceLoad1Before=2,
                       frozenAt="2026-01-01T00:00:00Z", scheduleSHA256=frozen["scheduleSHA256"],
                       workloadSHA256=frozen["workloadSHA256"], backendManifestSHA256="c" * 64,
                       tools=dict(goVersion="go1.27.5", goExecutableSHA256="b" * 64, goToolSHA256=dict(GO_TOOLS),
                                  backendManifestSHA256="c" * 64, backendExecutableSHA256="d" * 64),
                       **mix.harness_digests())
    expectation["navigation"] = {f"{i}:{op}": {} for i in range(len(workload["navigation"])) for op in mix.oracle.OPERATIONS}
    expectation["navigation"]["0:definition"] = {"spans": [["root.go", 14, 5, 14, 12]]}
    expectation["editor"] = {e["id"]: {} for e in frozen["events"] if e["kind"] in steady_mix.ANSWERED_EDITOR_KINDS}
    expectation["text"] = dict.fromkeys(mix.text_keys(workload, frozen, directory), {})
    paths = [name for name, _ in mix.oracle.DIVERGED_FILES] + [mix.oracle.DIVERGED_NEW_FILE]
    expectation["divergedChanges"] = [{path: f"{i:064x}" for path in paths} for i in range(10)]
    scale.dump(path, expectation)
    (directory / "schedule.json").write_text(json.dumps(frozen))
    return frozen, scale.digest(path)


def observation(arm, frozen, digest, index, package=None):
    count = int(arm == mix.NATIVE)
    broker = package["files"]["bin/goplsd"]["sha256"] if package else "f" * 64
    fork = package["engine"]["modules"] if package else {
        "github.com/go-extras/golang-tools": "v0.51.1-goplsd.14",
        "github.com/go-extras/golang-tools/gopls": "v0.24.0-goplsd.14"}
    catalog = mix.hybrid_defaults(arm, fork)
    catalog.update(mix.catalog_signature([{"name": name, "inputSchema": {"type": "object"}}
                                          for name in (*mix.NAVIGATION_TOOLS.values(), mix.BATCH_TOOL)]))
    ledger = steady_mix.Ledger(frozen)
    for event in frozen["events"]:
        window = event["kind"].endswith("-window")
        routes = None
        if event["kind"] == "batch":
            routes = ["shared-index"] * (1 + count)
        elif event["kind"].removesuffix("-window") in ("definition", "references"):
            routes = ["shared-index"] * (10 if window else 1)
        ledger.record(event, "correct", 100, samples=[100] * (10 if window else 1), routes=routes,
                      peak_in_flight=8 if window else None)
    middle = 100 if count else 70
    resources = dict(peakSampledDiskReadBytes=3, peakSampledDiskWrittenBytes=4,
                     validProductSamples=3, validDiskSamples=3, peakSampledProductFDs=12, validBackendSamples=3,
                     missingBackendSamples=1, minSampledBackends=count, maxSampledBackends=count,
                     memorySamplesBytes=[middle, 20, None, 1000], peakSampledPSSBytes=1000)
    topology = dict(backendProcesses=count, indexedContexts=10, indexedClients=10, editorSessions=10)
    if arm == mix.NATIVE:
        topology.update(nativeBackends=1, nativeSessions=10)
        final = dict(topology)
    else:
        work = dict.fromkeys((*mix.steady_admission.COUNTERS, *mix.steady_admission.GAUGES), 10)
        topology.update(engine="embedded", sessions={"editors": 10}, work=work, brokerSHA256=broker)
        final = dict(topology, work=dict(work, SharedBinds=27, SyntaxChecks=12, Retained=3, RetainedBytes=4))
    after_attach = dict(indexedContexts=10, indexedClients=10, editorSessions=0, backendProcesses=0)
    if arm == mix.NATIVE:
        after_attach.update(nativeBackends=0, nativeSessions=0)
    else:
        after_attach.update(engine="embedded", embeddedOpens=0, embeddedEditors=0, work=dict.fromkeys(work, 0), brokerSHA256=broker)
    native = {"nativeBackendAfter": {"backendExecutableSHA256": "d" * 64, "backendManifestSHA256": "c" * 64}}
    return dict(format=1, arm=arm, status="PASS", scheduleSHA256=frozen["scheduleSHA256"], expectationsSHA256=digest,
                **(native if arm == mix.NATIVE else {}),
                startedAt=f"2026-01-01T{index+1:02}:00:00Z", finishedAt=f"2026-01-01T{index+1:02}:11:00Z",
                loadBefore=[2, 1, 1], loadAtMix=[5, 3, 1], loadAfterMix=[7, 5, 2],
                host=dict(system="Linux", architecture="amd64", logicalCPUs=6, processor="test", memoryBytes=1, release="test"),
                cacheState=dict(CACHES), goModuleAfterSHA256=CACHES["goModuleSHA256"],
                goToolSHA256=dict(GO_TOOLS), goToolAfterSHA256=dict(GO_TOOLS),
                brokerSHA256=broker, brokerVersion=f"goplsd test (revision {REVISION}; source test; go1.27.5; linux/amd64)",
                forkModules=fork,
                memoryMetric="pssBytes", sampledPeakMemoryBytes=1000, steadyMemoryBytes=middle,
                topologyBefore=topology, topologyAfter=final, mixCPUSeconds=7, mixWallMs=600000,
                hybridCatalog=catalog, topologyAfterAttach=after_attach,
                attachments=[dict(worktree=i, catalogSHA256=steady_mix.digest(catalog),
                                  initializeMs=20, catalogMs=2, definitionMs=15, referencesMs=30,
                                  firstCorrectMs=67, routes=["shared-index", "shared-index"]) for i in range(10)],
                limits=dict(maxContexts=24, maxInitializing=6), sampledResources=resources,
                mix=steady_mix.reduce(ledger), ledger=list(ledger.rows.values()), **mix.harness_digests())


def slow(row, frozen, *, late=1, refused=0, wrong=0):
    """The same run with late starts and refused or wrong answers."""
    row = copy.deepcopy(row)
    ledger = steady_mix.Ledger(frozen)
    for number, result in enumerate(row["ledger"]):
        if number < late:
            result["startedLateSeconds"] = 6
        elif number < late + refused:
            result.update(outcome="refused", detail="timeout")
            result.pop("routes", None)
        elif number < late + refused + wrong:
            result["outcome"] = "incorrect"
        ledger.rows[result["id"]] = result
    # A real run reduces its ledger in the order in which the operations ended.
    ledger.rows = dict(reversed(ledger.rows.items()))
    mixed = steady_mix.reduce(ledger)
    return dict(row, mix=mixed, status=mixed["status"])


def newer_pair(frozen, digest):
    """One observation per arm from a broker whose engine is based on gopls v0.25.0."""
    root = "github.com/go-extras/golang-tools"
    native, engine = (observation(arm, frozen, digest, 0) for arm in mix.ARMS)
    native["forkModules"] = engine["forkModules"] = {root: "v0.53.1-goplsd.1", root + "/gopls": "v0.25.0-goplsd.1"}
    hints = {"idempotentHint": False, "readOnlyHint": True}
    for name in mix.default_catalog():
        engine["hybridCatalog"][name].update(readOnlyHint=True, annotationsSHA256=steady_mix.digest(hints))
    for sample in engine["attachments"]:
        sample["catalogSHA256"] = steady_mix.digest(engine["hybridCatalog"])
    return native, engine


class SteadyReportTests(unittest.TestCase):
    def package(self, target):
        fixture = test_release.ReleaseTests("test_engine_bundle_requires_explicit_selection")
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        archive, contents, manifest = fixture.engine_bundle(target)
        manifest["goVersion"] = "go1.27.5"
        test_release.release.write_archive(archive, contents, manifest, 1795910400)
        return archive, manifest

    def test_archive_matches_every_shared_identity_field(self):
        archive, manifest = self.package("darwin/arm64")
        digest = scale.digest(archive)
        record = dict(host=dict(system="Darwin", architecture="arm64"), tools=dict(goVersion="go1.27.5"),
                      candidateRevision=REVISION, brokerSHA256=manifest["files"]["bin/goplsd"]["sha256"],
                      forkModules=manifest["engine"]["modules"])
        self.assertEqual(report.check_package(record, archive, digest), digest)
        for field, value in (("candidateRevision", "1" * 40), ("brokerSHA256", "d" * 64),
                             ("host", dict(system="Linux", architecture="arm64")),
                             ("tools", dict(goVersion="go1.27.4")), ("forkModules", {})):
            with self.subTest(field=field), self.assertRaises(ValueError):
                report.check_package({**record, field: value}, archive, digest)
        for path, expected in ((None, digest), (archive, None), (archive, "0" * 64)):
            with self.subTest(path=path, expected=expected), self.assertRaises(ValueError):
                report.check_package(record, path, expected)

    def test_pairs_use_the_median_of_ratios_and_the_absolute_limit(self):
        pairs = [(5, 10), (6, 12), (100, 50), (100, 50), (100, 110)]
        self.assertEqual(report.gate(pairs, 1.10)["medianRatio"], 1.1)
        self.assertEqual(report.gate(pairs, 1.10)["status"], "PASS")
        self.assertEqual(report.gate(pairs, 1.09)["status"], "FAIL")
        self.assertEqual(report.gate([(500, 301)] * 5, 1.10, 300)["status"], "FAIL")
        self.assertEqual(report.gate([(500, 300)] * 5, 1.10, 300)["status"], "PASS")
        self.assertEqual(report.gate([(0, 3)] + pairs[1:], 1.10)["status"], "BLOCKED")
        self.assertEqual(report.gate(pairs[:4], 1.10)["status"], "BLOCKED")

    def test_five_alternating_pairs_from_the_pinned_schedule(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            frozen, digest = prepare(directory)
            paths = []
            archive, package = self.package("linux/amd64")
            templates = {arm: observation(arm, frozen, digest, 0, package) for arm in mix.ARMS}
            for index, arm in enumerate((mix.ARMS + mix.ARMS[::-1]) * 2 + mix.ARMS):
                row = templates[arm]
                row.update(startedAt=f"2026-01-01T{index+1:02}:00:00Z", finishedAt=f"2026-01-01T{index+1:02}:11:00Z")
                path = directory / f"{index}.json"
                path.write_text(json.dumps(row))
                paths.append(path)
            output = directory / "result.json"
            args = ["--freeze", str(directory), "--output", str(output), "--candidate-revision", REVISION,
                    "--archive", str(archive), "--sha256", scale.digest(archive)]
            self.assertEqual(report.main(args + list(map(str, paths))), 0)
            result = scale.read_manifest(output)
            self.assertEqual(result["status"], "PASS")
            self.assertEqual(result["archiveSHA256"], scale.digest(archive))
            self.assertEqual(result["forkModules"], package["engine"]["modules"])
            # A different valid ZIP can contain identical broker bytes for a different build target.
            wrong, _ = self.package("darwin/arm64")
            rejected = directory / "rejected.json"
            args = ["--freeze", str(directory), "--output", str(rejected), "--candidate-revision", REVISION,
                    "--archive", str(wrong), "--sha256", scale.digest(wrong)]
            self.assertEqual(report.main(args + list(map(str, paths))), 3)
            self.assertIn("clean candidate", scale.read_manifest(rejected)["reason"])
            self.assertEqual(len(result["observations"]), 10)
            self.assertEqual(len(result["gates"]), 10)
            self.assertEqual(result["cacheState"], CACHES)
            self.assertEqual(result["tools"]["goToolSHA256"], GO_TOOLS)
            self.assertEqual(result["observations"][0]["attachments"][9]["firstCorrectMs"], 67)
            self.assertEqual(result["observations"][0]["topologyAfterAttach"]["backendProcesses"], 0)
            native, engine = result["observations"][:2]
            self.assertNotIn("engineWorkDelta", native)
            self.assertNotIn("engineSetupWorkDelta", native)
            self.assertEqual(engine["topologyAfterAttach"]["work"]["SharedBinds"], 0)
            self.assertEqual(engine["engineSetupWorkDelta"], dict.fromkeys(mix.steady_admission.COUNTERS, 10))
            self.assertEqual(native["nativeBackendAfter"], templates[mix.NATIVE]["nativeBackendAfter"])
            self.assertNotIn("nativeBackendAfter", engine)
            self.assertEqual(native["topologyAfter"]["editorSessions"], 10)
            self.assertEqual(engine["topologyBefore"]["work"]["RetainedBytes"], 10)
            self.assertEqual(engine["topologyAfter"]["work"]["RetainedBytes"], 4)
            self.assertEqual(engine["engineWorkDelta"]["SharedBinds"], 17)
            self.assertEqual(engine["engineWorkDelta"]["SyntaxChecks"], 2)
            self.assertEqual(set(engine["engineWorkDelta"]), set(mix.steady_admission.COUNTERS))
            self.assertEqual(engine["mix"], templates[mix.ENGINE]["mix"])
            self.assertNotIn("ledger", engine)
            self.assertEqual(result["gates"]["steadyMemoryBytes"]["medianRatio"], .70)
            self.assertEqual(result["gates"]["completion.p95Ms"]["maxEngine"], 300)
            self.assertEqual(len(result["gates"]["batch.p50Ms"]["pairs"]), 5)
            with self.assertRaisesRegex(ValueError, "five full pairs"):
                report.compare(directory, paths[:-1], REVISION)
            with self.assertRaisesRegex(ValueError, "out of order"):
                report.compare(directory, [paths[0], paths[1], paths[1], *paths[3:]], REVISION)

    def test_paired_catalogs_follow_the_embedded_version(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            frozen, digest = prepare(directory)
            tools = report.read_freeze(directory)[1]["tools"]
            root = "github.com/go-extras/golang-tools"
            native, engine = newer_pair(frozen, digest)
            fork, catalog = engine["forkModules"], engine["hybridCatalog"]
            paths = [directory / f"{index}.json" for index in range(10)]
            for index, row in enumerate((engine, native, native, engine) * 2 + (engine, native)):
                scale.dump(paths[index], dict(row, startedAt=f"2026-01-01T{index+1:02}:00:00Z",
                                              finishedAt=f"2026-01-01T{index+1:02}:11:00Z"))
            result = report.compare(directory, paths, REVISION)
            self.assertEqual(result["status"], "PASS")
            self.assertEqual(result["hybridCatalogs"], {mix.NATIVE: native["hybridCatalog"], mix.ENGINE: catalog})
            for row, wrong in ((native, catalog), (engine, native["hybridCatalog"])):
                with self.assertRaisesRegex(ValueError, "hybrid catalog"):
                    report.check_identity(dict(row, hybridCatalog=wrong), REVISION, tools)
            for change in (dict(readOnlyHint=1), dict(readOnlyHint=False), dict(schemaSHA256="1" * 64),
                           dict(annotationsSHA256=steady_mix.digest({"readOnlyHint": True}))):
                bad = dict(catalog, go_search=dict(catalog["go_search"], **change))
                with self.subTest(change=change), self.assertRaisesRegex(ValueError, "catalog"):
                    report.check_identity(dict(engine, hybridCatalog=bad), REVISION, tools)
            for modules in (None, [], {}, {root + "/gopls": 25}):
                with self.subTest(modules=modules), self.assertRaisesRegex(mix.Blocked, "fork tags"):
                    report.check_identity(dict(engine, forkModules=modules), REVISION, tools)
            for tag in ("v0.51.1-goplsd.1", "v0.53.1-goplsd.2"):
                with self.assertRaisesRegex(ValueError, "fork tags"):
                    report.check_identity(dict(engine, forkModules={**fork, root: tag}), REVISION, tools)

            # Navigation is provided by the same broker in both arms. Even
            # consistent drift in every native attachment must block the pair.
            for path in paths:
                row = scale.read_manifest(path)
                if row["arm"] == mix.NATIVE:
                    row["hybridCatalog"][mix.BATCH_TOOL]["schemaSHA256"] = "1" * 64
                    for sample in row["attachments"]:
                        sample["catalogSHA256"] = steady_mix.digest(row["hybridCatalog"])
                    scale.dump(path, row)
            with self.assertRaisesRegex(ValueError, "catalog"):
                report.compare(directory, paths, REVISION)

    def test_lost_clients_and_engine_counter_resets_block_the_comparison(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            frozen, digest = prepare(directory)
            engine = observation(mix.ENGINE, frozen, digest, 0)
            native = observation(mix.NATIVE, frozen, digest, 0)
            paths = [directory / f"{index}.json" for index in range(10)]
            for index, row in enumerate((native, engine, engine, native) * 2 + (native, engine)):
                scale.dump(paths[index], dict(row, startedAt=f"2026-01-01T{index+1:02}:00:00Z",
                                              finishedAt=f"2026-01-01T{index+1:02}:11:00Z"))
            # A counter can reset between the MCP and editor snapshots even
            # when the mix ends above both earlier readings.
            first_engine = scale.read_manifest(paths[1])
            for stage in ("topologyAfterAttach", "topologyBefore", "topologyAfter"):
                # The last pair must get the same scrutiny as the first.
                last = scale.read_manifest(paths[-1])
                scale.dump(paths[-1], dict(last, **{stage: dict(last[stage], brokerSHA256="e" * 64)}))
                with self.subTest(stage=stage), self.assertRaisesRegex(ValueError, "running broker digest"):
                    report.compare(directory, paths, REVISION)
                scale.dump(paths[-1], last)
            after_attach = first_engine["topologyAfterAttach"]
            disguised = dict(first_engine, attachCell={}, topologyAfter={})
            self.assertFalse(mix.matching_engine_build(disguised))
            reset = dict(after_attach, work=dict(after_attach["work"], SharedBinds=12))
            scale.dump(paths[1], dict(first_engine, topologyAfterAttach=reset))
            with self.assertRaisesRegex(ValueError, "counters reset"):
                report.compare(directory, paths, REVISION)
            scale.dump(paths[1], first_engine)
            work = engine["topologyAfter"]["work"]
            for row, update in [(engine, dict(work=None)), (engine, dict(work=dict(work, Parses=9))),
                                (engine, dict(work=dict(work, RetainedBytes=-1))),
                                (engine, dict(work=dict(work, SyntaxChecks=True))),
                                (engine, dict(sessions={"editors": 9})), (native, dict(nativeSessions=9)),
                                (native, dict(indexedContexts=9)), (engine, dict(indexedClients=9)),
                                (native, dict(editorSessions=9))]:
                with self.subTest(update=update):
                    path = paths[int(row["arm"] == mix.ENGINE)]
                    original = scale.read_manifest(path)
                    scale.dump(path, dict(original, topologyAfter=dict(row["topologyAfter"], **update)))
                    try:
                        with self.assertRaisesRegex(ValueError, "engine work|counters|clients|editor"):
                            report.compare(directory, paths, REVISION)
                    finally:
                        scale.dump(path, original)

    def test_attach_pairs_use_separate_budgets_for_each_position(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            frozen, digest = prepare(directory)
            paths = [directory / f"{index}.json" for index in range(10)]
            edits = scale.read_manifest(directory / "expectations.json")["divergedChanges"]
            templates = {arm: observation(arm, frozen, digest, 0) for arm in mix.ARMS}
            for data in templates.values():
                for key in ("ledger", "mix", "mixWallMs", "mixCPUSeconds", "loadAtMix", "loadAfterMix",
                            "steadyMemoryBytes", "topologyBefore", "topologyAfter"):
                    del data[key]
                data["sampledResources"].pop("memorySamplesBytes")
            for count in (1, 5, 10):
                for state in ("identical", "diverged"):
                    for build in ("warm", "cold"):
                        cell = dict(worktrees=count, worktreeState=state, buildCache=build)
                        changes = edits[:count] if state == "diverged" else [{}] * count
                        for i, arm in enumerate((mix.ARMS + mix.ARMS[::-1]) * 2 + mix.ARMS):
                            data = templates[arm]
                            row = dict(data, attachCell=cell, changes=changes, attachCPUSeconds=5,
                                       startedAt=f"2026-01-01T{i+1:02}:00:00Z", finishedAt=f"2026-01-01T{i+1:02}:01:00Z",
                                       cacheState=mix.expected_caches(CACHES, build == "cold"),
                                       loadAfterAttach=[3, 2, 1], attachments=data["attachments"][:count],
                                       topologyAfterAttach=dict(data["topologyAfterAttach"], indexedContexts=count,
                                                                indexedClients=count))
                            scale.dump(paths[i], row)
                        with self.subTest(cell=cell):
                            result = report.compare(directory, paths, REVISION, attach=(count, state, build))
                            self.assertEqual(result["status"], "PASS")
                            self.assertEqual(result["attachCell"], cell)
                            self.assertEqual(len(result["gates"]), count)
                            self.assertEqual(len(result["observations"]), 10)
                            engine = result["observations"][1]
                            self.assertEqual(engine["topologyAfterAttach"]["work"]["SyntaxChecks"], 0)
                            self.assertNotIn("engineSetupWorkDelta", engine)
            # Last cell is 10 diverged cold. A slow tenth client fails the cell
            # even though all nine earlier clients meet the latency budget.
            for path in paths:
                row = scale.read_manifest(path)
                if row["arm"] == mix.ENGINE:
                    row["attachments"][-1].update(initializeMs=30, firstCorrectMs=77)
                    scale.dump(path, row)
            output = directory / "result.json"
            args = ["--freeze", str(directory), "--output", str(output), "--candidate-revision", REVISION,
                    "--attach", "10", "diverged", "cold", *map(str, paths)]
            self.assertEqual(report.main(args), 1)
            result = scale.read_manifest(output)
            self.assertIsNone(result["archiveSHA256"])
            self.assertEqual(result["gates"]["worktree01.firstCorrectMs"]["status"], "PASS")
            self.assertEqual(result["gates"]["worktree10.firstCorrectMs"]["status"], "FAIL")

            for selector in ((5, "diverged", "cold"), (10, "identical", "cold"), (10, "diverged", "warm"), None):
                with self.subTest(selector=selector), self.assertRaises(ValueError):
                    report.compare(directory, paths, REVISION, attach=selector)
            for path in paths:
                row = scale.read_manifest(path)
                row["changes"][-1][mix.oracle.DIVERGED_NEW_FILE] = "f" * 64
                scale.dump(path, row)
            with self.assertRaisesRegex(ValueError, "unmatched oracle"):
                report.compare(directory, paths, REVISION, attach=(10, "diverged", "cold"))

    def test_attachment_checks_clients_changes_and_process_resources(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            frozen, digest = prepare(directory)
            row = observation(mix.ENGINE, frozen, digest, 0)
            del row["mix"]
            cell = dict(worktrees=10, worktreeState="diverged", buildCache="cold")
            edits = scale.read_manifest(directory / "expectations.json")["divergedChanges"]
            row.update(attachCell=cell, attachCPUSeconds=1, loadAfterAttach=[1, 2, 3], changes=edits)
            report.check_attach_cell(row, "ptah", cell)
            for update in (dict(attachCPUSeconds=None), dict(loadAfterAttach=[]), dict(mix={}),
                           dict(changes=edits[:9]), dict(changes=edits[:1] * 10),
                           dict(topologyAfterAttach=dict(row["topologyAfterAttach"], indexedClients=9)),
                           dict(topologyAfterAttach=dict(row["topologyAfterAttach"], work={})),
                           dict(attachments=row["attachments"][:-1]),
                           dict(sampledResources=dict(row["sampledResources"], validDiskSamples=0)),
                           dict(sampledResources=dict(row["sampledResources"], maxSampledBackends=1))):
                with self.subTest(key=next(iter(update))), self.assertRaises(ValueError):
                    report.check_attach_cell(dict(row, **update), "ptah", cell)


    def test_recovery_requires_the_correct_process_transition_and_a_verified_answer_per_root(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            frozen, digest = prepare(directory)
            expected = scale.read_manifest(directory / "expectations.json")
            answer = steady_mix.digest(expected["navigation"]["0:definition"]["spans"])
            samples = [dict(worktree=i, outcome="correct", answerSHA256=answer, launchedAtMs=100+i*200,
                            initializeMs=120, definitionMs=20, firstCorrectMs=240+i*200) for i in range(10)]
            paths = [directory / f"{index}.json" for index in range(10)]
            templates = {arm: observation(arm, frozen, digest, 0) for arm in mix.ARMS}
            for data in templates.values():
                for key in ("ledger", "mix", "mixWallMs", "mixCPUSeconds", "loadAtMix", "loadAfterMix",
                            "steadyMemoryBytes", "topologyBefore", "topologyAfter"):
                    del data[key]
                data["sampledResources"].pop("memorySamplesBytes")
            for fault in ("restart", "engine-kill"):
                for i, arm in enumerate((mix.ARMS + mix.ARMS[::-1]) * 2 + mix.ARMS):
                    topology = (dict(nativeBackends=1, nativeSessions=10, backendProcesses=1) if arm == mix.NATIVE else
                                dict(engine="embedded", sessions={"editors": 10}, backendProcesses=0, brokerSHA256="f" * 64,
                                     work=dict.fromkeys(templates[arm]["topologyAfterAttach"]["work"], 10)))
                    recovered = topology if arm == mix.NATIVE else dict(topology, work=dict(topology["work"], Loads=1))
                    row = dict(templates[arm], fault=fault, recoveryCPUSeconds=5,
                               startedAt=f"2026-01-01T{i+1:02}:00:00Z", finishedAt=f"2026-01-01T{i+1:02}:01:00Z",
                               brokerRestarted=arm == mix.ENGINE or fault == "restart", registrationPreserved=True,
                               loadBeforeFault=[3, 2, 1], loadAfterRecovery=[2, 1, 1], topologyBeforeFault=topology,
                               topologyAfterRecovery=recovered, warmDefinitions=samples, recoveredDefinitions=samples)
                    scale.dump(paths[i], row)
                result = report.compare(directory, paths, REVISION, recover=fault)
                self.assertEqual(result["status"], "PASS")
                self.assertEqual(result["scope"], "editor recovery")
                engine = result["observations"][1]
                self.assertEqual(engine["engineSetupWorkDelta"]["Loads"], 10)
                self.assertEqual(engine["topologyAfterRecovery"]["work"]["Loads"], 1)
                run = scale.read_manifest(paths[1])
                self.assertTrue(mix.matching_engine_build(run, recovery=True))
                for phase in ("topologyBeforeFault", "topologyAfterRecovery"):
                    wrong = dict(run[phase], brokerSHA256="d" * 64)
                    self.assertFalse(mix.matching_engine_build(dict(run, **{phase: wrong}), recovery=True))
                self.assertNotIn("engineWorkDelta", engine)
                self.assertEqual(result["gates"]["worktree10.firstCorrectMs"]["medianEngine"], 2040)
                for other in (None, "engine-kill" if fault == "restart" else "restart"):
                    with self.assertRaises(ValueError):
                        report.compare(directory, paths, REVISION, recover=other)
                for path in paths:
                    row = scale.read_manifest(path)
                    for key in ("warmDefinitions", "recoveredDefinitions"):
                        for change in (dict(worktree=2), dict(launchedAtMs=50, firstCorrectMs=190),
                                       dict(firstCorrectMs=1), dict(outcome="stale"), dict(answerSHA256="0"*64)):
                            invalid = [samples[0], dict(samples[1], **change), *samples[2:]]
                            with self.subTest(change=change), self.assertRaises(ValueError):
                                report.check_recovery(dict(row, **{key: invalid}), expected, fault, 10)
                    for update in (dict(brokerRestarted=not row["brokerRestarted"]), dict(warmDefinitions=samples[:-1]),
                                   dict(registrationPreserved=False), dict(recoveryCPUSeconds=None), dict(loadAfterRecovery=[]),
                                   dict(topologyAfterRecovery=dict(row["topologyAfterRecovery"], backendProcesses=2))):
                        with self.assertRaises(ValueError):
                            report.check_recovery(dict(row, **update), expected, fault, 10)
                    if row["arm"] == mix.ENGINE:
                        bad = dict(row["topologyAfterRecovery"], work=None)
                        with self.assertRaisesRegex(ValueError, "engine work"):
                            report.check_recovery(dict(row, topologyAfterRecovery=bad), expected, fault, 10)
                        for sample in row["recoveredDefinitions"]:
                            sample["launchedAtMs"] += 50
                            sample["firstCorrectMs"] += 50
                        scale.dump(path, row)
                result = report.compare(directory, paths, REVISION, recover=fault)
                self.assertEqual(result["status"], "FAIL")
                self.assertEqual(result["gates"]["worktree01.firstCorrectMs"]["status"], "FAIL")
                self.assertEqual(result["gates"]["worktree10.firstCorrectMs"]["status"], "PASS")

    def test_every_required_go_tool_must_be_frozen(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            prepare(directory)
            path = directory / "expectations.json"
            expected = scale.read_manifest(path)
            for tools in (None, {}, dict(GO_TOOLS, compile="bad"), dict(GO_TOOLS, cgo="0" * 64),
                          *({k: v for k, v in GO_TOOLS.items() if k != name} for name in GO_TOOLS)):
                with self.subTest(tools=tools), self.assertRaisesRegex(ValueError, "Go tool digests"):
                    scale.dump(path, dict(expected, tools=dict(expected["tools"], goToolSHA256=tools)))
                    report.read_freeze(directory)

    def test_a_blocked_arm_cannot_hide_a_later_failure(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            prepare(directory)
            paths = [directory / f"arm-{i}.json" for i in range(10)]
            for path in paths:
                scale.dump(path, {"status": "BLOCKED"})
            self.assertEqual(report.compare(directory, paths, REVISION)["status"], "BLOCKED")
            paths[1].unlink()
            paths[2].write_text("{}", encoding="utf-8")
            scale.dump(paths[-1], {"status": "FAIL"})
            result = report.compare(directory, paths, REVISION)
            self.assertEqual(result["status"], "FAIL")
            self.assertNotIn("gates", result)
            for item in result["problems"][1:3]:
                self.assertEqual(item["status"], "BLOCKED")
                self.assertNotIn("sha256", item)
            self.assertEqual(result["problems"][-1], {"run": 10, "status": "FAIL", "sha256": scale.digest(paths[-1])})
            self.assertEqual(len(result["problems"]), 10)

    def test_a_slow_baseline_fails_the_series_but_keeps_the_budgets(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            frozen, digest = prepare(directory)
            templates = {arm: observation(arm, frozen, digest, 0) for arm in mix.ARMS}
            paths = [directory / f"{index}.json" for index in range(10)]
            order = (mix.ARMS + mix.ARMS[::-1]) * 2 + mix.ARMS

            def record(changed):
                for index, arm in enumerate(order):
                    row = changed.get(index, templates[arm])
                    scale.dump(paths[index], dict(row, startedAt=f"2026-01-01T{index+1:02}:00:00Z",
                                                  finishedAt=f"2026-01-01T{index+1:02}:11:00Z"))

            native = slow(templates[mix.NATIVE], frozen, late=3, refused=2)
            self.assertEqual(native["status"], "FAIL")
            record({0: native, 4: native})
            result = report.compare(directory, paths, REVISION)
            self.assertEqual(result["status"], "FAIL")
            self.assertNotIn("gates", result)
            self.assertEqual([(item["run"], item["arm"]) for item in result["problems"]], [(1, mix.NATIVE), (5, mix.NATIVE)])
            self.assertEqual(result["problems"][0]["reasons"], native["mix"]["reasons"])
            comparison = result["slowBaseline"]
            self.assertEqual(comparison["status"], "PASS")
            self.assertEqual(len(comparison["observations"]), 10)
            self.assertEqual(comparison["gates"]["steadyMemoryBytes"]["medianRatio"], .70)
            self.assertEqual(comparison["observations"][0]["mix"]["lateCount"], 3)
            engine = slow(templates[mix.ENGINE], frozen)
            stopped = dict(native, reason="the workload stopped")
            wrong = slow(templates[mix.NATIVE], frozen, wrong=1)
            missing = dict(native, ledger=native["ledger"][1:])
            many = slow(templates[mix.NATIVE], frozen, refused=25)
            self.assertEqual(len(many["mix"]["failures"]), 20)
            record({0: many})
            self.assertEqual(report.compare(directory, paths, REVISION)["slowBaseline"]["status"], "PASS")
            hidden = copy.deepcopy(many)
            hidden["mix"]["failures"][0] = dict(hidden["mix"]["failures"][0], detail="not_ready")
            changed = dict(native, forkModules={})
            for name, rows in (("late engine", {1: engine}), ("late engine and baseline", {0: native, 1: engine}),
                               ("stopped baseline", {0: stopped}), ("wrong baseline answer", {0: wrong}),
                               ("incomplete ledger", {0: missing}), ("changed failure", {0: hidden}), ("different build", {0: native, 4: changed})):
                with self.subTest(name):
                    record(rows)
                    result = report.compare(directory, paths, REVISION)
                    self.assertEqual(result["status"], "FAIL")
                    self.assertNotIn("slowBaseline", result)
                    self.assertNotIn("gates", result)

    def test_incomplete_pass_cannot_hide_a_later_failure(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            prepare(directory)
            paths = [directory / f"arm-{i}.json" for i in range(10)]
            for path in paths:
                scale.dump(path, {"status": "PASS"})
            scale.dump(paths[-1], {"status": "FAIL"})
            output = directory / "result.json"
            args = ["--freeze", str(directory), "--candidate-revision", REVISION, *map(str, paths)]
            self.assertEqual(report.main([*args, "--output", str(output)]), 1)
            result = scale.read_manifest(output)
            self.assertEqual(result["status"], "FAIL")
            self.assertNotIn("gates", result)
            self.assertEqual(result["problems"][-1], {"run": 10, "status": "FAIL", "sha256": scale.digest(paths[-1])})
            self.assertEqual(result["problems"][0]["run"], 1)
            self.assertEqual(result["problems"][0]["status"], "BLOCKED")
            self.assertEqual(result["problems"][0]["sha256"], scale.digest(paths[0]))
            self.assertIn("unmatched oracle", result["problems"][0]["reason"])
            scale.dump(paths[-1], {"status": "PASS"})
            blocked = directory / "blocked.json"
            self.assertEqual(report.main([*args, "--output", str(blocked)]), 3)
            self.assertIn("unmatched oracle", scale.read_manifest(blocked)["reason"])

    def test_pinned_workloads_require_both_frozen_cache_digests(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            prepare(directory)
            path = directory / "expectations.json"
            expected = scale.read_manifest(path)
            for key in ("goBuildSHA256", "goModuleSHA256"):
                for digest in (None, "invalid", mix.acceptance_guard.manifest_digest({})):
                    with self.subTest(key=key, digest=digest), self.assertRaisesRegex(ValueError, "frozen cache"):
                        scale.dump(path, dict(expected, cacheState=dict(CACHES, **{key: digest})))
                        report.read_freeze(directory)

    def test_comparison_rejects_mismatched_cells_and_inconsistent_ledgers(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            frozen, digest = prepare(directory)
            row = observation(mix.ENGINE, frozen, digest, 0)
            native = observation(mix.NATIVE, frozen, digest, 1)
            binding = report.read_freeze(directory)
            with patch.object(report, "read_freeze", return_value=binding), patch.object(scale, "digest", return_value="hash"):
                def compare_two(first, second):
                    rows = [dict(first), dict(second)] + [{"status": "PASS"}] * 8
                    with patch.object(scale, "read_manifest", side_effect=rows):
                        report.compare(directory, [None] * 10, REVISION)
                for key, value in (("cacheState", {}), ("host", {}), ("brokerSHA256", "9" * 64),
                                   ("expectationsSHA256", "c" * 64), ("loadBefore", [3, 1, 1]),
                                   ("hybridCatalog", {**native["hybridCatalog"], "go_search": {}})):
                    with self.subTest(key=key), self.assertRaises(ValueError):
                        compare_two(row, dict(native, **{key: value}))
                proof = native["nativeBackendAfter"]
                for change in (None, {}, dict(proof, backendExecutableSHA256="0" * 64),
                               dict(proof, backendManifestSHA256="0" * 64)):
                    with self.subTest(change=change), self.assertRaisesRegex(ValueError, "private backend"):
                        compare_two(row, dict(native, nativeBackendAfter=change))
                with self.assertRaisesRegex(ValueError, "private backend"):
                    compare_two(dict(row, nativeBackendAfter=proof), native)
                changed = dict(GO_TOOLS, compile="9" * 64)
                for update in (dict(goToolSHA256=changed), dict(goToolAfterSHA256=changed),
                               dict(goToolSHA256=changed, goToolAfterSHA256=changed), dict(goToolAfterSHA256=None)):
                    with self.subTest(update=update), self.assertRaisesRegex(ValueError, "Go tools"):
                        compare_two(dict(row, **update), dict(native, **update))
                for key in ("goBuildSHA256", "goModuleSHA256"):
                    drift = dict(CACHES, **{key: "9" * 64})
                    updates = dict(cacheState=drift, goModuleAfterSHA256=drift["goModuleSHA256"])
                    with self.subTest(key=key), self.assertRaisesRegex(ValueError, "cache"):
                        compare_two(dict(row, **updates), dict(native, **updates))
                for digest in (None, "9" * 64):
                    with self.subTest(after=digest), self.assertRaisesRegex(ValueError, "module cache after"):
                        compare_two(row, dict(native, goModuleAfterSHA256=digest))
                with self.assertRaisesRegex(ValueError, "alternating"):
                    compare_two(row, row)
            bad_catalog = dict(row["hybridCatalog"], go_search={})
            with self.assertRaisesRegex(ValueError, "hybrid catalog"):
                report.check_identity(dict(row, hybridCatalog=bad_catalog), REVISION, binding[1]["tools"])
            for change in (dict(firstCorrectMs=45), dict(catalogMs=-2, firstCorrectMs=63), dict(catalogSHA256="0" * 64),
                           dict(worktree=1), dict(routes=["native-gopls", "shared-index"]), dict(routes=[])):
                attachments = [dict(row["attachments"][0], **change), *row["attachments"][1:]]
                with self.subTest(change=change), self.assertRaisesRegex(ValueError, "attach"):
                    report.check_resources(dict(row, attachments=attachments))
            fallback = [dict(row["attachments"][0], routes=["shared-index", "goplsd-engine"]), *row["attachments"][1:]]
            with self.assertRaisesRegex(ValueError, "engine or editor at attach"):
                report.check_resources(dict(row, attachments=fallback))
            report.check_resources(dict(row, attachments=fallback,
                                        topologyAfterAttach=dict(row["topologyAfterAttach"], embeddedOpens=1)))
            for sample, changes in (
                (row, [dict(embeddedEditors=1), dict(engine="native"), dict(embeddedOpens=False),
                       dict(backendProcesses=1), dict(indexedContexts=9), dict(editorSessions=1)]),
                (native, [dict(nativeSessions=1), dict(nativeBackends=1), dict(indexedClients=9),
                          dict(nativeBackends=2, backendProcesses=2)]),
            ):
                with self.assertRaisesRegex(ValueError, "attach"):
                    report.check_resources(dict(sample, topologyAfterAttach=None))
                for change in changes:
                    with self.subTest(change=change), self.assertRaisesRegex(ValueError, "attach"):
                        report.check_resources(dict(sample, topologyAfterAttach=dict(sample["topologyAfterAttach"], **change)))
            with self.assertRaisesRegex(ValueError, "memory series"):
                report.check_resources(dict(row, steadyMemoryBytes=1000))
            with self.assertRaisesRegex(ValueError, "backend observation"):
                report.check_resources(dict(row, sampledResources=dict(row["sampledResources"], maxSampledBackends=1)))
            with self.assertRaisesRegex(ValueError, "duplicate"):
                report.check_ledger(dict(row, ledger=[row["ledger"][0]] * 2), frozen)
            with self.assertRaisesRegex(ValueError, "ledger differs"):
                report.check_ledger(dict(row, ledger=row["ledger"][1:]), frozen)
            window = next(item for item in row["ledger"] if item["kind"].endswith("-window"))
            with patch.dict(window, routes=["native-gopls"] * 10), self.assertRaisesRegex(ValueError, "route"):
                report.check_ledger(row, frozen)
            window["samples"][0] = 1000
            window["peakInFlight"] = 1
            with self.assertRaisesRegex(ValueError, "ledger differs"):
                report.check_ledger(row, frozen)
