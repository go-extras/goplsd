"""Reduce exact shared-index observations using the frozen paired gates."""

import argparse
from collections import defaultdict
from hashlib import sha256
from html import escape
from itertools import accumulate
import json
import math
from pathlib import Path
import statistics

import scale
from scale_shared_index import MEASUREMENT_METHOD
import shared_index_evidence as evidence
import shared_index_oracle as oracle


def percentile(values, rank):
    ordered = sorted(values)
    return ordered[math.ceil(rank * len(ordered)) - 1] if ordered else None


def bounds(values):
    values = list(values)
    return [min(values), max(values)] if values else None


def steady_pss(window, recorded):
    samples = [sample["pssBytes"] for sample in window]
    if len(samples) != 5:
        raise ValueError("observation has an incomplete steady PSS sampling window")
    steady = statistics.median(samples) if None not in samples else None
    if steady != recorded:
        raise ValueError("recorded steady PSS differs from the sample median")
    return steady


def observations(row, comparison):
    warm = [query["ms"] for client in row["warm"] for query in client]
    if len(warm) != comparison["initialWorktrees"] * comparison["warmRoundsPerWorktree"]:
        raise ValueError("observation has an incomplete warm workload")
    steady = steady_pss(row["steady"], row["steadyPSSBytes"])
    boundary = row["boundary"]
    before, after = boundary["cpuBeforeSeconds"], boundary["cpuAfterSeconds"]
    cpu = after - before if None not in (before, after) else None
    if cpu != boundary["cpuSeconds"]:
        raise ValueError("recorded incremental CPU differs from the boundary counters")
    return {
        "steadyPSS": steady,
        "warmP50": percentile(warm, .5),
        "warmP95": percentile(warm, .95),
        "incrementalCPU": cpu,
        "firstCorrect": boundary.get("firstCorrectMs"),
    }


def verify_product_samples(row, comparison):
    if row["oomKills"] != 0:
        raise ValueError("complete observation has an OOM kill or missing OOM accounting")
    independent = row["arm"] == "independent-gopls"
    windows = [("oneWorktreeSteady", "oneWorktreePSSBytes", 1),
               ("steady", "steadyPSSBytes", comparison["initialWorktrees"] if independent else 1)]
    if row["scenario"] != "ten-only":
        windows.append(("addedSteady", "addedPSSBytes", comparison["addedWorktree"] if independent else 1))
    for window, field, roots in windows:
        samples = row[window]
        if any(sample["rootProcessCount"] != roots or sample["processCount"] < roots for sample in samples):
            raise ValueError(f"{window} has an unexpected number of live product processes")
        steady_pss(samples, row[field])
    if row["scenario"] != "ten-only":
        before, after = row["steadyPSSBytes"], row["addedPSSBytes"]
        expected_delta = after - before if None not in (before, after) else None
        if row["deltaPSSBytes"] != expected_delta:
            raise ValueError("recorded PSS delta differs from the two steady windows")


def resources(row):
    initial = row["initial"]
    startup = row.get("workerStartupMs") or 0
    service = [item["elapsedMs"] + item["firstQueries"][0]["ms"] for item in initial]
    return {
        "workerStartupMs": row.get("workerStartupMs"),
        "firstCheckoutReadyMs": startup + initial[0]["elapsedMs"],
        "firstCheckoutReadyAndQueryMs": startup + service[0],
        "cumulativeCheckoutServiceMs": [startup + total for total in accumulate(service)],
        "lastCheckoutFirstAnswerFromStartMs": startup + initial[-1]["actualStartOffsetMs"] + service[-1],
        "cohortStartupMs": row["initialWallMs"],
        "initialCPUSeconds": row["initialCPUSeconds"],
        "cpuThroughBoundarySeconds": row["boundary"].get("cpuAfterSeconds"),
        "oneWorktreePSSBytes": row["oneWorktreePSSBytes"],
        "steadyPSSBytes": row["steadyPSSBytes"],
        "steadyPSSRangeBytes": bounds(sample["pssBytes"] for sample in row["steady"] if sample["pssBytes"] is not None),
        "addedPSSBytes": row.get("addedPSSBytes"),
        "deltaPSSBytes": row.get("deltaPSSBytes"),
        "peakPSSBytes": row["peakPSSBytes"],
        "steadyRootProcesses": [sample.get("rootProcessCount") for sample in row["steady"]],
        "steadyTreeProcesses": [sample["processCount"] for sample in row["steady"]],
        "admissionLagMs": [item["actualStartOffsetMs"] - item["scheduledOffsetMs"] for item in row["initial"]],
    }


def summarize(raw, controls, protocol, protocol_digest, *, pilot=False):
    if raw["smoke"] or controls["smoke"] or raw["fixture"]["corpus"] != "ptah":
        raise ValueError("the decision requires exact Ptah evidence and exact controls")
    if any(result["manifestSHA256"] != protocol_digest for result in (raw, controls)):
        raise ValueError("observations or controls differ from the decision manifest")
    if raw["candidateSHA256"] != controls["candidateSHA256"]:
        raise ValueError("controls and measurements use different executable inputs")
    qualified_method = raw.get("measurementMethod") == MEASUREMENT_METHOD
    if not pilot and not qualified_method:
        raise ValueError("the decision requires first-pair latency and stable process CPU samples")
    comparison = protocol["comparison"]
    scenario_names = [*protocol["corpora"]["ptah"]["variants"], "ten-only"]
    wanted_order = [(repeat, arm, scenario)
                    for repeat, arms in enumerate(comparison["order"])
                    for arm in arms for scenario in scenario_names]
    found_order = [(row["repeat"], row["arm"], row["scenario"]) for row in raw["observations"]]
    matched_order = found_order == wanted_order[:len(found_order)]
    repeated = defaultdict(dict)
    measured = defaultdict(dict)
    for row in raw["observations"]:
        key = (row["scenario"], row["repeat"])
        arm = row["arm"]
        if arm in repeated[key]:
            raise ValueError("duplicate paired observation")
        repeated[key][arm] = row
        if row["complete"]:
            try:
                measured[key][arm] = observations(row, comparison)
                if qualified_method:
                    verify_product_samples(row, comparison)
            except ValueError as error:
                raise ValueError(f"{key[1]} {arm} {key[0]}: {error}") from error
    limits = protocol["gates"]
    gates = {}
    lifecycle = controls.get("lifecycle", {})
    controls_pass = (set(controls["controls"]) == {item["name"] for item in protocol["corpora"]["small"]["controls"]}
                     and lifecycle.get("finalPayloads") == 0 and lifecycle.get("pinnedSiblingVerified") is True)
    if not pilot:
        legacy_bindings = {
            "switch-header": ["definition", "references"],
            "switch-case": ["definition", "references"],
            "embedded-type-use": ["definition"],
            "embedded-type-declaration": ["definition", "references"],
        }
        extended_bindings = {
            "switch-header": ["definition", "references"],
            "switch-case": ["definition", "references"],
            "embedded-field-use": ["definition", "references"],
            "embedded-type-declaration": ["definition", "references"],
            "interface-method-use": ["definition", "references"],
            "deep-export-method-use": ["definition", "references"],
            "deep-export-field-x-use": ["definition", "references"],
            "deep-export-field-y-use": ["definition", "references"],
            "unrelated-method-use": ["definition", "references"],
            "promoted-method-use": ["definition", "references"],
            "composite-interface-method-use": ["definition", "references"],
            "composite-promoted-method-use": ["definition", "references"],
            "pointer-interface-method-use": ["definition", "references"],
            "pointer-method-use": ["definition", "references"],
            "method-value-use": ["definition", "references"],
            "method-expression-use": ["definition", "references"],
            "api-private-method-use": ["definition", "references"],
            "client-private-method-use": ["definition", "references"],
            "mixed-simple-method-use": ["definition", "references"],
            "promoted-field-use": ["definition", "references"],
            "embedded-field-selector": ["definition", "references"],
            "struct-literal-field": ["definition", "references"],
            "named-interface-method-use": ["definition", "references"],
            "named-concrete-method-use": ["definition", "references"],
            "nested-signature-interface-use": ["definition", "references"],
            "nested-signature-concrete-use": ["definition", "references"],
            "alias-interface-method-use": ["definition", "references"],
            "named-argument-interface-use": ["definition", "references"],
            "different-named-argument-use": ["definition", "references"],
            "slice-argument-method-use": ["definition", "references"],
            "variadic-method-use": ["definition", "references"],
            "compiler-export-method-use": ["references"],
            "compiler-export-field-x-use": ["references"],
            "compiler-export-field-y-use": ["references"],
        }
        scoped_bindings = controls.get("scopedBindings")
        if isinstance(scoped_bindings, dict) and "cases" in scoped_bindings:
            controls_pass &= (scoped_bindings.get("cases") == extended_bindings
                              and scoped_bindings.get("compilerExportLoads", 0) > 0)
        else:
            controls_pass &= scoped_bindings in (legacy_bindings, extended_bindings)
    if not pilot and not matched_order:
        raise ValueError("observation order differs from the counterbalanced manifest")
    complete = all(
        row.get("complete") for name in scenario_names for repeat in range(comparison["repetitions"])
        for arm in comparison["arms"] for row in [repeated[name, repeat].get(arm, {})]
    )
    for scenario in scenario_names[:-1]:
        checks = {}
        ratios = defaultdict(list)
        for repeat in range(comparison["repetitions"]):
            group = measured[scenario, repeat]
            if any(arm not in group for arm in comparison["arms"]):
                continue
            before, after = (group[arm] for arm in ("shared-gopls", "prototype-reuse-on"))
            for metric in before:
                if before[metric] is not None and before[metric] > 0 and after[metric] is not None and after[metric] >= 0:
                    ratios[metric].append({"run": repeat, "baseline": before[metric], "sharing": after[metric],
                                           "ratio": after[metric] / before[metric]})
        thresholds = {
            "steadyPSS": 1 - limits["minimumTenWorktreeSteadyPSSReduction"],
            "warmP50": limits["maximumWarmLatencyRatio"],
            "warmP95": limits["maximumWarmLatencyRatio"],
            "firstCorrect": limits["maximumFirstCorrectLatencyRatio"],
        }
        if scenario in limits["incrementalCPUCaseNames"]:
            thresholds["incrementalCPU"] = limits["maximumIncrementalCPURatio"]
        for metric, threshold in thresholds.items():
            paired = ratios[metric]
            ratio = statistics.median(item["ratio"] for item in paired) if len(paired) == comparison["repetitions"] else None
            checks[metric] = {
                "threshold": threshold,
                "medianRatio": ratio,
                "ratioRange": bounds(item["ratio"] for item in paired),
                "baselineRange": bounds(item["baseline"] for item in paired),
                "sharingRange": bounds(item["sharing"] for item in paired),
                "pairs": paired,
                "pass": ratio <= threshold if ratio is not None else None,
            }
        gates[scenario] = checks
    reuse_pairs = {}
    for scenario in scenario_names:
        pairs = []
        for repeat in range(comparison["repetitions"]):
            group = repeated[scenario, repeat]
            off, on = (group.get(arm, {}) for arm in ("prototype-reuse-off", "prototype-reuse-on"))
            if not off.get("complete") or not on.get("complete"):
                continue
            before, after = (measured[scenario, repeat][arm] for arm in ("prototype-reuse-off", "prototype-reuse-on"))
            paired = {name: {"reuseOff": before[name], "reuseOn": after[name]} for name in before}
            pairs.append({"run": repeat, "metrics": paired,
                          "reuseOffArtifacts": off["candidateStats"]["uniquePayloads"],
                          "reuseOnArtifacts": on["candidateStats"]["uniquePayloads"],
                          "reuseOffWork": off["boundary"].get("added", {}).get("work"),
                          "reuseOnWork": on["boundary"].get("added", {}).get("work")})
        reuse_pairs[scenario] = pairs
    ten_only = {
        arm: [measured["ten-only", repeat][arm]["incrementalCPU"]
              for repeat in range(comparison["repetitions"])
              if arm in measured["ten-only", repeat]]
        for arm in comparison["arms"]
    }
    no_duplicate = []
    for repeat in range(comparison["repetitions"]):
        group = repeated["identical", repeat]
        candidate = group.get("prototype-reuse-on", {})
        if candidate.get("complete"):
            attach = candidate["boundary"]["added"]["work"]
            stats = candidate["candidateStats"]
            first_misses = candidate["initial"][0]["work"]["cacheMisses"]
            no_duplicate.append(
                attach["parseActions"] <= limits["allowedIdenticalRepeatedParses"]
                and attach["typeCheckActions"] <= limits["allowedIdenticalRepeatedTypeChecks"]
                and attach["cacheMisses"] <= limits["allowedIdenticalExtraPayloads"]
                and stats["uniquePayloads"] == first_misses
                and stats["referencedPayloads"] == first_misses * comparison["addedWorktree"]
                and stats["deltaEntries"] == 0)
    passes = [test["pass"] for scenario in gates.values() for test in scenario.values()]
    metadata = [
        {"scenario": row["scenario"], "run": row["repeat"], "estimateBytes": stats["maxCheckoutMetadataEstimateBytes"],
         "sharedBaseEstimateBytes": stats["sharedBaseMetadataEstimateBytes"]}
        for row in raw["observations"] if row["arm"] == "prototype-reuse-on" and row["complete"]
        for stats in [row["candidateStats"]] if "maxCheckoutMetadataEstimateBytes" in stats
    ]
    fixed_metadata_allowance = protocol["resources"]["snapshotFixedBytesPerWorktree"]
    metadata_pass = len(metadata) == len(scenario_names) * comparison["repetitions"] and all(
        row["estimateBytes"] <= fixed_metadata_allowance for row in metadata
    )
    earlier_attempts = raw.get("earlierAttempts", [])
    status = "INCOMPLETE"
    if (not pilot and qualified_method and complete and controls_pass and metadata_pass and not earlier_attempts
            and len(no_duplicate) == comparison["repetitions"] and None not in passes):
        status = "MEETS GATES" if all(passes) and all(no_duplicate) else "MISSES GATES"
    resource_rows = [{"run": row["repeat"], "scenario": row["scenario"], "arm": row["arm"],
                      **resources(row)} for row in raw["observations"] if row["complete"]]
    return {"status": status, "complete": complete, "controlsPass": controls_pass, "identicalReuse": no_duplicate,
            "matchedExecutionOrder": matched_order,
            "snapshotMetadata": metadata, "snapshotMetadataWithinFixedAllowance": metadata_pass,
            "gates": gates, "prototypeReusePairs": reuse_pairs, "tenOnlyCPUSeconds": ten_only,
            "resources": resource_rows,
            "earlierAttempts": earlier_attempts}


def chart(summary):
    metrics = {"steadyPSS": "Steady PSS", "warmP50": "Warm p50", "warmP95": "Warm p95",
               "firstCorrect": "First correct", "incrementalCPU": "Incremental CPU"}
    rows = [(scenario, metrics[metric], result["medianRatio"], result["threshold"])
            for scenario, tests in summary["gates"].items() for metric, result in tests.items()]
    maximum = max(1.25, *(ratio or 0 for _, _, ratio, _ in rows))
    height = 116 + 32 * len(rows)
    width = 780
    base = 250
    usable = 390
    x = lambda value: base + usable * value / maximum
    items = [f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" '
             f'viewBox="0 0 {width} {height}" role="img" aria-labelledby="title">',
             '<title id="title">Shared-index resource and latency ratios</title>',
             f'<rect width="{width}" height="{height}" fill="#f4f6f8" rx="14"/>',
             '<g font-family="system-ui,sans-serif" fill="#1d2b39">',
             '<text x="24" y="33" font-weight="650" font-size="20">Shared index vs. shared gopls</text>',
             '<text x="24" y="58" font-size="13">Lower is better. Tick marks show acceptance thresholds.</text>']
    for number, (scenario, name, ratio, limit) in enumerate(rows):
        y = 85 + 32 * number
        color = "#176c61" if ratio is not None and ratio <= limit else "#b54637"
        items.append(f'<text x="24" y="{y+14}" font-size="13">{escape(scenario)} / {escape(name)}</text>')
        items.append(f'<line x1="{base}" x2="{base+usable}" y1="{y+10}" y2="{y+10}" stroke="#d6dee5"/>')
        if ratio is not None:
            items.append(f'<rect x="{base}" y="{y+3}" width="{x(ratio)-base:.1f}" height="14" fill="{color}" rx="3"/>')
        items.append(f'<line x1="{x(limit):.1f}" x2="{x(limit):.1f}" y1="{y}" y2="{y+20}" stroke="#1d2b39"/>')
        label = f"{ratio:.2f}×" if ratio is not None else "pending"
        items.append(f'<text x="665" y="{y+14}" font-size="13">{label}</text>')
    items.extend(["</g>", "</svg>"])
    return "\n".join(items) + "\n"


def independent_results(raw, extra, protocol):
    comparison = protocol["comparison"]
    keys = ("fixture", "tools", "manifestSHA256", "oracleSHA256", "platform", "cgroup")
    if raw.get("measurementMethod") == MEASUREMENT_METHOD:
        keys += ("harnessSHA256", "oracleDriverSHA256", "supportScriptsSHA256", "measureWire")
    for key in keys:
        if raw[key] != extra[key]:
            raise ValueError(f"independent comparison differs in {key}")
    if extra["smoke"] or extra.get("measurementMethod") != raw.get("measurementMethod"):
        raise ValueError("independent comparison requires the same exact timing method")
    rows = []
    for row in extra["observations"]:
        if row["arm"] != "independent-gopls":
            raise ValueError("independent comparison contains another arm")
        observation = {"repeat": row["repeat"], "scenario": row["scenario"],
                       "admitted": len(row["initial"]), "complete": row["complete"], "oomKills": row["oomKills"]}
        if row["complete"]:
            if extra.get("measurementMethod") == MEASUREMENT_METHOD:
                verify_product_samples(row, comparison)
            observation.update(observations(row, comparison), peakPSS=row["peakPSSBytes"],
                               nativeRoots=[sample["rootProcessCount"] for sample in row["steady"]],
                               resources=resources(row))
        else:
            observation["failure"] = row.get("failure")
        rows.append(observation)
    return rows


def layout_results(raw, layouts, primary_oracle_path, oracle_path, protocol):
    if len(layouts) != 3 or {item["layout"] for item in layouts} != {"plain", "dense", "postings"}:
        raise ValueError("layout comparison requires one file per format")
    oracle_data = evidence.read_json(oracle_path)
    if oracle_data.get("layoutProbeSHA256") != scale.digest(oracle.LAYOUT_PROBE):
        raise ValueError("layout oracle does not include the fixed frequent-reference probe")
    primary = evidence.read_json(primary_oracle_path)["variants"]
    projection = {scenario: dict(row, answers=row["answers"][:-1])
                  for scenario, row in oracle_data["variants"].items()}
    if projection != primary:
        raise ValueError("layout oracle changes the primary probe answers or source scope")
    comparison = protocol["comparison"]
    probe_count = len(protocol["corpora"]["ptah"]["queries"]) + 1
    stable_keys = ("fixture", "tools", "manifestSHA256", "platform", "cgroup", "candidateSHA256", "measurementMethod")
    layout_keys = ("harnessSHA256", "oracleDriverSHA256", "supportScriptsSHA256")
    detail = {}
    pairs = 0
    for data in layouts:
        if (data["smoke"] or not data["measureWire"] or any(data[key] != raw[key] for key in stable_keys)
                or any(data[key] != layouts[0][key] for key in layout_keys)):
            raise ValueError("layout inputs differ outside the representation")
        pairs += evidence.verify(data, oracle_path, comparison, probe_count)
        rows = data["observations"]
        if (len(rows) != 2 or {row["scenario"] for row in rows} != {"identical", "body"}
                or any(not row["complete"] or row["repeat"] != 0 or row["arm"] != "prototype-reuse-on" for row in rows)):
            raise ValueError("layout file needs complete identical and body cells with reuse on")
        metrics = {}
        for row in rows:
            verify_product_samples(row, comparison)
            warm = [sample for client in row["warm"] for sample in client]
            frequent = [sample for client in row["warm"] for sample in client[probe_count - 1::probe_count]]
            cold = row["initial"][0]["firstQueries"]
            stats = row["candidateStats"]
            wire = row["layoutWire"]
            if wire["format"] != "jsonl-v1" or wire["encodedPackages"] != stats["uniquePayloads"]:
                raise ValueError("serialized layout did not cover the live package payloads")
            metrics[row["scenario"]] = {
                "measurements": observations(row, comparison),
                "resources": resources(row),
                "wire": wire,
                "phases": row["layoutPhases"],
                "work": row["boundary"]["added"]["work"],
                "inputBytesRead": stats["work"]["logicalBytesRead"],
                "counts": {key: stats[key] for key in ("uniquePayloads", "referencedPayloads", "declarations", "occurrences", "references")},
                "firstReferencesMs": cold[-1]["operationMs"]["references"],
                "frequentReferenceSpans": cold[-1]["referenceSpans"],
                "warmDefinitionP50Ms": percentile([sample["operationMs"]["definition"] for sample in warm], .5),
                "warmFrequentReferencesP50Ms": percentile([sample["operationMs"]["references"] for sample in frequent], .5),
                "warmFrequentReferencesP95Ms": percentile([sample["operationMs"]["references"] for sample in frequent], .95),
                "warmFrequentReferencesSamples": len(frequent),
            }
        detail[data["layout"]] = metrics
    for scenario in ("identical", "body"):
        expected = detail["plain"][scenario]["counts"]
        if any(layout[scenario]["counts"] != expected for layout in detail.values()):
            raise ValueError("layout fact or artifact counts differ")
    return {"oracleVerifiedPairs": pairs, "rows": detail}


def layout_chart(layouts):
    variants = [("plain", "Plain", "#365a7c"), ("dense", "Dense", "#167d6e"), ("postings", "Postings", "#9f5130")]
    scenarios = [("identical", "Identical checkout"), ("body", "Function-body edit")]
    panels = [
        ("Steady PSS with ten worktrees", "MiB", 2**20, 1, lambda row: row["measurements"]["steadyPSS"]),
        ("Serialized package size", "MiB", 2**20, 1, lambda row: row["wire"]["fileBytes"]),
        ("Serialization CPU", "s", 1, 2, lambda row: row["phases"]["serialize"]["cpuSeconds"]),
        ("Warm frequent-reference p95", "ms", 1, 3, lambda row: row["warmFrequentReferencesP95Ms"]),
    ]
    width = 820
    panel_height = 139
    height = 83 + panel_height * len(panels)
    out = [f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" '
           f'viewBox="0 0 {width} {height}" role="img" aria-labelledby="title desc">',
           '<title id="title">Shared-index layout comparison</title>',
           '<desc id="desc">Absolute memory, size, serialization CPU, and reference latency for three layouts.</desc>',
           f'<rect width="{width}" height="{height}" rx="16" fill="#f4f6f8"/>',
           '<g fill="#132735" font-family="system-ui,sans-serif">',
           '<text x="24" y="36" font-size="24" font-weight="650">Comparing index layouts</text>',
           '<text x="24" y="59" font-size="14">One cell per layout and scenario. Lower is better.</text>']
    for number, (title, unit, divisor, precision, measure) in enumerate(panels):
        y = 76 + number * panel_height
        values = {scenario: [measure(layouts["rows"][layout][scenario]) for layout, _, _ in variants]
                  for scenario, _ in scenarios}
        maximum = max([1e-9, *(value for group in values.values() for value in group if value is not None)])
        out.append(f'<rect x="18" y="{y}" width="784" height="129" rx="9" fill="#fff"/>')
        out.append(f'<text x="34" y="{y+24}" font-size="16" font-weight="650">{title} ({unit})</text>')
        for column, (scenario, label) in enumerate(scenarios):
            x = 34 + 392 * column
            out.append(f'<text x="{x}" y="{y+47}" font-size="13" font-weight="650">{label}</text>')
            for offset, ((_, layout, color), value) in enumerate(zip(variants, values[scenario], strict=True)):
                row_y = y + 65 + offset * 21
                out.append(f'<text x="{x}" y="{row_y+10}" font-size="13">{layout}</text>')
                length = 204 * value / maximum if value is not None else 0
                if value is not None:
                    out.append(f'<rect x="{x+82}" y="{row_y}" width="{length:.1f}" height="12" rx="3" fill="{color}"/>')
                text = f"{value/divisor:.{precision}f}" if value is not None else "unavailable"
                out.append(f'<text x="{x+90+length:.1f}" y="{row_y+10}" font-size="13">{text}</text>')
    out.extend(["</g>", "</svg>"])
    return "\n".join(out) + "\n"


def allocator_stage(natural, probe):
    scavenged = probe["afterScavenging"]
    counts = {key: natural[key] for key in ("liveCheckouts", "liveUniquePayloads", "unreferencedBasePayloads")}
    if any(scavenged[key] != value for key, value in counts.items()):
        raise ValueError("allocator probe changed live or retained payload counts")
    return {
        **counts,
        "naturalPSSBytes": steady_pss(natural["samples"], natural["pssBytes"]),
        "scavengedPSSBytes": steady_pss(scavenged["samples"], scavenged["pssBytes"]),
        "heapBefore": probe["before"],
        "heapAfter": probe["after"],
        "probeCPUSeconds": probe["cpuSeconds"],
        "probeWallNanos": probe["wallNanos"],
    }


def allocator_results(raw, baseline, pruned, probe_count):
    if baseline["candidateSHA256"] == pruned["candidateSHA256"]:
        raise ValueError("allocator comparison requires two builds")
    count = len(baseline["observations"])
    if count < 2 or count != len(pruned["observations"]):
        raise ValueError("allocator comparison requires matched diagnostic observations")
    digests = baseline["observations"][0]["finalOracleDigests"]
    if len(digests) != probe_count:
        raise ValueError("allocator oracle probe count differs from the fixed workload")
    results = {}
    for label, data in (("baseline", baseline), ("pruned", pruned)):
        if (data["smoke"] or not data["allocatorProbe"]
                or any(data[key] != raw[key] for key in ("fixture", "tools"))):
            raise ValueError("allocator comparison differs from the exact fixture or toolchain")
        rows = []
        for row in data["observations"]:
            if row["finalOracleDigests"] != digests:
                raise ValueError("allocator comparison answers differ")
            churn, fresh = row["churn"], row["freshControl"]
            stages = {
                "churned": allocator_stage(churn["divergedLivingSiblings"], churn["allocatorAfterChurn"]),
                "released": allocator_stage(churn["releasedAll"], churn["allocatorAfterRelease"]),
                "fresh": allocator_stage(fresh, fresh["allocator"]),
            }
            if [stages[stage]["liveCheckouts"] for stage in ("churned", "released", "fresh")] != [2, 0, 2]:
                raise ValueError("allocator comparison has unexpected live checkout counts")
            if stages["churned"]["liveUniquePayloads"] != stages["fresh"]["liveUniquePayloads"]:
                raise ValueError("churned and fresh processes have different live payload counts")
            for prefix in ("natural", "scavenged"):
                key = prefix + "PSSBytes"
                observed, control = (stages[stage][key] for stage in ("churned", "fresh"))
                stages["churned"][prefix + "PSSAboveFreshBytes"] = (
                    observed - control if observed is not None and control is not None else None
                )
            rows.append(stages)
        results[label] = {"candidateSHA256": data["candidateSHA256"], "observations": rows}
    return {"finalOracleDigests": digests, "builds": results}


def pilot_chart(raw, protocol, independent=None):
    comparison = protocol["comparison"]
    rows = {row["arm"]: row for row in raw["observations"]
            if row["repeat"] == 0 and row["scenario"] == "identical" and row["complete"]}
    if raw["smoke"] or set(rows) != set(comparison["arms"]):
        raise ValueError("pilot chart requires one complete exact triplet")
    measures = {arm: observations(row, comparison) for arm, row in rows.items()}
    arms = [("shared-gopls", "Shared gopls", "#365a7c"),
            ("prototype-reuse-off", "Prototype, reuse off", "#a2572d"),
            ("prototype-reuse-on", "Prototype, reuse on", "#167d6e")]
    for row in independent or ():
        if row["repeat"] == 0 and row["scenario"] == "identical" and row["complete"]:
            measures["independent-gopls"] = row
            arms.insert(0, ("independent-gopls", "Independent gopls", "#683b86"))
            break
    panel_height = 124 + 24 * (len(arms) - 3)
    height = 142 + 3 * panel_height
    latency_title = ("First correct answer" if raw.get("measurementMethod") == MEASUREMENT_METHOD
                     else "Attach and both verified query pairs")
    panels = [("steadyPSS", "Physical memory", "GiB", 2**30),
              ("incrementalCPU", "CPU to add the checkout", "s", 1),
              ("firstCorrect", latency_title, "s", 1000)]

    out = [f'<svg xmlns="http://www.w3.org/2000/svg" width="820" height="{height}" viewBox="0 0 820 {height}" '
           'role="img" aria-labelledby="title desc">',
           '<title id="title">Adding an identical worktree on Ptah</title>',
           '<desc id="desc">One exact trial comparing shared gopls and a saved-file index with and without reuse.</desc>',
           f'<rect width="820" height="{height}" rx="16" fill="#f4f6f8"/>',
           '<g fill="#132735" font-family="system-ui,sans-serif">',
           '<text x="24" y="36" font-size="24" font-weight="650">Adding an identical worktree</text>',
           '<text x="24" y="64" font-size="14">Ptah saved-file definitions and references · one paired Linux trial</text>']
    for number, (key, title, unit, denominator) in enumerate(panels):
        y = 92 + number * (panel_height + 10)
        values = [measures[arm][key] for arm, _, _ in arms]
        maximum = max([1e-9, *(value for value in values if value is not None)]) * 1.04
        out.append(f'<rect x="18" y="{y}" width="784" height="{panel_height}" rx="9" fill="#ffffff"/>')
        suffix = " with ten live worktrees" if key == "steadyPSS" else ""
        out.append(f'<text x="34" y="{y+23}" font-size="15" font-weight="650">{title}{suffix}</text>')
        for offset, ((_, label, color), value) in enumerate(zip(arms, values, strict=True)):
            row_y = y + 43 + offset * 24
            out.append(f'<text x="34" y="{row_y+11}" font-size="13">{label}</text>')
            if value is None:
                out.append(f'<text x="198" y="{row_y+11}" font-size="13">unavailable</text>')
                continue
            width = 526 * value / maximum
            out.append(f'<rect x="198" y="{row_y}" width="{width:.1f}" height="13" rx="3" fill="{color}"/>')
            out.append(f'<text x="{206+width:.1f}" y="{row_y+11}" font-size="13">{value/denominator:.2f} {unit}</text>')
    out.extend(["</g>", "</svg>"])
    return "\n".join(out) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("raw", type=Path)
    parser.add_argument("--controls", type=Path, required=True)
    parser.add_argument("--summary", type=Path, required=True)
    parser.add_argument("--chart", type=Path, required=True)
    parser.add_argument("--pilot", action="store_true", help="chart the first exact identical-worktree comparison")
    parser.add_argument("--independent", type=Path, help="additional direct gopls process observations")
    parser.add_argument("--oracle", type=Path, help="matching normalized oracle payloads for the paired run")
    parser.add_argument("--prepared", type=Path, help="prepared Ptah inputs for materializing exact query coordinates")
    parser.add_argument("--layout", type=Path, nargs=3, help="plain, dense and postings observations")
    parser.add_argument("--layout-oracle", type=Path, help="matching oracle with the frequent-reference probe")
    parser.add_argument("--layout-chart", type=Path, help="absolute layout measurements as an SVG")
    parser.add_argument("--allocator", type=Path, nargs=2, metavar=("BASELINE", "PRUNED"),
                        help="allocator observations before and after base pruning")
    args = parser.parse_args()
    if not args.pilot and args.oracle is None:
        parser.error("the decision requires --oracle")
    if bool(args.layout) != bool(args.layout_oracle):
        parser.error("--layout and --layout-oracle must be used together")
    if args.layout and not args.oracle:
        parser.error("--layout requires the primary --oracle")
    if args.layout_chart and not args.layout:
        parser.error("--layout-chart requires --layout")
    raw = evidence.read_json(args.raw)
    protocol_bytes = oracle.MANIFEST.read_bytes()
    protocol = json.loads(protocol_bytes)
    result = summarize(raw, evidence.read_json(args.controls), protocol,
                       sha256(protocol_bytes).hexdigest(), pilot=args.pilot)
    probe_count = len(protocol["corpora"]["ptah"]["queries"])
    if args.oracle:
        result["oracleVerifiedPairs"] = evidence.verify(raw, args.oracle, protocol["comparison"], probe_count)
    if args.prepared:
        result["queryCoordinates"] = evidence.query_coordinates(args.prepared.resolve(), raw["fixture"])
    extra = None
    if args.independent:
        independent_raw = evidence.read_json(args.independent)
        extra = independent_results(raw, independent_raw, protocol)
        result["independentGopls"] = extra
        if args.oracle:
            result["independentOracleVerifiedPairs"] = evidence.verify(independent_raw, args.oracle, protocol["comparison"], probe_count)
    if args.layout:
        layouts = [evidence.read_json(path) for path in args.layout]
        result["layouts"] = layout_results(raw, layouts, args.oracle, args.layout_oracle, protocol)
    if args.allocator:
        baseline, pruned = (evidence.read_json(path) for path in args.allocator)
        result["allocator"] = allocator_results(raw, baseline, pruned, probe_count)
    scale.dump(args.summary, result)
    drawing = pilot_chart(raw, protocol, extra) if args.pilot else chart(result)
    args.chart.write_text(drawing, encoding="utf-8")
    if args.layout_chart:
        args.layout_chart.write_text(layout_chart(result["layouts"]), encoding="utf-8")


if __name__ == "__main__":
    main()
