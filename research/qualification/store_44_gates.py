"""Reduce the schema 2 #44 run to the verdicts of its rule.

The rule is in docs/persistent-index-restart.md, "Decision rule for the
#44 gates with the schema 2 store". The store criteria use the ratio of
the arms' medians. The recorded #44 run uses the median of the five
per-repeat ratios to shared gopls, with total CPU in the frozen protocol.
The requested incremental CPU comparison is reported separately after
subtracting matched ten-only controls. The 300 ms gate uses the pooled p95
of the store arm's requests.

Usage: python3 research/qualification/store_44_gates.py <raw directory> [--target darwin-arm64]
"""

import argparse
import json
import math
from pathlib import Path
import statistics
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))
import scale_indexed_report as report  # noqa: E402

PREFIX = "store-s2-"
SHARED, BATCH, BATCH_STORE = "shared-gopls", "indexed-batch", "indexed-batch-store"
SINGLE, SINGLE_STORE = "indexed-mcp", "indexed-mcp-store"
STORE_LIMIT, LATENCY_LIMIT, CPU_LIMIT, MEMORY_REDUCTION, OPERATION_MS = 1.10, 1.10, 0.5, 0.30, 300


def load(base, name, target):
    raw = json.loads((base / name).read_text(encoding="utf-8"))
    platform = raw["platform"]
    arch = platform.get("arch") or platform["architecture"]
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(arch, arch)
    os_name = platform["os"].lower()
    if f"{os_name}-{arch}" != target:
        raise ValueError(f"{name}: platform does not match {target}")
    return raw


def darwin_inputs(raw):
    tools = raw["tools"]
    if raw["fixture"]["corpus"] != "ptah":
        raise ValueError("the #44 macOS comparison requires the Ptah fixture")
    if "broker" in raw:
        return (raw["fixture"], raw["broker"]["sha256"], tools["backendExecutableSHA256"],
                tools["goExecutableSHA256"], raw["backendManifestSHA256"], raw["oracleSHA256"])
    return (raw["fixture"], tools["broker"]["sha256"], tools["backend"]["sha256"],
            tools["go"]["sha256"], tools["backendManifestSHA256"], tools["oracleSHA256"])


def writer_observed(store, *, settled=True):
    return (store.get("failed") == store.get("dropped") == 0 and (store.get("saved") or 0) > 0
            and (not settled or store.get("pending") == 0))


def darwin_guard_valid(guard):
    return (guard and guard["validProductSamples"] > 0 and guard["minSampledFree"] >= guard["stopFloor"]
            and guard["peakPerProcessFDs"] <= 224 and "stopReason" not in guard)


def darwin_cell(row, raw):
    expected_clients = 10
    if (raw.get("memoryMetric") != "physical-footprint" or raw["contexts"] != expected_clients
            or raw["clientsPerContext"] != 1 or raw["repetitions"] != 5 or raw.get("seedCleanBase")
            or row["agentClients"] != expected_clients or row["editors"] != 0
            or any(len(row[key]) != expected_clients for key in ("attachMs", "initial", "warm"))):
        raise ValueError("Darwin observation has an invalid workload")
    rounds = raw["roundsPerContext"]
    operation = raw.get("operation")
    if any(len(initial["queries"]) != 2 for initial in row["initial"]):
        raise ValueError("Darwin observation lacks two verified first answers per agent")
    memory = [sample["physicalFootprintBytes"] for sample in row["steady"]]
    if (len(memory) != 5 or any(not value or value <= 0 for value in memory)
            or statistics.median(memory) != row["steadyPhysicalFootprintBytes"]
            or max(memory) > row["sampledPeakPhysicalFootprintBytes"]
            or not darwin_guard_valid(row.get("descriptorGuard"))):
        raise ValueError("Darwin observation lacks valid footprint or descriptor evidence")
    if row["mode"] in (BATCH, BATCH_STORE, SINGLE, SINGLE_STORE):
        service = row.get("service") or {}
        if (service.get("indexedContexts") != expected_clients or service.get("mcpClients") != expected_clients
                or any(service.get(key) != 0 for key in ("nativeBackends", "nativeSessions", "editorSessions"))):
            raise ValueError("Darwin observation has an unexpected indexed process topology")
    initial = [{**item, "pairs": item["queries"]} for item in row["initial"]]
    report.validate_queries(initial, row["warm"], rounds, operation)


def by_arm_and_repeat(raw):
    cells = {}
    darwin = raw["platform"]["os"].lower() == "darwin"
    for row in raw["observations"]:
        arm, repeat = row["mode"] if darwin else row["arm"], row["repeat"]
        if "failure" in row or not darwin and not row["complete"]:
            raise ValueError(f"incomplete cell: {arm} repeat {repeat}: {row.get('failure')}")
        if darwin:
            darwin_cell(row, raw)
        else:
            report.validated(row, raw)
        repeats = cells.setdefault(arm, {})
        if repeat in repeats:
            raise ValueError(f"duplicate cell: {arm} repeat {repeat}")
        repeats[repeat] = row
    return cells


def first_correct(row):
    if "attachMs" in row:
        return sum(row["attachMs"]) / 1000
    return sum(item["elapsedMs"] for item in row["initial"]) / 1000


BATCH_VALUES = {
    "firstCorrectSeconds": first_correct,
    "pairP50Ms": lambda row: report.cell_percentile(row, .5),
    "pairP95Ms": lambda row: report.cell_p95(row),
}


def batch(raw, label):
    if raw["platform"]["os"].lower() == "darwin":
        if raw.get("operation") or raw["roundsPerContext"] != 8 or raw["worktreeState"] != {"clean": "identical", "diverged": "diverged"}[label]:
            raise ValueError(f"{label}: wrong Darwin batch workload")
        memory, memory_field = "steadyPhysicalFootprintMiB", "steadyPhysicalFootprintBytes"
    else:
        memory, memory_field = "steadyPSSMiB", "steadyPSSBytes"
    measures = {memory: lambda row: row[memory_field] / report.MIB, **BATCH_VALUES}
    cells = by_arm_and_repeat(raw)
    repeats = sorted(cells[SHARED])
    if any(sorted(cells[arm]) != repeats or len(repeats) != 5 for arm in (SHARED, BATCH, BATCH_STORE)):
        raise ValueError(f"{label}: every arm needs the same five repeats")
    stores = [cells[BATCH_STORE][r].get("service", {}).get("artifactStore") or {} for r in repeats]
    result = {"cohort": label, "repeats": len(repeats),
              "storeWriter": [{key: store.get(key) for key in ("saved", "failed", "dropped", "pending")}
                              for store in stores]}
    for name, value in measures.items():
        values = {arm: [value(cells[arm][r]) for r in repeats] for arm in (SHARED, BATCH, BATCH_STORE)}
        medians = {arm: statistics.median(items) for arm, items in values.items()}
        paired = [store / shared for store, shared in zip(values[BATCH_STORE], values[SHARED], strict=True)]
        result[name] = {"medians": medians, "storeRatio": medians[BATCH_STORE] / medians[BATCH],
                        "pairedSharedRatios": paired, "sharedRatio": statistics.median(paired)}
    result["storeCriteria"] = {
        name: result[name]["storeRatio"] <= STORE_LIMIT for name in measures
    }
    result["frozenGates"] = {
        "memoryReduction": 1 - result[memory]["sharedRatio"] >= MEMORY_REDUCTION,
        "firstCorrect": result["firstCorrectSeconds"]["sharedRatio"] <= LATENCY_LIMIT,
        "pairP50": result["pairP50Ms"]["sharedRatio"] <= LATENCY_LIMIT,
        "pairP95": result["pairP95Ms"]["sharedRatio"] <= LATENCY_LIMIT,
    }
    result["writerClean"] = all(writer_observed(item) for item in result["storeWriter"])
    return result


def boundary(base, target, expected=None):
    cpu = {}
    for number in range(1, 6):
        for mode in ("off", "on"):
            raw = load(base, f"{PREFIX}boundary-{mode}-{number}-ptah-{target}.json", target)
            if raw["experimentalArtifactStore"] != (mode == "on"):
                raise ValueError(f"boundary {mode} {number} has the wrong store setting")
            if expected is not None and darwin_inputs(raw) != expected:
                raise ValueError(f"boundary {mode} {number} uses different qualification inputs")
            required_arms = {SINGLE, SHARED} if mode == "off" else {SINGLE}
            required = {(arm, scenario) for arm in required_arms for scenario in ("ten-only", "identical", "body")}
            observed = set()
            for row in raw["observations"]:
                if not row.get("complete"):
                    raise ValueError(f"incomplete boundary cell {mode} {number} {row['arm']} {row['scenario']}")
                cell = row["arm"], row["scenario"]
                if cell in observed:
                    raise ValueError(f"duplicate boundary cell {mode} {number} {cell}")
                observed.add(cell)
                if expected is not None and not darwin_guard_valid(row.get("descriptorGuard")):
                    raise ValueError(f"boundary {mode} {number} lacks valid descriptor evidence")
                if expected is not None and mode == "on" and not writer_observed(
                    (row.get("serviceAfter") or {}).get("artifactStore") or {}, settled=False
                ):
                    raise ValueError(f"boundary {mode} {number} lacks a clean active writer")
                arm = row["arm"] + ("-store" if mode == "on" else "")
                cpu.setdefault(arm, {}).setdefault(row["scenario"], {})[number] = row["boundary"]["cpuSeconds"]
            if observed != required:
                raise ValueError(f"boundary {mode} {number} lacks the three scenarios per arm")
    result = {}
    for scenario in ("identical", "body"):
        store, indexed, shared = (cpu[arm][scenario] for arm in ("indexed-mcp-store", "indexed-mcp", SHARED))
        controls = {arm: cpu[arm]["ten-only"] for arm in cpu}
        numbers = sorted(shared)
        paired = [store[n] / shared[n] for n in numbers]
        increments = {
            arm: [cpu[arm][scenario][n] - controls[arm][n] for n in numbers]
            for arm in cpu
        }
        incremental = {arm: statistics.median(values) for arm, values in increments.items()}
        store_increment = incremental["indexed-mcp-store"]
        shared_increment = incremental[SHARED]
        if store_increment < 0 or shared_increment <= 0:
            raise ValueError(f"{scenario}: the median increments do not define a valid CPU comparison")
        incremental_shared_ratio = store_increment / shared_increment
        paired_incremental_ratio = None
        if all(value > 0 for value in increments[SHARED]):
            paired_incremental_ratio = statistics.median(
                store_value / shared_value for store_value, shared_value
                in zip(increments["indexed-mcp-store"], increments[SHARED], strict=True))
        result[scenario] = {
            "medianCPUSeconds": {arm: statistics.median(cpu[arm][scenario].values()) for arm in cpu},
            "medianTenOnlyCPUSeconds": {arm: statistics.median(values.values()) for arm, values in controls.items()},
            "medianIncrementalCPUSeconds": incremental,
            "incrementalSharedRatio": incremental_shared_ratio,
            "incrementalPairedSharedRatio": paired_incremental_ratio,
            "incrementalGate": incremental_shared_ratio <= CPU_LIMIT,
            "storeRatio": statistics.median(store.values()) / statistics.median(indexed.values()),
            "pairedSharedRatios": paired,
            "sharedRatio": statistics.median(paired),
        }
        result[scenario]["storeCriterion"] = result[scenario]["storeRatio"] <= STORE_LIMIT
        result[scenario]["frozenGate"] = result[scenario]["sharedRatio"] <= CPU_LIMIT
    return result


def operations(base, target, expected=None):
    result = []
    for operation in ("definition", "references"):
        for rounds in (1, 8):
            raw = load(base, f"{PREFIX}{operation}-{rounds}-ptah-{target}.json", target)
            if expected is not None:
                if darwin_inputs(raw) != expected:
                    raise ValueError(f"{operation} {rounds} uses different qualification inputs")
                if raw.get("operation") != operation or raw["roundsPerContext"] != rounds or raw["worktreeState"] != "identical":
                    raise ValueError(f"{operation} {rounds} has the wrong Darwin workload")
            cells = by_arm_and_repeat(raw)
            pooled = {}
            cell_p95 = {}
            arms = (SINGLE, SINGLE_STORE, SHARED) if expected is not None else (SINGLE, SINGLE_STORE)
            for arm in arms:
                rows = [cells[arm][r] for r in sorted(cells[arm])]
                if len(rows) != 5:
                    raise ValueError(f"{operation} {rounds}: {arm} needs five cells")
                if expected is not None and arm == SINGLE_STORE and not all(
                    writer_observed((row.get("service") or {}).get("artifactStore") or {}) for row in rows
                ):
                    raise ValueError(f"{operation} {rounds}: store arm lacks a clean active writer")
                values = sorted(query["ms"] for row in rows for client in row["warm"] for query in client)
                pooled[arm] = {"n": len(values), "p95": values[math.ceil(.95 * len(values)) - 1]}
                cell_p95[arm] = statistics.median(report.cell_p95(row) for row in rows)
            result.append({
                "operation": operation, "requestsPerAgent": rounds, "pooledP95Ms": pooled,
                "medianCellP95Ms": cell_p95, "storeCellP95Ratio": cell_p95[SINGLE_STORE] / cell_p95[SINGLE],
                "frozenGate": pooled[SINGLE_STORE]["p95"] <= OPERATION_MS,
            })
    return result


def summarize(base, target):
    summary = {}
    expected = None
    darwin = target.startswith("darwin-")
    for name, label in ((f"{PREFIX}batch-ptah-{target}.json", "clean"),
                        (f"{PREFIX}batch-diverged-ptah-{target}.json", "diverged")):
        if darwin or (base / name).exists():
            raw = load(base, name, target)
            if darwin:
                identity = darwin_inputs(raw)
                if expected is not None and identity != expected:
                    raise ValueError(f"{label} batch uses different qualification inputs")
                expected = identity
            summary[label] = batch(raw, label)
    if darwin or all((base / f"{PREFIX}boundary-{mode}-{n}-ptah-{target}.json").exists()
                     for mode in ("off", "on") for n in range(1, 6)):
        summary["boundary"] = boundary(base, target, expected)
    if darwin or all((base / f"{PREFIX}{op}-{rounds}-ptah-{target}.json").exists()
                     for op in ("definition", "references") for rounds in (1, 8)):
        summary["operations"] = operations(base, target, expected)
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("raw_directory", type=Path)
    parser.add_argument("--target", choices=("linux-amd64", "darwin-amd64", "darwin-arm64"), default="linux-amd64")
    args = parser.parse_args()
    print(json.dumps(summarize(args.raw_directory, args.target), indent=2))


if __name__ == "__main__":
    main()
