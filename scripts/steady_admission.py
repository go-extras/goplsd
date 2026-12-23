"""Schedule worktree admission and verify the corresponding foreground work."""

import math
import time

from acceptance_verdict import metric, require
import shared_index_oracle as oracle
import steady_edits
import steady_mix


CONTROL = "ten-only"
CELLS = ("identical", "body", "api", "attached-body", "attached-api")
STATES = ("base", "body", "api")
CPU_WINDOW_SECONDS = 60
# A later reading would count work that the paired run does not count.
CPU_LATE_SECONDS = 1
COUNTERS = ("Loads", "LoadedPackages", "Parses", "ParseHits", "SyntaxChecks", "ImportChecks",
            "ExportHits", "OverlayChecks", "SharedBinds", "AnalysisRuns", "AnalysisHits")
GAUGES = ("SharedCores", "Retained", "RetainedBytes")


def phase(case):
    return "base" if case == "identical" else case.removeprefix("attached-")


def caller_workload(workload):
    plan = steady_edits.recipe(workload["corpus"])
    return dict(workload, navigation=[dict(plan["caller"], includeDeclaration=True)])


def check_freeze(expected):
    steady_edits.check_frozen(expected)
    navigation = expected["admissionNavigation"]
    require(set(navigation) == set(STATES), "missing an admission variant")
    for result in navigation.values():
        require(set(result) == {"0:definition", "0:references"} and all(
            item["selected"] and item["spans"] for item in result.values()), "missing an admission probe")


def cpu_window_ms(minutes):
    """The measured interval from the midpoint. A short trial has less time left."""
    return min(CPU_WINDOW_SECONDS, minutes * steady_mix.MINUTE_SECONDS / 2) * 1000


def during_mix(origin, minutes, action, cpu, *, clock=time.monotonic, sleep=time.sleep):
    """Read the CPU at the same two moments with and without an admission."""
    duration = minutes * steady_mix.MINUTE_SECONDS
    middle = origin + duration / 2
    sleep(max(0, middle - clock()))
    before = cpu()
    started = clock()
    if started > middle + CPU_LATE_SECONDS:
        before = None
    result = action() if action else None
    finished = clock()
    require(middle <= started <= middle + steady_mix.LATE_SECONDS, "late worktree admission")
    require(finished <= origin + duration, "admission outlasted the background workload")
    end = middle + cpu_window_ms(minutes) / 1000
    sleep(max(0, end - clock()))
    # A longer admission has no reading at the moment that the control uses.
    after = cpu() if finished <= end else None
    sampled = clock()
    if sampled > end + CPU_LATE_SECONDS:
        after = None
    sleep(max(0, origin + duration - clock()))
    return dict(startedMs=(started - origin) * 1000, finishedMs=(finished - origin) * 1000, result=result,
                cpuBeforeSeconds=before, cpuAfterSeconds=after, cpuSampledMs=(sampled - origin) * 1000)


def check_window(window, minutes, wall_ms):
    length = minutes * steady_mix.MINUTE_SECONDS * 1000
    slack = steady_mix.LATE_SECONDS * 1000
    start, finish = window["startedMs"], window["finishedMs"]
    require(metric(start) and metric(finish) and length / 2 <= start <= length / 2 + slack
            and start <= finish <= length and metric(wall_ms) and length <= wall_ms <= length + slack,
            "invalid background duration or worktree admission time")
    before, after, sampled = (window[k] for k in ("cpuBeforeSeconds", "cpuAfterSeconds", "cpuSampledMs"))
    end = length / 2 + cpu_window_ms(minutes)
    late = CPU_LATE_SECONDS * 1000
    require(all(value is None or metric(value) for value in (before, after)) and metric(sampled) and end <= sampled <= wall_ms,
            "invalid admission CPU reading")
    require(None in (before, after) or (after >= before and start <= length / 2 + late and finish <= end
                                        and sampled <= end + late),
            "the admission CPU was not read at the frozen moments")


def cpu_seconds(row):
    """Return the CPU around the admission, or nothing if a reading is missing."""
    window = row["admissionWindow"]
    if None in (window["cpuBeforeSeconds"], window["cpuAfterSeconds"]):
        return None
    return window["cpuAfterSeconds"] - window["cpuBeforeSeconds"]


def valid_work(sample):
    return isinstance(sample, dict) and all(type(sample.get(k)) is int and sample[k] >= 0
                                            for k in (*COUNTERS, *GAUGES))


def check_work(before, after):
    require(valid_work(before) and valid_work(after), "missing or invalid engine work counters")
    require(all(before[k] <= after[k] for k in COUNTERS), "engine counters reset within a broker lifetime")


def work_delta(start, end):
    """Subtract only cumulative counters from the same broker lifetime."""
    before, after = start.get("work"), end.get("work")
    check_work(before, after)
    return {name: after[name] - before[name] for name in COUNTERS}


def check_attachment(sample, number, row, allowed_routes):
    require(sample["catalogSHA256"] == steady_mix.digest(row["hybridCatalog"]), "different tool catalog at attach")
    phases = [sample[k] for k in ("initializeMs", "catalogMs", "definitionMs", "referencesMs")]
    require(sample["worktree"] == number and all(metric(value) for value in phases)
            and metric(sample["firstCorrectMs"]) and sample["firstCorrectMs"] > 0
            and math.isclose(sum(phases), sample["firstCorrectMs"], rel_tol=1e-12)
            and isinstance(sample["routes"], list) and len(sample["routes"]) == 2
            and all(route in allowed_routes for route in sample["routes"]),
            "invalid attach timing or route")


def check_result(row, expected, minutes, count, allowed_routes):
    expected = steady_edits.for_arm(expected, row)
    case = row["admissionCase"]
    window = row["admissionWindow"]
    check_window(window, minutes, row["mixWallMs"])
    before, after = row["cpuBeforeSeconds"], row["cpuAfterSeconds"]
    require(metric(before) and metric(after) and after >= before and math.isclose(
        row["mixCPUSeconds"], after - before, rel_tol=1e-12), "inconsistent CPU window")
    attached = case.startswith("attached-")
    for key, n in (("topologyBefore", count + int(attached)), ("topologyAfter", count + int(case != CONTROL))):
        observed = row[key]
        require(observed["editorSessions"] == observed["indexedClients"] == observed["indexedContexts"] == n,
                "unexpected clients at the admission boundary")
        if row["arm"] == "shared-engine":
            require(observed["sessions"]["editors"] == n, "unexpected embedded editor count")
        else:
            require(observed["nativeSessions"] >= n, "missing native editor sessions")
    if row["arm"] == "shared-engine":
        check_work(row["topologyBefore"]["work"], row["topologyAfter"]["work"])
    result = window["result"]
    if case == CONTROL:
        require(result is None, "control includes an admission")
        return
    require(case in CELLS and isinstance(result, dict), "unknown or missing admission")
    plan = steady_edits.recipe(expected["corpus"])
    state = phase(case)
    require(result["sourceSHA256"] == plan["sha256"][state] and result["state"] == state,
            "admitted the wrong source")
    require(result["answers"] == expected["editAnswers"][state] and
            result["probes"] == steady_edits.probes(plan, state), "wrong foreground editor results")
    if attached:
        require(result["warmAnswers"] == expected["editAnswers"]["base"], "unverified preattached editor")
    else:
        require(result["warmAnswers"] is None, "unexpected preattached editor")
    check_attachment(result["attachment"], count, row, allowed_routes)
    initial = "base" if attached else state
    require(result["initialNavigationSHA256"] == steady_mix.digest(expected["admissionNavigation"][initial])
            and result["navigationSHA256"] == steady_mix.digest(expected["admissionNavigation"][state]),
            "unverified foreground navigation")
    require(isinstance(result["routes"], list) and len(result["routes"]) == len(oracle.OPERATIONS)
            and all(route in allowed_routes for route in result["routes"]),
            "unexpected foreground navigation route")
    elapsed = result["firstCorrectMs"]
    require(metric(elapsed) and elapsed > 0 and elapsed <= window["finishedMs"] - window["startedMs"]
            and (attached or elapsed >= result["attachment"]["firstCorrectMs"]), "invalid foreground latency")
