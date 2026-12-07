"""Reduce the schema 2 #44 run to the verdicts of its rule.

The rule is in docs/persistent-index-restart.md, "Decision rule for the
#44 gates with the schema 2 store". The store criteria use the ratio of
the arms' medians. The recorded #44 run uses the median of the five
per-repeat ratios to shared gopls, with total CPU in the frozen protocol.
The requested incremental CPU comparison is reported separately after
subtracting matched ten-only controls. The 300 ms gate uses the pooled p95
of the store arm's requests.

Usage: python3 research/qualification/store_44_gates.py <directory with the raw results>
"""

import json
import math
from pathlib import Path
import statistics
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))
import scale_indexed_report as report  # noqa: E402

base = Path(sys.argv[1])
PREFIX = "store-s2-"
SHARED, BATCH, BATCH_STORE = "shared-gopls", "indexed-batch", "indexed-batch-store"
SINGLE, SINGLE_STORE = "indexed-mcp", "indexed-mcp-store"
STORE_LIMIT, LATENCY_LIMIT, CPU_LIMIT, MEMORY_REDUCTION, OPERATION_MS = 1.10, 1.10, 0.5, 0.30, 300


def load(name):
    return json.loads((base / name).read_text(encoding="utf-8"))


def by_arm_and_repeat(raw):
    cells = {}
    for row in raw["observations"]:
        if not row["complete"]:
            raise ValueError(f"incomplete cell: {row['arm']} repeat {row['repeat']}: {row.get('failure')}")
        report.validated(row, raw)
        cells.setdefault(row["arm"], {})[row["repeat"]] = row
    return cells


def first_correct(row):
    return sum(item["elapsedMs"] for item in row["initial"]) / 1000


BATCH_VALUES = {
    "steadyPSSMiB": lambda row: row["steadyPSSBytes"] / report.MIB,
    "firstCorrectSeconds": first_correct,
    "pairP50Ms": lambda row: report.cell_percentile(row, .5),
    "pairP95Ms": lambda row: report.cell_p95(row),
}


def batch(raw, label):
    cells = by_arm_and_repeat(raw)
    repeats = sorted(cells[SHARED])
    if any(sorted(cells[arm]) != repeats or len(repeats) != 5 for arm in (SHARED, BATCH, BATCH_STORE)):
        raise ValueError(f"{label}: every arm needs the same five repeats")
    stores = [cells[BATCH_STORE][r].get("service", {}).get("artifactStore") or {} for r in repeats]
    result = {"cohort": label, "repeats": len(repeats),
              "storeWriter": [{key: store.get(key) for key in ("saved", "failed", "dropped", "pending")}
                              for store in stores]}
    for name, value in BATCH_VALUES.items():
        values = {arm: [value(cells[arm][r]) for r in repeats] for arm in (SHARED, BATCH, BATCH_STORE)}
        medians = {arm: statistics.median(items) for arm, items in values.items()}
        paired = [store / shared for store, shared in zip(values[BATCH_STORE], values[SHARED], strict=True)]
        result[name] = {"medians": medians, "storeRatio": medians[BATCH_STORE] / medians[BATCH],
                        "pairedSharedRatios": paired, "sharedRatio": statistics.median(paired)}
    result["storeCriteria"] = {
        name: result[name]["storeRatio"] <= STORE_LIMIT for name in BATCH_VALUES
    }
    result["frozenGates"] = {
        "memoryReduction": 1 - result["steadyPSSMiB"]["sharedRatio"] >= MEMORY_REDUCTION,
        "firstCorrect": result["firstCorrectSeconds"]["sharedRatio"] <= LATENCY_LIMIT,
        "pairP50": result["pairP50Ms"]["sharedRatio"] <= LATENCY_LIMIT,
        "pairP95": result["pairP95Ms"]["sharedRatio"] <= LATENCY_LIMIT,
    }
    result["writerClean"] = all(item["failed"] == 0 and item["dropped"] == 0 and (item["saved"] or 0) > 0
                                for item in result["storeWriter"])
    return result


def boundary():
    cpu = {}
    for number in range(1, 6):
        for mode in ("off", "on"):
            raw = load(f"{PREFIX}boundary-{mode}-{number}-ptah-linux-amd64.json")
            if raw["experimentalArtifactStore"] != (mode == "on"):
                raise ValueError(f"boundary {mode} {number} has the wrong store setting")
            for row in raw["observations"]:
                if not row.get("complete"):
                    raise ValueError(f"incomplete boundary cell {mode} {number} {row['arm']} {row['scenario']}")
                arm = row["arm"] + ("-store" if mode == "on" else "")
                cpu.setdefault(arm, {}).setdefault(row["scenario"], {})[number] = row["boundary"]["cpuSeconds"]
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


def operations():
    result = []
    for operation in ("definition", "references"):
        for rounds in (1, 8):
            raw = load(f"{PREFIX}{operation}-{rounds}-ptah-linux-amd64.json")
            cells = by_arm_and_repeat(raw)
            pooled = {}
            cell_p95 = {}
            for arm in (SINGLE, SINGLE_STORE):
                rows = [cells[arm][r] for r in sorted(cells[arm])]
                if len(rows) != 5:
                    raise ValueError(f"{operation} {rounds}: {arm} needs five cells")
                values = sorted(query["ms"] for row in rows for client in row["warm"] for query in client)
                pooled[arm] = {"n": len(values), "p95": values[math.ceil(.95 * len(values)) - 1]}
                cell_p95[arm] = statistics.median(report.cell_p95(row) for row in rows)
            result.append({
                "operation": operation, "requestsPerAgent": rounds, "pooledP95Ms": pooled,
                "medianCellP95Ms": cell_p95, "storeCellP95Ratio": cell_p95[SINGLE_STORE] / cell_p95[SINGLE],
                "frozenGate": pooled[SINGLE_STORE]["p95"] <= OPERATION_MS,
            })
    return result


summary = {}
for name, label in ((f"{PREFIX}batch-ptah-linux-amd64.json", "clean"),
                    (f"{PREFIX}batch-diverged-ptah-linux-amd64.json", "diverged")):
    if (base / name).exists():
        summary[label] = batch(load(name), label)
if all((base / f"{PREFIX}boundary-{mode}-{n}-ptah-linux-amd64.json").exists()
       for mode in ("off", "on") for n in range(1, 6)):
    summary["boundary"] = boundary()
if all((base / f"{PREFIX}{op}-{rounds}-ptah-linux-amd64.json").exists()
       for op in ("definition", "references") for rounds in (1, 8)):
    summary["operations"] = operations()
print(json.dumps(summary, indent=2))
