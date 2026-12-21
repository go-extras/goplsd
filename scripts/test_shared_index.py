"""Focused regressions for the shared-index evidence path."""

from contextlib import ExitStack
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
from xml.etree import ElementTree

import scale
import scale_shared_index as measure
import shared_index_evidence as evidence
import shared_index_oracle as oracle
import shared_index_report as report


class EvidenceTests(unittest.TestCase):
    def test_shared_engine_qualification_preserves_frozen_ptah_workload(self):
        overlay = oracle.ACCEPTANCE_SOURCES.with_name("shared-engine-ptah.json")
        base = json.loads(oracle.BASE_MANIFEST.read_text(encoding="utf-8"))
        with patch.object(oracle, "MANIFEST", overlay):
            qualified = oracle.manifest()
        qualification = qualified.pop("qualification")
        self.assertEqual(list(qualified["corpora"]), ["ptah"])
        base["corpora"] = {"ptah": base["corpora"]["ptah"]}
        self.assertEqual(qualified, base)
        self.assertEqual(qualification["backendManifest"]["variant"], "v0.24.0-goplsd.4")
        self.assertEqual(qualification["backendManifest"]["patchSHA256"], scale.digest(
            oracle.BASE_MANIFEST.parents[2] / "patches/gopls-v0.24.0-private-mcp.patch"
        ))

    def test_shared_engine_qualification_binds_sdk_and_backend_across_replays(self):
        overlay = oracle.ACCEPTANCE_SOURCES.with_name("shared-engine-ptah.json")
        with tempfile.TemporaryDirectory() as scratch, patch.object(oracle, "MANIFEST", overlay):
            go, backend = Path(scratch) / "go", Path(scratch) / "gopls"
            go.write_bytes(b"synthetic SDK")
            backend.write_bytes(b"synthetic gopls")
            sidecar = backend.with_name("gopls.manifest.json")
            version = "go version go1.27.5 darwin/arm64"
            pin = oracle.manifest()["qualification"]["backendManifest"]
            sidecar.write_text(json.dumps(dict(pin, format=1, binarySHA256=scale.digest(backend),
                                              goVersion=version)), encoding="utf-8")
            args = SimpleNamespace(go=go, backend=backend)
            with patch.object(scale, "run", return_value=version) as run:
                tools = oracle.validate_tools(args, exact=False)
                self.assertEqual(run.call_args.kwargs["env"]["GOTOOLCHAIN"], "local")
                self.assertEqual(tools["backendManifestSHA256"], scale.digest(sidecar))
                self.assertEqual(oracle.validate_tools(args, exact=True, expected=tools), tools)
                with self.assertRaisesRegex(ValueError, "oracle Go version differs"):
                    oracle.validate_tools(args, exact=True, expected=dict(tools, goVersion="go1.27.4"))
                sidecar.write_text(sidecar.read_text(encoding="utf-8") + "\n", encoding="utf-8")
                with self.assertRaisesRegex(ValueError, "differs from the frozen protocol"):
                    oracle.validate_tools(args, exact=True, expected=tools)
                backend.write_bytes(b"replacement gopls")
                with self.assertRaisesRegex(ValueError, "gopls executable or build manifest differs"):
                    oracle.validate_tools(args, exact=False)

    def test_shared_engine_qualification_rejects_a_mismatched_preparation_sdk(self):
        overlay = oracle.ACCEPTANCE_SOURCES.with_name("shared-engine-ptah.json")
        with tempfile.TemporaryDirectory() as scratch, patch.object(oracle, "MANIFEST", overlay):
            prepared = Path(scratch)
            scale.dump(prepared / "fixture.json", {
                "corpus": "ptah",
                "revision": oracle.manifest()["corpora"]["ptah"]["revision"],
                "manifestSHA256": scale.digest(overlay),
                "goExecutableSHA256": "0" * 64,
            })
            go = prepared / "go"
            go.write_bytes(b"wrong SDK")
            with self.assertRaisesRegex(ValueError, "different Go executable"):
                oracle.verify_prepared(prepared, "ptah", go=go)

    def test_qualification_manifest_adds_one_corpus_without_mutating_the_frozen_manifest(self):
        base_digest = scale.digest(oracle.BASE_MANIFEST)
        overlay = {
            "format": 1,
            "baseManifestSHA256": base_digest,
            "qualification": {"recordExecutableDigests": True},
            "corpus": {
                "name": "public",
                "repository": "https://example.invalid/repository.git",
                "revision": "f" * 40,
                "queries": [],
                "variants": {"identical": [], "body": [], "api": []},
            },
        }
        with tempfile.TemporaryDirectory() as scratch:
            path = Path(scratch) / "overlay.json"
            path.write_text(json.dumps(overlay), encoding="utf-8")
            with patch.object(oracle, "MANIFEST", path):
                protocol = oracle.manifest()
                self.assertEqual(list(protocol["corpora"]), ["public"])
                self.assertEqual(protocol["corpora"]["public"]["revision"], "f" * 40)
                self.assertTrue(protocol["qualification"]["recordExecutableDigests"])
            overlay["baseManifestSHA256"] = "0" * 64
            path.write_text(json.dumps(overlay), encoding="utf-8")
            with patch.object(oracle, "MANIFEST", path), self.assertRaisesRegex(
                ValueError, "does not match the frozen base manifest"
            ):
                oracle.manifest()

    def test_exact_replay_validates_platform_tools_from_oracle(self):
        args = SimpleNamespace(go=Path("/tools/go"), backend=Path("/tools/gopls"))
        expected = {
            "goVersion": "go1.27.4",
            "goExecutableSHA256": "darwin-go",
            "backendExecutableSHA256": "darwin-gopls",
        }
        with patch.object(oracle.scale, "run", return_value="go version go1.27.4 darwin/arm64"), patch.object(
            oracle.scale, "digest", side_effect=["darwin-go", "darwin-gopls"]
        ):
            self.assertEqual(oracle.validate_tools(args, exact=True, expected=expected), expected)
        with patch.object(oracle.scale, "run", return_value="go version go1.27.4 darwin/arm64"), patch.object(
            oracle.scale, "digest", side_effect=["darwin-go", "wrong-gopls"]
        ), self.assertRaisesRegex(ValueError, "differs from the frozen protocol"):
            oracle.validate_tools(args, exact=True, expected=expected)

    @staticmethod
    def proc_stat(waited):
        values = ["0"] * 22
        values[11] = "42"
        values[13] = str(waited)
        return "101 (native gopls) " + " ".join(values)

    def test_cpu_sample_rejects_reap_between_stat_reads(self):
        # The fake procfs fixture also runs on hosts without POSIX sysconf.
        with patch.object(measure.os, "sysconf", return_value=100, create=True):
            tree = measure.ProductTree(101)
        with patch.object(Path, "exists", return_value=True), patch.object(Path, "iterdir", return_value=[]):
            with patch.object(Path, "read_text", side_effect=[self.proc_stat(0), self.proc_stat(90)]):
                self.assertIsNone(tree.sample()["cpuSeconds"])
            with patch.object(Path, "read_text", return_value=self.proc_stat(90)):
                self.assertEqual(tree.sample()["cpuSeconds"], 132 / tree.ticks)

    @unittest.skipUnless(Path("/proc/self/smaps_rollup").exists() and Path("/proc/self/task").is_dir(),
                         "requires Linux procfs with process memory accounting")
    def test_child_reaped_after_real_procfs_enumeration(self):
        tree = measure.ProductTree(os.getpid())
        original = Path.read_text
        with subprocess.Popen([sys.executable, "-c", "import sys; sys.stdin.read()"], stdin=subprocess.PIPE) as child:
            def read(path, *args, **kwargs):
                data = original(path, *args, **kwargs)
                if path.name == "children" and str(child.pid) in data.split():
                    child.stdin.close()
                    child.wait(timeout=10)
                return data

            try:
                with patch.object(Path, "read_text", read):
                    sample = tree.sample(memory=True, retry_exited=True)
            finally:
                child.stdin.close()
        self.assertIn("exitedChildAttempt", sample)
        self.assertIsNone(sample["exitedChildAttempt"]["pssBytes"])
        self.assertGreater(sample["pssBytes"], 0)

    def steady_walk(self, mode, *, retry=True):
        # The first snapshot lists 202 just before it exits. A new snapshot
        # sees a different child and different root memory and descriptors.
        with patch.object(measure.os, "sysconf", return_value=100, create=True):
            tree = measure.ProductTree(101, pss_by_role=True)
        walks = 0

        def read(path):
            nonlocal walks
            if path.name == "children":
                return ("202" if walks == 1 or mode == "churn" else "303") if path.parent.name == "101" else ""
            pid = int(path.parent.name)
            if path.name == "stat":
                if pid == 101:
                    walks += 1
                    if mode == "root":
                        raise ProcessLookupError
                    if mode == "changed" and walks == 2:
                        tree.add(101, "replacement")
                fields = self.proc_stat(0).split()
                if mode == "reused" and pid == 101:
                    fields[-3] = str(walks)
                return " ".join(fields)
            self.assertEqual(path.name, "smaps_rollup")
            if pid == 202 and mode != "ok":
                if mode == "empty":
                    return ""
                if mode == "denied":
                    raise PermissionError
                raise FileNotFoundError
            return f"Pss: {walks * 10 if pid == 101 else 1} kB\n"

        def paths(path):
            if path.name == "task":
                return [path / path.parent.name]
            self.assertEqual(path.name, "fd")
            return [path / str(i) for i in range(walks)]

        def stat(path):
            self.assertEqual(path.name, "202")
            if mode != "live":
                raise FileNotFoundError
            return object()

        with (patch.object(Path, "exists", return_value=True),
              patch.object(Path, "read_text", read), patch.object(Path, "iterdir", paths),
              patch.object(Path, "stat", stat)):
            sample = tree.sample(memory=True, retry_exited=retry)
        return walks, sample

    def test_steady_sample_restarts_the_entire_walk_once_after_a_child_exits(self):
        walks, result = self.steady_walk("exit")
        self.assertEqual(walks, 2)
        self.assertEqual(result["pssBytes"], 21 * 1024)
        self.assertEqual(result["descriptors"], 4)
        self.assertEqual(result["pssByRoleBytes"], {"product": 20 * 1024, "product-descendants": 1024})
        self.assertEqual(result["exitedChildAttempt"], {
            "cpuSeconds": None, "descriptors": None, "processCount": 2, "rootProcessCount": 1, "pssBytes": None,
        })
        walks, result = self.steady_walk("churn")
        self.assertEqual(walks, 2)
        self.assertIsNone(result["pssBytes"])
        self.assertIsNone(result["descriptors"])
        self.assertIn("exitedChildAttempt", result)

    def test_steady_sample_never_replaces_a_valid_or_unreadable_tree(self):
        for mode in ("ok", "root", "empty", "live", "denied", "changed", "reused", "no-retry"):
            with self.subTest(mode=mode):
                walks, result = self.steady_walk(mode, retry=mode != "no-retry")
                self.assertEqual(walks, 2 if mode in ("changed", "reused") else 1)
                self.assertEqual(result["pssBytes"], 11 * 1024 if mode == "ok" else None)
                self.assertNotIn("exitedChildAttempt", result)

    def test_steady_uses_default_when_entrypoint_has_no_override(self):
        args = SimpleNamespace(smoke=False, corpus="ptah")
        tree = Mock()
        tree.sample.side_effect = [{"pssBytes": value} for value in (5, 1, 4, 2, 3)]
        with patch.object(measure.time, "sleep") as sleep:
            samples, median = measure.steady(args, tree)
        self.assertEqual([sample["pssBytes"] for sample in samples], [5, 1, 4, 2, 3])
        self.assertEqual(median, 3)
        self.assertEqual([call.args[0] for call in sleep.call_args_list], [3, 1, 1, 1, 1])

    def test_first_pair_stops_latency_clock_and_second_pair_is_verified(self):
        nanos = [0]
        probes = [SimpleNamespace(root=Path("/fixture")), SimpleNamespace(root=Path("/fixture"))]
        called = []

        def request(_client, probe):
            called.append(probe)
            duration = 125 if len(called) == 1 else 900
            nanos[0] += duration * 1_000_000
            return {}, duration

        tree = Mock()
        tree.cpu_seconds.side_effect = [100, 104]
        with ExitStack() as stack, patch.object(measure.time, "monotonic_ns", side_effect=lambda: nanos[0]):
            with patch.object(measure, "request", side_effect=request), patch.object(
                measure, "admitted", return_value=(object(), {})
            ), patch.object(measure, "verified_latency", side_effect=lambda _probe, _answer, ms: {"ms": ms}):
                result = measure.boundary(stack, None, None, None, "test", [], [], probes, tree, 1)
        self.assertEqual(result["firstCorrectMs"], 125)
        self.assertEqual(called, probes)
        self.assertEqual(len(result["added"]["firstQueries"]), 2)
        self.assertEqual(result["cpuSeconds"], 4)

    def test_stale_control_sends_both_operations(self):
        peer = Mock()
        peer.call.side_effect = [scale.RPCError("definition", measure.STALE_GENERATION),
                                 scale.RPCError("references", measure.STALE_GENERATION)]
        candidate = measure.Candidate(peer, Path("/fixture"), "check")
        request = {"file": "main.go", "includeDeclaration": True}
        candidate.reject_stale(request, 7, 1)
        self.assertEqual([args[0][0] for args in peer.call.call_args_list], ["definition", "references"])
        peer.call.side_effect = [scale.RPCError("definition", measure.STALE_GENERATION), {}]
        with self.assertRaisesRegex(ValueError, "references accepted"):
            candidate.reject_stale(request, 7, 1)
        peer.call.side_effect = scale.RPCError("definition", -32001)
        with self.assertRaises(scale.RPCError):
            candidate.reject_stale(request, 7, 1)

    def test_layout_probe_keeps_separate_rpc_measurements(self):
        root = Path.cwd() / "fixture"
        peer = Mock()
        peer.call.return_value = {"checkout": "check", "generation": 1, "coverage": "complete", "tags": [],
                                  "historical": False, "locations": [["main.go", 0, 0, 0, 4]]}
        candidate = measure.Candidate(peer, root, "check", layout_study=True)
        candidate.generation = 1
        query = {"file": "main.go", "includeDeclaration": True}
        with patch.object(measure.scale_worktrees, "ms", side_effect=[3, 18]):
            answer = candidate.query(query, 7)
        probe = Mock()
        probe.verify.return_value = {"definition": [], "references": []}
        metrics = measure.verified_latency(probe, answer, 23)
        self.assertEqual(metrics["operationMs"], {"definition": 3, "references": 18})
        self.assertEqual(metrics["referenceSpans"], 1)

    def test_report_requires_active_manifest_digest(self):
        raw = {"manifestSHA256": "recorded", "candidateSHA256": "candidate", "smoke": False, "fixture": {"corpus": "ptah"}}
        controls = {"manifestSHA256": "recorded", "candidateSHA256": "candidate", "smoke": False}
        with self.assertRaisesRegex(ValueError, "decision manifest"):
            report.summarize(raw, controls, {}, "changed")

    def test_checkout_service_time_excludes_scheduled_wait(self):
        raw = report.oracle.MANIFEST.parent / "evidence" / "ptah" / "observations.json.gz"
        row = next(r for r in evidence.read_json(raw)["observations"]
                   if (r["repeat"], r["scenario"], r["arm"]) == (0, "identical", "prototype-reuse-on"))
        timing = report.resources(row)
        service = timing["cumulativeCheckoutServiceMs"]
        self.assertEqual(len(service), 10)
        self.assertEqual(service[0], timing["firstCheckoutReadyAndQueryMs"])
        self.assertAlmostEqual(service[-1] / 1000, 26.92, places=2)
        self.assertAlmostEqual(timing["lastCheckoutFirstAnswerFromStartMs"] / 1000, 100.46, places=2)

    def test_resource_gates_rederive_pss_and_cpu(self):
        folder = report.oracle.MANIFEST.parent / "evidence"
        raw = evidence.read_json(folder / "ptah" / "observations.json.gz")
        row = raw["observations"][0]
        protocol = report.oracle.manifest()
        comparison = protocol["comparison"]
        report.observations(row, comparison)
        with self.assertRaisesRegex(ValueError, "steady PSS differs"):
            report.observations(dict(row, steadyPSSBytes=row["steadyPSSBytes"] + 1), comparison)
        control = next(r for r in raw["observations"] if r["scenario"] == "ten-only")
        boundary = dict(control["boundary"], cpuSeconds=control["boundary"]["cpuSeconds"] + 1)
        controls = evidence.read_json(folder / "controls-fixed.json.gz")
        with self.assertRaisesRegex(ValueError, "ten-only: recorded incremental CPU differs"):
            report.summarize(dict(raw, observations=[dict(control, boundary=boundary)]), controls,
                             protocol, scale.digest(report.oracle.MANIFEST))

    def test_report_requires_counterbalanced_order_and_owned_process_counts(self):
        folder = report.oracle.MANIFEST.parent / "evidence"
        raw = evidence.read_json(folder / "ptah" / "observations.json.gz")
        controls = evidence.read_json(folder / "controls-fixed.json.gz")
        independent = evidence.read_json(folder / "ptah" / "independent.json.gz")
        protocol = report.oracle.manifest()
        digest = scale.digest(report.oracle.MANIFEST)
        first, second, *remaining = raw["observations"]
        with self.assertRaisesRegex(ValueError, "order differs from the counterbalanced manifest"):
            report.summarize(dict(raw, observations=[second, first, *remaining]), controls, protocol, digest)

        row = independent["observations"][0]
        complete = report.independent_results(raw, independent, protocol)
        self.assertEqual(complete[0]["nativeRoots"], [10] * 5)
        with patch.dict(row["addedSteady"][0], rootProcessCount=10):
            with self.assertRaisesRegex(ValueError, "addedSteady has an unexpected number"):
                report.independent_results(raw, independent, protocol)
        with patch.dict(row, oomKills=None):
            with self.assertRaisesRegex(ValueError, "missing OOM accounting"):
                report.independent_results(raw, independent, protocol)
        with patch.dict(row, deltaPSSBytes=row["deltaPSSBytes"] + 1):
            with self.assertRaisesRegex(ValueError, "PSS delta differs"):
                report.independent_results(raw, independent, protocol)

    def test_layout_oracle_cannot_change_the_original_probe_scope(self):
        original_case = {"answers": [{"definition": ["old"], "references": []}], "selected": ["main.go"]}
        original = {"variants": {"identical": original_case}}
        modified_case = dict(original_case, selected=["other.go"], answers=[
            *original_case["answers"], {"definition": ["new"], "references": []},
        ])
        extended = {"variants": {"identical": modified_case},
                    "layoutProbeSHA256": scale.digest(report.oracle.LAYOUT_PROBE)}
        layouts = [{"layout": name} for name in ("plain", "dense", "postings")]
        with patch.object(evidence, "read_json", side_effect=[extended, original]):
            with self.assertRaisesRegex(ValueError, "changes the primary probe answers or source scope"):
                report.layout_results({}, layouts, Path("primary.json"), Path("layout.json"), {})

    def test_layout_chart_preserves_missing_values_and_reports_absolute_units(self):
        row = {"measurements": {"steadyPSS": 600 * 2**20}, "wire": {"fileBytes": 100 * 2**20},
               "phases": {"serialize": {"cpuSeconds": None}}, "warmFrequentReferencesP95Ms": .123}
        layouts = {"rows": {layout: {"identical": row, "body": row} for layout in ("plain", "dense", "postings")}}
        diagram = ElementTree.fromstring(report.layout_chart(layouts))
        text = [node.text for node in diagram.findall(".//{http://www.w3.org/2000/svg}text")]
        self.assertIn("Steady PSS with ten worktrees (MiB)", text)
        self.assertIn("600.0", text)
        self.assertIn("100.0", text)
        self.assertIn("0.123", text)
        self.assertEqual(text.count("unavailable"), 6)

    def test_allocator_recomputes_resident_excess_with_semantic_controls(self):
        root = report.oracle.MANIFEST.parent / "evidence"
        raw = evidence.read_json(root / "ptah" / "observations.json.gz")
        baseline, pruned = (evidence.read_json(root / f"retention-{build}.json.gz") for build in ("baseline", "fixed"))

        def probe(stage, drop):
            after = dict(stage, pssBytes=stage["pssBytes"] - drop,
                         samples=[dict(sample, pssBytes=sample["pssBytes"] - drop) for sample in stage["samples"]])
            return {"before": {"heapAllocBytes": 123}, "after": {"heapAllocBytes": 100},
                    "cpuSeconds": 0.2, "wallNanos": 10_000_000, "afterScavenging": after}

        # Preserve the archived natural samples. Stand in for future scavenging samples.
        drop = 128 * 2**20
        for data in (baseline, pruned):
            data["allocatorProbe"] = True
            for row in data["observations"]:
                churn, fresh = row["churn"], row["freshControl"]
                churn["allocatorAfterChurn"] = probe(churn["divergedLivingSiblings"], drop)
                churn["allocatorAfterRelease"] = probe(churn["releasedAll"], 0)
                fresh["allocator"] = probe(fresh, 0)
        result = report.allocator_results(raw, baseline, pruned, 2)
        stages = result["builds"]["pruned"]["observations"][0]
        excess = stages["churned"]["naturalPSSBytes"] - stages["fresh"]["naturalPSSBytes"]
        self.assertEqual(stages["churned"]["naturalPSSAboveFreshBytes"], excess)
        self.assertEqual(stages["churned"]["scavengedPSSAboveFreshBytes"], excess - drop)
        self.assertEqual(stages["released"]["liveCheckouts"], 0)

        row = pruned["observations"][0]
        with patch.dict(row, finalOracleDigests=["stale", "answers"]):
            with self.assertRaisesRegex(ValueError, "comparison answers differ"):
                report.allocator_results(raw, baseline, pruned, 2)

        after = row["churn"]["allocatorAfterChurn"]["afterScavenging"]
        with patch.dict(after, pssBytes=after["pssBytes"] + 1):
            with self.assertRaisesRegex(ValueError, "steady PSS differs"):
                report.allocator_results(raw, baseline, pruned, 2)
        with patch.dict(after, liveUniquePayloads=0):
            with self.assertRaisesRegex(ValueError, "probe changed live or retained payload counts"):
                report.allocator_results(raw, baseline, pruned, 2)

    def test_archived_pilot_rejects_a_wrong_warm_answer(self):
        pilot = report.oracle.MANIFEST.parent / "evidence" / "ptah-pilot"
        raw = evidence.read_json(pilot / "observations.json.gz")
        independent = pilot / "oracle.json.gz"
        protocol = report.oracle.manifest()
        query_count = len(protocol["corpora"]["ptah"]["queries"])
        self.assertEqual(evidence.verify(raw, independent, protocol["comparison"], query_count), 336)
        raw["observations"][0]["warm"][0][0]["answerSHA256"] = "wrong-checkout"
        with self.assertRaisesRegex(ValueError, "warm queries differs from the oracle"):
            evidence.verify(raw, independent, protocol["comparison"], query_count)

    def test_pilot_and_retried_failure_cannot_emit_gate_success(self):
        root = report.oracle.MANIFEST.parent / "evidence"
        first = evidence.read_json(root / "ptah" / "observations.json.gz")
        controls = evidence.read_json(root / "controls-fixed.json.gz")
        protocol = report.oracle.manifest()
        digest = scale.digest(report.oracle.MANIFEST)
        rows = [row for row in first["observations"] if row["repeat"] == 0]
        # Repeat one archived trial in the manifest's arm order to exercise the decision path.
        raw = dict(first, earlierAttempts=[], observations=[
            dict(row, repeat=repeat) for repeat, arms in enumerate(protocol["comparison"]["order"])
            for arm in arms for row in rows if row["arm"] == arm
        ])
        self.assertEqual(report.summarize(raw, controls, protocol, digest)["status"], "MEETS GATES")
        self.assertEqual(report.summarize(raw, controls, protocol, digest, pilot=True)["status"], "INCOMPLETE")
        failed = {"repeat": 0, "scenario": "identical", "arm": "prototype-reuse-on",
                  "complete": False, "failure": "reference differs from independent oracle"}
        result = report.summarize(dict(raw, earlierAttempts=[failed]), controls, protocol, digest)
        self.assertEqual(result["status"], "INCOMPLETE")
        self.assertEqual(result["earlierAttempts"], [failed])

        index = next(i for i, row in enumerate(raw["observations"])
                     if (row["repeat"], row["scenario"], row["arm"]) == (0, "identical", "prototype-reuse-on"))
        original = raw["observations"][index]
        stats = dict(original["candidateStats"], uniquePayloads=original["candidateStats"]["uniquePayloads"] + 1)
        raw["observations"][index] = dict(original, candidateStats=stats)
        self.assertEqual(report.summarize(raw, controls, protocol, digest)["status"], "MISSES GATES")


if __name__ == "__main__":
    unittest.main()
