#!/usr/bin/env python3
"""Summarize and plot indexed MCP process-tree measurements."""

import argparse
from collections import defaultdict
import json
import math
from pathlib import Path
import statistics

import scale
import scale_indexed_mcp as benchmark
from scale_report import save_chart

MIB = 1 << 20
STYLE = {
    "independent-gopls": ("Independent gopls", "#526695", "o"),
    "shared-gopls": ("Shared gopls", "#b65f16", "s"),
    benchmark.ENGINE: ("goplsd shared engine (LSP)", "#396daa", "P"),
    "indexed-mcp": ("goplsd indexed MCP", "#0b796e", "D"),
    "indexed-batch": ("goplsd indexed batch", "#946538", "X"),
    "indexed-snapshot": ("goplsd published snapshot", "#80509b", "s"),
    "indexed-batch-store": ("goplsd indexed batch, artifact store", "#5b7f2a", "P"),
    "indexed-mcp-store": ("goplsd indexed MCP, artifact store", "#3f6fb0", "v"),
}


def distribution(values, *, latency=False):
    values = sorted(value for value in values if value is not None)
    if not values:
        return {"n": 0, "median": None}
    summary = {"n": len(values), "median": statistics.median(values), "min": values[0], "max": values[-1]}
    if latency and len(values) >= 20:
        summary["p95"] = values[math.ceil(.95 * len(values)) - 1]
    return summary


def cell_percentile(row, fraction):
    """Return a nearest-rank percentile of one cell's warm requests.

    At one request per agent a cell has ten requests, so its p95 is its slowest.
    """
    values = sorted(query["ms"] for client in row["warm"] for query in client)
    return values[math.ceil(fraction * len(values)) - 1]


def cell_p95(row):
    return cell_percentile(row, .95)


def is_sha256(value):
    return isinstance(value, str) and len(value) == 64 and all(char in "0123456789abcdef" for char in value)


def validate_indexed_clients(row, storage="off"):
    service = row.get("service")
    counts = {"indexedContexts": 10, "mcpClients": 10, "nativeBackends": 0, "nativeSessions": 0, "editorSessions": 0}
    if (not isinstance(service, dict)
            or any(type(service.get(key)) is not int or service[key] != count for key, count in counts.items())):
        raise ValueError("expected ten indexed clients without native sessions")
    benchmark.validate_indexed_store(service, storage)


def indexed_engine_mode(raw, row, arm):
    batch, single = raw.get("engineBatch", False), raw.get("engineSingle")
    if type(batch) is not bool or single is not None and (batch or single not in ("default", "off")):
        raise ValueError("invalid indexed engine mode")
    if single:
        schedule = raw.get("samples", raw)
        if (schedule.get("operation") not in benchmark.oracle.OPERATIONS
                or schedule.get("warmSchedule") != "simultaneous-per-agent"):
            raise ValueError("unexpected indexed engine operation schedule")
    if arm in benchmark.INDEXED_ARMS and not (batch or single) and row.get("engine") is not None:
        raise ValueError("indexed engine status disagrees with the recording header")
    return batch or single is not None


def paired_warm_batch(raw, *, corpus="ptah"):
    """Reduce the five alternating batch pairs for the selected corpus.

    This compares latency, leaving host eligibility and qualification of
    the build and oracle to the campaign. An LSP pair is never an MCP batch.
    """
    mac = raw["platform"]["os"] == "darwin"
    if mac:
        schedule = (raw["contexts"] == 10 and raw["clientsPerContext"] == 1
                    and raw["roundsPerContext"] == 8 and raw["repetitions"] == 5
                    and raw.get("operation") is None and not raw.get("seedCleanBase")
                    and raw["sourceScope"] == "saved non-test Go packages")
    else:
        samples = raw["samples"]
        schedule = (raw["platform"]["os"] == "Linux" and raw["requestedContexts"] == [10]
                    and raw["scenarios"] == ["saved"] and raw["repeats"] == 5
                    and samples["warmRoundsPerContext"] == 8 and samples["clientsPerWorktree"] == 1
                    and samples.get("operation") is None and samples["warmSchedule"] == "sequential-per-agent"
                    and raw["variant"] == "identical" and not raw.get("saveVariant")
                    and not raw["smoke"] and not raw["indexTests"] and not raw.get("afterRestart"))
    fixture = raw["fixture"]
    if corpus not in benchmark.INDEXED_CORPORA:
        raise ValueError("unknown indexed corpus")
    pin = benchmark.oracle.engine_manifest(corpus)
    source = benchmark.oracle.qualification_protocol(pin)["corpora"][corpus]
    arms = raw["arms"]
    rows = raw["observations"]
    if (not schedule or raw.get("engineSingle") is not None or fixture["corpus"] != corpus or fixture["revision"] != source["revision"]
            or fixture.get("analysisTarget") or raw["worktreeState"] not in ("identical", "diverged")
            or sorted(arms) != sorted((benchmark.INDEXED_BATCH, benchmark.SHARED)) or len(rows) != 10):
        raise ValueError(f"paired batch latency requires the ten-worktree {corpus} schedule")
    pairs = []
    expected = None
    for repeat in range(5):
        order = arms if repeat % 2 == 0 else arms[::-1]
        cells = {}
        for arm, row in zip(order, rows[2 * repeat:2 * repeat + 2], strict=True):
            if (row["mode" if mac else "arm"] != arm or row["repeat"] != repeat or "failure" in row
                    or not mac and (not row["complete"] or row["contexts"] != 10 or row["scenario"] != "saved")):
                raise ValueError("expected five complete alternating batch pairs in execution order")
            if indexed_engine_mode(raw, row, arm):
                broker = raw.get("tools", {}).get("broker", {}).get("sha256") if mac else raw.get("brokerSHA256")
                validate_indexed_engine(row, arm, broker)
            elif arm == benchmark.INDEXED_BATCH:
                validate_indexed_clients(row)
            if (len(row["initial"]) != 10 or len(row["warm"]) != 10
                    or mac and (row["agentClients"] != 10 or row["editors"] or row.get("seed") is not None)
                    or not mac and row.get("oomKills")):
                raise ValueError("incomplete batch clients")
            for initial, warm in zip(row["initial"], row["warm"], strict=True):
                answers = [sample["answerSHA256"] for sample in initial["queries" if mac else "pairs"]]
                if expected is None:
                    expected = answers
                if (len(answers) != 2 or answers != expected or any(not is_sha256(value) for value in answers)
                        or [sample["answerSHA256"] for sample in warm] != expected * 4):
                    raise ValueError("batch answers differ from the initial probes or the other clients")
                if any(type(value) not in (int, float) or not math.isfinite(value) or value <= 0
                       for value in (sample["ms"] for sample in warm)):
                    raise ValueError("batch latencies must be finite and positive")
            p50, p95 = benchmark.warm_percentiles(row["warm"])
            cells[arm] = {"p50Ms": p50, "p95Ms": p95,
                          "hostLoadBefore": row.get("hostLoadBefore"), "hostLoadAfter": row.get("hostLoadAfter")}
        ratios = {key: cells[benchmark.INDEXED_BATCH][key + "Ms"] / cells[benchmark.SHARED][key + "Ms"]
                  for key in ("p50", "p95")}
        if not all(math.isfinite(value) for value in ratios.values()):
            raise ValueError("the batch latency ratio must be finite")
        pairs.append({"repeat": repeat, "order": order, "cells": cells, "ratios": ratios})
    result = {"pairs": pairs, "worktreeState": raw["worktreeState"]}
    for percentile in ("p50", "p95"):
        median = statistics.median(pair["ratios"][percentile] for pair in pairs)
        result[percentile] = {"medianRatio": median, "maxRatio": 1.10, "status": "PASS" if median <= 1.10 else "FAIL"}
    return result


def restored(row):
    """Report whether a measured service read a store its previous life filled.

    The previous life must have saved artifacts and stopped with nothing
    pending, failed, or dropped; the measured service must have read from the
    store without an error.
    """
    saved = (row.get("previousLife") or {}).get("artifactStore") or {}
    service = row.get("service") or {}
    return (saved.get("saved", 0) > 0 and all(saved.get(key) == 0 for key in ("pending", "failed", "dropped"))
            and service.get("storeHits", 0) > 0 and service.get("storeErrors") == 0)


def store_in_use(row):
    """Report whether a store cell's service ran with its store.

    A service whose file system cannot hold the store starts without one and
    says so in status; such a cell measured the control arm.
    """
    service = row.get("service") or {}
    return service.get("artifactStore") is not None and not service.get("artifactStoreUnavailable")


# The artifact store's latency criteria, fixed before their runs: the median
# over cells of each cell's p95 with the store enabled must stay within 110%
# of the same statistic with the store disabled. Batch cells also compare the
# median of each cell's p50.
STORE_CONTROLS = {benchmark.INDEXED_SINGLE_STORE: benchmark.INDEXED,
                  benchmark.INDEXED_STORE: benchmark.INDEXED_BATCH}
CELL_STATISTICS = (("warmOperationCellP95Ms", "cellP95MedianMs", "ratio"),
                   ("warmPairCellP95Ms", "cellP95MedianMs", "ratio"),
                   ("warmPairCellP50Ms", "cellP50MedianMs", "p50Ratio"))
MAXIMUM_STORE_RATIO = 1.10


def store_comparison(rows, repeats, after_restart=False):
    """Compare each store arm with its control.

    A comparison is valid only if both arms completed every requested repeat
    without a failed attempt and every store cell ran with its store;
    summarize already rejects duplicate repeats. After a restart, every store
    cell must also have read its artifacts from the store, or the run
    measured an empty one.
    """
    by_key = {(row["scenario"], row["contexts"], row["arm"]): row for row in rows}
    comparisons = []
    for (scenario, contexts, arm), enabled in sorted(by_key.items()):
        disabled = by_key.get((scenario, contexts, STORE_CONTROLS.get(arm)))
        measured = [item for item in CELL_STATISTICS if item[0] in enabled]
        if disabled is None or not measured:
            continue
        valid = repeats > 0 and all(
            row["completeTrials"] == row["attempts"] == repeats and not row["failures"]
            for row in (enabled, disabled)) and enabled.get("storeCells") == repeats
        if after_restart:
            # The restored-store rule includes steady memory, so every cell
            # needs a memory sample.
            valid = (valid and enabled["restoredCells"] == repeats
                     and all(row["steadyPSSMiB"]["n"] == repeats for row in (enabled, disabled)))
        comparison = {"scenario": scenario, "contexts": contexts, "cells": enabled["completeTrials"],
                      "afterRestart": after_restart, "valid": valid}
        within = valid
        for summary_key, median_key, ratio_key in measured:
            medians = {"disabled": disabled[summary_key]["median"], "enabled": enabled[summary_key]["median"]}
            ratio = medians["enabled"] / medians["disabled"] if valid else None
            comparison[median_key], comparison[ratio_key] = medians, ratio
            within = within and ratio <= MAXIMUM_STORE_RATIO
        memory = {"disabled": disabled["steadyPSSMiB"]["median"], "enabled": enabled["steadyPSSMiB"]["median"]}
        if None not in memory.values():
            comparison["steadyPSSMedianMiB"] = memory
            comparison["memoryRatio"] = memory["enabled"] / memory["disabled"]
        if after_restart:
            within = within and comparison["memoryRatio"] <= MAXIMUM_STORE_RATIO
        comparison["withinLimit"] = within
        comparisons.append(comparison)
    return comparisons


def validate_queries(initial_rows, warm_rows, rounds, operation):
    for initial, warm in zip(initial_rows, warm_rows, strict=True):
        if operation:
            expected = initial.get("operationDigests") or []
            if len(warm) != rounds or not expected:
                raise ValueError("operation cohort lacks verified samples")
            for item in warm:
                probe = item.get("probeIndex")
                if (item.get("operation") != operation or type(probe) is not int or not 0 <= probe < len(expected)
                        or set(item.get("operationMs", ())) != {operation}
                        or item["answerSHA256"] != expected[probe][operation]):
                    raise ValueError("operation cohort differs from its verified oracle")
        else:
            digests = [item["answerSHA256"] for item in initial["pairs"]]
            if not digests or [item["answerSHA256"] for item in warm] != [digests[i % len(digests)] for i in range(rounds)]:
                raise ValueError("warm answer digests differ from verified first answers")


def process_sample_matches(sample, roots):
    return (isinstance(sample, dict) and type(sample.get("rootProcessCount")) is int and sample["rootProcessCount"] == roots
            and type(sample.get("processCount")) is int and sample["processCount"] >= roots)


def validate_engine_samples(row, clients, broker_sha256, *, indexed=False):
    # Both protocols retain one launcher per agent. Only LSP opens editor sessions.
    engine = benchmark.validate_engine_state(row.get("engine"), 0 if indexed else clients)
    if not is_sha256(broker_sha256) or engine.get("brokerSHA256") != broker_sha256:
        raise ValueError("the engine observation must identify the measured broker")
    roots = 1 + clients
    if not row.get("steady") or not all(process_sample_matches(sample, roots) for sample in row["steady"]):
        raise ValueError("the shared engine needs the broker and every client launcher")


def validate_indexed_engine(row, arm, broker_sha256, *, single=None):
    """Check the process evidence even when summarizing without the standalone archive."""
    if not isinstance(row.get("steady"), list) or len(row["steady"]) != 5:
        raise ValueError("expected five indexed engine process samples")
    if arm == benchmark.SHARED:
        if (row.get("engine") is not None or row.get("service") is not None
                or not all(process_sample_matches(s, 1) for s in row["steady"])):
            raise ValueError("expected one shared gopls process root")
    elif arm == (benchmark.INDEXED if single else benchmark.INDEXED_BATCH):
        validate_indexed_clients(row, single or "off")
        validate_engine_samples(row, 10, broker_sha256, indexed=True)
    else:
        raise ValueError("unexpected indexed engine arm")


def validated(row, raw):
    count = row["contexts"]
    rounds = raw["samples"]["warmRoundsPerContext"]
    operation = raw["samples"].get("operation")
    clients = count * raw["samples"].get("clientsPerWorktree", 1)
    mixed = row["scenario"] == "mixed-editor"
    if (len(row["initial"]) != clients or len(row["warm"]) != clients
            or (mixed and len(row["editor"]["warmOverlayMs"]) != rounds)):
        raise ValueError("complete observation has an incomplete workload")
    validate_queries(row["initial"], row["warm"], rounds, operation)
    if indexed_engine_mode(raw, row, row["arm"]):
        validate_indexed_engine(row, row["arm"], raw.get("brokerSHA256"), single=raw.get("engineSingle"))
    elif row["arm"] == benchmark.ENGINE:
        validate_engine_samples(row, clients + int(mixed), raw.get("brokerSHA256"))
    else:
        roots = (1 + clients + int(mixed) if row["arm"] in benchmark.INDEXED_ARMS
                 else {benchmark.SHARED: 1, "independent-gopls": count + int(mixed)}[row["arm"]])
        if any(sample["rootProcessCount"] is not None and sample["rootProcessCount"] != roots for sample in row["steady"]):
            raise ValueError("steady PSS sampling missed a product root")
    memory = [sample["pssBytes"] for sample in row["steady"]]
    median = statistics.median(memory) if memory and None not in memory else None
    if median != row["steadyPSSBytes"] or (median is not None and row["peakPSSBytes"] < max(memory)):
        raise ValueError("recorded memory values disagree with raw PSS samples")
    if raw["samples"].get("pssByRole") and any(
            not sample.get("pssByRoleBytes") or sum(sample["pssByRoleBytes"].values()) != sample["pssBytes"]
            for sample in row["steady"] if sample["pssBytes"] is not None):
        raise ValueError("memory attribution does not add up to the measured tree")
    if raw.get("saveVariant") and ("firstCorrectMs" not in row.get("save", {}) or not row["save"].get("answerSHA256")):
        raise ValueError("complete observation has no verified post-save answer")
    if raw.get("saveVariant") == "module-comment-reconnect":
        saved = row["save"]
        if saved["answerSHA256"] != row["initial"][0]["pairs"][0]["answerSHA256"]:
            raise ValueError("reconnect changed the answer for the comment-only edit")
        if row["arm"] in benchmark.INDEXED_ARMS and not isinstance(saved.get("sameIndexEpoch"), bool):
            raise ValueError("indexed reconnect lacks epoch evidence")
    return row


def summarize(raw):
    operation = raw["samples"].get("operation")
    groups = defaultdict(list)
    for row in raw["observations"]:
        groups[row["scenario"], row["contexts"], row["arm"]].append(row)
    rows = []
    for (scenario, count, arm), trials in sorted(groups.items()):
        passed = [validated(row, raw) for row in trials if row["complete"]]
        if len({row["repeat"] for row in passed}) != len(passed):
            raise ValueError("more than one complete observation for a repeat")
        queries = [query["ms"] for row in passed for client in row["warm"] for query in client]
        operation_samples = [query for row in passed for client in row["warm"] for query in client]
        has_pair_operation_timings = not operation and bool(operation_samples) and all(
            set(query.get("operationMs", ())) == set(benchmark.oracle.OPERATIONS)
            for query in operation_samples
        )
        editor = [sample for row in passed for sample in row.get("editor", {}).get("warmOverlayMs", [])]
        oom_kills = [row.get("oomKills") for row in trials if row.get("oomKills") is not None]
        summary = {"scenario": scenario, "contexts": count, "arm": arm, "completeTrials": len(passed),
                     "attempts": len(trials), "failures": [row["failure"] for row in trials if "failure" in row],
                     "oomKills": sum(oom_kills) if oom_kills else None,
                     "steadyPSSMiB": distribution(row["steadyPSSBytes"] / MIB for row in passed if row["steadyPSSBytes"] is not None),
                     "peakPSSMiB": distribution(row["peakPSSBytes"] / MIB for row in passed if row["peakPSSBytes"] is not None),
                     "editorDefinitionMs": distribution(editor, latency=True),
                     "attachSeconds": distribution(item["elapsedMs"] / 1000 for row in passed for item in row["initial"]),
                     "attachTotalSeconds": distribution(
                         sum(item["elapsedMs"] for item in row["initial"]) / 1000
                         for row in passed
                     ),
                     "attachCPUSeconds": distribution(row["attachCPUSeconds"] for row in passed),
                     "warmWallSeconds": distribution(row["warmWallMs"] / 1000 for row in passed),
                     "warmCPUSeconds": distribution(row["warmCPUSeconds"] for row in passed),
                     "processes": distribution(sample["processCount"] for row in passed for sample in row["steady"])}
        if arm == benchmark.ENGINE and passed:
            summary["brokerSHA256"] = raw["brokerSHA256"]
        percentiles = [benchmark.warm_percentiles(row["warm"]) for row in passed]
        if operation:
            summary["warmOperationMs"] = distribution(queries, latency=True)
            # The agents of a cell query at once, so its requests are slow or
            # fast together; this statistic treats the cell as the sample.
            summary["warmOperationCellP95Ms"] = distribution(p95 for _, p95 in percentiles)
            summary["warmDefinitionMs" if operation == "definition" else "warmReferencesMs"] = distribution(
                [query["operationMs"][operation] for query in operation_samples], latency=True,
            )
            proofs = [row["warmService"]["indexedProofAttemptsDelta"] for row in passed
                      if "warmService" in row and "indexedProofAttemptsDelta" in row["warmService"]]
            if proofs:
                if len(proofs) != len(passed):
                    raise ValueError("only part of the operation cohort has checkout-proof attempt evidence")
                summary["warmProofAttempts"] = distribution(proofs)
        else:
            summary["warmPairMs"] = distribution(queries, latency=True)
            if passed:
                summary["warmPairCellP95Ms"] = distribution(p95 for _, p95 in percentiles)
                summary["warmPairCellP50Ms"] = distribution(p50 for p50, _ in percentiles)
        if arm in benchmark.STORE_ARMS:
            summary["storeCells"] = sum(store_in_use(row) for row in passed)
        if arm in benchmark.STORE_ARMS and raw.get("afterRestart"):
            summary["restoredCells"] = sum(restored(row) for row in passed)
            summary["storeHits"] = distribution(row["service"].get("storeHits") for row in passed if "service" in row)
            summary["storeMisses"] = distribution(row["service"].get("storeMisses") for row in passed if "service" in row)
            summary["typeChecks"] = distribution(row["service"].get("typeChecks") for row in passed if "service" in row)
            files = [row["previousLife"]["storeFiles"] for row in passed if "storeFiles" in row.get("previousLife", {})]
            if files and len(files) == len(passed):
                # The previous life filled the store; its WAL peaks while saves commit.
                summary["previousLifeStorePeakBytes"] = {
                    kind: distribution(item["peakBytes"].get(kind, 0) for item in files) for kind in ("db", "db-wal", "total")}
                summary["previousLifeStoreAfterStopBytes"] = distribution(item["afterStopBytes"]["total"] for item in files)
        scans = [row["warmService"]["indexedInventoryScanDelta"] for row in passed
                 if "warmService" in row]
        if scans:
            if len(scans) != len(passed):
                raise ValueError("only part of the indexed cohort has inventory scan evidence")
            summary["warmInventoryScans"] = distribution(scans)
        if has_pair_operation_timings:
            definitions = [query["operationMs"]["definition"] for query in operation_samples]
            references = [query["operationMs"]["references"] for query in operation_samples]
            definition_reference_pairs = [sum(query["operationMs"].values()) for query in operation_samples]
            summary.update(
                warmDefinitionMs=distribution(definitions, latency=True),
                warmReferencesMs=distribution(references, latency=True),
                warmDefinitionReferencesMs=distribution(definition_reference_pairs, latency=True),
            )
        if raw.get("saveVariant"):
            summary["saveToCorrectMs"] = distribution(row["save"]["firstCorrectMs"] for row in passed)
            summary["saveFailedAttempts"] = sum(len(row.get("save", {}).get("failedAttempts", [])) for row in trials)
            if arm in benchmark.INDEXED_ARMS:
                summary["savesRetainingIndexEpoch"] = sum(row["save"]["sameIndexEpoch"] for row in passed)
            if raw["saveVariant"] == "module-comment-reconnect":
                summary["reconnectCPUSeconds"] = distribution(row["save"]["reconnectCPUSeconds"] for row in passed)
        if raw["samples"].get("pssByRole"):
            attributed = [sample["pssByRoleBytes"] for row in passed for sample in row["steady"]
                          if sample["pssBytes"] is not None]
            roles = {role for sample in attributed for role in sample}
            summary["steadyPSSByRoleMiB"] = {role: distribution(sample.get(role, 0) / MIB for sample in attributed)
                                             for role in sorted(roles)}
        rows.append(summary)
    return rows


TRACE_PARTS = {
    "admission": ("request.admission",),
    "resolution": ("request.resolve",),
    "checkoutInventory": ("request.checkout.before", "request.checkout.after"),
    "externalInventory": ("request.external.before", "request.external.after"),
    "lookup": ("index.lookup",),
}


def trace_attribution(raw, path):
    if not raw.get("trace") or len(raw["observations"]) != 1:
        raise ValueError("trace attribution requires one captured trial")
    row, = raw["observations"]
    if not row["complete"] or row["contexts"] != 1 or row["arm"] not in benchmark.INDEXED_ARMS:
        raise ValueError("trace attribution requires a successful single indexed context")
    start = row["warmTraceStartUnixNs"]
    duration = (row["warmTraceEndUnixNs"] - start) / 1e6
    with path.open(encoding="utf-8") as stream:
        spans = [span for span in scale.trace_records(stream, start)
                 if 0 <= span["startMs"] and span["startMs"] + span["ms"] <= duration]
    calls = [span for span in spans if span["stage"] == "request.total"]
    calls_per_pair = 2 if row["arm"] in benchmark.SINGLE_QUERY_ARMS else 1
    if len(calls) != calls_per_pair * raw["samples"]["warmRoundsPerContext"]:
        raise ValueError("trace request spans do not cover all warm operations")
    durations = defaultdict(list)
    for call in calls:
        begin, end = call["startMs"], call["startMs"] + call["ms"]
        within = [span for span in spans if begin <= span["startMs"] and span["startMs"] + span["ms"] <= end]
        measured = 0
        for name, stages in TRACE_PARTS.items():
            matching = [span for span in within if span["stage"] in stages]
            if sorted(span["stage"] for span in matching) != sorted(stages):
                raise ValueError(f"trace lacks one span per stage for {name}")
            elapsed = sum(span["ms"] for span in matching)
            durations[name].append(elapsed)
            measured += elapsed
        if measured > call["ms"]:
            raise ValueError("trace stages overlap")
        durations["other"].append(call["ms"] - measured)
        durations["request"].append(call["ms"])
    inventory = {}
    for stage in ("request.checkout.before", "request.checkout.after", "index.external.inventory", "background.checkout"):
        matches = [span for span in spans if span["stage"] == stage]
        inventory[stage] = {"bytes": distribution(span["bytes"] for span in matches),
                            "entries": distribution(span["entries"] for span in matches)}
    return {"operations": len(calls), "traceLogSHA256": scale.digest(path),
            "callStages": {stage: dict(distribution(values), totalMs=sum(values)) for stage, values in durations.items()},
            "inventory": inventory,
            "resolveSubprocesses": {stage: sum(span["stage"] == stage for span in spans)
                                    for stage in sorted({span["stage"] for span in spans if span["stage"].startswith("resolve.command")})}}


def plot(rows, destination, *, styles=STYLE, title="Semantic query latency and process-tree resources"):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    scenarios = [scenario for scenario in benchmark.SCENARIOS if any(row["scenario"] == scenario for row in rows)]
    operation_cohort = any("warmOperationMs" in row for row in rows)
    latency_metric = "warmOperationMs" if operation_cohort else "warmPairMs"
    latency_label = "Single semantic operation (ms)" if operation_cohort else "Definition + references (ms)"
    columns = [("steadyPSSMiB", "Steady product PSS (MiB)", "linear"),
               (latency_metric, latency_label, "log"),
               ("warmCPUSeconds", "CPU for warm burst (s)", "linear")]
    fig, axes = plt.subplots(len(scenarios), len(columns), squeeze=False, figsize=(14, 3.4 * len(scenarios)))
    for i, scenario in enumerate(scenarios):
        data = [row for row in rows if row["scenario"] == scenario]
        for j, (metric, label, axis_scale) in enumerate(columns):
            ax = axes[i][j]
            for arm, (name, color, marker) in styles.items():
                points = [row for row in data if row["arm"] == arm and row[metric]["median"] is not None]
                if points:
                    ax.plot([row["contexts"] for row in points], [row[metric]["median"] for row in points],
                            color=color, marker=marker, linewidth=2, label=name)
            ax.set_xticks(sorted({row["contexts"] for row in data}), minor=False)
            ax.set_xlabel("Active worktrees")
            ax.set_ylabel(label)
            ax.set_yscale(axis_scale)
            ax.set_title({"saved": "Saved files", "mixed-editor": "Live editor and saved-file agents"}[scenario])
            ax.grid(axis="y", alpha=.25)
    handles, labels = axes[0][0].get_legend_handles_labels()
    if handles:
        fig.legend(handles, labels, loc="lower center", bbox_to_anchor=(.5, 0),
                   ncol=len(handles), frameon=False)
    fig.suptitle(title, fontweight="bold")
    fig.tight_layout(rect=(0, .07, 1, .95))
    save_chart(fig, destination, "Indexed MCP comparison on the frozen worktree corpus")
    plt.close(fig)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--summary", type=Path, required=True)
    parser.add_argument("--figure", type=Path)
    parser.add_argument("--trace-log", type=Path)
    parser.add_argument("--paired-batch", action="store_true", help="compare five alternating Ptah indexed-batch and shared-gopls pairs")
    args = parser.parse_args()
    data = json.loads(args.input.read_text(encoding="utf-8"))
    rows = summarize(data)
    result = {"observationsSHA256": scale.digest(args.input), "filesystem": data.get("filesystem"), "rows": rows}
    if args.paired_batch:
        result["pairedWarmBatch"] = dict(paired_warm_batch(data), recordingSHA256=result["observationsSHA256"])
    comparisons = store_comparison(rows, data["repeats"], data.get("afterRestart", False))
    if comparisons:
        result["artifactStoreComparison"] = comparisons
    if args.trace_log:
        result["traceAttribution"] = trace_attribution(data, args.trace_log)
    scale.dump(args.summary, result)
    if args.figure:
        plot(rows, args.figure)


if __name__ == "__main__":
    main()
