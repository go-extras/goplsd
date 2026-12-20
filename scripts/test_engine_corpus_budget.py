"""Check the frozen budgets of shared-engine cells on new corpora."""

from datetime import datetime
import gzip
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import engine_corpus_budget as budget
import scale


def recordings(corpus, platform):
    folder = Path(__file__).resolve().parents[1] / "research/qualification/results/calibration-251"
    return [folder / f"calib-{corpus}-{kind}-{platform}.json.gz" for kind in ("nav", "boundary")]


def write_test_budget(budgets, inputs):
    """Use the reducer test's synthetic tools, fixture and oracle for both controls."""
    corpus = inputs["fixture"]["corpus"]
    platform = budget.platform_name(inputs["platform"])
    folder = budgets.parent / "results/calibration-251"
    folder.mkdir(parents=True, exist_ok=True)
    nav, edge = recordings(corpus, platform)
    tools = inputs["tools"]
    for path in (nav, edge):
        raw = json.loads(gzip.decompress(path.read_bytes()))
        raw["fixture"] = inputs["fixture"]
        if path == nav and platform == "darwin-arm64":
            raw["tools"]["go"]["sha256"] = tools["goExecutableSHA256"]
            raw["tools"]["backend"]["sha256"] = tools["backendExecutableSHA256"]
            raw["tools"]["backendManifestSHA256"] = tools["backendManifestSHA256"]
            raw["tools"]["oracleSHA256"] = inputs["oracleSHA256"]
        else:
            raw.update(tools=tools, oracleSHA256=inputs["oracleSHA256"],
                       backendManifestSHA256=tools["backendManifestSHA256"])
        (folder / path.name).write_bytes(gzip.compress(json.dumps(raw).encode()))
    record = budget.freeze(corpus, platform, folder / nav.name, folder / edge.name)
    path = budgets / f"{corpus}-{platform}.json"
    scale.dump(path, record)
    return path


class CorpusBudgetTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name)
        self.navigation = self.work / "nav.json"
        self.boundary = self.work / "edge.json"

    def unpack(self, platform="linux-amd64"):
        nav, edge = recordings("tailscale", platform)
        self.navigation.write_bytes(gzip.decompress(nav.read_bytes()))
        self.boundary.write_bytes(gzip.decompress(edge.read_bytes()))
        return scale.read_manifest(self.navigation), scale.read_manifest(self.boundary)

    def test_all_four_original_budgets_reproduce(self):
        for corpus in budget.NEW_CORPORA:
            for platform in budget.PLATFORMS:
                with self.subTest(corpus=corpus, platform=platform):
                    expected = scale.read_manifest(budget.budget_path(corpus, platform))
                    nav, edge = recordings(corpus, platform)
                    self.navigation.write_bytes(gzip.decompress(nav.read_bytes()))
                    self.boundary.write_bytes(gzip.decompress(edge.read_bytes()))
                    record = budget.freeze(corpus, platform, self.navigation, self.boundary,
                                           now=datetime.fromisoformat(expected["frozenAt"]))
                    self.assertEqual(record, expected)
                    self.assertEqual(record["calibration"]["navigationSHA256"], scale.digest(self.navigation))
                    self.assertEqual(record["calibration"]["boundarySHA256"], scale.digest(self.boundary))
                    self.assertFalse(record["calibration"]["brokerStarted"])
                    self.assertEqual(budget.load(corpus, platform), dict(
                        record, sha256=scale.digest(budget.budget_path(corpus, platform))))

    def test_platform_and_corpus_must_match_both_recordings(self):
        for source, other in (("linux-amd64", "darwin-arm64"), ("darwin-arm64", "linux-amd64")):
            with self.subTest(source=source):
                self.unpack(source)
                with self.assertRaisesRegex(ValueError, "platform"):
                    budget.freeze("tailscale", other, self.navigation, self.boundary)
                with self.assertRaisesRegex(ValueError, "corpus"):
                    budget.freeze("kubernetes", source, self.navigation, self.boundary)
                self.boundary.write_bytes(gzip.decompress(recordings("tailscale", other)[1].read_bytes()))
                with self.assertRaisesRegex(ValueError, "platform"):
                    budget.freeze("tailscale", source, self.navigation, self.boundary)

    def test_rejects_truncated_or_duplicate_rounds(self):
        for platform in budget.PLATFORMS:
            for kind, width in (("navigation", 1), ("boundary", 4)):
                for change in ("missing", "extra", "duplicated", "boolean"):
                    with self.subTest(platform=platform, kind=kind, change=change):
                        self.unpack(platform)
                        path = getattr(self, kind)
                        raw = scale.read_manifest(path)
                        rows = raw["observations"]
                        if change == "missing":
                            del rows[width:]
                        elif change == "extra":
                            rows.extend(rows[:width])
                        elif change == "boolean":
                            rows[0]["repeat"] = False
                        else:
                            rows[-1] = rows[0]
                        scale.dump(path, raw)
                        with self.assertRaises(ValueError):
                            budget.freeze("tailscale", platform, self.navigation, self.boundary)

    def test_rejects_incompatible_controls(self):
        for platform in budget.PLATFORMS:
            for name in ("fixture", "sdk", "backend", "manifest", "oracle"):
                with self.subTest(platform=platform, name=name):
                    _, edge = self.unpack(platform)
                    mismatch = "0" * 64
                    if name == "fixture":
                        edge["fixture"]["manifestSHA256"] = mismatch
                    elif name == "sdk":
                        edge["fixture"]["goExecutableSHA256"] = edge["tools"]["goExecutableSHA256"] = mismatch
                    elif name == "backend":
                        edge["tools"]["backendExecutableSHA256"] = mismatch
                    elif name == "manifest":
                        edge["backendManifestSHA256"] = edge["tools"]["backendManifestSHA256"] = mismatch
                    else:
                        edge["oracleSHA256"] = mismatch
                    scale.dump(self.boundary, edge)
                    with self.assertRaises(ValueError):
                        budget.freeze("tailscale", platform, self.navigation, self.boundary)
    def test_incomplete_or_failed_observations(self):
        for kind, defect, change in (
                ("navigation", "candidate arm", lambda row: row.update(arm="shared-engine")),
                ("navigation", "failure", lambda row: row.update(failure="timed out")),
                ("navigation", "OOM", lambda row: row.update(oomKills=1)),
                ("navigation", "boolean memory", lambda row: row.update(steadyPSSBytes=False)),
                ("navigation", "incomplete admissions", lambda row: row["initial"].pop()),
                ("navigation", "answer before readiness", lambda row: row["initial"][0].update(firstCorrectMs=0.1)),
                ("navigation", "missing setup time", lambda row: row["initial"][0].pop("initializeMs")),
                ("navigation", "negative latency", lambda row: row["initial"][0].update(firstCorrectMs=-1)),
                ("navigation", "short warm sequence", lambda row: row["warm"][1].pop()),
                ("navigation", "different warm result", lambda row: row["warm"][0][0].update(answerSHA256="0" * 64)),
                ("boundary", "incomplete round", lambda row: row.update(complete=False)),
                ("boundary", "early start", lambda row: row["initial"][1].update(scheduledOffsetMs=0)),
                ("boundary", "short background sequence", lambda row: row["boundary"]["background"].pop()),
                ("boundary", "missing added pair", lambda row: row["boundary"]["added"]["pairs"].pop()),
                ("boundary", "early answer", lambda row: row["boundary"]["added"].update(firstCorrectMs=0.001)),
                ("boundary", "short window", lambda row: row["boundary"].update(elapsedMs=0.001)),
                ("boundary", "missing duration", lambda row: row["boundary"]["added"]["pairs"][0].pop("ms")),
                ("boundary", "missing CPU", lambda row: row["boundary"].update(cpuSeconds=None)),
                ("boundary", "incorrect CPU", lambda row: row["boundary"].update(cpuSeconds=999))):
            with self.subTest(kind=kind, defect=defect):
                nav, edge = self.unpack()
                raw = nav if kind == "navigation" else edge
                change(next(row for row in raw["observations"] if row["scenario"] != "ten-only"))
                scale.dump(getattr(self, kind), raw)
                with self.assertRaises(ValueError):
                    budget.freeze("tailscale", "linux-amd64", self.navigation, self.boundary)

    def test_invalid_mac_controls(self):
        for changes in (dict(editors=1), dict(mode="shared-engine"), dict(verifiedQueryPairs=99),
                        dict(steadyPhysicalFootprintBytes=0), dict(complete=False)):
            with self.subTest(changes=changes):
                nav, _ = self.unpack("darwin-arm64")
                nav["observations"][-1].update(changes)
                scale.dump(self.navigation, nav)
                with self.assertRaises(ValueError):
                    budget.freeze("tailscale", "darwin-arm64", self.navigation, self.boundary)

    def test_retained_controls_bind_the_budget(self):
        _, inputs = self.unpack()
        budgets = self.work / "engine-budgets"
        budgets.mkdir()
        with mock.patch.object(budget, "BUDGETS", budgets):
            def limits():
                return budget.frozen_limits("tailscale", inputs["platform"], inputs=inputs)
            self.assertEqual(limits()[1]["status"], "BLOCKED")
            path = write_test_budget(budgets, inputs)
            original = scale.read_manifest(path)
            self.assertEqual(limits()[1]["status"], "PASS")
            for changes in ({"corpus": "kubernetes"}, {"platform": "darwin-arm64"},
                            {"limits": dict(budget.LIMITS, steadyMemory=0.8)}, {"frozenAt": "2026-01-01"},
                            {"calibration": {}}, {"calibration": dict(original["calibration"], brokerStarted=0)}):
                with self.subTest(changes=changes):
                    scale.dump(path, dict(original, **changes))
                    with self.assertRaisesRegex(ValueError, "invalid frozen budget"):
                        limits()
            scale.dump(path, original)
            control = self.work / "results/calibration-251" / recordings("tailscale", "linux-amd64")[0].name
            content = gzip.decompress(control.read_bytes())
            control.unlink()
            with self.assertRaisesRegex(ValueError, "invalid frozen budget"):
                limits()
            # Even changing only whitespace leaves the medians intact but changes the digest.
            for value in (b"bad gzip", gzip.compress(content)[:-3], gzip.compress(content + b" "),
                          gzip.compress(b'{"arms":[],' + content.lstrip()[1:])):
                control.write_bytes(value)
                with self.assertRaisesRegex(ValueError, "invalid frozen budget"):
                    limits()

    def test_platform_names(self):
        self.assertEqual(budget.platform_name({"os": "Linux", "arch": "x86_64"}), "linux-amd64")
        self.assertEqual(budget.platform_name({"os": "Darwin", "arch": "arm64"}), "darwin-arm64")
        self.assertEqual(budget.platform_name({"os": "darwin", "architecture": "arm64"}), "darwin-arm64")
        self.assertIsNone(budget.platform_name({"os": "Darwin", "arch": "x86_64"}))


if __name__ == "__main__":
    unittest.main()
