"""Recheck the retained A16 runs without starting a service or replaying a corpus."""

from collections import Counter
import gzip
import hashlib
import json
from pathlib import Path
import unittest

import acceptance_soak as soak


RECORDS = Path(__file__).resolve().parents[1] / "research/qualification/results/soak"
# The default and memory-only campaigns used different versions of the driver.
BUILDS = {
    "default": ("aabc6de4418f1a8745f1897cbc2d5c301681655d",
                "5173f3e996ce45687e4dbe4099bccbc455b41a5de374474b80fb5bca6cdc592e"),
    "memory": ("2943c985401a35a5e0168c0c2a34870564e61168",
               "d490d16fec223583525883f811ddbb286afcfe86449a08ef63a6939da3ed2260"),
}
GATES = {"coverage", "duration", "engine", "protocol", "reactivation", "resources",
         "retention", "schedule", "semantic", "shutdown", "steadyRetention"}
DURATION, TTL, CYCLES, PERIOD = 7200, 300, 6, 1800
TARGETS = ("linux/amd64", "darwin/arm64")
# Calls include checks after changes, not just independently scheduled queries.
# Overlay isolation checks depend on overlap and are counted separately.
OPERATIONS = {
    "indexed:query": (7119, 10875), "indexed:batch": (2893, 4194),
    "hybrid:query": (3751, 5981), "hybrid:diagnostics": (1210, 2052),
    "native:diagnostics": (2240, 2934), "editor:overlay": (240, 360),
}


def read(name):
    with gzip.open(RECORDS / (name + ".json.gz"), "rt", encoding="utf-8") as source:
        return json.load(source)


def expected_events(schedule, seconds):
    events = Counter((index, when, kind) for index, actions in enumerate(schedule)
                     for when, kind in actions)
    events.update(("editor", when, "overlay") for when in range(0, seconds, 30))
    return events


class SoakEvidenceTests(unittest.TestCase):
    def test_checksums(self):
        manifest = json.loads((RECORDS / "checksums.json").read_bytes())
        stems = {target.replace("/", "-") + "-" + store for target in TARGETS for store in BUILDS}
        records = {stem + suffix for stem in stems for suffix in ("-reference.json.gz", "-verification.json.gz")}
        records.update({"darwin-arm64-memory-reference-failed.json.gz", "darwin-arm64-default-blocked.json.gz"})
        inputs = {stem + "-envelope.json" for stem in stems} | {"inputs.json"}
        self.assertEqual(set(manifest["sourceSHA256"]), records)
        self.assertEqual(set(manifest["publicSHA256"]), records | inputs)
        for name in sorted(records | inputs):
            with self.subTest(file=name):
                digest = hashlib.sha256((RECORDS / name).read_bytes()).hexdigest()
                self.assertEqual(digest, manifest["publicSHA256"][name])
                if name in records:
                    run = read(name.removesuffix(".json.gz"))
                    self.assertEqual(run["publication"]["sourceSHA256"], manifest["sourceSHA256"][name])

    def test_incomplete_attempts(self):
        failed = read("darwin-arm64-memory-reference-failed")
        self.assertEqual(failed["status"], "FAIL")
        self.assertEqual(failed["gates"]["protocol"]["status"], "FAIL")
        self.assertEqual(len(failed["steadyLedger"]["failures"]), 256)
        self.assertEqual(failed["gates"]["shutdown"]["status"], "PASS")
        self.assertFalse(failed.get("envelopeSHA256"))
        blocked = read("darwin-arm64-default-blocked")
        self.assertEqual((blocked["status"], blocked["stage"]), ("BLOCKED", "shutdown"))
        self.assertIn("gopls.manifest.json", blocked["reason"])
        self.assertNotIn("gates", blocked)

    def test_paired_runs(self):
        inputs = json.loads((RECORDS / "inputs.json").read_bytes())
        for target in TARGETS:
            for store in BUILDS:
                with self.subTest(target=target, store=store):
                    name = target.replace("/", "-") + "-" + store
                    raw = (RECORDS / (name + "-envelope.json")).read_bytes()
                    limits = json.loads(raw)
                    ref, run = read(name + "-reference"), read(name + "-verification")
                    self.assertLess(ref["recordedAt"], run["startedAt"])
                    self.assertEqual(hashlib.sha256(raw).hexdigest(), run["envelopeSHA256"])
                    self.assertEqual(ref["plan"], run["plan"])
                    for field in ("archiveSHA256", "candidateSHA256", "backendSHA256",
                                  "backendManifestSHA256", "sdkSHA256"):
                        self.assertRegex(ref[field], r"^[a-f0-9]{64}$")
                        self.assertEqual(ref[field], run[field], field)
                    ref_series, identity = self.check_record(ref, target, store, inputs, True)
                    self.assertEqual(soak.envelope_from(ref_series, identity, 1.25), limits)
                    series, candidate = self.check_record(run, target, store, inputs, False)
                    status, reason = soak.resource_verdict(series, limits, candidate)
                    self.assertEqual(status, "PASS", reason)
                    self.assertEqual(run["gates"]["resources"]["limits"], limits["metrics"])
                    self.assertEqual(run["gates"]["resources"]["reference"], limits["reference"])

    def check_record(self, run, target, store, inputs, reference):
        self.assertEqual(run["arm"], "shared-engine")
        self.assertEqual(run["system"]["target"], target)
        self.assertEqual(run["cell"]["store"], store)
        self.assertEqual((run["candidateRevision"], run["harnessSHA256"]), BUILDS[store])
        self.assertEqual(run["stage"], "verdict")
        self.assertEqual(run["status"], "BLOCKED" if reference else "PASS")
        self.assertRegex(run["publication"]["sourceSHA256"], r"^[a-f0-9]{64}$")
        self.assertFalse(run.get("engineFailure"))
        self.assertFalse(run.get("missingEngineSample"))
        for samples in (run["baselineSamples"], run["samples"], run["idleSamples"], run["steadySamples"],
                        *(cycle["idleSamples"] for cycle in run["steadyCycles"])):
            self.assertTrue(samples)
            for sample in samples:
                self.assertTrue(soak.navigation.checked_engine(sample, run["candidateSHA256"]))
                self.assertEqual(sample["backends"], 0)
        self.assertEqual(set(run["gates"]), GATES)
        for key, gate in run["gates"].items():
            self.assertEqual(gate["status"], "BLOCKED" if reference and key == "resources" else "PASS", key)
        self.assertEqual(set(run["projects"]), set(inputs))
        for name, project in run["projects"].items():
            source = inputs[name]
            for key in ("base", "churnFile", "overlayQuery", "revision"):
                self.assertEqual(project[key], source[key])
            for key in ("oracleSHA256", "scopeSHA256"):
                self.assertEqual(project[key], source["hosts"][target][key])
            for key in ("beforeSHA256", "afterSHA256"):
                self.assertEqual(project["checkout"][key], source["checkoutSHA256"])
        self.check_workload(run, store)
        self.check_release(run)
        observed = soak.observed_envelope(run["samples"], run["idleSamples"], DURATION // PERIOD)
        self.assertEqual(run["resourceSeries"], observed)
        return observed, soak.run_identity(run, store, run["samples"][0]["memoryMetric"])

    def check_workload(self, run, store):
        main = soak.plan(DURATION, TTL)
        cycle = soak.plan(PERIOD, TTL)
        plan = soak.plan_summary(main, DURATION, TTL, store, run["projects"], (CYCLES, PERIOD, cycle))
        self.assertEqual(plan, run["plan"])
        self.assertTrue(soak.schedule_complete(run["schedule"], plan["events"]))
        self.assertEqual(len(run["steadyCycles"]), CYCLES)
        for row in run["steadyCycles"]:
            self.assertTrue(soak.schedule_complete(row["schedule"], plan["steadyEventsPerCycle"]))
        self.check_events(run["eventLog"], expected_events(main, DURATION), run["activeSeconds"])
        self.check_calls(run["ledger"], False, run["activeSeconds"])
        expected = expected_events(cycle, PERIOD)
        length = sum(expected.values())
        log = run["steadyEventLog"]
        self.assertEqual(len(log), length * CYCLES)
        for i, row in enumerate(run["steadyCycles"]):
            self.assertEqual(row["cycle"], i + 1)
            self.check_events(log[i * length:(i + 1) * length], expected, row["activeSeconds"])
        self.check_calls(run["steadyLedger"], True, sum(c["activeSeconds"] for c in run["steadyCycles"]))
        self.assertEqual(len(run["topologies"]), CYCLES + 2)
        for row in run["topologies"]:
            keys = ("clients", "editors", "indexedContexts", "contexts", "checkouts", "backends")
            self.assertEqual(tuple(row[key] for key in keys), (10, 1, 9, 13, 9, 0))

    def check_events(self, log, expected, seconds):
        actual = Counter((agent, at, kind) for at, _, agent, kind, _, _ in log)
        self.assertFalse(actual - expected, "unplanned event")
        self.assertFalse(expected - actual, "missing event")
        for at, start, _, _, status, elapsed_ms in log:
            self.assertEqual(status, "ok")
            self.assertGreaterEqual(start, at)
            self.assertGreaterEqual(elapsed_ms, 0)
            # The log rounds each start and duration to a millisecond.
            self.assertLessEqual(start + elapsed_ms / 1000, seconds + 0.001)

    def check_calls(self, ledger, steady, seconds):
        self.assertEqual(ledger["failures"], [])
        counts = ledger["counts"]
        expected = {key: {"ok": pair[int(steady)]} for key, pair in OPERATIONS.items()}
        expected["indexed:idle"] = {"evicted": 6}
        if not steady:
            expected["hybrid:idle"] = {"evicted": 3}
        isolation = counts["editor:isolation"]["ok"]
        self.assertGreater(isolation, 0)
        expected["editor:isolation"] = {"ok": isolation}
        self.assertEqual(counts, expected)
        self.assertEqual(set(ledger["latency"]), set(OPERATIONS))
        for key, latency in ledger["latency"].items():
            self.assertEqual(latency["count"], counts[key]["ok"])
            self.assertLessEqual(0, latency["p50Ms"])
            self.assertLessEqual(latency["p50Ms"], latency["p95Ms"])
            self.assertLessEqual(latency["p95Ms"], latency["maxMs"])
        for key, row in counts.items():
            self.assertAlmostEqual(ledger["okPerSecond"][key], row.get("ok", 0) / seconds)

    def check_release(self, run):
        baseline = soak.idle_point(run["idleSettled"], run["idleSamples"])
        cycles = run["steadyCycles"]
        settled = [soak.idle_point(row["settled"], row["idleSamples"]) for row in cycles]
        retention = soak.steady_retention(baseline, settled, CYCLES)
        self.assertEqual(retention["status"], "PASS")
        if run["candidateRevision"] == BUILDS["default"][0]:
            # The first harness predates the recent-artifact counter.
            for cycle in retention["cycles"]:
                self.assertIsNone(cycle["indexAfterIdle"].pop("recentArtifacts"))
        self.assertEqual(run["gates"]["steadyRetention"], retention)
        for period in [run, *cycles]:
            self.assertGreaterEqual(period["idleSeconds"], max(600, TTL + 120))
            point = period["idleSettled" if period is run else "settled"]
            for key in ("active", "clients", "closing", "contexts", "deliveries", "editors", "pending", "queued"):
                self.assertEqual(point[key], 0, key)
            if run["cell"]["store"] == "memory":
                self.assertIsNone(point["storeFiles"])
                self.assertIsNone(point["artifactStore"])
            else:
                self.assertGreater(point["storeFiles"]["db"], 0)
                for key in ("pending", "failed", "graphsFailed"):
                    self.assertEqual(point["artifactStore"][key], 0, key)
        self.assertCountEqual([row["agent"] for row in run["finalSequence"]], [*range(10), "editor"])
        self.assertTrue(all(row["status"] == "PASS" for row in run["finalSequence"]))
        self.assertEqual(run["cleanup"]["brokerExit"], 0)
        for key in ("aliveProcesses", "sockets", "unexpectedFiles"):
            self.assertFalse(run["cleanup"][key], key)
        store = run["cleanup"]["store"]
        if run["cell"]["store"] == "memory":
            self.assertIsNone(store)
        else:
            self.assertGreater(store["files"]["db"], 0)
            self.assertLessEqual(sum(db["other"]["bytes"] for db in store["payloads"].values()), 1024**3)
