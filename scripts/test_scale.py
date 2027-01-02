from contextlib import nullcontext
import copy
import json
import os
from pathlib import Path
import random
import socket
import subprocess
from tempfile import TemporaryDirectory
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import xml.etree.ElementTree as ET

import compare_indexed_observations
import scale
import scale_artifact
import scale_indexed_mcp
import scale_indexed_report
import scale_request_path
import scale_scenario
import scale_warm


class ScaleTests(unittest.TestCase):
    def test_interrupted_editor_stops_before_waiting_for_its_reader(self):
        events = []
        with patch.object(scale.subprocess, "Popen") as start:
            process = start.return_value.__enter__.return_value
            process.terminate.side_effect = lambda: events.append("terminate")
            process.wait.side_effect = lambda **kwargs: events.append("wait")
            with self.assertRaises(KeyboardInterrupt):
                with scale.process(["editor"], {}, None, "client", None,
                                   join_reader=lambda: events.append("join")):
                    raise KeyboardInterrupt
        self.assertEqual(events, ["terminate", "wait", "join"])
        process.stdin.close.assert_not_called()

    def test_windows_user_has_own_directories_and_no_go_telemetry(self):
        with TemporaryDirectory() as work:
            home = Path(work) / "home"
            env = {"HOME": str(home), "GOENV": "off"}
            for _ in range(2):
                user = scale.windows_user(env)
            self.assertEqual({Path(user[key]).parent for key in ("LOCALAPPDATA", "APPDATA")}, {home})
            self.assertEqual((user["USERPROFILE"], user["GOENV"]), (str(home), "off"))
            self.assertEqual(Path(user["APPDATA"], "go", "telemetry", "mode").read_text(encoding="utf-8"), "off")
            self.assertEqual(env, {"HOME": str(home), "GOENV": "off"})

    def test_failure_reason_ends_with_the_failed_commands_stderr(self):
        refused = subprocess.CalledProcessError(128, ["git", "checkout"], stderr="fatal: 'soak-a01' is already used\n")
        self.assertEqual(scale.failure_reason(refused),
                         f"CalledProcessError: {refused}; stderr: fatal: 'soak-a01' is already used")
        raw = subprocess.CalledProcessError(1, ["go"], stderr=b"x" * 500 + b"tail\xff")
        self.assertTrue(scale.failure_reason(raw).endswith("x" * 395 + "tail\ufffd"))
        self.assertEqual(len(scale.failure_reason(raw).split("; stderr: ")[1]), scale.STDERR_TAIL)
        late = subprocess.TimeoutExpired(["git", "fetch"], 5, stderr=b"remote: slow\n")
        self.assertTrue(scale.failure_reason(late).endswith("; stderr: remote: slow"))
        uncaptured = subprocess.CalledProcessError(2, ["go"])
        self.assertEqual(scale.failure_reason(uncaptured), f"CalledProcessError: {uncaptured}")
        self.assertEqual(scale.failure_reason(subprocess.CalledProcessError(2, ["go"], stderr=" \n")),
                         scale.failure_reason(uncaptured))
        self.assertEqual(scale.failure_reason(ValueError("bad")), "ValueError: bad")
        self.assertEqual(scale.failure_reason(subprocess.SubprocessError("bare")), "SubprocessError: bare")

    def test_error_text_keeps_other_messages_unchanged(self):
        refused = subprocess.CalledProcessError(128, ["git"], stderr="fatal: refused\n")
        self.assertEqual(scale.error_text(refused), f"{refused}; stderr: fatal: refused")
        for error in (ValueError("bad"), OSError(2, "missing"), subprocess.SubprocessError("bare"),
                      subprocess.CalledProcessError(1, ["go"], stderr=None)):
            self.assertEqual(scale.error_text(error), str(error))

    def test_linux_processor_keeps_the_guest_cpu_ids(self):
        arm = ("processor\t: 0\nCPU implementer\t: 0x61\nCPU architecture: 8\n"
               "CPU variant: 0x0\nCPU part: 0x42\nCPU revision: 1\n")
        guest = arm + "\n" + arm.replace("0x42", "0x43") + "\n" + arm
        expected = ("CPU implementer 0x61, CPU architecture 8, CPU variant 0x0, "
                    "CPU part 0x42, CPU revision 1")
        self.assertEqual(scale.linux_processor(guest, "aarch64", ""),
                         expected + " / " + expected.replace("0x42", "0x43"))
        self.assertEqual(scale.linux_processor(arm + "model name: reported model\n", "arm64", ""), "reported model")
        self.assertEqual(scale.linux_processor("processor: 0\n", "aarch64", ""), "")
        self.assertEqual(scale.linux_processor("processor: 0\n", "x86_64", "x86 fallback"), "x86 fallback")

    def test_resolve_go_uses_the_native_sdk_executable(self):
        for system, executable in (("Windows", "go.exe"), ("Linux", "go")):
            with self.subTest(system=system), TemporaryDirectory() as directory:
                sdk = Path(directory).resolve()
                native = sdk / "bin" / executable
                native.parent.mkdir()
                native.touch()
                launcher = sdk / "launcher"
                with patch.object(scale.platform, "system", return_value=system), patch.object(scale, "run", return_value=str(sdk)) as run:
                    self.assertEqual(scale.resolve_go(launcher), native)
                run.assert_called_once_with(launcher, "env", "GOROOT")

    def test_save_measurements_restore_fixture_without_same_stat_control(self):
        calls = []
        recorded = []

        def save_probe(_peer, _path, marker, preserve_mtime):
            calls.append((marker, preserve_mtime))
            return {"marker": marker}

        def record(name, operation):
            recorded.append((name, operation()))

        args = SimpleNamespace(include_same_stat=False)
        with patch.object(scale_request_path, "save_probe", side_effect=save_probe):
            scale_request_path.measure_saves(args, object(), Path("probe.go"), record)

        self.assertEqual(calls, [("SaveProbe", False), ("DiskProbe", False)])
        self.assertEqual(recorded, [("ordinary_save", {"marker": "SaveProbe"})])

    def test_save_measurements_use_same_stat_control_to_restore_fixture(self):
        calls = []
        recorded = []

        def save_probe(_peer, _path, marker, preserve_mtime):
            calls.append((marker, preserve_mtime))
            return {"marker": marker}

        def record(name, operation):
            recorded.append((name, operation()))

        args = SimpleNamespace(include_same_stat=True)
        with patch.object(scale_request_path, "save_probe", side_effect=save_probe):
            scale_request_path.measure_saves(args, object(), Path("probe.go"), record)

        self.assertEqual(calls, [("SaveProbe", False), ("DiskProbe", True)])
        self.assertEqual(recorded, [
            ("ordinary_save", {"marker": "SaveProbe"}),
            ("same_size_mtime_save", {"marker": "DiskProbe"}),
        ])

    @unittest.skipUnless(os.name == "posix" and hasattr(os, "uname") and os.uname().sysname == "Linux",
                         "mountinfo format is Linux-specific")
    def test_indexed_harness_records_deepest_linux_filesystem(self):
        with TemporaryDirectory() as directory:
            mountinfo = Path(directory) / "mountinfo"
            mountinfo.write_text(
                "10 1 0:1 / / rw - overlay overlay rw\n"
                "11 10 0:2 / /work rw - tmpfs tmpfs rw\n",
                encoding="utf-8",
            )
            filesystem = scale_indexed_mcp.linux_filesystem_type(Path("/work/fixture"), mountinfo)
        self.assertEqual(filesystem, "tmpfs")

    def test_service_cleanup_uses_control_shutdown_before_signals(self):
        class Process:
            pid = 42
            returncode = None

            def poll(self):
                return self.returncode

            def wait(self, timeout=None):
                self.assert_shutdown(timeout)
                return self.returncode

            def assert_shutdown(self, _timeout):
                if self.returncode is None:
                    raise AssertionError("waited before control shutdown")

        process = Process()
        args = SimpleNamespace(
            broker=Path("/broker"), backend=Path("/backend"), manifest=Path("/manifest"),
            go=Path("/go"), extended=False, mode="control", timeout=1,
            service_request_timeout=None,
        )

        def shutdown(*_args):
            process.returncode = 0

        with patch.object(scale_request_path.subprocess, "Popen", return_value=process), patch.object(
            scale_request_path.scale, "wait_for_socket"
        ), patch.object(scale_request_path, "control", side_effect=shutdown) as control:
            with scale_request_path.serve(args, Path("/runtime"), {}, object()):
                pass
        control.assert_called_once_with(args, Path("/runtime"), {}, "shutdown")

    def test_service_passes_an_idle_ttl_only_when_one_is_asked(self):
        class Process:
            pid, returncode = 42, 0

            def poll(self):
                return self.returncode

            def wait(self, timeout=None):
                return self.returncode

        commands = []

        def popen(command, **_kwargs):
            commands.append([str(word) for word in command])
            return Process()

        for idle in (None, 90):
            args = SimpleNamespace(
                broker=Path("/broker"), backend=Path("/backend"), manifest=Path("/manifest"),
                go=Path("/go"), extended=False, mode="control", timeout=1,
                service_request_timeout=None, service_idle_ttl=idle,
            )
            with patch.object(scale_request_path.subprocess, "Popen", side_effect=popen), patch.object(
                scale_request_path.scale, "wait_for_socket"
            ):
                with scale_request_path.serve(args, Path("/runtime"), {}, object()):
                    pass
        self.assertNotIn("--idle-ttl", commands[0])
        self.assertEqual(commands[1][commands[1].index("--idle-ttl") + 1], "90s")

    def test_service_cleanup_reaps_when_control_shutdown_is_interrupted(self):
        class Process:
            pid = 42

            def __init__(self):
                self.returncode = None
                self.waits = []

            def poll(self):
                return self.returncode

            def wait(self, timeout=None):
                self.waits.append(timeout)
                if self.returncode is None:
                    raise scale_request_path.subprocess.TimeoutExpired("broker", timeout)
                return self.returncode

            def kill(self):
                self.returncode = -9

        process = Process()
        args = SimpleNamespace(
            broker=Path("/broker"), backend=Path("/backend"), manifest=Path("/manifest"),
            go=Path("/go"), extended=False, mode="control", timeout=1,
            service_request_timeout=None,
        )

        with patch.object(scale_request_path.subprocess, "Popen", return_value=process), patch.object(
            scale_request_path.scale, "wait_for_socket"
        ), patch.object(scale_request_path, "control", side_effect=KeyboardInterrupt):
            with self.assertRaises(KeyboardInterrupt):
                with scale_request_path.serve(args, Path("/runtime"), {}, object()):
                    pass
        self.assertEqual(process.waits, [30, 5])
        self.assertEqual(process.returncode, -9)

    @unittest.skipIf(os.name == "nt", "the scale harness uses POSIX descriptors")
    def test_peer_call_many_matches_out_of_order_replies(self):
        client, server = socket.socketpair()
        observed = []

        def serve():
            buffer = b""
            while len(observed) != 3:
                buffer += server.recv(4096)
                while b"\n" in buffer:
                    raw, buffer = buffer.split(b"\n", 1)
                    observed.append(json.loads(raw))
            for request in reversed(observed):
                payload = json.dumps({"jsonrpc": "2.0", "id": request["id"],
                                      "result": request["params"]["value"]}).encode() + b"\n"
                server.sendall(payload)

        worker = threading.Thread(target=serve)
        worker.start()
        try:
            peer = scale.Peer(client.fileno(), client.fileno(), 2, lsp=False)
            results = peer.call_many([
                ("probe", {"value": "first"}),
                ("probe", {"value": "second"}),
                ("probe", {"value": "third"}),
            ])
        finally:
            worker.join(timeout=2)
            client.close()
            server.close()
        self.assertFalse(worker.is_alive())
        self.assertEqual([result for result, _ in results], ["first", "second", "third"])
        self.assertTrue(all(elapsed >= 0 for _, elapsed in results))

    def test_indexed_report_uses_measured_operation_timings(self):
        raw = {
            "samples": {"warmRoundsPerContext": 4, "clientsPerWorktree": 1},
            "observations": [{
                "scenario": "saved",
                "contexts": 1,
                "arm": "indexed-mcp",
                "complete": True,
                "repeat": 0,
                "initial": [{"elapsedMs": 125, "pairs": [
                    {"answerSHA256": "definition"},
                    {"answerSHA256": "references"},
                ]}],
                "warm": [[
                    {"ms": 35, "answerSHA256": "definition",
                     "operationMs": {"definition": 10, "references": 20}},
                    {"ms": 55, "answerSHA256": "references",
                     "operationMs": {"definition": 30, "references": 40}},
                    {"ms": 34, "answerSHA256": "definition",
                     "operationMs": {"definition": 12, "references": 18}},
                    {"ms": 56, "answerSHA256": "references",
                     "operationMs": {"definition": 28, "references": 42}},
                ]],
                "warmService": {"indexedInventoryScanDelta": 4},
                "steady": [{"pssBytes": 1 << 20, "rootProcessCount": 2, "processCount": 2}],
                "steadyPSSBytes": 1 << 20,
                "peakPSSBytes": 1 << 20,
                "attachCPUSeconds": 0.1,
                "warmWallMs": 100,
                "warmCPUSeconds": 0.1,
                "oomKills": 0,
            }],
        }

        summary, = scale_indexed_report.summarize(raw)
        self.assertEqual(summary["attachTotalSeconds"]["median"], 0.125)
        self.assertEqual(summary["warmDefinitionMs"]["median"], 20)
        self.assertEqual(summary["warmReferencesMs"]["median"], 30)
        self.assertEqual(summary["warmDefinitionReferencesMs"]["median"], 50)
        self.assertEqual(summary["warmInventoryScans"]["median"], 4)

    def test_indexed_report_does_not_infer_operations_from_probe_slots(self):
        raw = {
            "samples": {"warmRoundsPerContext": 2, "clientsPerWorktree": 1},
            "observations": [{
                "scenario": "saved", "contexts": 1, "arm": "indexed-mcp",
                "complete": True, "repeat": 0,
                "initial": [{"elapsedMs": 125, "pairs": [
                    {"answerSHA256": "first"}, {"answerSHA256": "second"},
                ]}],
                "warm": [[
                    {"ms": 10, "answerSHA256": "first"},
                    {"ms": 20, "answerSHA256": "second"},
                ]],
                "steady": [{"pssBytes": 1 << 20, "rootProcessCount": 2, "processCount": 2}],
                "steadyPSSBytes": 1 << 20, "peakPSSBytes": 1 << 20,
                "attachCPUSeconds": 0.1, "warmWallMs": 30, "warmCPUSeconds": 0.1,
                "oomKills": 0,
            }],
        }

        summary, = scale_indexed_report.summarize(raw)
        self.assertNotIn("warmDefinitionMs", summary)
        self.assertNotIn("warmReferencesMs", summary)
        self.assertNotIn("warmDefinitionReferencesMs", summary)

    def test_indexed_report_validates_simultaneous_operation_cohort(self):
        warm = [{"ms": number, "operation": "definition", "probeIndex": number % 2,
                 "operationMs": {"definition": number},
                 "answerSHA256": ("first" if number % 2 == 0 else "second")}
                for number in range(1, 21)]
        raw = {
            "samples": {"warmRoundsPerContext": 20, "clientsPerWorktree": 1,
                        "operation": "definition", "warmSchedule": "simultaneous-per-agent"},
            "observations": [{
                "scenario": "saved", "contexts": 1, "arm": "indexed-mcp",
                "complete": True, "repeat": 0,
                "initial": [{"elapsedMs": 100, "pairs": [{"answerSHA256": "pair"}],
                             "operationDigests": [
                                 {"definition": "first", "references": "unused"},
                                 {"definition": "second", "references": "unused"},
                             ]}],
                "warm": [warm],
                "warmService": {"indexedInventoryScanDelta": 2},
                "steady": [{"pssBytes": 1 << 20, "rootProcessCount": 2, "processCount": 2}],
                "steadyPSSBytes": 1 << 20, "peakPSSBytes": 1 << 20,
                "attachCPUSeconds": 0.1, "warmWallMs": 30, "warmCPUSeconds": 0.1,
                "oomKills": 0,
            }],
        }

        summary, = scale_indexed_report.summarize(raw)
        self.assertEqual(summary["warmOperationMs"]["median"], 10.5)
        self.assertEqual(summary["warmDefinitionMs"]["p95"], 19)
        self.assertEqual(summary["warmInventoryScans"]["median"], 2)
        self.assertNotIn("warmPairMs", summary)

    def test_store_comparison_uses_the_median_of_cell_p95(self):
        def cell(arm, repeat, slowest):
            warm = [[{"ms": slowest if client == 0 else 10, "operation": "definition", "probeIndex": 0,
                      "operationMs": {"definition": slowest if client == 0 else 10}, "answerSHA256": "first"}]
                    for client in range(10)]
            return {
                "scenario": "saved", "contexts": 10, "arm": arm, "complete": True, "repeat": repeat,
                "initial": [{"elapsedMs": 100, "pairs": [], "operationDigests": [
                    {"definition": "first", "references": "unused"}]}] * 10,
                "warm": warm, "steady": [{"pssBytes": 1, "rootProcessCount": 11, "processCount": 11}],
                "steadyPSSBytes": 1, "peakPSSBytes": 1, "attachCPUSeconds": 1, "warmWallMs": 30,
                "warmCPUSeconds": 0.1, "oomKills": 0,
                "service": {"artifactStore": {"saved": 1} if arm.endswith("-store") else None},
            }

        raw = {
            "samples": {"warmRoundsPerContext": 1, "clientsPerWorktree": 1,
                        "operation": "definition", "warmSchedule": "simultaneous-per-agent"},
            # One slow store cell moves the pooled p95 but not the median of
            # cell p95 values.
            "observations": [cell("indexed-mcp", r, s) for r, s in enumerate((100, 110, 120))]
                            + [cell("indexed-mcp-store", r, s) for r, s in enumerate((105, 900, 115))],
        }
        rows = scale_indexed_report.summarize(raw)
        enabled = next(row for row in rows if row["arm"] == "indexed-mcp-store")
        self.assertEqual(enabled["warmOperationCellP95Ms"]["median"], 115)
        comparison, = scale_indexed_report.store_comparison(rows, 3)
        self.assertEqual(comparison["cellP95MedianMs"], {"disabled": 110, "enabled": 115})
        self.assertAlmostEqual(comparison["ratio"], 115 / 110)
        self.assertTrue(comparison["valid"])
        self.assertTrue(comparison["withinLimit"])

        # A store cell whose service started without its store measured the
        # control arm.
        unavailable = copy.deepcopy(raw)
        unavailable["observations"][-2]["service"] = {"artifactStoreUnavailable": "database or disk is full (13)"}
        comparison, = scale_indexed_report.store_comparison(scale_indexed_report.summarize(unavailable), 3)
        self.assertFalse(comparison["valid"])
        self.assertFalse(comparison["withinLimit"])

        # Both arms short of the requested repeats in the same way.
        partial = {**raw, "observations": [row for row in raw["observations"] if row["repeat"] != 0]}
        comparison, = scale_indexed_report.store_comparison(scale_indexed_report.summarize(partial), 3)
        self.assertFalse(comparison["valid"])
        self.assertFalse(comparison["withinLimit"])

        raw["observations"][-1]["complete"] = False
        raw["observations"][-1]["failure"] = "timeout"
        comparison, = scale_indexed_report.store_comparison(scale_indexed_report.summarize(raw), 3)
        self.assertFalse(comparison["valid"])
        self.assertFalse(comparison["withinLimit"])

    def test_store_files_keep_the_peak_of_each_kind(self):
        with TemporaryDirectory() as directory:
            store = Path(directory) / "artifacts"
            files = scale_indexed_mcp.StoreFiles(store)
            # Before the service creates the directory there is nothing.
            files.sample()
            store.mkdir()
            (store / "artifacts-a.db").write_bytes(b"d" * 100)
            (store / "artifacts-a.db-wal").write_bytes(b"w" * 5000)
            (store / "artifacts-b.db-wal").write_bytes(b"w" * 1000)
            files.sample()
            (store / "artifacts-a.db-wal").write_bytes(b"")
            (store / "artifacts-b.db-wal").unlink()
            files.sample()
            report = files.report()
        self.assertEqual(report["peakBytes"], {"db": 100, "db-wal": 6000, "total": 6100})
        self.assertEqual(report["afterStopBytes"], {"db": 100, "db-wal": 0, "total": 100})
        self.assertEqual(report["samples"], 3)

    def test_restored_store_comparison_checks_restoration_and_batch_p50(self):
        def cell(arm, repeat, low, hits=829, pss=1, failed=0):
            # Ten requests at low and ten at 120 ms: p50 is low, p95 is 120.
            warm = [[{"ms": low if client < 5 else 120, "answerSHA256": "a"}] * 2 for client in range(10)]
            return {
                "scenario": "saved", "contexts": 10, "arm": arm, "complete": True, "repeat": repeat,
                "initial": [{"elapsedMs": 100, "pairs": [{"answerSHA256": "a"}]}] * 10,
                "warm": warm, "steady": [{"pssBytes": pss, "rootProcessCount": 11, "processCount": 11}],
                "steadyPSSBytes": pss, "peakPSSBytes": pss or 1, "attachCPUSeconds": 1, "warmWallMs": 30,
                "warmCPUSeconds": 0.1, "oomKills": 0,
                "previousLife": {"artifactStore": {"saved": 829, "pending": 0, "failed": failed, "dropped": 0}},
                "service": {"storeHits": hits if arm == "indexed-batch-store" else 0, "storeErrors": 0,
                            "typeChecks": 0, "artifactStore": {"saved": 0}},
            }

        def compare(store_low, hits=(829, 829, 829), pss=(1, 1, 1), failed=(0, 0, 0)):
            raw = {"samples": {"warmRoundsPerContext": 2, "clientsPerWorktree": 1}, "afterRestart": True,
                   "observations": [cell("indexed-batch", repeat, 50) for repeat in range(3)]
                                   + [cell("indexed-batch-store", repeat, store_low, hit, size, fail)
                                      for repeat, (hit, size, fail) in enumerate(zip(hits, pss, failed))]}
            comparison, = scale_indexed_report.store_comparison(scale_indexed_report.summarize(raw), 3, True)
            return comparison

        comparison = compare(52)
        self.assertEqual(comparison["cellP50MedianMs"], {"disabled": 50, "enabled": 52})
        self.assertEqual(comparison["cellP95MedianMs"], {"disabled": 120, "enabled": 120})
        self.assertTrue(comparison["valid"])
        self.assertTrue(comparison["withinLimit"])
        # A slower median request fails even when the p95 is unchanged.
        comparison = compare(60)
        self.assertAlmostEqual(comparison["p50Ratio"], 1.2)
        self.assertEqual(comparison["ratio"], 1)
        self.assertTrue(comparison["valid"])
        self.assertFalse(comparison["withinLimit"])
        # A store cell that read nothing from the store measured an empty one.
        comparison = compare(52, hits=(829, 0, 829))
        self.assertFalse(comparison["valid"])
        self.assertFalse(comparison["withinLimit"])
        # So did one whose previous life failed to save part of its artifacts.
        comparison = compare(52, failed=(0, 3, 0))
        self.assertFalse(comparison["valid"])
        # Memory is part of the restored-store criterion.
        comparison = compare(52, pss=(2, 2, 2))
        self.assertEqual(comparison["memoryRatio"], 2)
        self.assertTrue(comparison["valid"])
        self.assertFalse(comparison["withinLimit"])
        comparison = compare(52, pss=(1, None, 1))
        self.assertFalse(comparison["valid"])
        self.assertFalse(comparison["withinLimit"])

    def test_indexed_comparison_has_dependency_free_svg_renderer(self):
        with TemporaryDirectory() as directory:
            output = Path(directory) / "comparison.svg"
            compare_indexed_observations.plot_svg_bars(
                [{"arm": "candidate", "scenario": "saved", "contexts": 5, "latency": {"median": 0}},
                 {"arm": "candidate", "scenario": "mixed-editor", "contexts": 1,
                  "latency": {"median": None}}], output,
                {"candidate": ("Candidate", "#123456", "o")}, (("latency", "Latency", 1),), "Comparison",
            )
            root = ET.parse(output).getroot()
            self.assertEqual(root.tag, "{http://www.w3.org/2000/svg}svg")
            rendered = output.read_text(encoding="utf-8")
            self.assertIn("Candidate · saved/5w", rendered)
            self.assertIn("Candidate · mixed-editor/1w", rendered)
            self.assertIn(">0.000</text>", rendered)
            self.assertIn("No complete trial", rendered)
            labels = [node for node in root if node.attrib.get("class") == "label"]
            self.assertTrue(labels)
            self.assertEqual(labels[0].attrib["x"], "177")

    def test_indexed_comparison_selects_single_operation_metric(self):
        self.assertEqual(
            compare_indexed_observations.semantic_latency_metric(
                {"samples": {"operation": "definition"}}
            ),
            ("warmOperationMs", "Median definition"),
        )
        self.assertEqual(
            compare_indexed_observations.semantic_latency_metric({"samples": {}}),
            ("warmPairMs", "Median definition and references"),
        )

    def test_indexed_comparison_identifies_the_executed_binary(self):
        data = {
            "brokerSHA256": "broker",
            "brokerVCS": {"vcs.modified": "false", "vcs.revision": "broker-revision"},
            "tools": {"backendExecutableSHA256": "backend"},
        }
        self.assertEqual(compare_indexed_observations.build_identity(data, False),
                         {"revision": "broker-revision", "executableSHA256": "broker"})
        self.assertEqual(compare_indexed_observations.build_identity(data, True),
                         {"revision": None, "executableSHA256": "backend"})
        data["backendVCS"] = {"vcs.modified": "false", "vcs.revision": "backend-revision"}
        self.assertEqual(compare_indexed_observations.build_identity(data, True),
                         {"revision": "backend-revision", "executableSHA256": "backend"})

    def test_indexed_comparison_combines_independent_raw_blocks(self):
        def raw(latency, arm):
            roots = 2 if arm == "indexed-batch" else 1
            return {
                "format": 1,
                "platform": {"os": "Linux", "arch": "x86_64"},
                "fixture": {"revision": "fixture"},
                "variant": "identical",
                "cache": {"goplsDisk": "empty per cell"},
                "cgroup": {"cpu.max": "max", "memory.max": "max"},
                "limits": "extended",
                "samples": {"warmRoundsPerContext": 1, "clientsPerWorktree": 1},
                "repeats": 1,
                "harnessSHA256": "harness",
                "oracleSHA256": "oracle",
                "backendManifestSHA256": "manifest",
                "tools": {"backendExecutableSHA256": "backend"},
                "arms": [arm],
                "scenarios": ["saved"],
                "requestedContexts": [1],
                "saveVariant": None,
                "smoke": False,
                "brokerSHA256": "broker",
                "brokerVCS": {"vcs.modified": "false", "vcs.revision": "revision"},
                "observations": [{
                    "scenario": "saved",
                    "contexts": 1,
                    "arm": arm,
                    "complete": True,
                    "repeat": 0,
                    "initial": [{"elapsedMs": 100, "pairs": [{"answerSHA256": "answer"}]}],
                    "warm": [[{"ms": latency, "answerSHA256": "answer"}]],
                    "steady": [{"pssBytes": 1 << 20, "rootProcessCount": roots, "processCount": roots}],
                    "steadyPSSBytes": 1 << 20,
                    "peakPSSBytes": 1 << 20,
                    "attachCPUSeconds": 0.1,
                    "warmWallMs": latency,
                    "warmCPUSeconds": 0.1,
                    "oomKills": 0,
                }],
            }

        for arm, binary in (("indexed-batch", "broker"), ("independent-gopls", "backend"), ("shared-gopls", "backend")):
            with self.subTest(arm=arm), TemporaryDirectory() as directory:
                first = Path(directory) / "first.json"
                second = Path(directory) / "second.json"
                scale.dump(first, raw(10, arm))
                scale.dump(second, raw(30, arm))
                result = compare_indexed_observations.compare([["variant", str(first), str(second)]])
                self.assertEqual(len(result["inputs"]), 2)
                self.assertEqual(result["rows"][0]["completeTrials"], 2)
                self.assertEqual(result["rows"][0]["warmPairMs"]["median"], 20)
                self.assertEqual(result["builds"]["variant"]["executableSHA256"], binary)

    def test_summary_keeps_timeouts_and_mismatches(self):
        group = {"fixture": "small", "mode": "independent", "cacheState": "cold_cache"}
        rows = [dict(group, state="complete", semanticMs=value) for value in range(1, 21)]
        rows.extend([dict(group, state="timeout"), dict(group, state="mismatch", semanticMs=0.01)])
        report = scale.summarize(rows)["small/independent/cold_cache"]
        self.assertEqual(report["outcomes"], {"complete": 20, "failed": 0, "timeout": 1, "mismatch": 1, "unexecuted": 0})
        self.assertEqual(report["semanticMs"]["p50"], 10.5)
        self.assertEqual(report["semanticMs"]["p95"], 19)
        self.assertIsNone(scale.stats([0.01, 2])["p95"])

    def test_semantic_normalization_preserves_locations_and_kinds(self):
        with TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            one, two = root / "first", root / "second"

            def symbols(checkout, kind):
                return [{
                    "name": "Marker",
                    "kind": kind,
                    "location": {
                        "uri": (checkout / "api.go").as_uri(),
                        "range": {"start": {"line": 0, "character": 0}},
                    },
                }]

            self.assertEqual(scale.normalize(one, symbols(one, 5)), scale.normalize(two, symbols(two, 5)))
            self.assertNotEqual(scale.normalize(one, symbols(one, 5)), scale.normalize(two, symbols(two, 12)))
            with self.assertRaises(ValueError):
                scale.prove(scale.normalize(one, symbols(one, 5)), ["Different", "api.go"])

    def test_prototype_rebinds_utf16_locations_to_current_checkout(self):
        with TemporaryDirectory() as directory:
            path = Path(directory).resolve() / "second" / "api.go"
            source = "package probe\n// 🐙 appears before a name\nvar One = \"🦉\"; var Two int\n".encode()
            payload = [{"name": "Two", "offset": source.index(b"Two")}]
            self.assertEqual(scale_artifact.reconstruct(payload, source, path), [["Two", path.as_uri(), 2, 20]])
            payload[0]["offset"] = 1
            with self.assertRaises(ValueError):
                scale_artifact.reconstruct(payload, source, path)

    def test_preparation_disables_implicit_downloads_in_measurement(self):
        root = Path("/tmp/owned-scale")
        go = Path("/opt/go/bin/go")
        env = scale.environment(root, go, offline=True)
        self.assertEqual(env["GOPROXY"], "off")
        self.assertEqual(env["GOSUMDB"], "off")
        self.assertEqual(env["GOMODCACHE"], str(root / "modcache"))
        self.assertEqual(env["GOCACHE"], str(root / "gocache"))
        self.assertEqual(env["GOTOOLCHAIN"], "local")

    def test_trial_orders_cold_before_warm_and_uses_one_namespace(self):
        with TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            cache = root / "cache"
            cache.mkdir()
            args = SimpleNamespace(operations=3)
            invocations = []
            def operation(_args, env, _mode, _root, _runtime, _sampler, _query, _expected):
                invocations.append(env["GOPLSCACHE"])
                return {"state": "complete", "semanticMs": 100 + len(invocations)}
            with patch.object(scale, "one_operation", side_effect=operation):
                rows, _ = scale.measure_trial(args, {}, root, {"query": "a", "expected": ["a", "a"]}, "independent", cache, root)
            self.assertEqual(invocations, [str(cache)] * 3)
            self.assertEqual([row["cacheState"] for row in rows], ["cold_cache", "warm_disk_cache", "warm_disk_cache"])
            self.assertEqual([row["semanticMs"] for row in rows], [101, 102, 103])

    def test_retained_timeout_keeps_the_completed_operation(self):
        with TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            peer = SimpleNamespace(initialize=lambda *_: (2, 3))
            symbol = [["Marker", 5, "api.go", None]]
            with (
                patch.object(scale, "session_mode", return_value=nullcontext()),
                patch.object(scale, "lsp", return_value=nullcontext(peer)),
                patch.object(scale, "search", side_effect=[symbol, TimeoutError("second query")]),
            ):
                rows, _ = scale.measure_trial(
                    SimpleNamespace(operations=3), {}, root, {"query": "Marker", "expected": ["Marker", "api.go"]},
                    "retained", root / "cache", root,
                )
            self.assertEqual([(row["state"], row["cacheState"]) for row in rows],
                             [("complete", "cold_cache"), ("timeout", "retained_warm_session")])
            self.assertEqual(rows[1]["reason"], "second query")

    def test_fanout_timeout_checkpoints_the_previous_observation(self):
        rows = []
        root = Path("/tmp/owned")
        with (
            patch.object(scale, "session_mode", return_value=nullcontext()),
            patch.object(scale_scenario, "agent", return_value=nullcontext(object())),
            patch.object(scale_scenario, "select_ids", return_value=["one", "two"]),
            patch.object(scale_scenario, "compare", side_effect=[["ScaleMarker", "SiblingMarker"], TimeoutError("second query")]),
        ):
            with self.assertRaises(TimeoutError):
                scale_scenario.compare_modes(SimpleNamespace(), {}, root, root / "child", random.Random(7), 1, rows.append)
        self.assertEqual([(row["state"], row["cacheState"]) for row in rows],
                         [("complete", "cold_contexts"), ("timeout", "retained_warm_contexts")])
        self.assertEqual(rows[1]["reason"], "second query")

    def test_warm_comparison_checks_saved_locations_independently(self):
        current = [["b/provider.go", None]]
        stale = [["a/provider.go", None]]
        row = {"case": "same_size_old_mtime", "oracle": {"locations": current, "savedLocations": current},
               "warm": {"locations": current, "savedLocations": stale}}
        self.assertEqual(scale_warm.compare_case(row, "b/provider.go", True), "mismatch")
        row["warm"]["savedLocations"] = current
        self.assertEqual(scale_warm.compare_case(row, "b/provider.go", True), "complete")

    def test_differential_hash_reports_wrong_symbols_even_when_faster(self):
        self.assertNotEqual(scale.semantic_digest([["Right", 5]]), scale.semantic_digest([["Wrong", 5]]))
        self.assertEqual(list(scale_artifact.json_stream('{"name":"one"}\n{"name":"two"}')), [{"name": "one"}, {"name": "two"}])


if __name__ == "__main__":
    unittest.main()
