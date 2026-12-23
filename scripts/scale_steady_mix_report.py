#!/usr/bin/env python3
"""Compare the five alternating pairs of one #341 attachment, steady workload, edit, admission or recovery scenario."""

import argparse
import json
import math
from pathlib import Path
import re
import statistics
import zipfile

from acceptance_verdict import load_observation, metric, parse_timestamp, require, require_reference_start
import scale
import scale_indexed_boundary_report as boundary_report
import scale_steady_mix as mix
import steady_admission
from steady_admission import work_delta
import steady_edits
import steady_mix

PAIRS = 5
SINGLES = ("definition", "references", "definition-window", "references-window", "completion", "hover")
SHARED = ("host", "brokerSHA256", "brokerVersion", "forkModules", "limits", "memoryMetric")
MEMORY = {"Linux": "pssBytes", "Darwin": "physicalFootprintBytes"}
PEAK = {"pssBytes": "peakSampledPSSBytes", "physicalFootprintBytes": "peakSampledPhysicalFootprintBytes"}


def gate(pairs, limit, absolute=None):
    """Preserve both operands. A missing value or denominator invalidates the whole ratio."""
    rows = [{"native": native, "engine": engine, "ratio": engine / native if native and engine is not None else None}
            for native, engine in pairs]
    ratios = [row["ratio"] for row in rows]
    ratio = statistics.median(ratios) if len(rows) == PAIRS and None not in ratios else None
    engines = [row["engine"] for row in rows]
    median = statistics.median(engines) if len(rows) == PAIRS and None not in engines else None
    status = "BLOCKED" if ratio is None else "PASS" if ratio <= limit else "FAIL"
    if absolute is not None and median is not None and median > absolute:
        status = "FAIL"
    return {"pairs": rows, "medianRatio": ratio, "maxRatio": limit, "medianEngine": median,
            "maxEngine": absolute, "status": status}


def gates(pairs):
    results = {"steadyMemoryBytes": gate([(n["steadyMemoryBytes"], e["steadyMemoryBytes"]) for n, e in pairs], .70)}
    for kind in (*SINGLES, "batch", "editor-diagnostics"):
        for field in (("p50Ms", "p95Ms") if kind == "batch" else ("p95Ms",)):
            values = [(n["mix"]["kinds"][kind][field], e["mix"]["kinds"][kind][field]) for n, e in pairs]
            results[f"{kind}.{field}"] = gate(values, 1.10, 300 if kind in SINGLES else None)
    return results


def check_replies(row, frozen, *, refusals=False):
    """Rebuild the distributions from individual replies, including all window samples.

    This applies to a run with late starts as well. The caller decides on the verdict.
    """
    ledger = steady_mix.Ledger(frozen)
    for result in row["ledger"]:
        event = ledger.expected.get(result["id"])
        require(event and result["id"] not in ledger.rows and all(
            result[key] == event[key] for key in ("client", "kind", "worktree", "minute")),
            "unexpected, duplicate or mislabeled event")
        require(metric(result["elapsedMs"]) and metric(result["startedLateSeconds"]), "invalid event timing")
        refused = refusals and result["outcome"] == "refused"
        require(refused or result["outcome"] == "correct", "the pinned workloads admit only positive probes")
        kind = event["kind"]
        if refused:
            pass
        elif kind == "batch" or kind.removesuffix("-window") in ("definition", "references"):
            routes = result.get("routes")
            calls = 2 if kind == "batch" and row["arm"] == mix.NATIVE else len(event.get("probes", [None]))
            require(isinstance(routes, list) and len(routes) == calls and
                    all(route in mix.ROUTES[row["arm"]] for route in routes), "missing or unexpected navigation route")
            if kind == "batch" and row["arm"] == mix.ENGINE:
                require(routes == ["shared-index"], "missing atomic batch")
        ledger.rows[result["id"]] = result
    require(not ledger.missing(), "ledger differs from a complete passing run")
    summary = steady_mix.reduce(ledger)
    # The driver lists the first 20 failures in the order in which they ended.
    # The saved ledger is sorted by operation, so compare them as a set.
    recorded = row["mix"]
    failed = {result["id"]: result for result in ledger.rows.values() if result["outcome"] not in steady_mix.PASSING}
    listed = {result["id"]: result for result in recorded["failures"]}
    require(dict(summary, failures=None) == dict(recorded, failures=None)
            and len(listed) == len(recorded["failures"]) == min(20, len(failed))
            and all(failed.get(name) == result for name, result in listed.items()),
            "ledger differs from its recorded summary")
    require(row["mixWallMs"] >= frozen["events"][-1]["at"] * 1000, "run ended before its last scheduled event")
    return summary


def check_ledger(row, frozen):
    require(check_replies(row, frozen)["status"] == "PASS", "ledger differs from a complete passing run")


def slow_baseline(row, frozen):
    """Whether the baseline ran the whole workload, but too late or with refused requests.

    Its remaining replies can only favor the baseline: a refused request has no
    latency, and the load is lower than scheduled.
    """
    if row.get("arm") != mix.NATIVE or row["status"] != "FAIL" or "reason" in row or "mix" not in row:
        return False
    try:
        return check_replies(row, frozen, refusals=True)["unmeasuredCount"] == 0
    except (KeyError, TypeError, ValueError, AttributeError):
        return False


def check_attachments(row, count):
    require(len(row["attachments"]) == count, "incomplete attach")
    for number, sample in enumerate(row["attachments"]):
        steady_admission.check_attachment(sample, number, row, mix.ROUTES[row["arm"]])
    require(isinstance(row.get("topologyAfterAttach"), dict), "missing topology after attach")
    mix.verify_attachment_topology(row["topologyAfterAttach"], row)


def check_attach_cell(row, corpus, cell):
    count = cell["worktrees"]
    require(row.get("attachCell") == cell and "mix" not in row, "different attachment workload")
    check_attachments(row, count)
    markers, new_file, _ = mix.ATTACH_EDITS[corpus]
    paths = {name for name, _ in markers} | {new_file} if cell["worktreeState"] == "diverged" else set()
    changes = row["changes"]
    require(len(changes) == count and all(isinstance(files, dict) and set(files) == paths and
            all(re.fullmatch("[0-9a-f]{64}", digest) for digest in files.values()) for files in changes)
            and all(len({files[path] for files in changes}) == count for path in paths),
            "missing or repeated per-worktree changes")
    require(load_observation(row["loadAfterAttach"]) and metric(row["attachCPUSeconds"]),
            "invalid attachment measurements")
    check_short_resources(row)


def check_short_resources(row):
    resources = row["sampledResources"]
    require(mix.measured_resources(row) and not row.get("topologyProblems")
            and all(metric(resources[k]) for k in ("peakSampledDiskReadBytes", "peakSampledDiskWrittenBytes"))
            and resources[PEAK[row["memoryMetric"]]] == row["sampledPeakMemoryBytes"]
            and 0 <= resources["minSampledBackends"] <= resources["maxSampledBackends"] <= int(row["arm"] == mix.NATIVE),
            "invalid resources or backend observations")


def positional_gates(pairs, count, field):
    # Compare like positions so many fast warm attaches cannot hide a slow first one.
    def latency(row, index):
        return row[field][index]["firstCorrectMs"]

    return {f"worktree{index+1:02}.firstCorrectMs":
            gate([(latency(native, index), latency(engine, index)) for native, engine in pairs], 1.10)
            for index in range(count)}


def check_edit_run(row, expected, count):
    require("mix" not in row and "attachCell" not in row and "fault" not in row, "different edit workload")
    check_attachments(row, count)
    check_short_resources(row)
    require(load_observation(row["loadAtEdits"]) and load_observation(row["loadAfterEdits"])
            and metric(row["editCPUSeconds"]), "invalid edit measurements")
    check_connected_clients(row, count)
    expected = steady_edits.for_arm(expected, row)
    steady_edits.check_samples(steady_edits.recipe(expected["corpus"]), expected["editAnswers"], row["edits"], count)


def edit_gates(pairs):
    results = {}
    for i, state in enumerate(steady_edits.STATES):
        if state == "base":
            continue
        if state != "syntax":
            results[f"{state}.firstCorrectMs"] = gate([
                (n["edits"][i]["firstCorrectMs"], e["edits"][i]["firstCorrectMs"]) for n, e in pairs], 1.10)
        # Each step asks for diagnostics on the saved file first.
        results[f"{state}.diagnosticsMs"] = gate([
            (n["edits"][i]["receivedMs"][0], e["edits"][i]["receivedMs"][0]) for n, e in pairs], 1.10)
    return results


def check_editor_sessions(row, key, count):
    embedded = row["arm"] == mix.ENGINE
    observed = row[key]
    require(observed["backendProcesses"] == int(not embedded) and (
        observed["engine"] == "embedded" and observed["sessions"]["editors"] >= count if embedded
        else observed["nativeBackends"] == 1 and observed["nativeSessions"] >= count),
        "missing editor sessions or unexpected engine during " + key)


def check_connected_clients(row, count):
    """The steady and saved-edit workloads keep every agent and editor live."""
    for key in ("topologyBefore", "topologyAfter"):
        observed = row[key]
        check_editor_sessions(row, key, count)
        require(observed["editorSessions"] == observed["indexedClients"] == observed["indexedContexts"] == count,
                "unexpected clients or editors during " + key)
        if row["arm"] == mix.ENGINE:
            require(observed["sessions"]["editors"] == count, "unexpected embedded editor count")


def check_recovery(row, expected, fault, count):
    require(row.get("fault") == fault and "mix" not in row and "attachCell" not in row,
            "different recovery workload")
    check_attachments(row, count)
    check_short_resources(row)
    embedded = row["arm"] == mix.ENGINE
    require(row["brokerRestarted"] is (embedded or fault == "restart"), "unexpected recovery process lifetime")
    require(row["registrationPreserved"] is True, "lost project registration")
    require(load_observation(row["loadBeforeFault"]) and load_observation(row["loadAfterRecovery"])
            and metric(row["recoveryCPUSeconds"]), "invalid recovery measurements")
    for key in ("topologyBeforeFault", "topologyAfterRecovery"):
        check_editor_sessions(row, key, count)
        if embedded:
            require(steady_admission.valid_work(row[key].get("work")), "missing engine work at recovery")
    spans = expected["navigation"]["0:definition"]["spans"]
    require(isinstance(spans, list) and spans, "missing expected recovery definition")
    answer = steady_mix.digest(spans)
    for key in ("warmDefinitions", "recoveredDefinitions"):
        samples = row[key]
        require(len(samples) == count, "incomplete recovery workload")
        previous = 0
        for number, sample in enumerate(samples):
            require(sample["worktree"] == number and sample["outcome"] == "correct"
                    and sample["answerSHA256"] == answer, "unexpected recovery answer")
            launch, initialize, reply, elapsed = (sample[k] for k in (
                "launchedAtMs", "initializeMs", "definitionMs", "firstCorrectMs"))
            require(all(metric(v) for v in (launch, initialize, reply, elapsed))
                    and launch >= previous and initialize > 0 and reply > 0
                    and math.isclose(launch + initialize + reply, elapsed, rel_tol=1e-12),
                    "invalid recovery timing")
            previous = elapsed


def check_resources(row):
    require(mix.measured_resources(row) and metric(row["mixCPUSeconds"]) and metric(row["mixWallMs"])
            and row["mixWallMs"] > 0, "incomplete process tree or timing")
    check_attachments(row, 10)
    resources = row["sampledResources"]
    require(all(metric(resources[k]) for k in ("peakSampledDiskReadBytes", "peakSampledDiskWrittenBytes")),
            "missing process-tree disk counters")
    samples = resources["memorySamplesBytes"]
    valid = [value for value in samples if value is not None]
    require(len(valid) == resources["validProductSamples"] and all(type(v) is int and v > 0 for v in valid)
            and max(valid) == row["sampledPeakMemoryBytes"] == resources[PEAK[row["memoryMetric"]]]
            and statistics.median(valid) == row["steadyMemoryBytes"], "inconsistent memory series")
    expected = int(row["arm"] == mix.NATIVE)
    require(type(resources["missingBackendSamples"]) is int and resources["missingBackendSamples"] >= 0
            and resources["validBackendSamples"] + resources["missingBackendSamples"] == len(samples)
            and resources["minSampledBackends"] == resources["maxSampledBackends"] == expected
            and not row.get("topologyProblems"), "invalid backend observation during the mix")
    for key in ("topologyBefore", "topologyAfter"):
        observed = row[key]
        require(observed["backendProcesses"] == expected and (
            observed["nativeBackends"] == 1 if expected else observed["engine"] == "embedded"),
            "invalid backend observation at mix boundary")


def check_identity(row, revision, tools):
    host = row["host"]
    require(MEMORY[host["system"]] == row["memoryMetric"] and host["processor"] and host["logicalCPUs"]
            and host["memoryBytes"] and host["architecture"] and host["release"], "incomplete reference host")
    require(re.fullmatch("[0-9a-f]{40}", revision) and f"(revision {revision}; " in row["brokerVersion"]
            and f"; {tools['goVersion']}; " in row["brokerVersion"], "expected a clean broker at the specified revision")
    require(re.fullmatch("[0-9a-f]{64}", row["brokerSHA256"]), "missing broker digest")
    catalog = row["hybridCatalog"]
    defaults = mix.hybrid_defaults(row["arm"], row["forkModules"])
    require(set(catalog) == {*defaults, *mix.NAVIGATION_TOOLS.values(), mix.BATCH_TOOL}
            and all(catalog[name] == value for name, value in defaults.items()), "unexpected hybrid catalog")
    for item in catalog.values():
        require(all(re.fullmatch("[0-9a-f]{64}", item[field]) for field in ("schemaSHA256", "annotationsSHA256"))
                and (item["readOnlyHint"] is None or type(item["readOnlyHint"]) is bool), "invalid tool catalog entry")
    require(row["limits"] == {"maxContexts": 24, "maxInitializing": 6}, "unexpected service limits")


def read_freeze(directory):
    frozen = scale.read_manifest(directory / "schedule.json")
    path = directory / "expectations.json"
    expected = scale.read_manifest(path)
    corpus = frozen["corpus"]
    require(corpus in ("ptah", "x-tools"), "smoke schedules cannot qualify a corpus")
    workload = scale.read_manifest(mix.oracle.BASE_MANIFEST.parents[1] / "qualification/steady-mix" / f"{corpus}.json")
    require(frozen == steady_mix.schedule(workload, frozen["seed"], 10, 10), "expected the pinned ten-by-ten schedule")
    pins = mix.qualification_manifest(corpus)["qualification"]
    tools = expected["tools"]
    require(expected["format"] == mix.FORMAT and expected["corpus"] == corpus
            and expected["revision"] == workload["sources"]["revision"]
            and expected["profile"] == workload["profile"] and expected["indexEligible"] is True
            and expected["workloadSHA256"] == frozen["workloadSHA256"]
            and expected["scheduleSHA256"] == frozen["scheduleSHA256"]
            and tools["goVersion"] == pins["goVersion"]
            and tools["backendManifestSHA256"] == expected["backendManifestSHA256"]
            and all(re.fullmatch("[0-9a-f]{64}", tools[k]) for k in (
                "goExecutableSHA256", "backendManifestSHA256", "backendExecutableSHA256")),
            "oracle does not match the pinned schedule and tools")
    host_tools = tools.get("goToolSHA256")
    require(isinstance(host_tools, dict) and set(host_tools) == set(mix.go_tool_names(workload["profile"]["cgo"]))
            and all(isinstance(value, str) and re.fullmatch("[0-9a-f]{64}", value) for value in host_tools.values()),
            "missing or invalid Go tool digests")
    cache = expected["cacheState"]
    require(cache["module"] == "prepared" and cache["analysis"] == "fresh" and cache["sqlite"] == "off"
            and all(isinstance(cache.get(key), str) and re.fullmatch("[0-9a-f]{64}", cache[key])
                    and cache[key] != mix.acceptance_guard.manifest_digest({})
                    for key in ("goBuildSHA256", "goModuleSHA256")), "missing or invalid frozen cache identity")
    require(expected["oracleCatalog"] == mix.default_catalog(), "unexpected oracle catalog")
    navigation = {f"{index}:{op}" for index in range(len(workload["navigation"])) for op in mix.oracle.OPERATIONS}
    editor = {e["id"] for e in frozen["events"] if e["kind"] in steady_mix.ANSWERED_EDITOR_KINDS}
    require(set(expected["navigation"]) == navigation and set(expected["editor"]) == editor
            and set(expected["text"]) == set(mix.text_keys(workload, frozen, Path("."))),
            "incomplete oracle coverage")
    binding = {"format": mix.FORMAT, "scheduleSHA256": frozen["scheduleSHA256"], **mix.harness_digests()}
    require(all(expected[k] == v for k, v in binding.items()), "freeze used different measurement code")
    return frozen, expected, dict(binding, expectationsSHA256=scale.digest(path), cacheState=cache)


def incomplete(problems, *, defer_validation=False):
    """Give the verdict of a series in which a run did not pass."""
    # A bad PASS on its own remains a validation error. For admission, inspect
    # both the baseline and the trial before deciding if this is the only issue.
    if not defer_validation and all(item.get("reportedStatus") == "PASS" for item in problems):
        raise ValueError(problems[0]["reason"])
    status = "FAIL" if any(item["status"] == "FAIL" for item in problems) else "BLOCKED"
    return {"status": status, "reason": "one or more arm reports did not pass", "problems": problems}


def compare(directory, paths, revision, *, attach=None, recover=None, edits=False, boundary=None):
    require(len(paths) == PAIRS * 2, "expected five full pairs")
    frozen, expected, binding = read_freeze(directory)
    if boundary is not None:
        require(boundary in (steady_admission.CONTROL, *steady_admission.CELLS)
                and attach is None and recover is None and not edits, "invalid admission case")
        steady_admission.check_freeze(expected)
        binding["admissionCase"] = boundary
    if edits:
        require(attach is None and recover is None and expected.get("editAnswers"), "expected a freeze with edits")
        steady_edits.check_frozen(expected)
    if recover is not None:
        require(attach is None and recover in ("restart", "engine-kill"), "invalid recovery scenario")
        binding["fault"] = recover
    if attach is not None:
        count, state, build = attach
        require(str(count) in {str(k) for k in mix.ATTACH_COUNTS}
                and state in ("identical", "diverged") and build in ("warm", "cold"), "invalid attachment cell")
        cell = dict(worktrees=int(count), worktreeState=state, buildCache=build)
        changes = expected["divergedChanges"][:int(count)] if state == "diverged" else [{} for _ in range(int(count))]
        binding.update(attachCell=cell, changes=changes, cacheState=mix.expected_caches(expected["cacheState"], build == "cold"))
    cutoff = parse_timestamp(expected["frozenAt"])
    limit = expected["maxReferenceLoad1Before"]
    inputs, catalogs, observations, pairs = {}, {}, [], []
    problems = []
    comparable = True
    paced = not edits and attach is None and recover is None
    previous = None
    for index, path in enumerate(paths):
        try:
            row = scale.read_manifest(path)
            require(isinstance(row, dict) and row.get("status") in ("FAIL", "BLOCKED", "PASS"), "unknown arm verdict")
            if row["status"] == "PASS" and not comparable:
                continue
            digest = scale.digest(path)
            if row["status"] != "PASS":
                problem = {"run": index + 1, "status": row["status"], "sha256": digest}
                if row.get("arm") in mix.ARMS:
                    problem["arm"] = row["arm"]
                    problem["reasons"] = [row["reason"]] if "reason" in row else row.get("mix", {}).get("reasons", [])
                problems.append(problem)
                comparable = comparable and paced and slow_baseline(row, frozen)
                if not comparable:
                    continue
        except (OSError, ValueError):
            comparable = False
            problems.append({"run": index + 1, "status": "BLOCKED", "reason": "missing or invalid arm report"})
            continue
        try:
            require(all(row.get(k) == v for k, v in binding.items()), "unmatched oracle, schedule, cache or driver")
            require(row.get("goToolSHA256") == row.get("goToolAfterSHA256") == expected["tools"]["goToolSHA256"],
                    "missing or changed Go tools during replay")
            require(row.get("goModuleAfterSHA256") == expected["cacheState"]["goModuleSHA256"],
                    "missing or changed module cache after replay")
            arm = row["arm"]
            if arm == mix.NATIVE:
                require(row.get("nativeBackendAfter") == mix.backend_identity(expected["tools"]),
                        "missing or changed private backend after replay")
            else:
                require("nativeBackendAfter" not in row, "unexpected private backend in the embedded arm")
                require(mix.matching_engine_build(row, attach=attach is not None, recovery=recover is not None),
                        "missing or different running broker digest")
            if not index:
                require(arm in mix.ARMS, "unknown arm")
                order = (arm, mix.NATIVE if arm == mix.ENGINE else mix.ENGINE)
                inputs = {k: row[k] for k in SHARED}
            require(arm == (order + order[::-1])[index % 4], "expected alternating pair order")
            require(all(row[k] == v for k, v in inputs.items()), "different host, limits or broker")
            if arm not in catalogs:
                check_identity(row, revision, expected["tools"])
                catalogs[arm] = row["hybridCatalog"]
                require(all(catalogs[arm][tool] == catalogs[order[0]][tool]
                            for tool in (*mix.NAVIGATION_TOOLS.values(), mix.BATCH_TOOL)),
                        "navigation catalog differs between arms")
            else:
                require(steady_mix.digest(row["hybridCatalog"]) == steady_mix.digest(catalogs[arm]),
                        "hybrid catalog changed between runs")
            require(cutoff <= parse_timestamp(row["startedAt"]) < parse_timestamp(row["finishedAt"]),
                    "runs overlap, predate the freeze or are out of order")
            cutoff = parse_timestamp(row["finishedAt"])
            require_reference_start(row["loadBefore"], limit, arm)
            require(("admissionCase" in row) == (boundary is not None), "unexpected admission workload")
            require(("fault" in row) == (recover is not None), "recovery scenario differs from the requested workload")
            require(("edits" in row) == edits, "edit scenario differs from the requested workload")
            if edits:
                check_edit_run(row, expected, frozen["worktrees"])
                fields = ("loadAtEdits", "loadAfterEdits", "editCPUSeconds", "edits", "topologyBefore", "topologyAfter")
            elif recover is not None:
                check_recovery(row, expected, recover, frozen["worktrees"])
                fields = ("loadBeforeFault", "loadAfterRecovery", "recoveryCPUSeconds", "brokerRestarted", "registrationPreserved",
                          "warmDefinitions", "recoveredDefinitions", "topologyBeforeFault", "topologyAfterRecovery")
            elif attach is None:
                require("attachCell" not in row, "attachment run supplied for a steady mix")
                require(load_observation(row["loadAtMix"]) and load_observation(row["loadAfterMix"]), "missing load readings")
                if row["status"] == "PASS":
                    check_ledger(row, frozen)
                check_resources(row)
                fields = ("loadAtMix", "loadAfterMix", "mixCPUSeconds", "mixWallMs", "steadyMemoryBytes",
                          "mix", "topologyBefore", "topologyAfter")
                if boundary is not None:
                    steady_admission.check_result(row, expected, frozen["minutes"], frozen["worktrees"], mix.ROUTES[row["arm"]])
                    fields += ("admissionWindow", "cpuBeforeSeconds", "cpuAfterSeconds")
                else:
                    check_connected_clients(row, frozen["worktrees"])
                del row["ledger"]
            else:
                check_attach_cell(row, frozen["corpus"], cell)
                fields = ("loadAfterAttach", "attachCPUSeconds")
            resources = row["sampledResources"]
            observation = {k: row[k] for k in ("arm", "startedAt", "finishedAt", "loadBefore", "sampledPeakMemoryBytes",
                                               "attachments", "topologyAfterAttach", *fields)}
            if arm == mix.NATIVE:
                observation["nativeBackendAfter"] = row["nativeBackendAfter"]
            observation["sha256"] = digest
            observation["resources"] = {k: v for k, v in resources.items() if k != "memorySamplesBytes"}
            if arm == mix.ENGINE and attach is None:
                ready = row["topologyBeforeFault" if recover is not None else "topologyBefore"]
                observation["engineSetupWorkDelta"] = work_delta(row["topologyAfterAttach"], ready)
                if recover is None:
                    observation["engineWorkDelta"] = work_delta(ready, row["topologyAfter"])
            observations.append(observation)
            if index % 2 == 0:
                previous = row
            else:
                pairs.append((previous, row) if arm == mix.ENGINE else (row, previous))
        except (KeyError, TypeError, ValueError, AttributeError, OverflowError, IndexError) as error:
            # Stop comparing, but keep reading verdicts through the end of the series.
            comparable = False
            if row["status"] == "PASS":
                problems.append({"run": index + 1, "status": "BLOCKED", "reportedStatus": "PASS",
                                 "sha256": digest, "reason": str(error)})
            else:
                problems[-1]["invalid"] = str(error)
    if not comparable:
        return incomplete(problems, defer_validation=boundary is not None)
    if edits:
        scope = "saved editor changes"
        results = edit_gates(pairs)
    elif recover is not None:
        scope = "editor recovery"
        results = positional_gates(pairs, frozen["worktrees"], "recoveredDefinitions")
    elif attach is not None:
        scope = "MCP attachment"
        results = positional_gates(pairs, cell["worktrees"], "attachments")
    elif boundary is not None:
        # The steady memory budget applies to step 2. Step 4 compares the
        # foreground only after validating both complete background ledgers.
        scope = "admission background"
        results = {}
    else:
        scope = "steady development mix"
        results = gates(pairs)
    statuses = {result["status"] for result in results.values()}
    oracles = {}
    if (edits or boundary is not None) and expected.get("engineEdits"):
        # An engine based on another release was compared with the answers of the native backend.
        oracles["engineEditOracle"] = steady_edits.release_differences(expected) | {
            "applied": steady_edits.for_arm(expected, pairs[0][1]) is not expected}
    result = {**binding, **inputs, **oracles, "hybridCatalogs": catalogs, "scope": scope, "candidateRevision": revision,
              "corpus": frozen["corpus"], "sourceRevision": expected["revision"], "profile": expected["profile"],
              "tools": expected["tools"], "maxReferenceLoad1Before": limit, "observations": observations,
              "workloadSHA256": frozen["workloadSHA256"], "seed": frozen["seed"],
              "gates": results, "status": "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"}
    return slow_baseline_result(result, problems) if problems else result


def slow_baseline_result(result, problems):
    """Keep the frozen verdict, but show the candidate's budgets apart from it."""
    return {"status": "FAIL", "reason": "the baseline did not keep the frozen workload", "problems": problems,
            "slowBaseline": result}


def incremental_gates(case, observations, controls):
    """Align the controls by round and arm before computing either CPU difference."""
    require(case in steady_admission.CELLS and len(observations) == len(controls) == 2 * PAIRS,
            "incomplete admission cells")
    scopes = {"cpuSampledMs" in entry["admissionWindow"] for entry in (*observations, *controls)}
    require(len(scopes) == 1, "runs measured the CPU over different intervals")
    cpu, wall, mcp = [], [], []
    previous = None
    for start in range(0, len(controls), 2):
        control, observed = controls[start:start+2], observations[start:start+2]
        order = [r["arm"] for r in control]
        require(order == [r["arm"] for r in observed] and set(order) == set(mix.ARMS),
                "control and admission used different arm order")
        for entry in (*control, *observed):
            begin, end = parse_timestamp(entry["startedAt"]), parse_timestamp(entry["finishedAt"])
            require((previous is None or previous <= begin) and begin < end,
                    "controls and admissions must run consecutively in paired rounds")
            previous = end
        native, engine = ((0, 1) if order[0] == mix.NATIVE else (1, 0))
        used = [[steady_admission.cpu_seconds(run[i]) for run in (observed, control)] for i in (native, engine)]
        cpu.append(tuple(None if None in pair else pair[0] - pair[1] for pair in used))
        results = [observed[i]["admissionWindow"]["result"] for i in (native, engine)]
        wall.append(tuple(result["firstCorrectMs"] for result in results))
        mcp.append(tuple(result["attachment"]["firstCorrectMs"] for result in results))
    limit = 1.0 if steady_admission.phase(case) == "api" else .50
    # Retain bad differences in the evidence. Never take a median on a subset.
    incremental = gate(cpu, limit)
    incremental["scope"] = "minute from the admission" if scopes == {True} else "whole mix"
    for pair in incremental["pairs"]:
        if None in (pair["native"], pair["engine"]) or pair["native"] <= 0 or pair["engine"] < 0:
            pair["ratio"] = None
            incremental.update(status="BLOCKED", medianRatio=None)
    gates = {"incrementalCPUSeconds": incremental, "firstCorrectMs": gate(wall, 1.10)}
    if not case.startswith("attached-"):
        gates["mcpFirstCorrectMs"] = gate(mcp, 1.10)
    return gates


def compare_boundary(directory, paths, controls, revision, case):
    baseline = compare(directory, controls, revision, boundary=steady_admission.CONTROL)
    result = compare(directory, paths, revision, boundary=case)
    problems = [{"case": name, **item} for name, run in ((steady_admission.CONTROL, baseline), (case, result))
                for item in run.get("problems", [])]
    baseline, result = (run.get("slowBaseline", run) for run in (baseline, result))
    if any("observations" not in run for run in (baseline, result)):
        return incomplete(problems)
    require(all(baseline[k] == result[k] for k in (*SHARED, "hybridCatalogs", "scheduleSHA256", "expectationsSHA256", "cacheState",
                                                    "tools", "workloadSHA256")),
            "admission and control must share a host, binaries, tools, schedule and caches")
    extra = incremental_gates(case, result["observations"], baseline["observations"])
    result.update(scope="eleventh worktree", controls=baseline["observations"], gates=extra)
    statuses = {entry["status"] for entry in extra.values()}
    result["status"] = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
    return slow_baseline_result(result, problems) if problems else result


def check_package(result, archive, sha256):
    """All paired arms and any ten-only controls already agree on these build and host fields."""
    if archive is None and sha256 is None:
        return None  # Source-build comparisons have no package identity.
    host = result["host"]
    inputs = {"platform": {"os": host["system"], "arch": host["architecture"]},
              "broker": {"sha256": result["brokerSHA256"]}, "tools": result["tools"]}
    package = boundary_report.verify_broker(inputs, result["candidateRevision"], archive, sha256)
    require(package["forkModules"] == result["forkModules"], "embedded fork versions differ from the archive")
    return package["archiveSHA256"]


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--freeze", type=Path, required=True)
    parser.add_argument("--candidate-revision", required=True)
    parser.add_argument("--archive", type=Path, help="standalone engine ZIP used for both arms")
    parser.add_argument("--sha256", help="expected SHA-256 from the standalone build")
    phase = parser.add_mutually_exclusive_group()
    phase.add_argument("--attach", nargs=3, metavar=("WORKTREES", "STATE", "CACHE"),
                       help="compare only the specified attachment workload, e.g. 5 diverged cold")
    phase.add_argument("--boundary", choices=steady_admission.CELLS)
    parser.add_argument("--controls", type=Path, nargs=2*PAIRS, help="ten corresponding ten-only arm reports")
    phase.add_argument("--edits", action="store_true", help="compare saved edits and repair")
    phase.add_argument("--recover", choices=("restart", "engine-kill"))
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("reports", nargs="+", type=Path, help="ten report.json files in execution order")
    args = parser.parse_args(argv)
    try:
        require(bool(args.boundary) == bool(args.controls), "--boundary and --controls must be used together")
        if args.boundary:
            result = compare_boundary(args.freeze, args.reports, args.controls, args.candidate_revision, args.boundary)
        else:
            result = compare(args.freeze, args.reports, args.candidate_revision, attach=args.attach, recover=args.recover,
                             edits=args.edits)
        comparison = result.get("slowBaseline", result)
        if "observations" in comparison:
            comparison["archiveSHA256"] = check_package(comparison, args.archive, args.sha256)
    except (OSError, KeyError, TypeError, ValueError, AttributeError, OverflowError, zipfile.BadZipFile) as error:
        result = {"status": "BLOCKED", "reason": str(error)}
    with args.output.open("x", encoding="utf-8") as output:
        json.dump(result, output, indent=2, sort_keys=True, allow_nan=False)
        output.write("\n")
    return {"PASS": 0, "FAIL": 1, "BLOCKED": 3}[result["status"]]


if __name__ == "__main__":
    raise SystemExit(main())
