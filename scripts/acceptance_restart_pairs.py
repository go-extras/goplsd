"""Measure the original restart criteria through a bound campaign profile."""

from datetime import datetime, timezone
from pathlib import Path
import statistics
import subprocess

import acceptance_navigation as navigation
import acceptance_runtime as runtime
from acceptance_verdict import metric as nonnegative
import scale
import scale_index_restart_store as stores


DEFAULT, DISABLED = "default", "explicitly-disabled"
PAIRS = 5


def order(number):
    return [DISABLED, DEFAULT] if number % 2 else [DEFAULT, DISABLED]


def summarize(results):
    """Apply the registered paired ratios and steady-memory limit."""
    if len(results) != PAIRS:
        raise ValueError("the decision needs five complete pairs")
    timings, memory = ("wallMs", "cpuSeconds"), "steadyMemoryBytes"
    medians = {}
    savings = []
    for number, result in enumerate(results, 1):
        if result["pair"] != number or result["order"] != order(number):
            raise ValueError("the restart pairs do not alternate in recorded order")
        arms = result["arms"]
        if set(arms) != {DEFAULT, DISABLED}:
            raise ValueError("a pair lacks the default or explicitly disabled arm")
        for mode, arm in arms.items():
            observations = [arm["startup"][key] for key in timings] + [arm[memory]]
            if (arm["status"] != "PASS" or arm["mode"] != mode
                    or any(not nonnegative(value) or value == 0 for value in observations)):
                raise ValueError("a restart arm lacks validated timings or physical memory")
        savings.append({metric: 1 - arms[DEFAULT]["startup"][metric] / arms[DISABLED]["startup"][metric]
                        for metric in timings})
    for mode in (DEFAULT, DISABLED):
        rows = [pair["arms"][mode] for pair in results]
        medians[mode] = {key: statistics.median(row["startup"][key] for row in rows) for key in timings}
        medians[mode][memory] = statistics.median(row[memory] for row in rows)
    median_savings = {metric: statistics.median(pair[metric] for pair in savings) for metric in timings}
    memory_ratio = medians[DEFAULT][memory] / medians[DISABLED][memory]
    criteria = {"wallSaving": median_savings["wallMs"] >= stores.MINIMUM_SAVING,
                "cpuSaving": median_savings["cpuSeconds"] >= stores.MINIMUM_SAVING,
                "steadyMemory": memory_ratio <= stores.MAXIMUM_MEMORY_RATIO}
    return {"pairedSavings": savings, "medianSaving": median_savings, "medians": medians, "steadyMemoryRatio": memory_ratio,
            "criteria": criteria, "comparisonVerdict": "PASS" if all(criteria.values()) else "FAIL"}


def measure(args, scenarios, result):
    """Record each arm or its failure, retaining the fixed protocol before timing."""
    if args.max_reference_load1 is not None:
        result["system"] = runtime.observed_system(args.go, scenarios.layout.repository, reference=True)
    cgroup = Path("/sys/fs/cgroup")
    if (cgroup / "cpu.max").is_file() and "system" in result:
        names = ("cpu.max", "memory.max", "memory.swap.max", "pids.max")
        result["system"]["cgroup"] = {name: (cgroup / name).read_text(encoding="utf-8").strip()
                                      for name in names if (cgroup / name).is_file()}
    evidence = {"plan": {"frozenAt": datetime.now(timezone.utc).isoformat(), "pairs": PAIRS,
                         "minimumWallAndCPUSaving": stores.MINIMUM_SAVING, "maximumSteadyMemoryRatio": stores.MAXIMUM_MEMORY_RATIO,
                         "maxReferenceLoad1Before": args.max_reference_load1,
                         "referenceWaitSeconds": args.reference_wait_seconds if args.max_reference_load1 is not None else None,
                         "cache": "empty per-arm Go cache, primed by one unmeasured broker lifetime"},
                "pairs": []}
    result.update(stage="store restart pairs", storePairs=evidence)
    scale.dump(args.output, result)
    for number in range(1, PAIRS + 1):
        row = {"pair": number, "order": order(number), "arms": {}}
        evidence["pairs"].append(row)
        for mode in row["order"]:
            try:
                row["arms"][mode] = scenarios.paired_restart(mode)
            except navigation.CandidateFailure as error:
                result.update(status="FAIL", reason=str(error))
                row["arms"][mode] = {"status": "FAIL", "reason": str(error)}
                return
            except (OSError, EOFError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                result.update(status="BLOCKED", reason=scale.error_text(error))
                row["arms"][mode] = {"status": "BLOCKED", "reason": scale.error_text(error)}
                return
            finally:
                scale.dump(args.output, result)
    evidence["summary"] = summarize(evidence["pairs"])
    if args.max_reference_load1 is None:
        result.update(status="BLOCKED", stage="complete", reason="diagnostic pairs lack a frozen reference host load limit")
    else:
        result.update(status=evidence["summary"]["comparisonVerdict"], stage="complete")
