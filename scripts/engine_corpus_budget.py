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
import gzip
import hashlib
import json
from pathlib import Path
import statistics
import zlib

import scale
import shared_index_oracle as oracle
from acceptance_verdict import DIGEST, metric, parse_timestamp, require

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


def frozen_limits(corpus, recorded, *, inputs=None):
    """Return the limits for a new corpus and the budget record to publish with the verdict.

    The limits are None when no budget was frozen for the corpus on this platform.
    """
    platform = platform_name(recorded)
    budget = load(corpus, platform, inputs=inputs) if platform else None
    if budget is None:
        return None, {"status": "BLOCKED", "reason": f"no frozen {corpus} budget for {platform or recorded}"}
    return budget["limits"], {"status": "PASS", "sha256": budget["sha256"], "frozenAt": budget["frozenAt"],
                              "calibration": budget["calibration"]}


def load(corpus, platform, *, inputs=None):
    """Rebuild the budget from its retained controls before trusting any limit."""
    require(corpus in NEW_CORPORA and platform in PLATFORMS, "unknown calibration corpus or platform")
    path = budget_path(corpus, platform)
    if not path.is_file():
        return None
    folder = BUDGETS.parent / "results/calibration-251"
    controls = [folder / f"calib-{corpus}-{kind}-{platform}.json.gz" for kind in ("nav", "boundary")]
    try:
        content = path.read_bytes()
        data = scale.parse_manifest(content.decode("utf-8"), path.name)
        expected = freeze(corpus, platform, *controls, now=parse_timestamp(data["frozenAt"]), inputs=inputs)
        # Preserve the distinction between boolean and numeric fields.
        require(scale.semantic_digest(data) == scale.semantic_digest(expected),
                "record disagrees with the retained calibration")
    except (OSError, KeyError, TypeError, ValueError, OverflowError) as exc:
        raise ValueError(f"invalid frozen budget for {corpus} on {platform}: {exc}") from exc
    return dict(data, sha256=hashlib.sha256(content).hexdigest())


def recording(path):
    data = path.read_bytes()
    if path.suffix == ".gz":
        try:
            data = gzip.decompress(data)
        except (OSError, EOFError, zlib.error) as exc:
            raise ValueError(f"invalid compressed calibration {path.name}") from exc
    return scale.parse_manifest(data.decode("utf-8"), path.name), hashlib.sha256(data).hexdigest()


def identity(raw, platform, *, darwin_navigation=False):
    """Compare the analysis inputs only. The baseline never starts the broker."""
    require(platform_name(raw["platform"]) == platform, "a calibration recorded a different platform")
    tools = raw["tools"]
    if darwin_navigation:
        version = tools["go"]["version"].split()[2]
        sdk, backend = tools["go"]["sha256"], tools["backend"]["sha256"]
        answers = tools["oracleSHA256"]
    else:
        version = tools["goVersion"]
        sdk, backend = tools["goExecutableSHA256"], tools["backendExecutableSHA256"]
        answers = raw["oracleSHA256"]
        require(tools["backendManifestSHA256"] == raw["backendManifestSHA256"],
                "inconsistent calibration backend manifest")
    manifest = tools["backendManifestSHA256"]
    require(all(DIGEST.fullmatch(value) for value in (sdk, backend, answers, manifest)),
            "incomplete calibration tool or oracle digests")
    require(raw["fixture"]["goExecutableSHA256"] == sdk, "inconsistent fixture SDK")
    return raw["fixture"], version, backend, manifest, answers


def baseline_rows(raw, protocol, scenarios, *, mac=False):
    count = protocol["repetitions"]
    key = "mode" if mac else "arm"
    require(raw["format"] == 1 and raw["arms"] == [BASELINE]
            and raw["repetitions" if mac else "repeats"] == count
            and (mac or raw["scenarios"] == scenarios), "expected the full baseline-only schedule")
    rows = raw["observations"]
    expected = {(repeat, case) for repeat in range(count) for case in scenarios}
    for row in rows:
        require(row[key] == BASELINE and "failure" not in row and not row.get("oomKills")
                and row.get("complete", mac) is True, "a calibration observation failed or used another arm")
        cell = row["repeat"], "saved" if mac else row["scenario"]
        require(type(cell[0]) is int and cell in expected, "duplicate or unexpected calibration observation")
        expected.remove(cell)
    require(not expected, "missing calibration observations")
    return rows


def answers(samples):
    result = [sample["answerSHA256"] for sample in samples]
    require(all(DIGEST.fullmatch(value) for value in result), "missing calibration answer digest")
    return result


def check_admission_timing(item, pairs, elapsed, *, indexed=False):
    """Check time to the first verified pair against the client's serial work."""
    init = item.get("initializeMs")
    ready = item.get("workspaceReadyMs")
    if indexed:
        # MCP only times the handshake. LSP readiness already includes it.
        require("workspaceReadyMs" in item and ready is None, "unexpected indexed admission timing")
        ready = init
    first = item.get("firstCorrectMs")
    times = [pair.get("ms") for pair in pairs]
    # The remaining pairs run serially after the first-answer clock stops.
    # Round sums to the driver's monotonic clock resolution (ns in ms).
    require(times and all(metric(value) for value in (init, ready, first, elapsed, *times))
            and init <= ready <= first <= elapsed and first > 0
            and round(ready + times[0], 6) <= first
            and round(first + sum(times[1:]), 6) <= elapsed, "inconsistent worktree admission timing")
    return first


def verify_worktrees(row, protocol, initial, *, mac=False, boundary=False):
    count = protocol["initialWorktrees"]
    rounds = protocol["warmRoundsPerWorktree"]
    require(len(row["initial"]) == len(row["warm"]) == count, "incomplete calibration worktree set")
    if mac:
        require(len(row["attachMs"]) == count, "incorrect macOS attachment count")
    for index, item in enumerate(row["initial"]):
        pairs = item["queries" if mac else "pairs"]
        if boundary:
            require(item["scheduledOffsetMs"] == index * protocol["scheduledInitialAdmissionSpacingSeconds"] * 1000,
                    "incorrect calibration admission schedule")
        else:
            check_admission_timing(item, pairs, row["attachMs"][index] if mac else item.get("elapsedMs"))
        require(answers(pairs) == initial, "inconsistent initial queries")
    warm = [initial[i % len(initial)] for i in range(rounds)]
    require(all(answers(samples) == warm for samples in row["warm"]), "incomplete or inconsistent warm queries")


def navigation(raw, protocol, initial, mac):
    rows = baseline_rows(raw, protocol, ["saved"], mac=mac)
    count, rounds = protocol["initialWorktrees"], protocol["warmRoundsPerWorktree"]
    require(raw["worktreeState"] == "identical", "unexpected calibration worktree state")
    if mac:
        require(raw["contexts"] == count and raw["clientsPerContext"] == 1 and raw["roundsPerContext"] == rounds
                and raw["operation"] is None, "unexpected macOS navigation schedule")
    else:
        require(raw["requestedContexts"] == [count] and raw["variant"] == "identical"
                and raw["smoke"] is False and raw["indexTests"] is False,
                "unexpected navigation schedule")
    for row in rows:
        if mac:
            require(row["editors"] == 0 and row["agentClients"] == row["requestedAgentClients"] == count
                    and row["verifiedQueryPairs"] == count * (len(initial) + rounds),
                    "incomplete macOS navigation calibration")
        else:
            require(row["contexts"] == count and row["oomKills"] == 0, "incomplete navigation calibration")
        verify_worktrees(row, protocol, initial, mac=mac)
    memory = [row["steadyPhysicalFootprintBytes" if mac else "steadyPSSBytes"] for row in rows]
    require(all(metric(value) and value > 0 for value in memory), "missing calibration memory reading")
    attachments = [[item["firstCorrectMs"] for item in row["initial"]] for row in rows]
    return {"observations": len(rows), "contexts": count,
            "memoryMetric": "physicalFootprintBytes" if mac else "pssBytes",
            "steadyMemoryBytes": statistics.median(memory),
            "firstCorrectMs": [statistics.median(values) for values in zip(*attachments)]}


def check_boundary_timing(window):
    """Check completed controls and admissions before either arm contributes a measurement."""
    before, after, used = (window.get(key) for key in ("cpuBeforeSeconds", "cpuAfterSeconds", "cpuSeconds"))
    require(all(metric(value) for value in (before, after, used)) and used == after - before,
            "invalid boundary CPU reading")
    elapsed = window.get("elapsedMs")
    require(metric(elapsed) and elapsed > 0, "missing boundary duration")
    for pair in window["background"]:
        require(metric(pair.get("ms")) and pair["ms"] <= elapsed, "invalid background query duration")

    added = window["added"]
    if added is not None:
        check_admission_timing(added, added["pairs"], added.get("elapsedMs"))
        require(added["elapsedMs"] <= elapsed, "worktree admission timing exceeds the boundary window")
    return used


def boundary(raw, protocol, initial):
    rows = baseline_rows(raw, protocol, ["ten-only", *LIMITS["incrementalCPU"]])
    count = protocol["initialWorktrees"]
    require(raw["initialContexts"] == raw["backgroundPairs"] == count, "unexpected boundary worktree count")
    cpu, variants = {}, {"identical": initial}
    for row in rows:
        verify_worktrees(row, protocol, initial, boundary=True)
        window, case = row["boundary"], row["scenario"]
        require(answers(window["background"]) == [initial[0]] * count, "incomplete background queries")
        added = window["added"]
        if case == "ten-only":
            require(added is None, "ten-only calibration includes an extra worktree")
        else:
            queries = answers(added["pairs"])
            require(len(queries) == len(initial) and queries == variants.setdefault(case, queries),
                    "incomplete or inconsistent eleventh worktree")
        cpu[row["repeat"], case] = check_boundary_timing(window)
    result = {case: statistics.median(cpu[i, case] - cpu[i, "ten-only"] for i in range(protocol["repetitions"]))
              for case in LIMITS["incrementalCPU"]}
    return {"observations": len(rows), "incrementalCPUSeconds": result}


def freeze(corpus, platform, navigation_path, boundary_path, now=None, *, inputs=None):
    require(corpus in NEW_CORPORA and platform in PLATFORMS, "unknown calibration corpus or platform")
    nav, nav_digest = recording(navigation_path)
    edge, edge_digest = recording(boundary_path)
    pin = oracle.engine_manifest(corpus)
    plan = oracle.qualification_protocol(pin)
    protocol, source = plan["comparison"], plan["corpora"][corpus]
    mac = platform == "darwin-arm64"
    try:
        frozen = identity(nav, platform, darwin_navigation=mac)
        fixture, version = frozen[:2]
        require(fixture["corpus"] == corpus and edge["fixture"]["corpus"] == corpus, "wrong calibration corpus")
        require(fixture["revision"] == source["revision"] and version == pin["qualification"]["goVersion"]
                and fixture["manifestSHA256"] == hashlib.sha256(oracle.engine_manifest_bytes(pin)).hexdigest(),
                "calibration does not match the pinned corpus or Go version")
        require(identity(edge, platform) == frozen, "calibration inputs disagree")
        if inputs is not None:
            require(identity(inputs, platform) == frozen, "candidate inputs differ from the calibration")
        initial = answers(nav["observations"][0]["initial"][0]["queries" if mac else "pairs"])
        require(len(initial) == len(source["queries"]), "incomplete calibration query set")
        navigation_result = navigation(nav, protocol, initial, mac)
        boundary_result = boundary(edge, protocol, initial)
    except (KeyError, AttributeError, IndexError, TypeError, OverflowError) as exc:
        raise ValueError(f"malformed calibration: {exc}") from exc
    return {"format": 1, "corpus": corpus, "platform": platform,
            "frozenAt": (now or datetime.now(timezone.utc)).isoformat(),
            "rule": "docs/shared-engine-qualification.md#budgets", "limits": LIMITS,
            "calibration": {"navigationSHA256": nav_digest, "navigation": navigation_result,
                            "boundarySHA256": edge_digest, "boundary": boundary_result,
                            "brokerStarted": False}}


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("corpus", choices=NEW_CORPORA)
    parser.add_argument("--platform", choices=PLATFORMS, required=True)
    parser.add_argument("--navigation", type=Path, required=True, help="baseline-only ten-worktree recording")
    parser.add_argument("--boundary", type=Path, required=True, help="baseline-only ten-to-eleven recording")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    try:
        budget = freeze(args.corpus, args.platform, args.navigation, args.boundary)
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    with args.output.open("x", encoding="utf-8") as output:
        output.write(json.dumps(budget, indent=2, sort_keys=True) + "\n")


if __name__ == "__main__":
    main()
