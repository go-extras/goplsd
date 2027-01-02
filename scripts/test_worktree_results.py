"""Replay the published A11 observations against their recorded package manifests."""

from collections import Counter, defaultdict
import gzip
from itertools import product
import json
import os
from pathlib import Path
from statistics import median
import tempfile
import unittest
from unittest import mock

import scale
import scale_engine_navigation_report as navigation
import scale_indexed_boundary_report as boundary

ROOT = Path(__file__).resolve().parents[1] / "research/qualification/results/worktrees-07d6af99"
KUBERNETES_MAC = "e841fc106d5b2d281f154328c8da75d6e6b42d1f"
REVISION = "07d6af9915f9ea39e2c76789429ae767e9670556"
# The package checksums bind the original ZIPs, the manifest checksums bind
# what the offline checks can read without those ZIPs.
PACKAGES = {
    "darwin-arm64-kubernetes": (
        "b1ea5d95aea80b783a0224d19e06373484434438c77024dc99dd610c5572e384",
        "cb0ea283ea972dce27f7201277b57d22d2bc158e4a5736004313b8ab2aa9403f",
    ),
    "linux-amd64": ("4af531b1b8a9ba38d50879dbf35d6cc94dd8a8563d5bd49ac9af0a3d0a3d897f",
                    "1cdf6e8f9022d215b3595a708117c4b17b232f1e8f70e07c1a0a91d99cc53475"),
    "darwin-arm64": ("3b319389adb0882fe926c8999de76549ec2cb56a49ebfa5dc2b1c37f3e2773c6",
                     "66f2e9dcae763a8a506a78a54b794eb7482b169fb2fda1b4fc5211b356ffa629"),
}
SMALL, LARGE, MAC = "linux-amd64-small", "linux-amd64-large", "darwin-arm64"
BUILD_CACHE = {
    "linux-amd64": {"warm": "copied prepared fixture cache", "cold": "empty per cell"},
    "darwin-arm64": {"warm": "per-observation copy of prepared cache", "cold": "empty per observation"},
}
HOSTS = {SMALL: (6, 1.5), LARGE: (16, 3.0), MAC: (18, 2.5)}


def unpack(file, directory):
    path = directory / file.stem
    path.write_bytes(gzip.decompress(file.read_bytes()))
    return path


def answer_groups(sample):
    for client, record in enumerate(sample["initial"]):
        yield "initial", client, record.get("pairs", record.get("queries"))
    for client, queries in enumerate(sample["warm"]):
        yield "warm", client, queries
    if "boundary" in sample:
        change = sample["boundary"]
        yield "background", 0, change["background"]
        for stage, record in (("attached", sample.get("attached")), ("added", change["added"]),
                              ("saved", change.get("saved"))):
            if record:
                yield stage, 0, record["pairs"]


class WorktreeResults(unittest.TestCase):
    def answer_positions(self, path):
        # Query order is part of the frozen workload. Keep each client and
        # stage distinct so two equal digests at different positions cannot
        # compensate for a missing answer.
        arms = defaultdict(dict)
        record = json.loads(gzip.decompress(path.read_bytes()))
        for sample in record["observations"]:
            answers = arms[sample.get("arm", sample.get("mode"))]
            for stage, client, queries in answer_groups(sample):
                for index, query in enumerate(queries):
                    position = (sample["repeat"], sample.get("scenario"), stage, client, index)
                    self.assertNotIn(position, answers)
                    self.assertRegex(query["answerSHA256"], r"^[0-9a-f]{64}$")
                    answers[position] = query["answerSHA256"]
        self.assertTrue(arms)
        return record["fixture"]["corpus"], arms

    def check_replies(self, expected, actual):
        self.assertEqual(len(expected), len(actual))
        for position, digest in expected.items():
            self.assertEqual(actual.get(position), digest, position)

    def test_published_starting_loads(self):
        # The same reference host may contribute to two sets of results.
        # Count each raw observation once, even when both the paired and
        # three-way reports use it. Earlier failures live in subdirectories.
        groups = {
            "Linux 6": (SMALL, [ROOT / SMALL]),
            "Linux 12": (LARGE, [ROOT / LARGE, ROOT.parent / "worktrees-linux-kubernetes/07d6af99"]),
            "macOS": (MAC, [ROOT / MAC]),
        }
        expected = []
        for label, (host, directories) in groups.items():
            limit = HOSTS[host][1]
            above = 0
            starts = []
            for folder in directories:
                for path in folder.glob("*.json.gz"):
                    if not path.name.startswith(("mem-", "ind-", "single-", "batch-", "boundary-", "saves-")):
                        continue
                    data = json.loads(gzip.decompress(path.read_bytes()))
                    self.assertEqual((data["host"]["logicalCPUs"], data["maxReferenceLoad1Before"]), HOSTS[host], path)
                    for row in data["observations"]:
                        entry = row.get("loadBefore", row.get("hostLoadBefore"))
                        above += entry[0] > limit
                        start = row["referenceLoadBefore"][0]
                        self.assertLessEqual(start, limit, path)
                        starts.append(start)
            expected.append(f"| {label} | {len(starts)} | {limit} | {above} | 0 | "
                            f"{median(starts):.4f} | {max(starts):.4f} |")
        table = (ROOT / "README.md").read_text(encoding="utf-8").splitlines()
        begin = next(i for i, line in enumerate(table) if line.startswith("| Host | Observations | Limit |")) + 2
        self.assertEqual(table[begin:table.index("", begin)], expected)

    def test_published_answer_counts(self):
        # In addition to each arm's oracle check, compare the two streams
        # directly and recount the published answers, including setup.
        projects = {"x-tools": "x/tools", "ptah": "Ptah", "tailscale": "Tailscale", "kubernetes": "Kubernetes"}
        totals = defaultdict(Counter)
        kubernetes = ROOT.parent / "worktrees-linux-kubernetes/07d6af99"
        for folder in (ROOT / SMALL, ROOT / LARGE, ROOT / MAC, kubernetes):
            platform = "macOS" if folder.name == MAC else "Linux"
            for path in sorted(folder.glob("*.json.gz")):
                kind, _, suffix = path.name.partition("-")
                if kind not in ("mem", "batch", "single", "boundary", "saves"):
                    continue
                with self.subTest(file=path):
                    corpus, arms = self.answer_positions(path)
                    total = totals[platform, projects[corpus]]
                    shared = arms.pop("shared-gopls")
                    self.assertTrue(shared)
                    self.assertEqual(len(arms), 1)
                    self.check_replies(shared, next(iter(arms.values())))
                    warm = sum(position[2] == "warm" for position in shared)
                    singles = warm if kind == "single" else 0
                    total["pairs"] += len(shared) - singles
                    total["singles"] += singles
                    if kind == "batch":
                        total["batches"] += warm
                    if kind == "mem" and (folder / f"full-{suffix.removesuffix('.gz')}").exists():
                        control, independent = self.answer_positions(folder / f"ind-{suffix}")
                        self.assertEqual(control, corpus)
                        self.assertEqual(set(independent), {"independent-gopls"})
                        self.check_replies(shared, independent["independent-gopls"])
                        total["independent"] += len(shared)
        table = (ROOT / "README.md").read_text(encoding="utf-8").split("\n")
        expected = []
        for (platform, project), counts in sorted(totals.items()):
            fields = (platform, project, counts["pairs"], counts["batches"], counts["singles"],
                      0, counts["independent"] or "—")
            expected.append("| " + " | ".join(map(str, fields)) + " |")
        begin = next(i for i, line in enumerate(table) if line.startswith("| OS | Project | Pairs per side |")) + 2
        self.assertEqual(table[begin:table.index("", begin)], expected)

    def replay(self, host, corpus, stem, *, control=False, subdir="", **options):
        with tempfile.TemporaryDirectory() as work:
            folder, temp = ROOT / host, Path(work)
            directory = folder / subdir
            answers = unpack(folder / f"{corpus}-oracle.json.gz", temp)
            backend = folder / "backend.json"
            observation = unpack(directory / f"{stem}.json.gz", temp)
            raw, checksum = scale.read_manifest_with_digest(observation)
            self.assertRegex(raw["publication"]["sourceSHA256"], r"^[a-f0-9]{64}$")
            self.assertEqual(raw["fixture"]["corpus"], corpus)
            self.assertEqual((raw["host"]["logicalCPUs"], raw["maxReferenceLoad1Before"]), HOSTS[host])
            name = stem + "-summary"
            if control:
                suffix = stem.removeprefix("mem-")
                name = "full-" + suffix
                options["independent"] = unpack(directory / f"ind-{suffix}.json.gz", temp)
            if stem.startswith("saves-"):
                options["edit_oracle"] = unpack(folder / f"edits-{corpus}.json.gz", temp)
            target = "darwin-arm64" if host == MAC else "linux-amd64"
            # The first macOS Kubernetes attempt exhausted file descriptors.
            # Only its replacement uses the archive with bounded root reservations.
            fixed = host == MAC and corpus == "kubernetes" and subdir != "kube-early"
            revision = KUBERNETES_MAC if fixed else REVISION
            key = "darwin-arm64-kubernetes" if fixed else target
            archive_hash, manifest_hash = PACKAGES[key]
            manifest = ROOT / f"{key}-manifest.json"
            package, digest = scale.read_manifest_with_digest(manifest)
            self.assertEqual(digest, manifest_hash)
            self.assertEqual(package["revision"], revision)
            reducer = boundary if stem.startswith(("boundary-", "saves-")) else navigation
            if archives := os.environ.get("GOPLSD_TEST_WORKTREE_ARCHIVES"):
                archive = Path(archives) / f"{key}.zip"
                actual = reducer.qualify(raw, answers, backend, revision, archive=archive,
                                         sha256=archive_hash, **options)
            else:
                # The ZIPs are large. Offline checks start at the pinned
                # manifest that verify_archive returned at publication.
                archive = temp / "original.zip"
                with mock.patch.object(boundary.release, "verify_archive", return_value=package) as read_zip:
                    actual = reducer.qualify(raw, answers, backend, revision, archive=archive,
                                             sha256=archive_hash, **options)
                    read_zip.assert_called_once_with(archive, archive_hash, engine=True)
            # The reducer verifies the recorded state. Also pin it to the
            # published label, even if a report and its source move together.
            if stem.startswith(("mem-", "batch-", "single-")):
                kind = stem.partition("-")[0]
                state, _, suffix = stem.removeprefix(f"{kind}-{corpus}-").partition("-")
                self.assertEqual(actual["worktreeState"], state)
                cache = suffix.partition("-")[0] if kind == "mem" else "warm"
                self.assertEqual(actual["cache"]["goBuild"], BUILD_CACHE[target][cache])
            actual["observationSHA256"] = checksum
            self.assertEqual(actual, scale.read_manifest(directory / f"{name}.json"))
            self.check_resources(host, [r for r in raw["observations"] if "failure" not in r])
            if control:
                self.check_resources(host, scale.read_manifest(options["independent"])["observations"])
            return actual

    def check_resources(self, host, rows):
        for row in rows:
            if host == MAC:
                data = row["descriptorGuard"]
                self.assertGreaterEqual(data["minSampledFree"], data["stopFloor"])
                self.assertNotIn("stopReason", data)
                self.assertGreater(data["peakSampledProductFootprintBytes"], 0)
                disk = ("observedDiskReadBytes", "observedDiskWrittenBytes")
            else:
                data = row["sampledResources"]
                self.assertGreater(data["peakSampledPSSBytes"], 0)
                disk = ("peakSampledDiskReadBytes", "peakSampledDiskWrittenBytes")
                if not data["validDiskSamples"]:
                    for key in disk:
                        self.assertIsNone(data[key])
            for key in disk:
                if data[key] is not None:
                    self.assertGreaterEqual(data[key], 0)
            self.assertGreater(data["validProductSamples"], 0)
            self.assertGreater(data["peakSampledProductFDs"], 0)

    def test_attachments(self):
        for corpus in ("ptah", "x-tools"):
            for state in ("identical", "diverged"):
                for count, cache in ((1, "warm"), (5, "warm"), (10, "warm"), (10, "cold")):
                    host = LARGE if corpus == "ptah" and count == 10 else SMALL
                    self.check_attachments(host, corpus, state, count, cache)
                    self.check_attachments(MAC, corpus, state, count, cache)

    def check_attachments(self, host, corpus, state, count, cache):
        with self.subTest(host=host, corpus=corpus, state=state, count=count, cache=cache):
            stem = f"mem-{corpus}-{state}-{cache}-{count}"
            report = self.replay(host, corpus, stem, control=True, contexts=count)
            self.assertEqual(report["status"], "PASS")
            self.assertEqual(len(report["independentControl"]["observations"]), 5)
            self.assertEqual("steadyMemoryGate" in report, count == 10)

    def test_interrupted_mac_pair(self):
        # The last engine process lost its fixture. Preserve the verdict
        # and make it impossible to count the other nine rows as a pass.
        stem = "mem-tailscale-diverged-warm-10"
        result = self.replay(MAC, "tailscale", stem, subdir="interrupted", contexts=10)
        self.assertEqual(result["status"], "FAIL")
        self.assertEqual((result["cellsCompleted"], result["cellsExpected"]), (9, 10))
        self.assertEqual(result["failedCells"], [{"repeat": 4, "arm": "shared-engine"}])
        self.assertEqual(result["blockedCells"], [])
        file = ROOT / MAC / "interrupted" / f"{stem}.json.gz"
        rows = scale.parse_manifest(gzip.decompress(file.read_bytes()).decode(), file.name)["observations"]
        self.assertEqual(len(rows), 10)
        self.assertEqual(rows[-1]["failurePhase"], "observation")
        self.assertEqual(rows[-1]["failure"], "Error")
        self.assertNotIn("descriptorGuard", rows[-1])

    def test_incomplete_kubernetes_comparison(self):
        # The comparison stopped after two pairs. Record both engine
        # failures and keep the two completed baseline runs out of the gate.
        stem = "mem-kubernetes-identical-warm-10"
        result = self.replay(MAC, "kubernetes", stem, subdir="kube-early", contexts=10)
        self.assertEqual(result["status"], "FAIL")
        self.assertEqual((result["cellsCompleted"], result["cellsExpected"]), (2, 10))
        self.assertEqual(result["failedCells"], [{"repeat": r, "arm": "shared-engine"} for r in range(2)])
        file = ROOT / MAC / "kube-early" / f"{stem}.json.gz"
        rows = scale.parse_manifest(gzip.decompress(file.read_bytes()).decode(), file.name)["observations"]
        self.assertEqual(len(rows), 4)
        failures = [r for r in rows if "failure" in r]
        self.assertEqual([r["agentClients"] for r in failures], [4, 2])
        for r in failures:
            self.assertEqual(r["failurePhase"], "client-initialize")
            self.assertEqual(r["failure"], "protocol stream closed")

    def test_incomplete_control(self):
        # Keep the successful pair and the incomplete independent reference separate.
        suffix = "ptah-identical-warm-10"
        result = self.replay(SMALL, "ptah", "mem-" + suffix, subdir="capacity")
        self.assertEqual(result["status"], "PASS")
        self.assertNotIn("independentControl", result)
        with self.assertRaisesRegex(ValueError, "five independent observations"):
            self.replay(SMALL, "ptah", "mem-" + suffix, control=True, subdir="capacity")
        file = ROOT / SMALL / "capacity" / f"ind-{suffix}.json.gz"
        control = scale.parse_manifest(gzip.decompress(file.read_bytes()).decode(), file.name)
        row, = control["observations"]
        self.assertEqual(row["arm"], "independent-gopls")
        self.assertFalse(row["complete"])
        self.assertEqual((row["failure"], row["oomKills"]), ("BrokenPipeError", 5))

    def test_batch(self):
        cases = [
            (SMALL, "x-tools", "identical"),
            (SMALL, "x-tools", "diverged"),
            (LARGE, "ptah", "identical"),
            (LARGE, "ptah", "diverged"),
            (MAC, "x-tools", "diverged"),
        ]
        for host, corpus, state in cases:
            with self.subTest(host=host, corpus=corpus, state=state):
                report = self.replay(host, corpus, f"batch-{corpus}-{state}",
                                     batch_platform="darwin" if host == MAC else "Linux", indexed_corpus=corpus)
                self.assertEqual(report["status"], "PASS")

    def test_admission(self):
        cases = [
            (MAC, "x-tools"),
            (MAC, "ptah"),
            (SMALL, "x-tools"),
            (MAC, "tailscale"),
            (SMALL, "ptah"),
            (LARGE, "tailscale"),
            (MAC, "kubernetes"),
        ]
        for host, corpus in cases:
            with self.subTest(host=host, corpus=corpus):
                report = self.replay(host, corpus, f"boundary-{corpus}")
                self.assertEqual(report["status"], "PASS")
                self.assertEqual(report["cellsCompleted"], 40)

    def test_warm_memory(self):
        cases = [
            (MAC, "x-tools", "identical"),
            (MAC, "x-tools", "diverged"),
            (MAC, "ptah", "identical"),
            (MAC, "ptah", "diverged"),
            (MAC, "tailscale", "identical"),
            (MAC, "tailscale", "diverged"),
            (LARGE, "tailscale", "identical"),
            (LARGE, "tailscale", "diverged"),
            (MAC, "kubernetes", "identical"),
            (MAC, "kubernetes", "diverged"),
        ]
        for host, corpus, state in cases:
            with self.subTest(host=host, corpus=corpus, state=state):
                report = self.replay(host, corpus, f"mem-{corpus}-{state}-warm-10", contexts=10)
                self.assertEqual(report["status"], "PASS")
                self.assertEqual(len(report["firstCorrectMsByAttachment"]), 10)

    def test_saves(self):
        cases = [
            (MAC, "ptah"),
            (MAC, "tailscale"),
            (SMALL, "x-tools"),
            (LARGE, "tailscale"),
            (SMALL, "ptah"),
            (LARGE, "kubernetes"),
        ]
        for host, corpus in cases:
            with self.subTest(host=host, corpus=corpus):
                self.check_saves(host, corpus)

    def check_saves(self, host, corpus):
        report = self.replay(host, corpus, f"saves-{corpus}")
        self.assertEqual(report["status"], "PASS")
        self.assertEqual(report["cellsCompleted"], 30)
        self.assertEqual(len(report["editComparisons"]), 10)
        for comparison in report["editComparisons"]:
            self.assertIn(comparison["scenario"], ("attached-body", "attached-api"))
            for arm in ("shared-engine", "shared-gopls"):
                sample = comparison["cells"][arm]
                self.assertGreaterEqual(sample["firstCorrectMs"], 0)
                self.assertEqual(sample["incrementalCPUSeconds"], sample["saveCPUSeconds"] - sample["idleCPUSeconds"])

    def test_singles(self):
        for corpus, state, store, operation, count in product(
            ("x-tools", "ptah"), ("identical", "diverged"), ("default", "off"), ("definition", "references"), (1, 8),
        ):
            self.check_single(SMALL, corpus, state, store, operation, count)
            if (corpus, state, store, operation, count) != ("x-tools", "identical", "off", "references", 1):
                self.check_single(MAC, corpus, state, store, operation, count)

    def test_interrupted_saves(self):
        for folder, corpus, completed, status in (
            ("attempts/saves-ptah-1", "ptah", 9, "BLOCKED"),
            ("attempts/saves-ptah-2", "ptah", 1, "BLOCKED"),
            ("interrupted-saves", "kubernetes", 2, "FAIL"),
        ):
            with self.subTest(folder=folder):
                report = self.replay(MAC, corpus, f"saves-{corpus}", subdir=folder)
                self.assertEqual(report["status"], status)
                self.assertEqual((report["cellsCompleted"], report["cellsExpected"]), (completed, 30))

    def test_singles_blocked_by_host_load(self):
        for corpus, state, op, count, store, completed in (
            ("ptah", "diverged", "definition", 1, "default", 5),
            ("ptah", "diverged", "definition", 8, "default", 4),
            ("x-tools", "diverged", "definition", 1, "default", 5),
            ("x-tools", "diverged", "references", 1, "off", 7),
            ("x-tools", "identical", "references", 1, "off", 2),
        ):
            stem = f"single-{corpus}-{state}-{op}-{count}-{store}"
            folder = "load-x-tools" if state == "identical" else f"attempts/{stem}-1"
            with self.subTest(folder=folder):
                report = self.replay(MAC, corpus, stem, subdir=folder, indexed_corpus=corpus,
                                     single=navigation.Single(store, op, count))
                self.assertEqual(report["status"], "BLOCKED")
                self.assertEqual((report["cellsCompleted"], report["cellsExpected"]), (completed, 10))
                blocked, = report["blockedCells"]
                self.assertIn("exceeds the frozen limit", blocked["reason"])

    def check_single(self, host, corpus, state, store, op, count):
        stem = f"single-{corpus}-{state}-{op}-{count}-{store}"
        with self.subTest(host=host, name=stem):
            spec = navigation.Single(store, op, count)
            report = self.replay(host, corpus, stem, single=spec, indexed_corpus=corpus)
            self.assertEqual(report["status"], "PASS")
            single = report["singleOperation"]
            self.assertEqual(single["verified"], {"indexed-mcp": 50 * count, "shared-gopls": 50 * count})
            self.assertLessEqual(single["pooledMs"]["indexed-mcp"]["p95"], 300)
