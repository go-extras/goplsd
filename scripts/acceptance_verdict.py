"""Reduce a frozen acceptance plan and its per-cell qualification records."""

from collections import Counter
from datetime import datetime
import json
import math
import re


DIGEST = re.compile(r"[0-9a-f]{64}")
REVISION = re.compile(r"[0-9a-f]{40}")
IDENTITY_DIGESTS = ("sourceManifestSHA256", "fixtureSHA256", "candidateSHA256", "archiveSHA256",
                    "backendSHA256", "sdkSHA256", "scopeSHA256")
CACHE_KINDS = {"module", "goBuild", "memoryIndex", "sqlite"}
PROBE_OUTCOMES = {"ACCEPT", "REFUSE", "NATIVE_ONLY"}
VERDICTS = {"PASS", "FAIL", "BLOCKED", "NOT APPLICABLE"}


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def parse_timestamp(value):
    instant = datetime.fromisoformat(value)
    require(instant.tzinfo is not None, "timestamp needs a time zone")
    return instant


def metric(value):
    return type(value) in (int, float) and math.isfinite(value) and value >= 0


def load_observation(value):
    return isinstance(value, (list, tuple)) and len(value) == 3 and all(metric(item) for item in value)


def require_reference_start(before, limit, arm):
    require(metric(limit), "missing or invalid frozen reference host load1 limit")
    require(load_observation(before), f"missing reference host load observations for {arm}")
    require(before[0] <= limit, f"{arm} starting load1 ({before[0]:g}) exceeds the frozen limit ({limit:g})")


def fixture_input_digests(fixture):
    return [fixture[name]["sha256"] for name in ("workspaceChecksumFile", "sourcePatch") if name in fixture]


def validate_case(cell, fixtures, source_digests):
    """Check one frozen cell against the pinned sources.

    source_digests maps each corpus to the digest of its effective entry in the
    source manifest, so a change to another corpus's entry leaves this cell valid.
    """
    require(type(cell["id"]) is str and cell["id"], "cell id is missing")
    if "notApplicable" in cell:
        require(type(cell["notApplicable"]) is str and cell["notApplicable"].strip(), "missing exclusion reason")
        return
    identity = cell["identity"]
    require(REVISION.fullmatch(identity["fixtureRevision"]), "fixture needs a full revision")
    require(all(DIGEST.fullmatch(identity[key]) for key in IDENTITY_DIGESTS), "invalid evidence digest")
    require(all(DIGEST.fullmatch(patch) for patch in identity["patches"]), "invalid fixture patch digest")
    require(all(identity[key] for key in ("corpus", "profile", "host", "target")), "incomplete cell identity")
    fixture = fixtures.get(identity["corpus"], {})
    require(fixture.get("revision") == identity["fixtureRevision"]
            and identity["sourceManifestSHA256"] == source_digests.get(identity["corpus"]),
            "cell does not match the pinned acceptance source")
    require(identity["patches"] == fixture_input_digests(fixture), "cell does not match the pinned fixture inputs")
    caches = identity["cacheStates"]
    require(isinstance(caches, dict) and caches.keys() == CACHE_KINDS and all(caches.values()),
            "all four cache states must be declared")
    expectations = cell["probes"]
    require(isinstance(expectations, dict) and expectations, "missing probe expectations")
    require(any(p["outcome"] != "REFUSE" for p in expectations.values()) or (
        cell.get("frontend") == "indexed" and expectations == {
            "profile-admission": {"outcome": "REFUSE", "errorCode": "unsupported_index_profile"}
        }
    ), "missing positive probe or declared indexed profile refusal")
    for probe in expectations.values():
        require(probe["outcome"] in PROBE_OUTCOMES, "unknown expected probe outcome")
        if probe["outcome"] == "REFUSE":
            require(probe.get("errorCode"), "an expected refusal needs an exact error code")


def probe_counts(expected, actual):
    require(isinstance(actual, dict), "probe results must be keyed by probe id")
    require(expected.keys() == actual.keys(), "missing or unexpected probe results")
    counts = Counter({"accepted": 0, "refused": 0, "failed": 0, "fallbacks": 0})
    for name, result in actual.items():
        want = expected[name]
        fallback = result["fallback"]
        require(type(fallback) is bool, "probe fallback was not observed")
        counts["fallbacks"] += fallback
        if want["outcome"] == "REFUSE":
            correct = result["outcome"] == "REFUSED" and result.get("errorCode") == want["errorCode"] and not fallback
            counts["refused" if correct else "failed"] += 1
            continue
        correct = (result["outcome"] == "ACCEPTED" and result.get("oracleMatch") is True
                   and type(result.get("answerCount")) is int and result["answerCount"] > 0
                   and (not fallback or want.get("allowFallback") is True))
        if want["outcome"] == "NATIVE_ONLY":
            engine = want.get("engine", "native-gopls")
            correct = correct and engine in ("native-gopls", "goplsd-engine") and result.get("engine") == engine
        elif "engine" in want:
            correct = correct and result.get("engine") == want["engine"]
        counts["accepted" if correct else "failed"] += 1
    return dict(counts, total=len(expected))


def cell_verdict(cell, evidence, candidate, plan_digest, frozen):
    if "notApplicable" in cell:
        require(evidence is None, "received evidence for an excluded cell")
        return {"status": "NOT APPLICABLE", "reason": cell["notApplicable"]}
    if evidence is None:
        return {"status": "BLOCKED", "reason": "missing required cell evidence"}
    require(evidence["planSHA256"] == plan_digest and evidence["candidateRevision"] == candidate
            and evidence["identity"] == cell["identity"], "evidence identity differs from the frozen cell")
    started, finished = parse_timestamp(evidence["startedAt"]), parse_timestamp(evidence["finishedAt"])
    require(frozen <= started < finished, "evidence timing predates the frozen plan or has no duration")
    status = evidence["status"]
    require(status in VERDICTS - {"NOT APPLICABLE"}, "unsupported verdict for a required cell")
    if status != "PASS":
        require(type(evidence["reason"]) is str and evidence["reason"].strip(), "missing failure reason")
        result = {"status": status, "reason": evidence["reason"]}
        if "probes" in evidence:
            counts = probe_counts(cell["probes"], evidence["probes"])
            result.update(probes=counts, fallbackRate=counts["fallbacks"] / counts["total"])
        return result
    system = evidence["system"]
    require(system["target"] == cell["identity"]["host"] and system["filesystem"], "missing or mismatched host observation")
    require(all(type(system[k]) is int and system[k] > 0 for k in ("logicalCPUs", "memoryBytes")),
            "missing host capacity")
    require(type(evidence["seed"]) is int and evidence["command"], "missing invocation evidence")
    if "frontend" in cell:
        require(evidence["frontend"] == cell["frontend"], "frontend differs from the frozen cell")
    if "seed" in cell:
        require(evidence["seed"] == cell["seed"], "experiment seed differs from the frozen cell")
    counts = probe_counts(cell["probes"], evidence["probes"])
    fallback_rate = counts["fallbacks"] / counts["total"]
    result = {"status": "PASS", "probes": counts, "fallbackRate": fallback_rate}
    if counts["failed"]:
        return dict(result, status="FAIL", reason="unexpected refusal, fallback, or semantic result")
    if cell.get("performanceRequired"):
        budget = cell.get("budget", {})
        require(isinstance(budget, dict), "invalid frozen performance budget")
        maxima = budget.get("max", {})
        require(isinstance(maxima, dict), "invalid frozen performance budget")
        if not maxima or not DIGEST.fullmatch(budget.get("baselineSHA256", "")):
            return dict(result, status="BLOCKED", reason="no frozen baseline or performance budget")
        require(evidence.get("baselineSHA256") == budget["baselineSHA256"] and frozen < started,
                "the attempt did not verify the frozen baseline before measuring")
        require_reference_start(evidence.get("referenceLoadBefore"), budget.get("maxReferenceLoad1Before"), "candidate")
        require(load_observation(evidence.get("referenceLoadAfter")), "missing reference host load after the candidate attempt")
        require(all(metric(limit) for limit in maxima.values()), "invalid frozen performance budget")
        measured = evidence.get("metrics", {})
        require(isinstance(measured, dict) and all(metric(measured.get(key)) for key in maxima),
                "missing or invalid performance measurement")
        exceeded = sorted(key for key, limit in maxima.items() if measured[key] > limit)
        if exceeded:
            return dict(result, status="FAIL", reason="performance limit exceeded", exceeded=exceeded)
    return result


def profile_summaries(cells, verdicts):
    groups = {}
    for key, cell in cells.items():
        if "notApplicable" in cell:
            continue
        identity = cell["identity"]
        corpus, profile = identity["corpus"], identity["profile"]
        group_key = corpus, json.dumps(profile, sort_keys=True)
        row = groups.setdefault(group_key, {"corpus": corpus, "profile": profile, "requiredCells": 0,
                                             "cellsWithProbeEvidence": 0, "expectedProbes": 0, "counts": Counter()})
        row["requiredCells"] += 1
        row["expectedProbes"] += len(cell["probes"])
        if counts := verdicts[key].get("probes"):
            row["cellsWithProbeEvidence"] += 1
            row["counts"].update(counts)
    summaries = []
    for _, row in sorted(groups.items()):
        counts = row.pop("counts")
        totals = {key: counts[key] for key in ("total", "accepted", "refused", "failed", "fallbacks")}
        rate = totals["fallbacks"] / totals["total"] if totals["total"] else None
        summaries.append(dict(row, probes=totals, fallbackRate=rate))
    return summaries


def reduce(plan, plan_digest, records, source_manifest, source_digests):
    """Reduce cell records against their plan.

    source_digests maps each corpus to its per-corpus source digest. The result
    binds only the corpora that the plan's applicable cells cover.
    """
    require(plan["format"] == 1 and plan["cells"], "missing or unsupported acceptance plan")
    candidate, frozen = plan["candidateRevision"], parse_timestamp(plan["frozenAt"])
    require(REVISION.fullmatch(candidate) and DIGEST.fullmatch(plan_digest), "invalid campaign identity")
    require(source_manifest["format"] == 1 and isinstance(source_digests, dict)
            and all(isinstance(digest, str) and DIGEST.fullmatch(digest) for digest in source_digests.values()),
            "invalid acceptance source manifest")
    fixtures = {fixture["id"]: fixture for fixture in source_manifest["corpora"]}
    require(len(fixtures) == len(source_manifest["corpora"]), "duplicate acceptance source id")
    cells = {cell["id"]: cell for cell in plan["cells"]}
    require(len(cells) == len(plan["cells"]), "duplicate required cell id")
    require(any("notApplicable" not in cell for cell in cells.values()), "campaign has no applicable cell")
    for cell in cells.values():
        validate_case(cell, fixtures, source_digests)
    covered = sorted({cell["identity"]["corpus"] for cell in cells.values() if "notApplicable" not in cell})
    observed = {record["cell"]: record for record in records}
    require(len(observed) == len(records), "duplicate cell evidence")
    require(observed.keys() <= cells.keys(), "unexpected cell evidence")
    verdicts = {}
    for key, cell in cells.items():
        try:
            verdicts[key] = cell_verdict(cell, observed.get(key), candidate, plan_digest, frozen)
        except (KeyError, TypeError, ValueError) as error:
            verdicts[key] = {"status": "BLOCKED", "reason": str(error)}
    statuses = {row["status"] for row in verdicts.values()}
    verdict = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
    return {"status": verdict, "candidateRevision": candidate, "planSHA256": plan_digest,
            "sourceManifestSHA256ByCorpus": {corpus: source_digests[corpus] for corpus in covered},
            "cells": verdicts, "byCorpusProfile": profile_summaries(cells, verdicts)}
