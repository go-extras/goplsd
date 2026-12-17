"""Freeze and read the budgets of shared-engine cells on corpora added by #239.

#239 and #251 require a budget for each new corpus, frozen after a
calibration that runs only the baseline and before any candidate timing; a
missing budget blocks the performance verdict. The limits are the ratio
budgets of docs/shared-engine-qualification.md. The calibration records what
the baseline needs on this corpus and host, so a later paired run shows
whether its own baseline drifted from the frozen one.

    python3 scripts/engine_corpus_budget.py tailscale --platform linux-amd64 \\
        --navigation baseline-nav.json --boundary baseline-boundary.json \\
        --output research/qualification/engine-budgets/tailscale-linux-amd64.json
"""

import argparse
from datetime import datetime, timezone
import json
from pathlib import Path
import statistics

import scale

NEW_CORPORA = ("tailscale", "kubernetes")
PLATFORMS = ("linux-amd64", "darwin-arm64")
BASELINE = "shared-gopls"
LIMITS = {"steadyMemory": 0.70, "firstCorrect": 1.10,
          "incrementalCPU": {"identical": 0.50, "body": 0.50, "api": 1.00}}
BUDGETS = Path(__file__).resolve().parents[1] / "research/qualification/engine-budgets"


def budget_path(corpus, platform):
    return BUDGETS / f"{corpus}-{platform}.json"


def platform_name(recorded):
    """Map a recording's platform field to a budget platform, or None."""
    system, machine = recorded.get("os", ""), recorded.get("arch", recorded.get("architecture"))
    return {("linux", "x86_64"): "linux-amd64", ("linux", "amd64"): "linux-amd64",
            ("darwin", "arm64"): "darwin-arm64"}.get((system.lower(), machine))


def frozen_limits(corpus, recorded):
    """Return the limits for a new corpus and the budget record to publish with the verdict.

    The limits are None when no budget was frozen for the corpus on this platform.
    """
    platform = platform_name(recorded)
    budget = load(corpus, platform) if platform else None
    if budget is None:
        return None, {"status": "BLOCKED", "reason": f"no frozen {corpus} budget for {platform or recorded}"}
    return budget["limits"], {"status": "PASS", "sha256": budget["sha256"], "frozenAt": budget["frozenAt"],
                              "calibration": budget["calibration"]}


def load(corpus, platform):
    """Return the frozen budget with its digest, or None when none was committed."""
    path = budget_path(corpus, platform)
    if not path.is_file():
        return None
    data = scale.read_manifest(path)
    calibration = data.get("calibration")
    if (data.get("format") != 1 or data.get("corpus") != corpus or data.get("platform") != platform
            or data.get("limits") != LIMITS or not isinstance(data.get("frozenAt"), str)
            or not isinstance(calibration, dict) or not calibration.get("navigationSHA256")
            or not calibration.get("boundarySHA256")):
        raise ValueError(f"invalid frozen budget for {corpus} on {platform}")
    return dict(data, sha256=scale.digest(path))


def baseline_rows(raw, key):
    rows = [row for row in raw["observations"] if row.get(key) == BASELINE]
    if not rows or len(rows) != len(raw["observations"]):
        raise ValueError("a calibration records only the baseline")
    if any("failure" in row or row.get("complete") is False or row.get("oomKills") for row in rows):
        raise ValueError("a calibration observation failed")
    return rows


def navigation(raw):
    mac = "mode" in raw["observations"][0]
    rows = baseline_rows(raw, "mode" if mac else "arm")
    memory = [row["steadyPhysicalFootprintBytes" if mac else "steadyPSSBytes"] for row in rows]
    attachments = [[item["firstCorrectMs"] for item in row["initial"]] for row in rows]
    if len({len(item) for item in attachments}) != 1:
        raise ValueError("calibration observations admitted different worktree counts")
    return {"observations": len(rows), "contexts": len(attachments[0]),
            "memoryMetric": "physicalFootprintBytes" if mac else "pssBytes",
            "steadyMemoryBytes": statistics.median(memory),
            "firstCorrectMs": [statistics.median(values) for values in zip(*attachments)]}


def boundary(raw):
    rows = baseline_rows(raw, "arm")
    cpu = {(row["repeat"], row["scenario"]): row["boundary"].get("cpuSeconds") for row in rows}
    result = {}
    for scenario in LIMITS["incrementalCPU"]:
        increments = []
        for repeat in sorted({repeat for repeat, _ in cpu}):
            before, after = cpu.get((repeat, "ten-only")), cpu.get((repeat, scenario))
            if not all(type(value) in (int, float) and value >= 0 for value in (before, after)):
                raise ValueError("a calibration round lacks a CPU reading")
            increments.append(after - before)
        result[scenario] = statistics.median(increments)
    return {"observations": len(rows), "incrementalCPUSeconds": result}


def freeze(corpus, platform, navigation_path, boundary_path, now=None):
    nav, edge = (json.loads(path.read_text(encoding="utf-8")) for path in (navigation_path, boundary_path))
    for raw in (nav, edge):
        if raw["fixture"]["corpus"] != corpus:
            raise ValueError("a calibration recorded a different corpus")
    return {"format": 1, "corpus": corpus, "platform": platform,
            "frozenAt": (now or datetime.now(timezone.utc)).isoformat(),
            "rule": "docs/shared-engine-qualification.md#budgets", "limits": LIMITS,
            "calibration": {"navigationSHA256": scale.digest(navigation_path), "navigation": navigation(nav),
                            "boundarySHA256": scale.digest(boundary_path), "boundary": boundary(edge),
                            "brokerStarted": False}}


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("corpus", choices=NEW_CORPORA)
    parser.add_argument("--platform", choices=PLATFORMS, required=True)
    parser.add_argument("--navigation", type=Path, required=True, help="baseline-only ten-worktree recording")
    parser.add_argument("--boundary", type=Path, required=True, help="baseline-only ten-to-eleven recording")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    budget = freeze(args.corpus, args.platform, args.navigation, args.boundary)
    with args.output.open("x", encoding="utf-8") as output:
        output.write(json.dumps(budget, indent=2, sort_keys=True) + "\n")


if __name__ == "__main__":
    main()
