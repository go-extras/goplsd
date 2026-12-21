"""Regressions for the mixed-project soak driver."""

import copy
import json
import math
import os
from pathlib import Path
import shutil
import signal
import subprocess
import tempfile
import threading
import time
from types import SimpleNamespace
from unittest import mock
import unittest

import acceptance_soak as soak
import oracle_test_scope


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class PackagedSoakTests(unittest.TestCase):
    def test_soak_samples_the_broker_in_both_store_modes(self):
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"]).resolve(strict=True)
        backend = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory).resolve()
            args = SimpleNamespace(engine=True, archive=archive, sha256=soak.scale.digest(archive), go=os.environ.get("GO", "go"),
                                   oracle_backend=backend, oracle_backend_manifest=Path(str(backend) + ".manifest.json"),
                                   idle_ttl=300, timeout=30)
            result = {}
            soak.restart.bind_candidate(args, work, result)
            for store in ("default", "memory"):
                with self.subTest(store=store), soak.restart.owned_runtime() as runtime:
                    args.store, args.log_dir = store, work / store
                    args.log_dir.mkdir()
                    run = soak.Soak(args, work, result)
                    run.runtime, run.env, run.store_files = runtime, run.service_env(), None
                    with soak.churn.ProductTree(args.backend) as run.tree, run.service() as proc:
                        self.assertEqual("--no-artifact-store" in proc.args, store == "memory")
                        self.assertNotIn("--backend", proc.args)
                        self.assertNotIn("--max-backends", proc.args)
                        row = run.sample(0)
                        self.assertEqual(row["engineCheck"], {"engine": "embedded", "backendProcesses": [],
                                                              "candidateSHA256": result["candidateSHA256"]})
                        self.assertEqual(row["backends"], 0)
                        self.assertNotIn("missingEngineSample", result)
                    self.assertEqual(result["brokerExit"], 0)
                    self.assertFalse((runtime / "broker.sock").exists())


class PlanTests(unittest.TestCase):
    def test_the_schedule_is_frozen_and_respects_idle_windows(self):
        first, second = soak.plan(7200, 300), soak.plan(7200, 300)
        self.assertEqual(first, second)
        self.assertEqual(len(first), len(soak.AGENTS))
        downtime = 300 + soak.IDLE_MARGIN_SECONDS
        for index, events in enumerate(first):
            self.assertEqual(events, sorted(events))
            kinds = {kind for _, kind in events}
            if index == soak.EDITOR_AGENT:
                self.assertFalse(kinds & {"worktree", "idle"})
            for moment, kind in events:
                if kind != "idle":
                    continue
                inside = [other for other in events if moment < other[0] < moment + downtime]
                self.assertEqual(inside, [], f"agent {index} has events while detached")
        idle = sum(kind == "idle" for events in first for _, kind in events)
        self.assertGreater(idle, 0)

    def test_the_summary_binds_the_workload(self):
        schedule = soak.plan(7200, 300)
        summary = soak.plan_summary(schedule, 7200, 300, "default")
        self.assertEqual(summary, soak.plan_summary(schedule, 7200, 300, "default"))
        self.assertNotEqual(summary["workloadSHA256"],
                            soak.plan_summary(schedule, 7200, 300, "memory")["workloadSHA256"])
        self.assertNotEqual(summary["workloadSHA256"],
                            soak.plan_summary(soak.plan(7200, 240), 7200, 240, "default")["workloadSHA256"])
        self.assertEqual(sum(summary["eventCounts"].values()), summary["events"])
        self.assertIn("native:diagnostics", summary["eventCounts"])
        self.assertIn("indexed:batch", summary["eventCounts"])
        self.assertIn("hybrid:diagnostics", summary["eventCounts"])

    def test_the_limits_exceed_the_default_and_the_topology(self):
        limits = soak.derived_limits()
        self.assertGreater(limits["maxContexts"], 8)
        self.assertGreaterEqual(limits["maxContexts"],
                                limits["indexedContexts"] + limits["nativeConsumers"] + limits["replacedWorktrees"])
        self.assertEqual(limits["indexedContexts"], 9)
        self.assertEqual(limits["nativeConsumers"], 5)


class FixtureTests(unittest.TestCase):
    def test_marked_states_only_append(self):
        original = b"package p\n\nfunc A() {}\n\n"
        self.assertEqual(soak.state_bytes(original, "original", 4), original)
        kept = original.rstrip(b"\n")
        for state in ("comment", "api", "branch", "error"):
            marked = soak.state_bytes(original, state, 4)
            self.assertTrue(marked.startswith(kept + b"\n"), state)
        self.assertIn(b"func GoplsdSoakA4() {}", soak.state_bytes(original, "api", 4))
        self.assertIn(soak.UNDEFINED.encode(), soak.state_bytes(original, "error", 4))
        with self.assertRaises(ValueError):
            soak.state_bytes(original, "other", 4)

    def test_the_overlay_query_defines_in_another_file(self):
        queries = [{"id": "b", "file": "x.go"}, {"id": "a", "file": "y.go"}, {"id": "c", "file": "z.go"}]
        answers = {"a": {"definition": [["checkout", "y.go", 3, 5, 3, 6]]},
                   "b": {"definition": [["checkout", "lib/t.go", 9, 5, 9, 6]]},
                   "c": {"definition": [["checkout", "vendor/v.go", 1, 1, 1, 2]]}}
        self.assertEqual(soak.choose_files(answers, queries), ("lib/t.go", queries[0]))
        answers["b"]["definition"] = [["sdk", "fmt/print.go", 1, 1, 1, 2]]
        self.assertEqual(soak.choose_files(answers, queries), ("y.go", None))
        self.assertEqual(soak.choose_files({}, queries), (None, None))

    def test_an_overlay_shifts_only_its_file(self):
        expected = [["checkout", "a.go", 4, 5, 4, 8], ["checkout", "b.go", 2, 1, 2, 3]]
        self.assertEqual(soak.shifted(expected, "a.go"),
                         [["checkout", "a.go", 5, 5, 5, 8], ["checkout", "b.go", 2, 1, 2, 3]])

    def test_diagnostics_text_joins_content(self):
        result = {"content": [{"type": "text", "text": "1:2-1:3: [Error] "}, {"type": "text", "text": "undefined"}]}
        self.assertEqual(soak.diagnostics_text(result), "1:2-1:3: [Error] undefined")
        self.assertEqual(soak.diagnostics_text(None), "")

    def test_project_arguments(self):
        corpus, *paths = soak.project_argument("etcd=/p,/s.json,/o.json")
        self.assertEqual((corpus, paths), ("etcd", [Path("/p"), Path("/s.json"), Path("/o.json")]))
        for text in ("small=/p,/s,/o", "etcd=/p,/s"):
            with self.assertRaises(Exception):
                soak.project_argument(text)


REFERENCE_RESULT = {"startedAt": "2026-12-01T00:00:00+00:00", "plan": {"workloadSHA256": "w"},
                    "system": {"target": "linux/amd64", "filesystem": "ext4", "logicalCPUs": 16,
                               "memoryBytes": 64 << 30, "processor": "EPYC 9454P"},
                    "candidateSHA256": "c", "candidateVersion": "goplsd v0.2.0 (revision r)", "backendSHA256": "b",
                    "backendManifestSHA256": "m", "projects": {"etcd": {"revision": "e", "base": "e"}}}


def exited(pid, seconds=5):
    """Whether pid is gone or a zombie within seconds; a test container may not reap orphans."""
    deadline = time.monotonic() + seconds
    while True:
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return True
        state = subprocess.run(["ps", "-o", "stat=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
        if not state or state.startswith("Z"):
            return True
        if time.monotonic() > deadline:
            return False
        time.sleep(0.05)


def stop_pid(pid):
    try:
        os.kill(pid, signal.SIGKILL)
    except OSError:
        pass


def identity(store="default", metric="pssBytes", **changes):
    return soak.run_identity(dict(REFERENCE_RESULT, **changes), store, metric)


class ResourceTests(unittest.TestCase):
    def series(self, growth, processes=lambda t: 12):
        return [{"seconds": t, "memoryBytes": (1 << 30) + growth * t, "processes": processes(t), "indexSnapshots": 20}
                for t in range(0, 7200 + 900, 60)]

    def test_slopes_and_cycles(self):
        self.assertAlmostEqual(soak.slope_per_hour([(0, 0), (3600, 10), (7200, 20)]), 10)
        self.assertIsNone(soak.slope_per_hour([(0, 1)]))
        medians = soak.cycle_medians(self.series(0), "memoryBytes", cycles=4)
        self.assertEqual(len(medians), 3, "the warm-up and the partial cycle after the window are skipped")
        self.assertTrue(all(value == 1 << 30 for _, value in medians))
        self.assertEqual(len(soak.cycle_medians(self.series(0), "memoryBytes")), 4)

    def test_the_envelope_judges_only_its_own_workload(self):
        idle = [{"memoryBytes": 900 << 20, "processes": 3, "indexSnapshots": 0}] * 3
        flat = soak.observed_envelope(self.series(0), idle, 4)
        envelope = soak.envelope_from(flat, identity(), 1.25)
        self.assertGreater(envelope["metrics"]["memoryBytes"]["maxSlopePerHour"], 0)
        self.assertEqual(soak.resource_verdict(flat, envelope, identity())[0], "PASS")
        self.assertEqual(soak.resource_verdict(flat, None, identity())[0], "BLOCKED")
        self.assertEqual(soak.resource_verdict(flat, envelope, identity(plan={"workloadSHA256": "other"}))[0],
                         "BLOCKED")
        self.assertEqual(soak.resource_verdict(flat, envelope, identity(metric="physicalFootprintBytes"))[0],
                         "BLOCKED")
        # 180 MB an hour is growth; one more process in a later median is noise.
        growing = soak.observed_envelope(self.series(50_000), idle, 4)
        status, reason = soak.resource_verdict(growing, envelope, identity())
        self.assertEqual(status, "FAIL")
        self.assertIn("memoryBytes grows", reason)
        noisy = soak.observed_envelope(self.series(0, lambda t: 12 + (t >= 5400)), idle, 4)
        self.assertEqual(soak.resource_verdict(noisy, envelope, identity()), ("PASS", None))
        short = soak.observed_envelope(self.series(0)[:40], idle, 4)
        self.assertEqual(soak.resource_verdict(short, envelope, identity())[0], "BLOCKED")

    def judged(self):
        idle = [{"memoryBytes": 900 << 20, "processes": 3, "indexSnapshots": 0}] * 3
        flat = soak.observed_envelope(self.series(0), idle, 4)
        return flat, soak.envelope_from(flat, identity(), 1.25), idle

    def test_soak_envelope_digest_matches_the_limits_loaded(self):
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "limits.json"
            soak.scale.dump(path, {"limit": 1})
            loaded = soak.scale.digest(path)
            args = SimpleNamespace(project=[], broker=None, go=None, timeout=1, duration_seconds=7200,
                                   idle_ttl=300, store="default", steady_cycles=6, envelope=path, runtime_parent=work)
            run = soak.Soak(args, Path(work), {})
            run.projects["ptah-current"] = mock.Mock(overlay=True)
            parse = soak.scale.parse_manifest

            def update_limits(data, name):
                result = parse(data, name)
                if name == path.name:
                    soak.scale.dump(path, {"limit": 2})
                return result

            with (mock.patch.object(soak.scale, "parse_manifest", update_limits),
                  mock.patch.object(soak.scale, "run", return_value="version"),
                  mock.patch.object(soak.runtime_info, "observed_system", return_value={}),
                  mock.patch.object(soak, "plan_summary", return_value={}),
                  mock.patch.object(tempfile, "TemporaryDirectory", side_effect=RuntimeError("stop before launch")),
                  self.assertRaisesRegex(RuntimeError, "stop before launch")):
                run.run()
            self.assertNotEqual(soak.scale.digest(path), loaded)
            self.assertEqual(run.envelope, {"limit": 1})
            self.assertEqual(run.result["envelopeSHA256"], loaded)

    def test_a_malformed_envelope_or_an_incomplete_run_is_blocked(self):
        flat, envelope, idle = self.judged()
        self.assertEqual(soak.resource_verdict(flat, envelope, identity())[0], "PASS")
        # The reviewer's reproduction: matched identities, no limits, no samples.
        self.assertEqual(soak.resource_verdict({}, dict(envelope, metrics={}), identity())[0], "BLOCKED")
        limits = envelope["metrics"]
        malformed = {
            "no metrics": {"metrics": {}},
            "a missing metric": {"metrics": {key: limits[key] for key in ("memoryBytes", "processes")}},
            "an extra metric": {"metrics": dict(limits, goroutines=limits["processes"])},
            "a NaN limit": {"metrics": dict(limits, memoryBytes=dict(limits["memoryBytes"], maxPlateau=math.nan))},
            "an infinite limit": {"metrics": dict(limits,
                                                  processes=dict(limits["processes"], maxSlopePerHour=math.inf))},
            "a negative limit": {"metrics": dict(limits, indexSnapshots=dict(limits["indexSnapshots"], maxIdle=-1))},
            "a missing limit": {"metrics": dict(limits, processes={"maxSlopePerHour": 1, "maxPlateau": 1})},
            "a boolean limit": {"metrics": dict(limits, processes=dict(limits["processes"], maxPlateau=True))},
            "no metrics object": {"metrics": None},
        }
        for name, change in malformed.items():
            with self.subTest(name):
                status, reason = soak.resource_verdict(flat, dict(envelope, **change), identity())
                self.assertEqual(status, "BLOCKED", reason)
        self.assertEqual(soak.resource_verdict(flat, [envelope], identity())[0], "BLOCKED")
        unnamed = dict(envelope, reference=dict(envelope["reference"], memoryMetric=None))
        self.assertEqual(soak.resource_verdict(flat, unnamed, identity(metric=None))[0], "BLOCKED")
        nan_plateau = copy.deepcopy(flat)
        nan_plateau["memoryBytes"]["plateau"] = math.nan
        missing = {key: row for key, row in flat.items() if key != "indexSnapshots"}
        incomplete = {"no samples": soak.observed_envelope([], [], 4),
                      "no idle samples": soak.observed_envelope(self.series(0), [], 4),
                      "a NaN plateau": nan_plateau, "a missing series": missing, "no series": None}
        for name, observed in incomplete.items():
            with self.subTest(name):
                status, reason = soak.resource_verdict(observed, envelope, identity())
                self.assertEqual(status, "BLOCKED", reason)

    def test_an_envelope_is_never_frozen_from_missing_or_invalid_values(self):
        flat, _, idle = self.judged()
        nan_slope, negative = copy.deepcopy(flat), copy.deepcopy(flat)
        nan_slope["processes"]["slopePerHour"] = math.nan
        negative["memoryBytes"]["plateau"] = -1
        cases = {"no samples": soak.observed_envelope([], [], 4),
                 "no idle samples": soak.observed_envelope(self.series(0), [], 4),
                 "two cycles": soak.observed_envelope(self.series(0), idle, 3),
                 "a NaN slope": nan_slope, "a negative plateau": negative,
                 "a missing series": {key: row for key, row in flat.items() if key != "processes"}}
        for name, observed in cases.items():
            with self.subTest(name), self.assertRaises(soak.Blocked):
                soak.envelope_from(observed, identity(), 1.25)
        for metric_kind in (None, ""):
            with self.subTest(metric_kind=metric_kind), self.assertRaises(soak.Blocked):
                soak.envelope_from(flat, identity(metric=metric_kind), 1.25)

    def test_the_envelope_is_bound_to_its_reference_run(self):
        flat, envelope, _ = self.judged()
        reference = envelope["reference"]
        self.assertEqual({key: reference[key] for key in ("startedAt", "store", "workloadSHA256", "memoryMetric",
                                                          "candidateSHA256", "candidateVersion", "backendSHA256",
                                                          "backendManifestSHA256", "revisions", "system")},
                         {"startedAt": REFERENCE_RESULT["startedAt"], "store": "default", "workloadSHA256": "w",
                          "memoryMetric": "pssBytes", "candidateSHA256": "c",
                          "candidateVersion": "goplsd v0.2.0 (revision r)", "backendSHA256": "b",
                          "backendManifestSHA256": "m", "revisions": {"etcd": "e"},
                          "system": REFERENCE_RESULT["system"]})
        system = REFERENCE_RESULT["system"]
        # A reboot that moves the reported memory by a few pages keeps the host class.
        rebooted = identity(system=dict(system, memoryBytes=(64 << 30) - (3 << 20)), startedAt="later")
        self.assertEqual(soak.resource_verdict(flat, envelope, rebooted), ("PASS", None))
        others = {"store mode": identity(store="memory"), "workload": identity(plan={"workloadSHA256": "v"}),
                  "memory metric": identity(metric="physicalFootprintBytes")}
        for field, value in (("target", "darwin/arm64"), ("processor", "Xeon"), ("logicalCPUs", 8),
                             ("filesystem", "xfs"), ("memoryBytes", 32 << 30)):
            others[field] = identity(system=dict(system, **{field: value}))
        for name, judged in others.items():
            with self.subTest(name):
                status, reason = soak.resource_verdict(flat, envelope, judged)
                self.assertEqual(status, "BLOCKED")
                self.assertIn("another", reason)
        unstated = {"no host facts": identity(system={"unavailable": "OSError: x"}),
                    "no workload": identity(plan={}), "no store mode": identity(store=None)}
        for name, judged in unstated.items():
            with self.subTest(name):
                self.assertEqual(soak.resource_verdict(flat, envelope, judged)[0], "BLOCKED")
                with self.assertRaises(soak.Blocked):
                    soak.envelope_from(flat, judged, 1.25)
        # An envelope that does not name its reference run judges nothing.
        legacy = {key: value for key, value in envelope.items() if key != "reference"}
        for name, frozen in {"no reference": legacy, "format 1": dict(envelope, format=1),
                             "no host class": dict(envelope, reference=dict(reference, hostClass=None))}.items():
            with self.subTest(name):
                self.assertEqual(soak.resource_verdict(flat, frozen, identity())[0], "BLOCKED")

    def test_engine_envelopes_require_the_same_package_and_oracle(self):
        flat, native, _ = self.judged()
        engine = identity(arm="shared-engine", candidateRevision="r", archiveSHA256="a", sdkSHA256="s")
        envelope = soak.envelope_from(flat, engine, 1.25)
        self.assertEqual(soak.resource_verdict(flat, envelope, engine), ("PASS", None))
        self.assertEqual(soak.resource_verdict(flat, native, engine)[0], "BLOCKED")
        self.assertEqual(soak.resource_verdict(flat, envelope, identity())[0], "BLOCKED")
        for key in ("arm", "archiveSHA256", "candidateRevision", "candidateSHA256", "backendSHA256",
                    "backendManifestSHA256", "sdkSHA256"):
            with self.subTest(field=key):
                other = dict(engine, **{key: "another"})
                self.assertEqual(soak.resource_verdict(flat, envelope, other)[0], "BLOCKED")
                missing = dict(engine, **{key: None})
                with self.assertRaises(soak.Blocked):
                    soak.envelope_from(flat, missing, 1.25)

    def test_invalid_engine_samples_never_freeze_a_reference(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            args = SimpleNamespace(engine=True, store="default", duration_seconds=7200, write_envelope=work / "frozen",
                                   envelope_margin=1.25, output=work / "result.json")
            result = dict(REFERENCE_RESULT, arm="shared-engine", candidateRevision="r", archiveSHA256="a", sdkSHA256="s")
            run = soak.Soak(args, work, result)
            run.samples = [dict(row, memoryMetric="pssBytes") for row in self.series(0)]
            run.idle_samples = self.judged()[2]
            run.envelope = run.store_files = None
            run.broker = SimpleNamespace(pid=42)
            run.tree = SimpleNamespace(memory=lambda: {"metric": "pssBytes", "bytes": 1, "raw": {}}, cpu_seconds=lambda: 1)
            result["candidateSHA256"] = "c" * 64
            identity = "embedded:github.com/go-extras/golang-tools/gopls@v0.24.0-goplsd.14:go1.27.5:sha256:" + "c" * 64
            run.status = lambda: {"backend": identity, "backendProcesses": {"engine": "embedded"}}
            run.descendants = lambda: {}
            run.sample(0)
            run.verdict()
            self.assertEqual(result["gates"]["engine"]["status"], "BLOCKED")
            self.assertFalse(args.write_envelope.exists())
            run.descendants = lambda: {42: "/bin/goplsd", 43: "/bin/gopls"}
            self.assertEqual(run.sample(1)["backends"], 1)
            run.ledger = soak.Ledger()
            run.verdict()
            self.assertEqual(result["gates"]["engine"]["status"], "FAIL")
            self.assertIn("gopls", result["gates"]["engine"]["reason"])
            del result["engineFailure"]
            run.descendants = lambda: {42: "/bin/goplsd"}
            identity = identity[:-1] + "a"
            run.sample(2)
            run.verdict()
            self.assertEqual(result["gates"]["engine"]["status"], "FAIL")
            self.assertIn("standalone archive", result["gates"]["engine"]["reason"])
            self.assertFalse(args.write_envelope.exists())

    def test_the_verdict_reports_the_reference_run(self):
        flat, envelope, idle = self.judged()
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            args = SimpleNamespace(store="default", duration_seconds=7200, write_envelope=None, envelope_margin=1.25,
                                   output=work / "result.json")
            run = soak.Soak(args, work, dict(REFERENCE_RESULT, startedAt="later"))
            run.samples = [dict(row, memoryMetric="pssBytes") for row in self.series(0)]
            run.idle_samples = idle
            run.envelope = envelope
            run.verdict()
            gate = run.result["gates"]["resources"]
            self.assertEqual((gate["status"], gate["reference"]), ("PASS", envelope["reference"]))
            # A malformed envelope file is a BLOCKED gate, not a lost verdict.
            run.envelope = [envelope]
            run.verdict()
            self.assertEqual(run.result["gates"]["resources"]["status"], "BLOCKED")

    def test_a_refused_envelope_keeps_the_other_gates(self):
        _, _, idle = self.judged()
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            target = work / "envelope.json"
            args = SimpleNamespace(store="default", duration_seconds=7200, write_envelope=target, envelope_margin=1.25,
                                   output=work / "result.json")
            # A reference run without samples cannot freeze an envelope, but its wrong answer still fails it.
            run = soak.Soak(args, work, dict(REFERENCE_RESULT))
            run.envelope = None
            run.ledger.fail("wrong", 1, "query", "differs from the oracle")
            run.verdict()
            gates = run.result["gates"]
            self.assertEqual((run.result["status"], gates["semantic"]["status"]), ("FAIL", "FAIL"))
            self.assertEqual(gates["resources"]["status"], "BLOCKED")
            self.assertIn("cannot freeze", gates["resources"]["reason"])
            self.assertFalse(target.exists())

    @staticmethod
    def complete_schedule():
        return {"agents": {str(i): {"planned": 2, "executed": 2} for i in range(len(soak.AGENTS))},
                "editor": {"planned": 1, "executed": 1}}

    def reference(self, root):
        _, _, idle = self.judged()
        args = SimpleNamespace(store="default", duration_seconds=7200, write_envelope=root / "envelope.json",
                               envelope_margin=1.25, output=root / "result.json", steady_cycles=6)
        complete = self.complete_schedule()
        samples = [dict(row, seconds=t, brokerBytes=50 << 20) for row, t in zip(idle, (481, 541, 601))]
        cycles = [{"cycle": n, "schedule": copy.deepcopy(complete), "settled": samples[-1],
                   "idleSamples": samples} for n in range(1, 7)]
        result = dict(REFERENCE_RESULT, idleSettled=samples[-1], steadyCycles=cycles, schedule=complete,
                      cleanup={"brokerExit": 0}, finalSequence=[{"status": "PASS"}])
        result["plan"] = dict(result["plan"], events=20, steadyEventsPerCycle=20)
        run = soak.Soak(args, root, result)
        run.samples = [dict(row, memoryMetric="pssBytes") for row in self.series(0)]
        run.idle_samples = samples
        run.envelope = None
        run.ledger.count("editor", "isolation", "ok")
        run.ledger.count("indexed", "idle", "evicted")
        return run

    def test_only_a_complete_reference_can_freeze(self):
        for gate, status, change in (
                ("semantic", "FAIL", lambda run: run.ledger.fail("wrong", 1, "query", "wrong definition")),
                ("coverage", "BLOCKED", lambda run: run.ledger.counts.clear()),
                ("steadyRetention", "BLOCKED", lambda run: run.result["steadyCycles"].pop()),
                ("shutdown", "FAIL", lambda run: run.result["cleanup"].update(aliveProcesses=[1234])),
                ("reactivation", "FAIL", lambda run: run.result.update(finalSequence=[])),
                ("schedule", "FAIL", lambda run: run.result["plan"].update(events=21)),
                ("schedule", "FAIL", lambda run: run.result["schedule"]["agents"].pop("5")),
                ("schedule", "FAIL", lambda run: run.result["steadyCycles"][0].pop("schedule")),
                ("schedule", "FAIL", lambda run: run.result["schedule"]["agents"]["5"].update(executed=1)),
                ("schedule", "FAIL", lambda run: run.result["steadyCycles"][1]["schedule"]["editor"].update(executed=0))):
            with self.subTest(gate=gate), tempfile.TemporaryDirectory() as directory:
                run = self.reference(Path(directory))
                change(run)
                run.verdict()
                self.assertEqual(run.result["status"], status)
                self.assertEqual(run.result["gates"][gate]["status"], status)
                self.assertFalse(run.args.write_envelope.exists())
                resources = run.result["gates"]["resources"]
                self.assertEqual(resources["status"], "BLOCKED")
                self.assertIn(gate, resources["reason"])

    def test_publication_preserves_the_original_limits_and_never_replaces_them(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            run = self.reference(root)
            run.verdict()
            resources = run.result["gates"]["resources"]
            self.assertEqual(run.result["status"], "BLOCKED")
            self.assertEqual(resources["reference"], identity())
            self.assertIn("froze an envelope", resources["reason"])
            target = run.args.write_envelope
            original = target.read_bytes()
            self.assertEqual(json.loads(original), self.judged()[1])
            # Another writer publishes after the preflight but before this run finishes.
            later = self.reference(root)
            later.args.envelope_margin = 1.5
            later.verdict()
            self.assertEqual(target.read_bytes(), original)
            resources = later.result["gates"]["resources"]
            self.assertEqual(resources["status"], "BLOCKED")
            self.assertIn("cannot publish", resources["reason"])
            self.assertNotIn("reference", resources)
            self.assertEqual(list(root.iterdir()), [target])

    def test_invalid_freeze_options_are_refused_before_starting(self):
        projects = [arg for name in soak.CORPORA for arg in ("--project", f"{name}=a,b,c")]
        for flag, value, reason in (("--write-envelope", "run.json", "distinct"),
                                    ("--write-envelope", "run.json.pending", "distinct"),
                                    ("--envelope-margin", "nan", "finite"),
                                    ("--envelope-margin", "inf", "finite"),
                                    ("--duration-seconds", "nan", "finite")):
            with self.subTest(value=value), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                if flag == "--write-envelope":
                    value = str(root / value)
                with mock.patch("sys.stderr") as stderr, self.assertRaises(SystemExit) as caught:
                    soak.main([*projects, "--output", str(root / "run.json"), "--log-dir", str(root / "log"),
                               "--store", "default", flag, value])
                self.assertEqual(caught.exception.code, 2)
                self.assertIn(reason, stderr.write.call_args.args[0])
                self.assertEqual(list(root.iterdir()), [])

    def test_broker_retention_compares_two_idle_states(self):
        self.assertEqual(soak.broker_bytes({"pssByRoleBytes": {"broker": 5, "broker-descendants": 900}}), 5)
        self.assertIsNone(soak.broker_bytes({"pssBytes": 905}))
        mib = 1 << 20
        baseline = {"brokerBytes": 100 * mib, "retainedIndexBytes": 0}
        self.assertEqual(soak.broker_retention(baseline, {"brokerBytes": 120 * mib})["status"], "PASS")
        self.assertEqual(soak.broker_retention(baseline, {"brokerBytes": 140 * mib})["status"], "FAIL")
        # Memory the index reports it retains is allowed on top.
        held = {"brokerBytes": 140 * mib, "retainedIndexBytes": 20 * mib}
        self.assertEqual(soak.broker_retention(baseline, held)["status"], "PASS")
        self.assertEqual(soak.broker_retention(baseline, {"brokerBytes": None})["status"], "BLOCKED")
        self.assertEqual(soak.broker_retention(None, {"brokerBytes": 1})["status"], "BLOCKED")

    def test_steady_retention_judges_each_cycle_against_the_window_idle(self):
        mib = 1 << 20
        window = {"brokerBytes": 240 * mib, "retainedIndexBytes": 0}
        flat = [{"brokerBytes": (240 + growth) * mib} for growth in (6, 9, 12)]
        gate = soak.steady_retention(window, flat, required=3)
        self.assertEqual(gate["status"], "PASS")
        # The protocol requires six cycles unless a caller asks for more.
        self.assertEqual(soak.steady_retention(window, flat)["requiredCycles"], 6)
        self.assertEqual(soak.steady_retention(window, flat)["status"], "BLOCKED")
        self.assertEqual([row["growthBytes"] for row in gate["cycles"]], [6 * mib, 9 * mib, 12 * mib])
        # Growth that accumulates across cycles fails once it passes the allowance.
        creeping = [{"brokerBytes": (240 + growth) * mib} for growth in (14, 26, 38)]
        gate = soak.steady_retention(window, creeping, required=3)
        self.assertEqual(gate["status"], "FAIL")
        self.assertEqual([row["status"] for row in gate["cycles"]], ["PASS", "PASS", "FAIL"])
        # Memory the index reports it retains is allowed on top, as for the window.
        held = [{"brokerBytes": 278 * mib, "retainedIndexBytes": 10 * mib}] * 3
        self.assertEqual(soak.steady_retention(window, held, required=3)["status"], "PASS")
        # Too few cycles, or an unmeasured idle, judge nothing.
        self.assertEqual(soak.steady_retention(window, flat[:2])["status"], "BLOCKED")
        self.assertEqual(soak.steady_retention(window, flat, required=0)["status"], "BLOCKED")
        self.assertEqual(soak.steady_retention(window, [*flat[:2], {"brokerBytes": None}])["status"], "BLOCKED")
        self.assertEqual(soak.steady_retention({"brokerBytes": None}, flat)["status"], "BLOCKED")
        # A failed cycle is a failure even if a later one was not reached or measured.
        self.assertEqual(soak.steady_retention(window, creeping[2:])["status"], "FAIL")
        gate = soak.steady_retention(window, [creeping[2], {"brokerBytes": None}])
        self.assertEqual((gate["status"], [row["status"] for row in gate["cycles"]]), ("FAIL", ["FAIL", "BLOCKED"]))
        gate = soak.steady_retention(window, [*flat[:2], {"brokerBytes": None}])
        self.assertEqual((gate["reason"], len(gate["cycles"])), ("the broker's own memory was not measured after cycles [3]", 3))

    def test_the_steady_cycles_are_part_of_the_workload(self):
        schedule = soak.plan(7200, 300)
        cycle = soak.plan(soak.CYCLE_SECONDS, 300)
        plain = soak.plan_summary(schedule, 7200, 300, "default")
        steady = soak.plan_summary(schedule, 7200, 300, "default", steady=(3, soak.CYCLE_SECONDS, cycle))
        fewer = soak.plan_summary(schedule, 7200, 300, "default", steady=(2, soak.CYCLE_SECONDS, cycle))
        self.assertEqual(len({plain["workloadSHA256"], steady["workloadSHA256"], fewer["workloadSHA256"]}), 3)
        self.assertEqual((steady["steadyCycles"], steady["steadyCycleSeconds"]), (3, soak.CYCLE_SECONDS))
        self.assertEqual(steady["steadyEventsPerCycle"], sum(len(events) for events in cycle))
        # Every cycle replays the same frozen plan.
        self.assertEqual(cycle, soak.plan(soak.CYCLE_SECONDS, 300))

    def test_an_idle_point_is_the_median_of_its_last_quiet_samples(self):
        mib = 1 << 20
        settled = {"brokerBytes": 270 * mib, "retainedIndexBytes": 0, "indexSnapshots": 0}
        samples = [{"seconds": 361, "brokerBytes": 300 * mib, "contexts": 1},
                   {"seconds": 421, "brokerBytes": 238 * mib, "retainedIndexBytes": 2 * mib},
                   {"seconds": 481, "brokerBytes": 240 * mib, "contexts": 0},
                   {"seconds": 541, "brokerBytes": 239 * mib, "editors": 0, "active": 0},
                   dict(settled, seconds=601)]
        point = soak.idle_point(settled, samples)
        # The final sample fell on periodic work; the median of the last three quiet samples ignores it.
        self.assertEqual((point["brokerBytes"], point["idleSampleSeconds"]), (240 * mib, [481, 541, 601]))
        self.assertEqual(point["retainedIndexBytes"], 0)
        self.assertEqual(point["indexSnapshots"], 0)
        # A sample that still holds a context is not quiet.
        point = soak.idle_point(settled, samples[:3])
        self.assertEqual((point["brokerBytes"], point["idleSampleSeconds"]), (None, [421, 481]))
        self.assertIsNone(soak.idle_point(None, samples))
        # An unattributed sample cannot count.
        point = soak.idle_point(settled, [*samples[1:4], dict(settled, brokerBytes=None)])
        self.assertEqual(point["idleSampleSeconds"], [421, 481, 541])

    def test_the_verdict_reports_cold_to_idle_and_judges_the_steady_cycles(self):
        mib = 1 << 20
        flat, envelope, idle = self.judged()
        settled = lambda broker, live: {"brokerBytes": broker * mib, "retainedIndexBytes": 0,
                                        "runtime": {"heapLiveBytes": live * mib, "goroutines": 12,
                                                    "metadataBytes": 90 * mib, "heapReleasedBytes": 0,
                                                    "totalBytes": broker * mib}}
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            args = SimpleNamespace(store="default", duration_seconds=7200, write_envelope=None, envelope_margin=1.25,
                                   output=work / "result.json", steady_cycles=6)
            result = dict(REFERENCE_RESULT, startedAt="later", idleBaseline={"settled": settled(185, 5)},
                          idleSettled=settled(238, 6), schedule=self.complete_schedule())
            complete = self.complete_schedule()
            result["plan"] = dict(result["plan"], events=20, steadyEventsPerCycle=20)
            # Each idle's final sample falls on periodic work 30 MiB above the rest; the
            # gate judges the median of the last three samples, so the run passes.
            quiet = lambda broker: [{"seconds": t, "brokerBytes": (broker + (30 if t == 601 else 0)) * mib}
                                    for t in (481, 541, 601)]
            result["steadyCycles"] = [{"cycle": n, "settled": settled(270 + n, 6), "idleSamples": quiet(240 + n),
                                       "peakBrokerBytes": 7000 * mib, "schedule": complete} for n in range(1, 7)]
            run = soak.Soak(args, work, result)
            run.samples = [dict(row, memoryMetric="pssBytes") for row in self.series(0)]
            run.idle_samples = [dict(row, **sample) for row, sample in zip(idle, quiet(238))]
            run.envelope = envelope
            run.window_ledger, run.ledger = run.ledger, soak.Ledger()
            run.verdict()
            gates = result["gates"]
            self.assertNotIn("brokerRetention", gates)
            self.assertEqual(gates["steadyRetention"]["status"], "PASS")
            self.assertEqual(gates["steadyRetention"]["baselineBytes"], 238 * mib)
            self.assertEqual([row["growthBytes"] for row in gates["steadyRetention"]["cycles"]],
                             [n * mib for n in range(3, 9)])
            self.assertEqual(gates["steadyRetention"]["cycles"][0]["idleSampleSeconds"], [481, 541, 601])
            self.assertEqual(gates["schedule"]["status"], "PASS")
            memory = result["brokerMemory"]
            # The warm-up to window growth is reported, not judged.
            self.assertEqual((memory["coldToIdle"]["growthBytes"], memory["coldToIdle"]["withinAllowance"]),
                             (53 * mib, False))
            self.assertNotIn("status", memory["coldToIdle"])
            self.assertEqual([row["point"] for row in memory["liveHeap"]],
                             ["warm-up idle", "window idle", *(f"cycle {n} idle" for n in range(1, 7))])
            self.assertEqual(memory["liveHeap"][1]["heapLiveBytes"], 6 * mib)
            self.assertEqual(memory["sampledPeakBrokerBytes"]["cycles"], [7000 * mib] * 6)
            self.assertEqual(gates["semantic"]["status"], "PASS")
            # Asking for fewer cycles does not lower the protocol's six.
            run.args.steady_cycles, cycles = 1, result["steadyCycles"]
            result["steadyCycles"] = cycles[:1]
            run.verdict()
            self.assertEqual((result["gates"]["steadyRetention"]["status"],
                              result["gates"]["steadyRetention"]["requiredCycles"]), ("BLOCKED", 6))
            run.args.steady_cycles, result["steadyCycles"] = 6, cycles
            # A wrong answer in a steady cycle fails the run like one in the window.
            run.ledger.fail("wrong", 2, "query", "differs from the oracle")
            run.verdict()
            self.assertEqual((result["gates"]["semantic"]["status"], result["gates"]["semantic"]["failures"]), ("FAIL", 1))
            # So does a cycle that dropped planned work.
            run.ledger = soak.Ledger()
            result["steadyCycles"][1]["schedule"] = {"agents": {"0": {"planned": 2, "executed": 1}},
                                                     "editor": {"planned": 1, "executed": 1}}
            run.verdict()
            self.assertEqual(result["gates"]["schedule"]["status"], "FAIL")
            self.assertIn("steady cycles [2]", result["gates"]["schedule"]["reason"])

    def test_memory_only_sample_tracks_recent_packages_separately(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            args = SimpleNamespace(engine=False, store="memory", output=work / "result.json", idle_ttl=300)
            run = soak.Soak(args, work, {})
            run.store_files = None
            run.tree = SimpleNamespace(memory=lambda: {"metric": "pssBytes", "bytes": 1, "raw": {}}, cpu_seconds=lambda: 1)
            run.descendants = lambda: {}
            index = {"artifactEntries": 9, "recentArtifacts": 9, "recentHits": 27}
            run.status = lambda: {"index": index}
            row = run.sample(0)
            self.assertEqual({key: row[key] for key in index}, index)
            self.assertEqual(row["retainedIndexBytes"], 0)
            self.assertFalse(run.ledger.failures)
            index.update(artifactEntries=0, recentArtifacts=0)
            settled = dict(run.sample(1), brokerBytes=1)
            gate = soak.broker_retention({"brokerBytes": 1}, settled)
            self.assertEqual(gate["indexAfterIdle"]["recentArtifacts"], 0)
            self.assertFalse(run.ledger.failures)
            index.update(recentArtifacts=1)
            run.sample(2)
            self.assertEqual(run.ledger.failures[0]["category"], "retention")
            index.clear()
            row = run.sample(3)
            self.assertIsNone(row["recentArtifacts"])
            self.assertIsNone(row["recentHits"])

    def test_the_sample_records_the_broker_runtime(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            args = SimpleNamespace(engine=False, store="memory", output=work / "result.json", idle_ttl=300)
            run = soak.Soak(args, work, {})
            run.store_files = None
            run.tree = SimpleNamespace(memory=lambda: {"metric": "pssBytes", "bytes": 1, "raw": {}}, cpu_seconds=lambda: 1)
            run.descendants = lambda: {}
            runtime = {"goroutines": 41, "heapLiveBytes": 7 << 20}
            run.status = lambda: {"runtime": runtime}
            row = run.sample(0)
            self.assertEqual((row["goroutines"], row["runtime"]), (41, runtime))
            run.status = lambda: {}
            self.assertEqual((run.sample(0)["goroutines"], run.sample(0)["runtime"]), (None, None))

    def test_the_idle_probe_records_its_output_beside_the_logs(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            args = SimpleNamespace(log_dir=work, idle_probe=["sh", "-c", "echo broker {pid}; exit 3"])
            run = soak.Soak(args, work, {})
            run.broker = SimpleNamespace(pid=4242)
            run.probe("window")
            self.assertEqual((work / "idle-probe-window.txt").read_text(), "broker 4242\n")
            self.assertEqual(run.result["idleProbes"][0]["returncode"], 3)
            # A probe is stopped with what it started, whether it outlives its
            # budget or exits and leaves a child behind. The soak runs on POSIX
            # hosts; Windows has no process groups to stop.
            if os.name == "posix":
                for label, script, code in (("cycle-1", "sleep 30 & echo $! > {child}; wait", "timeout"),
                                            ("cycle-2", "sleep 30 & echo $! > {child}; exit 5", 5)):
                    child_file = work / f"{label}.pid"
                    run.args.idle_probe = ["sh", "-c", script.format(child=child_file)]
                    with mock.patch.object(soak, "REQUEST_SECONDS", 0.5):
                        started = time.monotonic()
                        run.probe(label)
                    self.assertLess(time.monotonic() - started, 10)
                    self.assertEqual(run.result["idleProbes"][-1]["returncode"], code)
                    child = int(child_file.read_text())
                    self.addCleanup(stop_pid, child)
                    self.assertTrue(exited(child), f"{label}: the probe's child {child} still runs")
            # Without a probe nothing runs and nothing is recorded.
            run = soak.Soak(SimpleNamespace(log_dir=work), work, {})
            run.probe("cycle-2")
            self.assertNotIn("idleProbes", run.result)

    def test_a_failed_cycle_ends_the_cycles_and_keeps_the_window(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            args = SimpleNamespace(output=work / "result.json", steady_cycles=3)
            run = soak.Soak(args, work, {})
            window = run.ledger
            calls = []
            workers = [SimpleNamespace(detach=lambda: calls.append("detach"))]
            editor = SimpleNamespace(close=lambda: calls.append("close"))

            def ready(_workers, _editor):
                # Attach traffic counts in no ledger.
                run.ledger.count("indexed", "query", "ok", 5)
                raise TimeoutError("protocol response deadline")

            run.ready = ready
            run.steady(workers, editor, [], 60)
            self.assertIs(run.window_ledger, window)
            rows = run.result["steadyCycles"]
            self.assertEqual(len(rows), 1)
            self.assertIn("TimeoutError: protocol response deadline", rows[0]["problem"])
            self.assertEqual(calls, ["detach", "close"])
            report = run.ledger.report(None)
            self.assertEqual(report["counts"], {})
            self.assertEqual([row["category"] for row in report["failures"]], ["crash"])
            self.assertEqual(window.report(None)["failures"], [])

    def test_a_dead_broker_still_reaches_cleanup_and_the_verdict(self):
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            run = soak.Soak(SimpleNamespace(output=work / "result.json"), work, {})
            run.final_sequence = lambda _workers, _editor: [{"agent": 0, "status": "FAIL"}]

            def gone():
                raise ConnectionRefusedError("control socket refused")

            run.status = gone
            workers = [SimpleNamespace(index=0, detach=gone)]
            run.finish(workers, SimpleNamespace(close=lambda: None))
            self.assertIn("ConnectionRefusedError", run.result["beforeShutdown"]["error"])
            failures = run.ledger.report(None)["failures"]
            self.assertEqual([(row["category"], row["agent"], row["kind"]) for row in failures],
                             [("crash", "service", "final"), ("crash", 0, "detach")])

    def test_reduce(self):
        self.assertEqual(soak.reduce({"a": {"status": "PASS"}, "b": {"status": "BLOCKED"}}), "BLOCKED")
        self.assertEqual(soak.reduce({"a": {"status": "FAIL"}, "b": {"status": "BLOCKED"}}), "FAIL")
        self.assertEqual(soak.reduce({"a": {"status": "PASS"}}), "PASS")


class LedgerTests(unittest.TestCase):
    def test_generations_never_go_back(self):
        ledger = soak.Ledger()
        self.assertTrue(ledger.generation(1, {"contextId": "c", "generation": 4}))
        self.assertTrue(ledger.generation(1, {"contextId": "c", "generation": 4}))
        self.assertFalse(ledger.generation(1, {"contextId": "c", "generation": 3}))
        self.assertTrue(ledger.generation(2, {"contextId": "c", "generation": 1}))
        self.assertTrue(ledger.generation(1, {}))

    def test_report_counts_and_latency(self):
        ledger = soak.Ledger()
        for elapsed in (1, 2, 3, 4):
            ledger.count("indexed", "query", "ok", elapsed)
        ledger.count("indexed", "query", "refused:timeout")
        report = ledger.report(2)
        self.assertEqual(report["counts"]["indexed:query"], {"ok": 4, "refused:timeout": 1})
        self.assertEqual(report["latency"]["indexed:query"]["maxMs"], 4)
        self.assertEqual(report["okPerSecond"]["indexed:query"], 2)


class WorkerTests(unittest.TestCase):
    def worker(self, root, other, selected, cohort_index=0):
        project = SimpleNamespace(selected=selected, fixed={"sdk": other}, answers={}, churn="a.go")
        fake = SimpleNamespace(projects={soak.AGENTS[cohort_index][0]: project}, ledger=soak.Ledger())
        worker = soak.Worker(fake, cohort_index)
        worker.root = root
        worker.scope = oracle_test_scope.Scope({"checkout": root}, {"sdk": other})
        return worker

    def test_hybrid_fallback_must_match_the_selected_arm(self):
        hybrid = soak.AGENTS.index(("ptah-current", "hybrid"))
        owner = SimpleNamespace(projects={"ptah-current": SimpleNamespace()}, ledger=soak.Ledger())
        worker = soak.Worker(owner, hybrid)
        self.assertEqual(worker.cohort, "hybrid")
        worker.arguments = lambda *_: {}
        worker.locations = lambda value: value
        worker.expected = lambda *_: ["ok"]
        for embedded, label in ((True, "goplsd-engine"), (False, "native-gopls")):
            worker.soak.args = SimpleNamespace(engine=embedded)
            payload = {"engine": label, "locations": ["ok"]}
            worker.recovering = lambda *_: ({"structuredContent": payload}, [])
            worker.navigate({"id": "test"}, "definition")
            worker.soak.args.engine = not embedded
            with self.assertRaises(soak.Unexpected):
                worker.navigate({"id": "test"}, "definition")
        self.assertEqual(worker.soak.ledger.counts["hybrid:query"]["fallback"], 2)

    def test_a_location_in_another_worktree_is_a_cross_worktree_answer(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory).resolve()
            root, other, elsewhere = base / "w1", base / "sdk", base / "w2"
            for folder in (root, other, elsewhere):
                folder.mkdir()
                (folder / "a.go").write_text("package p\n\nfunc Aaa() {}\n")
            worker = self.worker(root, other, {("checkout", "a.go")})
            span = {"start": {"line": 2, "character": 5}, "end": {"line": 2, "character": 8}}
            inside = {"uri": (root / "a.go").as_uri(), "range": span}
            self.assertEqual(worker.locations([inside]), [["checkout", "a.go", 2, 5, 2, 8]])
            self.assertEqual(worker.locations([]), [])
            with self.assertRaises(soak.Unexpected) as raised:
                worker.locations([{"uri": (elsewhere / "a.go").as_uri(), "range": span}])
            self.assertEqual(raised.exception.category, "cross-worktree")
            with self.assertRaises(soak.Unexpected) as raised:
                worker.locations(None)
            self.assertEqual(raised.exception.category, "wrong")

    def attaching(self, outcomes):
        """A worker whose MCP clients answer initialize with outcomes, one client per attempt."""
        clients = []

        class FakeAgent:
            def __init__(self, *args):
                self.closed = False
                self.proc = SimpleNamespace(pid=1000 + len(clients))
                clients.append(self)

            def open(self):
                return outcomes[len(clients) - 1]

            def close(self):
                self.closed = True

        base = Path(tempfile.mkdtemp()).resolve()
        self.addCleanup(shutil.rmtree, base)
        (base / "w").mkdir()
        (base / "sdk").mkdir()
        worker = self.worker(base / "w", base / "sdk", set(), cohort_index=3)
        # A known batch limit skips the catalog request this fake cannot answer.
        worker.maximum = 1
        worker.soak.args = worker.soak.runtime = worker.soak.env = None
        worker.soak.own = lambda pid: None
        worker.soak.tree = SimpleNamespace(add=lambda pid, role: None)
        return worker, clients, FakeAgent

    def test_a_timed_out_attach_retries_through_a_new_client(self):
        worker, clients, fake = self.attaching(["timeout", None])
        original = soak.overlays.Agent
        soak.overlays.Agent = fake
        try:
            worker.attach(budget=60)
        finally:
            soak.overlays.Agent = original
        self.assertEqual(len(clients), 2)
        self.assertTrue(clients[0].closed)
        self.assertIs(worker.agent, clients[1])
        self.assertEqual(worker.soak.ledger.counts["indexed:attach"]["retried"], 1)

    def test_another_attach_refusal_is_not_retried(self):
        worker, clients, fake = self.attaching(["permission_denied", None])
        original = soak.overlays.Agent
        soak.overlays.Agent = fake
        try:
            with self.assertRaisesRegex(soak.Unexpected, "ptah-current indexed attach refused: permission_denied"):
                worker.attach(budget=60)
        finally:
            soak.overlays.Agent = original
        self.assertEqual(len(clients), 1)
        self.assertTrue(clients[0].closed)

    def test_a_failed_recovery_keeps_the_refusal_and_labels_the_next_event(self):
        worker, clients, fake = self.attaching(["unavailable_root", None])
        worker.soak.stop = threading.Event()
        worker.next_query = lambda: ("query", "definition")
        worker.navigate = lambda *_: worker.call("goplsd_index_definition", {})
        with mock.patch.object(soak.overlays, "Agent", fake):
            worker.recover()
            self.assertIsNone(worker.agent)
            started = time.monotonic()
            worker.run([(0, "query")], started, started + 30)
        ledger = worker.soak.ledger
        self.assertEqual([(row["kind"], row["category"]) for row in ledger.failures],
                         [("recover", "refusal"), ("query", "refusal")])
        self.assertIn("unavailable_root", ledger.failures[0]["detail"])
        self.assertIn("not attached", ledger.failures[1]["detail"])
        self.assertEqual([row[4] for row in ledger.events], ["refusal"])
        self.assertEqual((worker.executed, worker.planned), (1, 1))
        self.assertTrue(clients[0].closed)
        self.assertIs(worker.agent, clients[1])

    def test_a_closed_agent_stream_is_still_a_crash(self):
        worker, _, _ = self.attaching([])
        worker.agent = mock.Mock()
        worker.agent.tool.return_value = (("closed", None, None), True)
        with self.assertRaisesRegex(soak.Unexpected, "stream closed") as raised:
            worker.call("goplsd_index_definition", {})
        self.assertEqual(raised.exception.category, "crash")

    def test_a_failed_branch_check_returns_the_worktree_to_the_base(self):
        worker, _, _ = self.attaching([])
        worker.project.base = "base"
        commands, checks = [], []
        worker.git = lambda *args: commands.append(args)

        def verify(after_change, budget=None):
            checks.append(worker.state)
            if worker.state == "branch":
                raise soak.Unexpected("refusal", "goplsd_index_definition was refused with timeout")

        worker.verify = verify
        with self.assertRaises(soak.Unexpected):
            worker.branch_event()
        self.assertEqual(commands, [("checkout", "--quiet", worker.branch),
                                    ("checkout", "--quiet", "--force", "--detach", "base")])
        self.assertEqual(worker.state, "original")
        self.assertEqual(checks, ["branch"])

    def test_a_batch_error_names_the_corpus_and_cohort(self):
        worker, _, _ = self.attaching([])
        worker.project.queries = [{"id": "q1", "operations": ["definition"]}]
        worker.arguments = lambda query, operation: {}
        payload = {"engine": "shared-index", "coverage": "complete", "results": [{"locations": None}]}
        worker.recovering = lambda name, arguments, kind: ({"structuredContent": payload}, 0)
        with self.assertRaisesRegex(soak.Unexpected, "^ptah-current indexed batch q1 definition: "):
            worker.batch()

    def test_a_saved_change_needs_a_successor_generation(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            worker = self.worker(root, root.parent, set())
            worker.check_identity({"contextId": "c", "generation": 3}, False)
            with self.assertRaises(soak.Unexpected) as raised:
                worker.check_identity({"contextId": "c", "generation": 3}, True)
            self.assertEqual(raised.exception.category, "stale")
            worker.check_identity({"contextId": "c", "generation": 4}, True)
            with self.assertRaises(soak.Unexpected) as raised:
                worker.check_identity({"contextId": "d", "generation": 1}, False)
            self.assertEqual(raised.exception.category, "retention")
            # A lifecycle event clears the identity before it attaches again.
            worker.identity = None
            worker.check_identity({"contextId": "d", "generation": 1}, True)
            worker.identity = None
            with self.assertRaises(soak.Unexpected):
                worker.check_identity({"contextId": "c", "generation": 2}, False)

    def test_an_indexed_answer_must_be_fresh(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            worker = self.worker(root, root.parent, set())
            meta = {"_meta": {soak.indexed_scale.CONTEXT_META: {"fresh": True, "identity": {"generation": 2}}}}
            self.assertEqual(worker.identity_of(meta), {"generation": 2})
            meta["_meta"][soak.indexed_scale.CONTEXT_META]["fresh"] = False
            with self.assertRaises(soak.Unexpected):
                worker.identity_of(meta)


@unittest.skipIf(shutil.which("go") is None, "needs a go command")
class NativeInputTests(unittest.TestCase):
    """Native and hybrid corpora must load every package offline before any agent attaches."""

    def module(self, root, source):
        root.mkdir()
        (root / "go.mod").write_text("module example.com/m\n\ngo 1.22\n")
        (root / "a.go").write_text(source)

    def env(self, base):
        env = dict(os.environ, GOPROXY="off", GOSUMDB="off", GOFLAGS="-mod=readonly", GOWORK="off",
                   GOCACHE=str(base / "cache"), GOMODCACHE=str(base / "modcache"), GOTOOLCHAIN="local")
        return env

    def test_complete_module_passes(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            self.module(base / "m", "package m\n\nimport \"strings\"\n\nvar _ = strings.ToUpper\n")
            soak.check_native_inputs(shutil.which("go"), base / "m", self.env(base), [], 60, "c")

    def test_missing_module_blocks_with_the_corpus(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            self.module(base / "m", "package m\n\nimport _ \"example.com/missing/pkg\"\n")
            with self.assertRaisesRegex(soak.Blocked, "^c: native and hybrid agents need whole-module offline inputs"):
                soak.check_native_inputs(shutil.which("go"), base / "m", self.env(base), [], 60, "c")


class WorktreeAliasTests(unittest.TestCase):
    """A selected file reached through an in-checkout symlink stays valid in every worktree."""

    def tree(self, root):
        (root / "tests/integration").mkdir(parents=True)
        (root / "tests/integration/example_test.go").write_text("package integration\n")
        (root / "client").mkdir()
        # A Path target uses the native separator; Windows rejects a link target spelled with "/".
        try:
            (root / "client/example_test.go").symlink_to(Path("..", "tests", "integration", "example_test.go"))
        except OSError as error:
            self.skipTest(f"symlinks are unavailable: {error}")

    def test_aliases_rebind_to_each_worktree(self):
        with tempfile.TemporaryDirectory() as directory:
            worktree = Path(directory).resolve() / "worktree"
            self.tree(worktree)
            aliases = [(("checkout", "client/example_test.go"), ("checkout", "tests/integration/example_test.go"))]
            bound = soak.worktree_aliases(worktree, aliases)
            self.assertEqual(bound, {worktree / "client/example_test.go": worktree / "tests/integration/example_test.go"})
            scope = oracle_test_scope.Scope({"checkout": worktree}, {})
            scope.selected_aliases = bound
            selected = {("checkout", "tests/integration/example_test.go")}
            location = {"uri": (worktree / "client/example_test.go").as_uri(),
                        "range": {"start": {"line": 0, "character": 0}, "end": {"line": 0, "character": 7}}}
            found = soak.navigation.normalized_locations(scope, selected, [location])
            self.assertEqual(found, [("checkout", "tests/integration/example_test.go", 0, 0, 0, 7)])

    def test_an_unselected_file_reached_through_an_alias_names_the_alias(self):
        with tempfile.TemporaryDirectory() as directory:
            worktree = Path(directory).resolve() / "worktree"
            self.tree(worktree)
            scope = oracle_test_scope.Scope({"checkout": worktree}, {})
            location = {"uri": (worktree / "client/example_test.go").as_uri(),
                        "range": {"start": {"line": 0, "character": 0}, "end": {"line": 0, "character": 7}}}
            with self.assertRaisesRegex(ValueError, "checkout:tests/integration/example_test.go "
                                                    "through an alias: checkout:client/example_test.go$"):
                soak.navigation.normalized_locations(scope, set(), [location])

    def test_alias_escaping_the_worktree_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory).resolve()
            main, worktree = base / "main", base / "worktree"
            self.tree(main)
            (worktree / "tests/integration").mkdir(parents=True)
            (worktree / "tests/integration/example_test.go").write_text("package integration\n")
            (worktree / "client").mkdir()
            (worktree / "client/example_test.go").symlink_to(main / "tests/integration/example_test.go")
            aliases = [(("checkout", "client/example_test.go"), ("checkout", "tests/integration/example_test.go"))]
            with self.assertRaises(soak.Blocked):
                soak.worktree_aliases(worktree, aliases)


@unittest.skipIf(shutil.which("git") is None, "needs git")
class WorktreeTests(unittest.TestCase):
    def git(self, repository, env, *words):
        return subprocess.run(["git", "-C", str(repository), *words], env=env, check=True,
                              capture_output=True, text=True).stdout.strip()

    def repository(self, base, env):
        repository = base / "repository"
        repository.mkdir()
        (repository / "a.go").write_bytes(b"package p\n\nfunc Aaa() {}\n")
        self.git(repository, env, "init", "-q")
        self.git(repository, env, "add", "a.go")
        self.git(repository, dict(env, **soak.REVISION_ENV), "commit", "-q", "-m", "base")
        return repository, self.git(repository, env, "rev-parse", "HEAD")

    def test_a_clean_checkout_is_its_own_base(self):
        with tempfile.TemporaryDirectory() as directory:
            env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
            repository, revision = self.repository(Path(directory).resolve(), env)
            project = SimpleNamespace(repository=repository, revision=revision, corpus="c")
            self.assertEqual(soak.Project.base_commit(project, env, 60), revision)
            # An added file such as go.work.sum is part of the prepared bytes.
            (repository / "go.work.sum").write_text("sum\n")
            base = soak.Project.base_commit(project, env, 60)
            self.assertNotEqual(base, revision)
            self.assertEqual(self.git(repository, env, "show", base + ":go.work.sum"), "sum")
            self.assertEqual(self.git(repository, env, "status", "--porcelain"), "?? go.work.sum")

    def test_the_branch_holds_the_api_state_and_worktrees_start_original(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory).resolve()
            env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
            repository, revision = self.repository(base, env)
            # A prepared checkout may carry a staged profile patch the oracle saw.
            original = "//go:build !ts_omit_ssh\n\npackage p\n\nfunc Aaa() {}\n"
            (repository / "a.go").write_bytes(original.encode())
            self.git(repository, env, "add", "a.go")
            project = SimpleNamespace(repository=repository, revision=revision, churn="a.go", fixed={}, aliases=[], corpus="c",
                                      record={"checkouts": {"source": {
                                          "afterSHA256": soak.guard.snapshot_checkout(repository)["sha256"]}}},
                                      verified=False)
            project.base = soak.Project.base_commit(project, env, 60)
            self.assertNotEqual(project.base, revision)
            self.assertEqual(project.base, soak.Project.base_commit(project, env, 60), "the base is reproducible")
            self.assertEqual(self.git(repository, env, "status", "--porcelain"), "M  a.go")
            fake = SimpleNamespace(projects={soak.AGENTS[0][0]: project}, work=base, git_env=env,
                                   args=SimpleNamespace(timeout=60))
            worker = soak.Worker(fake, 0)
            worker.create_worktree()
            self.assertTrue(project.verified)
            self.assertEqual(worker.churn_path.read_text(), original)
            branch = subprocess.run(["git", "-C", str(repository), "show", f"{worker.branch}:a.go"], env=env,
                                    check=True, capture_output=True).stdout
            self.assertEqual(branch, soak.state_bytes(original.encode(), "branch", 0))
            first = worker.root
            worker.remove_worktree()
            worker.cycle += 1
            worker.create_worktree()
            self.assertNotEqual(worker.root, first)
            self.assertFalse(first.exists())
            worker.git("checkout", "--quiet", worker.branch)
            self.assertEqual(worker.churn_path.read_bytes(), branch)
            worker.git("checkout", "--quiet", "--detach", project.base)
            self.assertEqual(worker.churn_path.read_text(), original)
            worker.cycle += 1
            project.verified = False
            project.record["checkouts"]["source"]["afterSHA256"] = "0" * 64
            with self.assertRaises(soak.Blocked):
                worker.create_worktree()


if __name__ == "__main__":
    unittest.main()
