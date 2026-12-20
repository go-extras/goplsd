"""Qualify the Kubernetes staging workspace, its vendor tree and live edits (#242).

The driver binds the prepared Kubernetes source to up to three prepared
profiles and their independent private-gopls oracles: the complete 36-module
vendored workspace with tests (staging-vendor), the same workspace without
tests, and the narrowed staging/src/k8s.io/api module. The prepared checkout
stays byte-identical. Two disposable worktrees at the pinned revision carry
every mutation: one for the edit oracle, one for the product.

One daemon serves the full workspace lanes on the product worktree: a clean
indexed attach with the documented initialization retry, warm rounds, the
test-excluded indexed and hybrid lanes, and then the vendor manifest
corruption from the kubernetes-vendor-manifest-error control while the first
client stays attached. The kubernetes-staging-live-edits control then runs
its leaf, public API and generated-file edits and the cache-preserving
restart on the same worktree. The narrowed lane has its own daemon over the
prepared checkout. Each acceptance criterion of #242 is judged from recorded
evidence. A wrong successful answer is FAIL; a missing input, oracle failure
or environment problem is BLOCKED, never PASS.
"""

import argparse
from contextlib import ExitStack, contextmanager
from copy import deepcopy
from datetime import datetime, timezone
import os
from pathlib import Path
import shutil
import stat
import statistics
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

import acceptance_capacity as capacity
import acceptance_cell as cell
import acceptance_control as controls
import acceptance_edits as edits
import acceptance_freshness as freshness
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_profiles as profiles
from acceptance_ptah import write_result
import acceptance_restart as restart
import acceptance_runtime as runtime
import acceptance_verdict as verdicts
import oracle_test_scope
import scale
import scale_request_path
import shared_index_oracle as oracle


CORPUS = "kubernetes"
LANES = {"full": "staging-vendor", "testExcluded": "staging-vendor-without-tests", "narrowed": "staging-api"}
VENDOR_CONTROL = "kubernetes-vendor-manifest-error"
EDIT_CONTROL = "kubernetes-staging-live-edits"
TRANSIENT = ("not_ready", "stale_generation", "timeout")
# docs/runtime.md and docs/contracts.md: a first attach or read may report these
# retryable codes; the attach is retried through a new goplsd mcp process.
WAITING = ("not_ready", "timeout")
# After an attached client settles on an error it is asked again for this
# long, and at least once more, so a later answer from an old graph is caught.
RETIRED_WATCH_SECONDS = 10
# Errors with these types carry their own message; others are named by type.
TYPED_ERRORS = (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError)
# mcp_answers requires one generation per pass; an edit seen between two
# queries of the same pass is retried like a transient refusal.
GENERATION_RACES = ("changed index generation", "generation changed during")
ENVELOPE = capacity.INITIALIZATION_SECONDS
# A vendored lane must never answer from the module cache.
ALLOWED_ROOTS = {"full": {"checkout", "sdk"}, "testExcluded": {"checkout", "sdk"},
                 "hybridTestExcluded": {"checkout", "sdk"}, "narrowed": {"checkout", "repository", "modcache", "sdk"}}
NATIVE_REMEDY = "prepare the profile with prepare-profile --native-preflight"
RUNNING = "RUNNING"
SECTIONS = ("full", "testExcluded", "hybridTestExcluded", "narrowed", "vendor", "edits")
CRITERIA = {
    "mainModuleScope": ("full", "narrowed"),
    "crossModuleProbes": ("full", "edits"),
    "initialization": ("full",),
    "vendorRefusals": ("full", "vendor"),
    "oracleAgreement": SECTIONS,
    "pathContainment": ("full", "testExcluded", "hybridTestExcluded", "narrowed"),
    "lifecycleMetrics": ("full", "testExcluded", "hybridTestExcluded", "narrowed", "edits"),
}
REFUSALS = ("indexedRefusals", "hybridRefusals")
# The full lane's values that a frozen navigation plan limits.
NAVIGATION_METRICS = ("firstCorrectAnswerMs", "warmDefinitionP95Ms", "warmReferencesP95Ms", "peakSampledMemoryBytes")


class Blocked(restart.Blocked):
    """The prepared inputs or the host cannot exercise this part of the story."""


def check_plan(lanes, manifest):
    """Check the pinned profiles and controls this driver relies on; return the derived plan.

    lanes maps each lane key to load_recipe's (recipe, modules, selected).
    """
    full, without, narrowed = (lanes[key] for key in LANES)
    if (full[0]["root"] != "." or full[0]["workspace"] != "committed" or full[0]["moduleMode"] != "vendor"
            or full[0]["selection"] != "main-modules" or not full[0]["indexTests"]
            or full[0].get("indexedRefusals") != {"vendor-klog-origin": "unsupported_index_query"}):
        raise ValueError("staging-vendor must be the complete vendored workspace with tests and the vendor-origin refusal")
    if ({key: value for key, value in without[0].items() if key not in ("indexTests", "indexedRefusals", "hybridRefusals")}
            != {key: value for key, value in full[0].items() if key not in ("indexTests", "indexedRefusals")}
            or without[0]["indexTests"] or without[1] != full[1] or not without[0].get("hybridRefusals")
            or not full[0]["indexedRefusals"].items() <= without[0].get("indexedRefusals", {}).items()):
        raise ValueError("staging-vendor-without-tests must differ from staging-vendor only in its test scope")
    if narrowed[0]["workspace"] != "off" or narrowed[0]["root"] == "." or narrowed[1] != [narrowed[0]["root"]]:
        raise ValueError("staging-api must select one staging module with the workspace off")
    if narrowed[0]["root"] not in full[1]:
        raise ValueError("the narrowed module must be one of the workspace modules")
    vendor, edit = manifest["controls"].get(VENDOR_CONTROL), manifest["controls"].get(EDIT_CONTROL)
    positives = [query["id"] for query in full[2]]
    for name, control in ((VENDOR_CONTROL, vendor), (EDIT_CONTROL, edit)):
        if not control or control.get("corpus") != CORPUS or control.get("profile") != LANES["full"]:
            raise ValueError(f"{name} must control the full workspace profile")
        if control["query"] not in positives:
            raise ValueError(f"{name} must probe a positive full-workspace query")
    if edit["mainModules"] != len(full[1]) or set(edit["editPhases"]) != set(edits.PHASES):
        raise ValueError("the live edits control must cover the complete workspace and every edit phase")
    if vendor["replace"]["file"] != "vendor/modules.txt" or vendor["indexedError"] != restart.LOAD_FAILURE:
        raise ValueError("the vendor control must corrupt only vendor/modules.txt and expect a load failure")
    generated = sorted(name for name, (_, path) in full[0].get("definitionFiles", {}).items()
                       if Path(path).name.startswith("zz_generated."))
    if not generated:
        raise ValueError("the full workspace profile pins no generated-code definition")
    return {"profiles": dict(LANES), "modules": list(full[1]), "narrowedRoot": narrowed[0]["root"],
            "mainModules": {"full": len(full[1]), "testExcluded": len(full[1]), "hybridTestExcluded": len(full[1]),
                            "narrowed": 1},
            "positives": {key: [query["id"] for query in lanes[key][2]] for key in LANES},
            "refusals": {key: {name: lanes[key][0].get(name, {}) for name in REFUSALS} for key in LANES},
            "generated": generated, "controls": {"vendor": vendor, "edit": edit}}


def load_plan():
    source = {"corpus": CORPUS}
    lanes = {key: profiles.load_recipe(source, name) for key, name in LANES.items()}
    return check_plan(lanes, profiles.load(controls.CONTROLS))


def rebase(section, repository, target):
    """Map a prepared profile's roots and workspace file from the prepared checkout to target."""
    def move(path):
        return str(Path(target) / Path(path).relative_to(repository))

    workspace = section["workspace"]
    return dict(section, roots={name: move(path) for name, path in section["roots"].items()},
                workspace=workspace if workspace == "off" else move(workspace))


def module_of(path, modules):
    """Return the workspace module directory that owns a checkout-relative path, or None for vendored code."""
    if path == "vendor" or path.startswith("vendor/"):
        return None
    owners = [module for module in modules if module == "." or path.startswith(module + "/")]
    return max(owners, key=lambda module: 0 if module == "." else len(module.split("/")), default=None)


def cross_module_evidence(queries, answers, modules):
    """Name definitions that leave their origin module and references that span several modules."""
    definitions, references = [], {}
    for query in queries:
        operations = answers.get(query["id"]) or {}
        origin = module_of(query["file"], modules)
        targets = {module_of(span[1], modules) for span in operations.get("definition", ()) if span[0] == "checkout"}
        if targets - {None, origin}:
            definitions.append(query["id"])
        spanned = sorted({module_of(span[1], modules) for span in operations.get("references", ())
                          if span[0] == "checkout"} - {None})
        if len(spanned) > 1:
            references[query["id"]] = spanned
    return {"definitions": sorted(definitions), "references": references}


def generated_definitions(answers):
    return sorted(name for name, operations in answers.items()
                  if any(Path(span[1]).name.startswith("zz_generated.") for span in operations.get("definition", ())))


def span_roots(answers):
    return sorted({span[0] for operations in answers.values() for spans in operations.values() for span in spans})


def initialization_verdict(attempts, envelope=ENVELOPE):
    """Judge first attaches against the fixed initialization budget in docs/runtime.md.

    attempts lists each initialize in order: a success has initialized set,
    a failure its typed code, and each its duration. Only a retryable timeout
    at the budget or a bounded not_ready may precede the successful attach;
    slow preparation cannot pass as a load.
    """
    if not attempts:
        return "BLOCKED", "no attach was attempted"
    for attempt in attempts:
        code, waited = attempt.get("code"), attempt.get("elapsedSeconds")
        if not verdicts.metric(waited):
            return "BLOCKED", "an attach has no recorded duration"
        if attempt.get("initialized") is True:
            if attempt is not attempts[-1]:
                return "BLOCKED", "the attempts continue after a successful attach"
            if waited > envelope + 15:
                return "FAIL", f"initialize succeeded after {waited:.0f} s, past the {envelope} s budget"
            continue
        if code not in WAITING:
            return "FAIL", f"initialize returned {code or 'an untyped error'}, not the documented retryable timeout or not_ready"
        if code == "timeout" and waited < envelope - 5:
            return "FAIL", f"initialize timed out after {waited:.0f} s, before the {envelope} s budget"
        if waited > envelope + 60:
            return "FAIL", f"initialize returned {code} after {waited:.0f} s; the {envelope} s budget was not bounded"
    if attempts[-1].get("initialized") is not True:
        return "FAIL", "no attach completed before the scenario deadline"
    return "PASS", None


def failure_code(error):
    """Return the typed refusal code of an RPC or indexed-tool failure, or None."""
    if isinstance(error, scale.RPCError):
        return error.failure
    text = str(error)
    if text.startswith("indexed query failed: "):
        return text.removeprefix("indexed query failed: ")
    if any(marker in text for marker in GENERATION_RACES):
        return "not_ready"
    return None


def describe(error):
    return scale.error_text(error) if isinstance(error, TYPED_ERRORS) else scale.failure_reason(error)


def unexpected_status(result):
    """The status of an error no handler expected: BLOCKED before the product phase, FAIL after."""
    return "FAIL" if result.get("phase") == "product" else "BLOCKED"


def connection_outcome(ask, expected):
    """Ask an attached client once and classify the reply for the vendor verdicts.

    ask returns the answers. A reply without a typed code that is not an
    answer, such as a location outside the selected sources, is invalid.
    """
    try:
        answers = ask()
    except ValueError as error:
        code = failure_code(error)
        if code is None and not isinstance(error, scale.RPCError):
            return {"kind": "invalid", "message": str(error)}
        return {"kind": "error", "code": code, "message": str(error)}
    return {"kind": "ok", "matches": answers == expected}


def watch(probe, deadline, seconds=None):
    """Ask an attached client until it answers or settles on an error code, and return every outcome.

    It waits while the client reports not_ready or timeout and stops at the
    first answer or untyped error. After the first other code it keeps asking
    until the deadline, cut to seconds, and at least once more, so a later
    answer from an old graph is still caught.
    """
    seconds = RETIRED_WATCH_SECONDS if seconds is None else seconds
    outcomes, settled = [], False
    while True:
        outcome = probe()
        outcomes.append(outcome)
        code = outcome.get("code")
        if outcome["kind"] != "error" or code is None:
            return outcomes
        if not settled and code not in WAITING:
            settled, deadline = True, min(deadline, time.monotonic() + seconds)
        elif time.monotonic() >= deadline:
            return outcomes
        time.sleep(.2)


def corrupted_verdict(outcomes, code):
    """Judge an attached client while the vendor manifest is invalid.

    It may wait while not ready. Its first other reply must be the frozen load
    failure. At least one later reply must repeat it or retire the binding; a
    reply that only waits does not count. Any answer is one from the previous
    graph.
    """
    if not outcomes:
        return "FAIL", "the attached client was not asked while the vendor manifest was invalid"
    refused = confirmed = False
    for outcome in outcomes:
        kind, observed = outcome.get("kind"), outcome.get("code")
        if kind == "ok":
            return "FAIL", "the attached client answered from the previous graph while the vendor manifest was invalid"
        if kind != "error" or observed is None:
            return "FAIL", f"the attached client returned an untyped reply: {outcome.get('message')}"
        if observed in WAITING:
            continue
        if not refused:
            if observed != code:
                return "FAIL", f"the attached client was refused with {observed}, not {code}"
            refused = True
        elif observed != code and observed not in freshness.RETIRED:
            return "FAIL", f"the attached client reported {observed} after {code}"
        else:
            confirmed = True
    if not refused:
        return "FAIL", f"the attached client was not refused with {code} before the deadline"
    if not confirmed:
        return "FAIL", f"the attached client did not settle on a refusal after {code}"
    return "PASS", None


def repaired_verdict(outcomes):
    """Judge the attached client after the vendor manifest is restored.

    It may wait while not ready, answer from the repaired graph, keep the load
    failure it reported (a reconnect is then required) or end with a
    retired-binding error. After a retired-binding error every later reply must
    be another one or the current answer. An answer from any other graph fails.
    """
    if not outcomes:
        return "FAIL", "the attached client was not asked after the repair"
    retired = settled = None
    for index, outcome in enumerate(outcomes):
        kind, code = outcome.get("kind"), outcome.get("code")
        if kind == "ok":
            if outcome.get("matches") is not True:
                return "FAIL", "the attached client answered with a different graph after the repair"
            continue
        if kind != "error":
            return "FAIL", f"the attached client returned an answer outside the repaired graph: {outcome.get('message')}"
        if code is None:
            return "FAIL", f"the attached client failed without a typed code: {outcome.get('message')}"
        if code in freshness.RETIRED:
            retired = index if retired is None else retired
        elif retired is not None:
            return "FAIL", f"the attached client reported {code} after a retired-binding error"
        elif code not in WAITING and code != restart.LOAD_FAILURE:
            return "FAIL", f"the attached client ended with {code} after the repair"
        if code not in WAITING and settled is None:
            settled = index
    if outcomes[-1].get("kind") == "ok":
        return "PASS", None
    if outcomes[-1].get("code") in WAITING:
        return "FAIL", "the attached client was still not ready at the deadline"
    if settled == len(outcomes) - 1:
        return "FAIL", "the attached client was asked only once after it settled"
    return "PASS", None


def edit_oracle_problem(outputs, control, positives, definitions):
    """Return why the private gopls edit oracle disagrees with the frozen control, or None.

    These are the oracle half of acceptance_edits.verify_passing_edits. Checked
    before the replay, a disagreement is BLOCKED rather than charged to the
    product.
    """
    original = outputs["baseline"]["answers"]
    if not edits.edits_match_anchors(original, control, positives, definitions):
        return "the baseline answers do not match the frozen anchors"
    for phase in edits.PHASES:
        native, files = outputs[phase], control["editPhases"][phase]["files"]
        if (native["diagnostics"] != {"checkedFiles": files, "errorDiagnostics": 0}
                or [item["path"] for item in native["changes"]] != files
                or not all(item["change"] == "changed" and item["allowed"] for item in native["changes"])
                or not edits.edits_match_anchors(native["answers"], control, positives, definitions)
                or (native["answers"] == original) != (phase == "leaf")):
            return f"the {phase} edit does not match the frozen anchors"
    return None


def steady_memory(recorded):
    """Median owned memory over the warm rounds, or None when the series is clipped or empty."""
    kind = recorded.get("memoryKind")
    warm = [row for row in recorded["operations"] if row["round"] > 0 and row["status"] == "returned"]
    if not kind or not warm or recorded.get("resourceSampleLimitReached"):
        return None
    start = min(row["startMs"] for row in warm)
    end = max(row["startMs"] + row["elapsedMs"] for row in warm)
    samples = [sample[kind] for sample in recorded["ownedProcessSamples"]
               if start <= sample["startMs"] <= end and sample.get(kind) is not None]
    return statistics.median(samples) if samples else None


def coverage(expected, answers, refusal_codes, refusals, context):
    """Count accepted, refused, failed and fallback probes as the campaign reducer does."""
    wanted = {name: {"outcome": "ACCEPT"} for name in expected}
    wanted.update({name: {"outcome": "REFUSE", "errorCode": code} for name, code in refusal_codes.items()})
    try:
        observed = cell.observed_probes({"check": "navigation", "context": context, "answers": answers,
                                         "refusals": {name: refusals[name] for name in refusal_codes if name in refusals}},
                                        {"answers": expected})
        return verdicts.probe_counts(wanted, observed)
    except (KeyError, TypeError, ValueError):
        return None


def lane_verdict(row, expected, refusal_codes, key, main_modules, definition_files):
    """Judge one lane's answers, refusals and scope against its independent oracle."""
    answers = row.get("answers")
    if not isinstance(answers, dict):
        return "FAIL", "the lane recorded no answers"
    if answers != expected:
        different = sorted(name for name in set(expected) | set(answers) if answers.get(name) != expected.get(name))
        return "FAIL", f"answers differ from the independent oracle: {', '.join(different)}"
    empty = sorted(name for name, operations in answers.items() if not operations or not all(operations.values()))
    if empty:
        return "FAIL", f"known-positive probes returned no locations: {', '.join(empty)}"
    outside = set(span_roots(answers)) - ALLOWED_ROOTS[key]
    if outside:
        return "FAIL", f"answers name roots outside the permitted set: {', '.join(sorted(outside))}"
    try:
        navigation.verify_definition_files(definition_files, answers)
    except ValueError as error:
        return "FAIL", str(error)
    reported = ((row.get("context") or {}).get("scope") or {}).get("mainModules")
    if type(reported) is not int or reported != main_modules:
        return "FAIL", f"the lane reports {reported} main modules, not {main_modules}"
    for name, code in refusal_codes.items():
        observed = (row.get("refusals") or {}).get(name) or {}
        if (observed.get("outcome"), observed.get("errorCode"), observed.get("fallback")) != ("REFUSED", code, False):
            return "FAIL", f"{name} was not refused with the preregistered {code}: {observed}"
    return "PASS", None


def refusals_verdict(row, code):
    """Judge the attached and the new client while the vendor manifest is invalid."""
    status, reason = corrupted_verdict(row["resident"], code)
    if status != "PASS":
        return status, reason
    observed = row["newClient"]
    if observed.get("outcome") == "ACCEPTED":
        return "FAIL", "a new client answered from the previous graph while the vendor manifest was invalid"
    if observed.get("outcome") != "REFUSED" or observed.get("errorCode") != code:
        return "FAIL", f"a new client was not refused with {code}: {observed}"
    return "PASS", None


def vendor_verdict(row, control, expected, main_modules):
    """Judge the vendor manifest corruption, its explicit refusals and the repaired state."""
    code = control["indexedError"]
    if any(row.get(name) is None for name in ("resident", "newClient", "residentAfterRepair", "reconnected")):
        return "BLOCKED", "the vendor scenario did not record every phase"
    status, reason = refusals_verdict(row, code)
    if status != "PASS":
        return status, reason
    if control["diagnosticText"] not in (row.get("diagnostic") or {}).get("message", ""):
        return "BLOCKED", "the Go SDK and private gopls did not confirm the frozen vendor failure"
    if not row.get("restored"):
        return "FAIL", "the disposable checkout differs from its baseline after the repair"
    if not row.get("moduleCacheUnchanged"):
        return "FAIL", "the module cache changed during the vendor scenario"
    status, reason = repaired_verdict(row["residentAfterRepair"])
    if status != "PASS":
        return status, reason
    if row["reconnected"].get("answers") != expected:
        return "FAIL", "a reconnected client differs from the oracle after the repair"
    if row["reconnected"].get("mainModules") != main_modules:
        return "FAIL", f"a reconnected client reports {row['reconnected'].get('mainModules')} main modules"
    return "PASS", None


def section_status(sections, needs):
    """Return the worst status of the needed sections with every reason, or None when all passed."""
    rows = {name: sections.get(name) or {} for name in needs}
    failed = [f"{name}: {row.get('reason')}" for name, row in rows.items() if row.get("status") == "FAIL"]
    if failed:
        return "FAIL", "; ".join(failed)
    blocked = [f"{name}: {row.get('reason') or 'no evidence recorded'}" for name, row in rows.items()
               if row.get("status") != "PASS"]
    return ("BLOCKED", "; ".join(blocked)) if blocked else None


def judge_scope(sections, plan):
    full, narrowed = sections["full"]["mainModules"], sections["narrowed"]
    if full.get("reported") != plan["mainModules"]["full"] or len(full.get("sdk") or ()) != plan["mainModules"]["full"]:
        return "FAIL", f"the full lane reports {full.get('reported')} main modules"
    if narrowed.get("label") != "narrowed" or narrowed["mainModules"].get("reported") != 1:
        return "FAIL", "the narrowed lane is not labeled as one selected module"
    return "PASS", None


def judge_cross_module(sections, plan):
    evidence, generated = sections["full"].get("crossModule") or {}, sections["full"].get("generated") or []
    if not evidence.get("definitions") or not evidence.get("references") or not set(plan["generated"]) <= set(generated):
        return "BLOCKED", "the oracle answers do not exercise cross-module and generated-code navigation"
    if sections["edits"].get("verified") is not True:
        return "FAIL", "the edits did not keep the probes equal to their oracles"
    return "PASS", None


def judge_vendor(sections, plan):
    refusal = (sections["full"].get("refusals") or {}).get("vendor-klog-origin") or {}
    if (refusal.get("outcome"), refusal.get("errorCode"), refusal.get("fallback")) != ("REFUSED", "unsupported_index_query", False):
        return "FAIL", "the vendor-origin query was not refused explicitly"
    if "modcache" in span_roots(sections["full"]["answers"]):
        return "FAIL", "the vendored lane answered from the module cache"
    return "PASS", None


def judge_paths(sections, plan):
    for key in ("full", "testExcluded", "hybridTestExcluded", "narrowed"):
        outside = set(span_roots(sections[key]["answers"])) - ALLOWED_ROOTS[key]
        if outside:
            return "FAIL", f"{key} answers name roots outside the permitted set: {sorted(outside)}"
    contexts = [(sections[key].get("context") or {}).get("identity", {}).get("contextId") for key in ("full", "testExcluded")]
    if None in contexts or contexts[0] == contexts[1]:
        return "FAIL", "the test-inclusive and test-excluded lanes shared one context"
    return "PASS", None


def navigation_breaches(sections):
    """Name the frozen navigation limits that a measured value exceeds.

    The memory peak is the highest of the full lane and both lifetimes of the edits, which load the same workspace.
    """
    metrics = sections["full"].get("metrics") or {}
    peaks = [metrics, *(((sections["edits"].get(lifetime) or {}).get("warmMetrics") or {})
                        for lifetime in ("baseline", "restart"))]
    peaks = [row.get("peakSampledMemoryBytes") for row in peaks]
    observed = dict(metrics, peakSampledMemoryBytes=max(filter(verdicts.metric, peaks), default=None))
    limits = (sections["full"].get("navigationBudget") or {}).get("max") or {}
    return [f"{name} {observed[name]:.0f} over {limit}" for name, limit in sorted(limits.items())
            if verdicts.metric(observed.get(name)) and observed[name] > limit]


def judge_metrics(sections, plan):
    proof = sections["edits"]
    budget = proof.get("recoveryVerdict") or {"status": "BLOCKED", "reason": "missing frozen recovery budget"}
    if budget.get("status") == "FAIL":
        # A measured breach stands even when other metrics are missing.
        return "FAIL", budget.get("reason") or "the recovery exceeded its frozen budget"
    if breaches := navigation_breaches(sections):
        return "FAIL", "the full workspace exceeded its frozen navigation budget: " + ", ".join(breaches)
    metrics = sections["full"].get("metrics") or {}
    names = ("firstCorrectAnswerMs", "warmDefinitionP50Ms", "warmDefinitionP95Ms", "warmReferencesP50Ms",
             "warmReferencesP95Ms", "sampledCPUSeconds", "peakSampledMemoryBytes", "steadyMemoryBytes")
    missing = [name for name in names if not verdicts.metric(metrics.get(name))]
    for key in ("full", "testExcluded", "hybridTestExcluded", "narrowed"):
        if not isinstance(sections[key].get("coverage"), dict):
            missing.append(key + ".coverage")
    for lifetime in ("baseline", "restart"):
        warm = (proof.get(lifetime) or {}).get("warmMetrics") or {}
        missing += [f"edits.{lifetime}.{name}" for name in ("wireP50Ms", "wireP95Ms", "steadyMemoryBytes")
                    if not verdicts.metric(warm.get(name))]
    if missing:
        return "BLOCKED", "metrics not recorded: " + ", ".join(missing)
    if budget.get("status") != "PASS":
        return budget.get("status", "BLOCKED"), budget.get("reason") or "the recovery budget has no verdict"
    navigation_budget = sections["full"].get("navigationBudget") or {}
    if not navigation_budget.get("max"):
        return "BLOCKED", navigation_budget.get("reason") or "missing frozen navigation budget"
    return "PASS", None


def judge_agreement(sections, plan):
    """Every lane verdict compared its answers and refusals with its oracle; the vendor and edit sections
    compared the failure state and every edited state. Only the edit proof needs a recheck here."""
    if sections["edits"].get("verified") is not True:
        return "FAIL", "the edits did not keep the probes equal to their oracles"
    return "PASS", None


def judge_initialization(sections, plan):
    attempts = {key: ((sections.get(key) or {}).get("initialization") or {}).get("attempts")
                for key in ("full", "testExcluded", "hybridTestExcluded", "narrowed")}
    if not attempts["full"]:
        return "BLOCKED", "the full lane recorded no attach"
    for key, rows in attempts.items():
        if rows is not None:
            status, reason = initialization_verdict(rows)
            if status != "PASS":
                return status, f"{key}: {reason}"
    return "PASS", None


JUDGES = {"mainModuleScope": judge_scope, "crossModuleProbes": judge_cross_module, "initialization": judge_initialization,
          "vendorRefusals": judge_vendor, "oracleAgreement": judge_agreement, "pathContainment": judge_paths,
          "lifecycleMetrics": judge_metrics}


def reduce_result(result, plan):
    """Judge every acceptance criterion from recorded evidence; nothing recorded is never PASS."""
    sections = result.get("sections") or {}
    checks = {}
    for name, needs in CRITERIA.items():
        # Attach evidence stands on its own even when a later probe of the lane failed.
        status = None if name == "initialization" else section_status(sections, needs)
        checks[name] = status or JUDGES[name](sections, plan)
    checkout = (result.get("checkouts") or {}).get("repository") or {}
    if not checkout.get("beforeSHA256") or checkout.get("beforeSHA256") != checkout.get("afterSHA256"):
        # Only the narrowed product lane reads the prepared checkout; before it runs, a change is preflight's.
        changed = checkout.get("afterSHA256") and unexpected_status(result) == "FAIL"
        checks["preparedCheckout"] = ("FAIL" if changed else "BLOCKED", "the prepared checkout was not proven unchanged")
    problems = result.get("problems") or []
    if problems:
        checks["stages"] = ("FAIL" if any(row["status"] == "FAIL" for row in problems) else "BLOCKED",
                            "; ".join(row["reason"] for row in problems))
    unchecked = [f"{name}: {row['processCheck']}" for name, row in (result.get("lifetimes") or {}).items()
                 if row.get("processCheck")]
    if unchecked:
        checks["processCleanup"] = ("BLOCKED", "; ".join(unchecked))
    if result.get("worktreeCleanup"):
        checks["worktreeCleanup"] = ("BLOCKED", "; ".join(result["worktreeCleanup"]))
    statuses = {status for status, _ in checks.values()}
    status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
    reasons = {name: reason for name, (state, reason) in checks.items() if state != "PASS"}
    return {"status": status, "reason": "; ".join(f"{name}: {reason}" for name, reason in reasons.items()) or None,
            "criteria": {name: {"status": state, "reason": reason} for name, (state, reason) in checks.items()}}


def native_inputs_problem(go, root, env, tags, timeout):
    """Return why native or hybrid clients cannot attach offline, or None.

    goplsd's native attach lists every package of each main module, so a
    profile prepared only for the indexed selection may lack those inputs
    (docs/development.md, --native-preflight). One timeout bounds the whole
    check, not each of the 36 module listings.
    """
    root = Path(root).resolve(strict=True)
    listing = ["list", "-e", "-json=ImportPath,Error,DepsErrors,Incomplete", "-tags=" + ",".join(tags), "./..."]
    deadline = time.monotonic() + timeout

    def remaining():
        left = deadline - time.monotonic()
        if left <= 0:
            raise TimeoutError(f"the whole-module native input check did not finish within {timeout} s")
        return left

    try:
        modules = [Path(row["Dir"]).resolve(strict=True)
                   for row in oracle_test_scope.go_json(go, ["list", "-m", "-json"], root, env, remaining(), "main modules")
                   if row.get("Main")]
        for module in modules:
            for row in oracle_test_scope.go_json(go, listing, module, env, remaining(), "native package inputs"):
                if row.get("Error") or row.get("DepsErrors") or row.get("Incomplete"):
                    where = module.relative_to(root).as_posix() if module.is_relative_to(root) else module.name
                    return f"native and hybrid clients need whole-module offline inputs, missing in {where}; {NATIVE_REMEDY}"
    except oracle_test_scope.TestScopeBlocked as error:
        return f"{error}; {NATIVE_REMEDY}"
    return None


def git_environment():
    return dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


def registered_worktrees(repository, work, env):
    """List the worktrees of repository that are registered under work."""
    work = work.resolve()
    listed = scale.git(repository, "worktree", "list", "--porcelain", env=env)
    roots = [line.removeprefix("worktree ") for line in listed.splitlines() if line.startswith("worktree ")]
    # Git prints forward slashes on Windows too, so compare paths rather than text.
    return [root for root in roots if Path(root) != work and Path(root).is_relative_to(work)]


@contextmanager
def worktrees(repository, revision, work, names, env, problems):
    """Add detached worktrees outside the prepared checkout and always remove them again.

    Cleanup problems are appended to problems instead of replacing the
    scenario's own outcome.
    """
    work.mkdir()
    added = []
    try:
        for name in names:
            root = work / name
            scale.git(repository, "worktree", "add", "--quiet", "--detach", str(root), revision, env=env)
            added.append(root.resolve(strict=True))
        yield added
    finally:
        for root in reversed(added):
            try:
                scale.git(repository, "worktree", "remove", "--force", str(root), env=env)
            except (OSError, subprocess.SubprocessError) as error:
                problems.append(f"git worktree remove {root.name} failed: {error}")
        for name in names:
            if (work / name).exists():
                try:
                    shutil.rmtree(work / name)
                except OSError as error:
                    problems.append(f"could not delete worktree {name}: {error.strerror or error}")
        # A failed or partial command can leave an entry without a directory, locked when add was interrupted.
        # git worktree prune would also drop entries of worktrees this run does not own.
        try:
            for root in registered_worktrees(repository, work, env):
                scale.git(repository, "worktree", "remove", "--force", "--force", root, env=env)
            stale = registered_worktrees(repository, work, env)
        except (OSError, subprocess.SubprocessError) as error:
            problems.append(f"could not remove the remaining worktree entries: {error}")
        else:
            if stale:
                problems.append(f"{len(stale)} worktree entries remain after the cleanup")


@contextmanager
def product_phase(result=None):
    """Treat an error while the candidate is serving as a candidate failure, as campaign-replay does.

    Every error type is converted, so an error that escapes a stage
    unconverted came from preflight, an oracle or the host and is BLOCKED.
    The first product phase marks result, and the mark stays set: a guard on
    the prepared checkout that trips on exit is then charged to the product.
    """
    if result is not None:
        result["phase"] = "product"
    try:
        yield
    except (restart.Blocked, navigation.CandidateFailure):
        raise
    except Exception as error:
        raise navigation.CandidateFailure(describe(error)) from error


def evidence_failure(error, result):
    """A guarded checkout changed: FAIL once the product ran, BLOCKED while preflight ran."""
    if result.get("phase") == "product":
        return navigation.CandidateFailure(str(error))
    return Blocked(f"preflight changed a guarded checkout: {error}")


def bind_lane(args, key, scope_path, oracle_path, prepared, plan):
    """Bind one prepared profile to its oracle as campaign-replay does."""
    spec, record = profiles.load(scope_path), profiles.load(oracle_path)
    _, queries = restart.verify_inputs(args, record, prepared, scope_path)
    if spec.get("profileID") != plan["profiles"][key]:
        raise Blocked(f"the {key} scope is not the prepared {plan['profiles'][key]} profile")
    for name in REFUSALS:
        # The oracle binds only the scope it was given, so an edited scope and a new oracle would still agree.
        if spec.get(name, {}) != plan["refusals"][key][name]:
            raise Blocked(f"the {key} scope does not carry the {name} of its catalog profile")
    repository = (prepared / "repository").resolve(strict=True)
    if any(not Path(path).resolve().is_relative_to(repository) for path in spec["original"]["roots"].values()):
        # The narrowed lane serves these roots directly; they must be the guarded checkout.
        raise Blocked(f"the {key} scope names roots outside the prepared checkout")
    if record.get("analysisTarget") != spec["target"] or record.get("indexTests") is not spec["indexTests"]:
        raise Blocked(f"the {key} oracle reports a different source profile")
    if sorted(query["id"] for query in queries) != sorted(plan["positives"][key]):
        raise Blocked(f"the {key} oracle does not cover exactly the profile's positive queries")
    try:
        navigation.verify_definition_files(spec.get("definitionFiles", {}), record["answers"])
    except ValueError as error:
        raise Blocked(f"the {key} oracle: {error}") from error
    names = sorted(set().union(*(spec.get(name, {}) for name in REFUSALS)))
    refusals = oracle.read_campaign_queries(prepared, names)[1] if names else []
    return SimpleNamespace(key=key, spec=spec, record=record, queries=queries, refusals=refusals,
                           scopeSHA256=scale.digest(scope_path), oracleSHA256=scale.digest(oracle_path))


def lane_tree(args, lane, section, work):
    """Select the lane's profile over section's roots with the offline environment of its oracle."""
    work.mkdir(parents=True)
    (work / "environment").mkdir()
    env, fixed = oracle.campaign_environment(args.go, lane.spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(section, env, work / "build")
    root = roots["checkout"]
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(args.go, root, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                       lane.spec["tags"], args.timeout, tests=lane.spec["indexTests"])
    files = scope.selected_sources(packages, lane.spec["indexTests"])
    inventory = {"packages": len(packages), "selectedGoFiles": len(files)}
    proof = lane.record.get("testExcludedProof")
    if proof is not None:
        # The oracle measured a mirror without tests, which holds no test-only package.
        test_only = oracle_test_scope.test_only_packages(packages)
        if sorted(test_only) != proof["removedTestOnlyPackages"]:
            raise Blocked(f"the {lane.key} selection over {root.name} has other test-only packages than its oracle's mirror")
        inventory["packages"] -= len(test_only)
    if inventory != {"packages": lane.record.get("packages"), "selectedGoFiles": lane.record.get("selectedGoFiles")}:
        raise Blocked(f"the {lane.key} selection over {root.name} differs from its oracle's inventory: {inventory}")
    prefix = root.relative_to(roots.get("repository", root))
    queries, refusals = deepcopy(lane.queries), deepcopy(lane.refusals)
    for query in [*queries, *refusals]:
        query["file"] = Path(query["file"]).relative_to(prefix).as_posix()
    return SimpleNamespace(root=root, repository=roots.get("repository", root), env=env, scope=scope, files=files,
                           queries=queries, refusals=refusals, inventory=inventory, patterns=patterns)


def settings(spec, env):
    goos, goarch = spec["target"].split("/")
    return {"goos": goos, "goarch": goarch, "cgo": str(int(spec["cgo"])), "gowork": env["GOWORK"],
            "indexTests": spec["indexTests"], "tags": spec["tags"], "buildFlags": ["-mod=" + spec["moduleMode"]],
            "env": dict(spec.get("compilerEnvironment", {}), GOMODCACHE=spec["moduleCache"])}


def daemon_processes(pid, record):
    """Map the daemon's descendants to their start times, or record why they are unknown and return None."""
    if os.name == "nt":
        record["processCheck"] = "the driver cannot list the daemon's processes on Windows"
        return None
    try:
        return restart.owned_processes(pid)
    except (OSError, subprocess.SubprocessError) as error:
        record["processCheck"] = f"could not list the daemon's processes: {error}"
        return None


@contextmanager
def daemon(args, directory, env, trace, name, record):
    """Run one owned daemon lifetime with its log under --log-dir when given.

    The daemon's descendants are listed before shutdown. Any that still run
    afterward are killed, and a lifetime that ended normally then fails. When
    the processes could not be checked, orphanProcesses stays None and
    processCheck says why, which blocks the result.
    """
    log = (args.log_dir / f"{name}.log").open("x+b" if args.engine else "w+b") if args.log_dir else tempfile.TemporaryFile()
    owned, orphans = None, None
    try:
        with log, scale_request_path.serve(SimpleNamespace(**vars(args), artifact_store=None), directory, env, log) as service, \
                trace.own(service.pid, "broker"):
            try:
                with navigation.engine_lifetime(args, service, directory, env, name):
                    yield service
            finally:
                owned = daemon_processes(service.pid, record)
    finally:
        try:
            if owned is not None:
                orphans = restart.survivors(owned, restart.SHUTDOWN_SECONDS) if owned else {}
            if orphans:
                restart.kill_owned(orphans)
        except (OSError, subprocess.SubprocessError) as error:
            record["processCheck"] = f"could not check the daemon's processes after shutdown: {error}"
        record["orphanProcesses"] = None if orphans is None else len(orphans)
    if orphans:
        raise navigation.CandidateFailure(f"the {name} left {len(orphans)} processes running after shutdown")


def register(args, directory, env, root, filters, profile_map):
    config = directory / "project.json"
    scale.dump(config, {"root": str(root), "discovery": "git", "directoryFilters": filters, "profiles": profile_map})
    return scale_request_path.control(args, directory, env, "project", "add", "--config", config)


@contextmanager
def client(args, directory, root, env, frontend, profile, sampler=None, timeout=None):
    """Connect one client; timeout bounds its initialization and defaults to args.timeout."""
    command = [args.broker, "mcp", "--root", root, "--runtime-dir", directory, "--" + frontend, "--profile", profile]
    with scale.process(command, env, root, f"kubernetes-{frontend}-{profile}", sampler) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout if timeout is None else timeout, lsp=False)
        peer.initialize(root)
        peer.timeout = args.timeout
        yield peer


def attach(args, stack, directory, tree, env, frontend, profile, trace, attempts):
    """Attach clients until one initializes, retrying the documented retryable codes.

    docs/runtime.md: an initial attach past the initialization budget returns
    a retryable timeout and is retried through a new goplsd mcp process;
    docs/contracts.md lists not_ready as retryable too. Every attempt is
    appended to attempts. One deadline bounds them all. Returns the open peer,
    kept in stack, or None when no attach completed before the deadline.
    """
    started = time.monotonic()
    deadline = started + args.timeout
    while True:
        attempt = ExitStack()
        try:
            peer = attempt.enter_context(client(args, directory, tree.root, env, frontend, profile, trace.tree,
                                                deadline - started))
        except scale.RPCError as error:
            attempt.close()
            attempts.append({"initialized": False, "code": error.failure, "message": str(error),
                             "elapsedSeconds": time.monotonic() - started})
            if error.failure not in WAITING:
                return None
            time.sleep(.2)
            started = time.monotonic()
            if started >= deadline:
                return None
            continue
        except BaseException as error:
            attempt.close()
            attempts.append({"initialized": False, "code": None, "message": f"client error: {describe(error)}",
                             "elapsedSeconds": time.monotonic() - started})
            raise
        finished = time.monotonic()
        if finished >= deadline:
            attempt.close()
            attempts.append({"initialized": False, "code": None, "message": "initialized after the deadline",
                             "elapsedSeconds": finished - started})
            return None
        attempts.append({"initialized": True, "elapsedSeconds": finished - started})
        stack.enter_context(attempt)
        return peer


def first_read(trace, ask, deadline):
    """Read once the connection stops reporting not_ready or timeout.

    A failed pass is removed from the timing trace and kept with its code, so
    every planned operation still has exactly one timing; the first correct
    answer is measured from the attach. A pass that ends after the deadline
    fails even when its answers are correct.
    """
    retries = []
    while True:
        mark = len(trace.operations)
        try:
            found = ask()
        except ValueError as error:
            code = failure_code(error)
            if code not in WAITING or time.monotonic() >= deadline:
                raise
            retries.append({"code": code, "operations": trace.operations[mark:]})
            del trace.operations[mark:]
        else:
            if time.monotonic() >= deadline:
                raise navigation.CandidateFailure("the first read ended after its deadline")
            return found, retries
        time.sleep(.2)


def lane_answers(peer, lane, tree, frontend, trace, timeout, repeats=0, *, engine=False):
    """Check the catalog, answer the positives with optional warm rounds, and ask the preregistered refusals."""
    listed = trace.call("tools/list", peer.call, "tools/list", {})
    navigation.verify_mcp_catalog(listed, lane.spec, frontend)
    codes = lane.spec.get(frontend + "Refusals", {})
    positives = [query for query in tree.queries if query["id"] not in codes]

    def answer():
        return navigation.mcp_answers(peer, lane.spec, frontend, tree.scope, tree.files, tree.root, positives, trace,
                                      navigation.fallback_engine(engine))

    (answers, context), retries = first_read(trace, answer, time.monotonic() + timeout)
    navigation.repeat_navigation(repeats, trace, (answers, context), answer)
    asked = [query for query in tree.refusals if query["id"] in codes]
    refusals = navigation.navigation_refusals(peer, tree.scope, tree.files, tree.root, asked, lane.spec, frontend,
                                              trace) if asked else {}
    return {"answers": answers, "context": context, "refusals": refusals, "codes": codes, "readRetries": retries}


def lane_row(key, lane, tree, frontend, plan):
    return {"status": RUNNING, "profile": lane.spec["profileID"], "frontend": frontend, "inventory": tree.inventory,
            "scopeSHA256": lane.scopeSHA256, "oracleSHA256": lane.oracleSHA256, "root": tree.root.name,
            "mainModules": {"expected": plan["mainModules"][key]},
            "initialization": {"attempts": [], "envelopeSeconds": ENVELOPE}}


def finish_lane(row, key, lane, recorded, found, plan, repeats=0):
    answers, context, refusals, codes = (found[name] for name in ("answers", "context", "refusals", "codes"))
    expected = {name: value for name, value in lane.record["answers"].items() if name not in codes}
    row.update(answers=answers, context=context, refusals=refusals, runtime=recorded, readRetries=found["readRetries"],
               coverage=coverage(expected, answers, codes, refusals, context))
    row["mainModules"]["reported"] = (context.get("scope") or {}).get("mainModules")
    metrics = (runtime.navigation_metrics(recorded, answers, repeats) if repeats else runtime.metrics(recorded, answers))
    row["metrics"] = dict(metrics, steadyMemoryBytes=steady_memory(recorded) if repeats else None)
    status, reason = lane_verdict(row, expected, codes, key, plan["mainModules"][key], lane.spec.get("definitionFiles", {}))
    row.update(status=status, reason=reason)
    return row


def settle(probe, deadline):
    """Repeat a refusal probe while it reports a transient state."""
    attempts = []
    while True:
        row = probe()
        attempts.append(row.get("errorCode"))
        if row.get("errorCode") not in TRANSIENT or time.monotonic() >= deadline:
            return dict(row, attempts=attempts)
        time.sleep(.2)


def attach_refusal(args, directory, tree, env, query):
    try:
        with client(args, directory, tree.root, env, "indexed", "default") as peer:
            return dict(controls.refuse_resident_definition(peer, tree.root, query), stage="query")
    except scale.RPCError as error:
        return {"outcome": "REFUSED", "errorCode": error.failure, "stage": "attach"}


def reconnect(args, directory, tree, env, lane, since, deadline):
    """Attach new clients until one answers before the deadline; return the answers and the time from since."""
    retries = []
    with runtime.Trace() as trace:
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise navigation.CandidateFailure(f"no new client recovered before the deadline: {retries}")
            try:
                with client(args, directory, tree.root, env, "indexed", "default", trace.tree, remaining) as peer:
                    answers, context = navigation.mcp_answers(peer, lane.spec, "indexed", tree.scope, tree.files,
                                                              tree.root, tree.queries, trace)
                break
            except ValueError as error:
                code = failure_code(error)
                if code not in (*TRANSIENT, restart.LOAD_FAILURE) or time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(f"a new client did not recover after the repair: {code or error}")
                retries.append(code)
            time.sleep(.2)
        finished = time.monotonic()
        if finished >= deadline:
            raise navigation.CandidateFailure("a new client recovered only after the deadline")
        elapsed = (finished - since) * 1000
    return {"answers": answers, "mainModules": (context.get("scope") or {}).get("mainModules"), "elapsedMs": elapsed,
            "retries": retries, "runtime": trace.record()}


def resident_definition(peer, root, query):
    """Ask the attached client for the vendored definition while the manifest is invalid."""
    observed = controls.refuse_resident_definition(peer, root, query)
    if observed["outcome"] == "ACCEPTED":
        return {"kind": "ok", "matches": False}
    return {"kind": "error", "code": observed.get("errorCode"), "message": "the vendored definition was refused"}


def cache_state(cache):
    """Map every module-cache entry to its type, size, identity and times.

    The change time moves with every write, so a file that is overwritten in
    place or replaced differs without reading the cache.
    """
    state = {}
    for entry in cache.rglob("*"):
        info = entry.lstat()
        # Reading a directory or adding to it is seen through its entries.
        state[entry.relative_to(cache).as_posix()] = (info.st_mode,) if stat.S_ISDIR(info.st_mode) else (
            info.st_mode, info.st_size, info.st_ino, info.st_mtime_ns, info.st_ctime_ns)
    return state


def vendor_scenario(args, work, directory, env, resident, lane, tree, control, row, main_modules):
    """Corrupt the frozen vendor stanza in the product worktree, require explicit refusals, then repair.

    row is the vendor section; it keeps the evidence of every phase reached.
    """
    query = next((query for query in tree.queries if query["id"] == control["query"]), None)
    if query is None:
        raise Blocked(f"the vendor control query {control['query']} is not a bound positive query")
    cache = Path(lane.spec["moduleCache"])
    cached = cache_state(cache)
    baseline = guard.snapshot_checkout(tree.root)
    path, original, modified = controls.vendor_replacement(tree.root, lane.spec, control["replace"])
    row.update(query=query["id"], file=control["replace"]["file"], originalSHA256=control["replace"]["originalSHA256"],
               invalidSHA256=control["replace"]["invalidSHA256"], resident=None, newClient=None,
               residentAfterRepair=None, reconnected=None)
    try:
        path.write_bytes(modified)
        changed = guard.compare_checkouts(baseline, guard.snapshot_checkout(tree.root), [row["file"]])
        if [item["path"] for item in changed["changes"]] != [row["file"]]:
            raise Blocked("the vendor mutation changed files outside the manifest")
        probe = SimpleNamespace(go=args.go, backend=args.backend, timeout=args.timeout)
        try:
            with guard.read_only_checkout(tree.root):
                row["diagnostic"] = controls.vendor_diagnostic(probe, dict(tree.env, GOCACHE=str(work / "diagnostic")),
                                                               tree.root, tree.root / query["file"], lane.spec, control)
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            raise Blocked(f"the oracle could not confirm the frozen vendor failure: {error}") from error
        with product_phase():
            deadline = time.monotonic() + args.timeout
            row["resident"] = watch(lambda: resident_definition(resident, tree.root, query), deadline)
            row["newClient"] = settle(lambda: attach_refusal(args, directory, tree, env, query), deadline)
        # isolated keeps a recorded FAIL, so a host error during the repair cannot turn it into BLOCKED.
        status, reason = refusals_verdict(row, control["indexedError"])
        if status == "FAIL":
            row.update(status=status, reason=reason)
    finally:
        path.write_bytes(original)
        repaired = time.monotonic()
    row["restored"] = guard.snapshot_checkout(tree.root)["sha256"] == baseline["sha256"]
    with product_phase():
        row["reconnected"] = reconnect(args, directory, tree, env, lane, repaired, repaired + args.timeout)
        with runtime.Trace() as trace:
            def ask():
                return navigation.mcp_answers(resident, lane.spec, "indexed", tree.scope, tree.files, tree.root,
                                              tree.queries, trace)[0]

            row["residentAfterRepair"] = watch(lambda: connection_outcome(ask, lane.record["answers"]),
                                               time.monotonic() + args.timeout)
    row["moduleCacheUnchanged"] = cache_state(cache) == cached
    status, reason = vendor_verdict(row, control, lane.record["answers"], main_modules)
    row.update(status=status, reason=reason)
    return row


def isolated(sections, name, function):
    """Run one section of a lifetime; record its failure and let the lifetime continue.

    Product errors arrive as candidate failures; any other error came from
    preflight, an oracle or the host. A section that passed and then lost
    later evidence does not stay PASS.
    """
    try:
        function()
        return
    except navigation.CandidateFailure as error:
        status, reason = "FAIL", str(error)
    except Exception as error:
        status, reason = "BLOCKED", describe(error)
    row = sections.setdefault(name, {"status": RUNNING})
    if row.get("status") in (RUNNING, "PASS"):
        row.update(status=status, reason=reason)


def attached_lane(args, directory, service, key, lane, tree, env, profile, plan, sections, repeats=0, keep=None):
    """Attach one indexed lane with the initialization retry and judge it; keep holds the client open when given."""
    row = sections[key] = lane_row(key, lane, tree, "indexed", plan)
    attempts = row["initialization"]["attempts"]
    with runtime.Trace() as trace, trace.own(service.pid, "broker"), product_phase(), ExitStack() as owned:
        peer = attach(args, owned if keep is None else keep, directory, tree, env, "indexed", profile, trace, attempts)
        if peer is None:
            raise navigation.CandidateFailure(f"no {key} attach completed: {[item['code'] for item in attempts]}")
        found = lane_answers(peer, lane, tree, "indexed", trace, args.timeout, repeats)
    finish_lane(row, key, lane, trace.record(), found, plan, repeats)
    return peer


def root_lifetime(args, work, plan, lanes, trees, repository, result):
    """Serve the full workspace lanes on the product worktree, then corrupt and repair its vendor tree."""
    sections = result["sections"]
    budget = navigation_budget(args, lanes["full"], repository, result["startedAt"])
    full, tree = lanes["full"], trees["full"]
    excluded = lanes["testExcluded"] if "testExcluded" in trees else None
    env = dict(tree.env, GOCACHE=str(work / "service-build"))
    profile_map = {"default": settings(full.spec, tree.env)}
    if excluded:
        if excluded.spec.get("directoryFilters", []) != full.spec.get("directoryFilters", []):
            raise Blocked("the full lanes need the same directory filters to share one registration")
        profile_map["without-tests"] = settings(excluded.spec, trees["testExcluded"].env)
    baseline = guard.snapshot_checkout(tree.root)["sha256"]
    state = SimpleNamespace(peer=None)
    lifetime = result["lifetimes"]["root"] = {}
    with ExitStack() as stack:
        directory = stack.enter_context(restart.owned_runtime())
        owner = stack.enter_context(runtime.Trace())
        with product_phase(result):
            service = stack.enter_context(daemon(args, directory, env, owner, "root-daemon", lifetime))
            register(args, directory, env, tree.root, full.spec.get("directoryFilters", []), profile_map)

        def full_lane():
            sdk = profiles.main_modules(args.go, tree.root, tree.root, tree.env, plan["modules"], args.timeout)
            state.peer = attached_lane(args, directory, service, "full", full, tree, env, "default", plan, sections,
                                       args.warm_repeats, keep=stack)
            row = sections["full"]
            row["navigationBudget"] = budget
            row["mainModules"]["sdk"] = sdk
            row["crossModule"] = cross_module_evidence(tree.queries, row["answers"], plan["modules"])
            row["generated"] = generated_definitions(row["answers"])

        result["stage"] = "full lane"
        isolated(sections, "full", full_lane)
        if excluded:
            other = trees["testExcluded"]
            result["stage"] = "test-excluded lane"
            isolated(sections, "testExcluded", lambda: attached_lane(
                args, directory, service, "testExcluded", excluded, other, env, "without-tests", plan, sections))

            def hybrid_lane():
                row = sections["hybridTestExcluded"] = lane_row("hybridTestExcluded", excluded, other, "hybrid", plan)
                problem = native_inputs_problem(args.go, other.root, dict(other.env, GOCACHE=str(work / "native-check")),
                                                excluded.spec["tags"], args.timeout)
                if problem:
                    raise Blocked(problem)
                attempts = row["initialization"]["attempts"]
                with runtime.Trace() as trace, trace.own(service.pid, "broker"), product_phase(), ExitStack() as owned:
                    hybrid = attach(args, owned, directory, other, env, "hybrid", "without-tests", trace, attempts)
                    if hybrid is None:
                        raise navigation.CandidateFailure(
                            f"no hybrid attach completed: {[item['code'] for item in attempts]}")
                    found = lane_answers(hybrid, excluded, other, "hybrid", trace, args.timeout,
                                         engine=args.engine)
                finish_lane(row, "hybridTestExcluded", excluded, trace.record(), found, plan)

            result["stage"] = "hybrid test-excluded lane"
            isolated(sections, "hybridTestExcluded", hybrid_lane)

        if guard.snapshot_checkout(tree.root)["sha256"] != baseline:
            raise navigation.CandidateFailure("navigation changed the product worktree")
        result["stage"] = "vendor manifest"
        if state.peer is None:
            sections["vendor"] = {"status": "BLOCKED", "reason": "the full lane left no attached client"}
        else:
            row = sections["vendor"] = {"status": RUNNING}
            isolated(sections, "vendor", lambda: vendor_scenario(
                args, work, directory, env, state.peer, full, tree, plan["controls"]["vendor"], row,
                plan["mainModules"]["full"]))
    lifetime["runtime"] = owner.record()


def narrowed_lifetime(args, work, plan, lane, tree, result):
    """Attach the explicitly selected staging module as its own context over the prepared checkout."""
    sections = result["sections"]
    sdk = profiles.main_modules(args.go, tree.root, tree.repository, tree.env, [plan["narrowedRoot"]], args.timeout)
    env = dict(tree.env, GOCACHE=str(work / "service-build"))
    lifetime = result["lifetimes"]["narrowed"] = {}
    with ExitStack() as stack:
        directory = stack.enter_context(restart.owned_runtime())
        owner = stack.enter_context(runtime.Trace())
        with product_phase(result):
            service = stack.enter_context(daemon(args, directory, env, owner, "narrowed-daemon", lifetime))
            register(args, directory, env, tree.root, lane.spec.get("directoryFilters", []),
                     {"default": settings(lane.spec, tree.env)})
        attached_lane(args, directory, service, "narrowed", lane, tree, env, "default", plan, sections)
        sections["narrowed"].update(label="narrowed", selectedModule=plan["narrowedRoot"])
        sections["narrowed"]["mainModules"]["sdk"] = sdk
    lifetime["runtime"] = owner.record()


def verify_navigation_plan(path, lane, candidate, started, system, repeats):
    """Check a navigation plan against the calibration inside the full lane's own oracle; return its limits."""
    require, plan = verdicts.require, profiles.load(path)
    record, limits = lane.record, plan.get("max")
    require(plan.get("format") == 1 and plan.get("candidateSHA256") == candidate
            and plan.get("baselineSHA256") == lane.oracleSHA256,
            "the navigation plan names different candidate or oracle bytes")
    require(isinstance(limits, dict) and set(limits) == set(NAVIGATION_METRICS) and all(map(verdicts.metric, limits.values())),
            "the navigation plan must limit exactly " + ", ".join(NAVIGATION_METRICS))
    calibration = record.get("calibration")
    require(isinstance(calibration, dict) and calibration.get("system") == system
            and calibration.get("cacheStates") == runtime.CACHE_STATES,
            "the oracle was not calibrated on this host with these cache states")
    load_limit = plan.get("maxReferenceLoad1Before")
    verdicts.require_reference_start(calibration.get("loadBefore"), load_limit, "navigation calibration")
    require(verdicts.load_observation(calibration.get("loadAfter")), "missing reference host load after the calibration")
    require(lane.spec.get("warmRepeats") == repeats, "the calibration ran other warm rounds than this run")
    measured = runtime.navigation_metrics(record["runtime"], record["answers"], repeats)
    require(measured == record["metrics"] and all(verdicts.metric(measured.get(name)) for name in NAVIGATION_METRICS),
            "the calibration lacks a limited metric or differs from its raw timing evidence")
    timestamp = verdicts.parse_timestamp
    require(timestamp(record["recordedAt"]) < timestamp(plan["frozenAt"]) < timestamp(started),
            "the navigation plan must be frozen after the calibration and before this run")
    return {"planSHA256": scale.digest(path), "baselineSHA256": lane.oracleSHA256, "max": limits,
            "oracle": {name: measured[name] for name in NAVIGATION_METRICS}, "rule": plan.get("rule"),
            "maxReferenceLoad1Before": load_limit}


def navigation_budget(args, lane, repository, started):
    """Return the frozen limits of the full lane, or why they do not apply."""
    if args.navigation_plan is None:
        return {"reason": "missing frozen navigation budget"}
    try:
        budget = verify_navigation_plan(args.navigation_plan, lane, scale.digest(args.broker), started,
                                        runtime.observed_system(args.go, repository, reference=True), args.warm_repeats)
        # The calibration timed its private gopls from a settled host, after the same preparation.
        budget["loadBefore"] = runtime.reference_start(budget["maxReferenceLoad1Before"], args.timeout, "navigation candidate")
        return budget
    except (OSError, KeyError, TypeError, ValueError) as error:
        return {"reason": f"the navigation plan does not apply: {error}"}


def edit_identity(args, lane, source, proof, repository, preparation):
    """The recovery identity campaign-control records for the live edits control."""
    identity = {"control": EDIT_CONTROL, "sourceRevision": source["revision"], "target": lane.spec["target"],
                "backend": navigation.native_tools(args.go, args.backend, args.manifest), "editPatches": proof["editPatches"],
                "controlsManifestSHA256": proof["controlsManifestSHA256"]}
    identity.update(checkoutSHA256=proof["oracle"]["baseline"]["checkoutSHA256"],
                    profileManifestSHA256=lane.spec["profileManifestSHA256"],
                    queryCatalogSHA256=source["queryCatalogSHA256"], sourceManifestSHA256=source["sourceManifestSHA256"],
                    mainModules=preparation["mainModules"], inventory=preparation["inventory"],
                    warmRepeats=args.warm_repeats, system=runtime.observed_system(args.go, repository, reference=True))
    return identity


def recovery_budget(args, lane, source, proof, repository, started):
    """Check the frozen live-edits recovery plan, or return why it does not apply."""
    if args.recovery_plan is None:
        return None, {"status": "BLOCKED", "reason": "missing frozen recovery budget"}
    try:
        preparation = profiles.load(args.scope.parent / "preparation.json")
        identity = edit_identity(args, lane, source, proof, repository, preparation)
        limit = profiles.load(args.recovery_plan).get("maxReferenceLoad1Before")
        proof["referenceLoadBefore"] = runtime.reference_start(limit, args.timeout, "recovery candidate")
        return controls.verify_recovery_plan(args.recovery_plan, args.baseline, identity, scale.digest(args.broker),
                                             started, proof["referenceLoadBefore"]), None
    except (OSError, KeyError, TypeError, ValueError) as error:
        return None, {"status": "BLOCKED", "reason": f"the recovery plan does not apply: {error}"}


def edits_stage(args, work, plan, lane, oracle_tree, product_tree, prepared, source, result):
    """Run the live edits control's oracle and replay on the two disposable worktrees."""
    control = plan["controls"]["edit"]
    proof = result["sections"]["edits"] = {
        "status": RUNNING, "control": EDIT_CONTROL, "warmRepeats": args.warm_repeats,
        "queryCatalogSHA256": source["queryCatalogSHA256"], "controlsManifestSHA256": controls.control_digest(EDIT_CONTROL),
        "editPatches": {phase: control["editPhases"][phase]["sha256"] for phase in edits.PHASES}, "phases": {}}
    patches = {phase: oracle.fixture_asset(control["editPhases"][phase], "saved edit") for phase in edits.PHASES}
    _, positives = oracle.read_campaign_queries(prepared, plan["positives"]["full"])
    baseline, renamed = edits.queries_for(control, positives)
    native = SimpleNamespace(backend=args.backend, timeout=args.timeout, warm_repeats=args.warm_repeats)
    result["stage"] = "edit oracle"
    proof["oracle"] = edits.capture_oracle(native, (oracle_tree.root, oracle_tree.env, oracle_tree.scope, oracle_tree.files),
                                           work / "edit-oracle", lane.spec, control, baseline, renamed, patches,
                                           calibrate=False)
    original = proof["oracle"]["baseline"]
    if ({name: original["answers"].get(name) for name in lane.record["answers"]} != lane.record["answers"]
            or original["checkoutSHA256"] != lane.record["checkouts"]["source"]["afterSHA256"]):
        raise Blocked("the edit worktree's oracle differs from the supplied full-workspace oracle")
    recipe, _, catalog = profiles.load_recipe({"corpus": control["corpus"]}, control["profile"])
    problem = edit_oracle_problem(proof["oracle"], control, catalog, recipe.get("definitionFiles", {}))
    if problem:
        raise Blocked(f"the private gopls edit oracle disagrees with the frozen control: {problem}")
    budget, verdict = recovery_budget(args, lane, source, proof, prepared / "repository", result["startedAt"])
    store = work / "edit-store"
    store.mkdir(mode=0o700)
    candidate = SimpleNamespace(go=args.go, backend=args.backend, manifest=args.manifest, broker=args.broker,
                                artifact_store=store, frontend="indexed", timeout=args.timeout,
                                warm_repeats=args.warm_repeats, extended=False, mode="wall")
    if getattr(args, "engine", False):
        candidate.engine = True
        candidate.candidate_sha256 = args.candidate_sha256
        candidate.engine_checks = args.engine_checks
    result["stage"] = "edit replay"
    with product_phase(result):
        try:
            edits.replay(candidate, (product_tree.root, product_tree.env, product_tree.scope, product_tree.files),
                         lane.spec, control, baseline, renamed, patches, proof)
        except scale.RPCError as error:
            # The shared replay attaches each daemon lifetime once and cannot retry through a new client.
            if str(error).startswith("initialize:") and error.failure in WAITING:
                raise Blocked(f"the live-edits replay got the documented retryable {error.failure} from its "
                              "only initialize") from error
            raise
    proof["verified"] = edits.verify_passing_edits(proof, control)
    worst = max(proof["phases"][phase]["restored"]["elapsedAfterRestoreMs"] for phase in edits.PHASES)
    proof["firstCorrectAfterRestoreMs"] = worst
    if budget is not None:
        verdict = dict(budget, status="PASS")
        if worst > budget["maxFirstCorrectAfterRestoreMs"]:
            verdict.update(status="FAIL", reason="saved-edit recovery exceeded the frozen budget")
    proof.update(recoveryVerdict=verdict, status="PASS" if proof["verified"] else "FAIL",
                 reason=None if proof["verified"] else "the saved edits and restart did not prove the frozen scenario")


def stage(result, names, function, *arguments):
    """Run one stage; its first unfinished section takes the failure and the later ones are BLOCKED.

    Product errors arrive as candidate failures; any other error came from
    preflight, an oracle or the host. An error after every section finished,
    such as a daemon that did not shut down, is kept as a stage problem.
    """
    sections = result["sections"]
    try:
        function(*arguments)
        return
    except navigation.CandidateFailure as error:
        status, reason = "FAIL", str(error)
    except Exception as error:
        status, reason = "BLOCKED", describe(error)
    reason = f"{result['stage']}: {reason}"
    unfinished = [name for name in names if (sections.get(name) or {}).get("status") in (None, RUNNING)]
    if not unfinished:
        result.setdefault("problems", []).append({"stage": result["stage"], "status": status, "reason": reason})
        return
    first, *rest = unfinished
    sections[first] = dict(sections.get(first) or {}, status=status, reason=reason)
    for name in rest:
        sections[name] = {"status": "BLOCKED", "reason": f"not run: {reason} ({status})"}


def file_digest(path):
    try:
        return scale.digest(path)
    except OSError:
        return None


def entry_digest(path, key, collection="corpora"):
    try:
        return scale.manifest_entry_digest(path, key, collection)
    except (OSError, ValueError):
        return None


def preflight(args, result):
    """Record the tools, every supplied input and the host first, so a BLOCKED result still carries them."""
    supplied = {"full": (args.scope, args.oracle), "testExcluded": (args.test_excluded_scope, args.test_excluded_oracle),
                "narrowed": (args.narrowed_scope, args.narrowed_oracle)}
    result["inputs"] = {
        "lanes": {key: {"scopeSHA256": file_digest(scope), "oracleSHA256": file_digest(record)}
                  for key, (scope, record) in supplied.items() if scope is not None},
        "navigationPlanSHA256": file_digest(args.navigation_plan) if args.navigation_plan else None,
        "recoveryPlanSHA256": file_digest(args.recovery_plan) if args.recovery_plan else None,
        "baselineSHA256": file_digest(args.baseline) if args.baseline else None,
        # Each shared manifest is bound by Kubernetes' own entries, so another corpus's edits keep this record valid.
        "manifests": {"profiles": entry_digest(profiles.PROFILES, CORPUS),
                      "controls": {name: entry_digest(controls.CONTROLS, name, "controls") for name in (VENDOR_CONTROL, EDIT_CONTROL)},
                      "queries": entry_digest(oracle.ACCEPTANCE_QUERIES, CORPUS), "sources": entry_digest(oracle.ACCEPTANCE_SOURCES, CORPUS)},
        "tools": {"backend": file_digest(args.backend), "backendManifest": file_digest(args.manifest),
                  "sdk": file_digest(args.go)}}
    result.update(corpus=CORPUS, candidateSHA256=file_digest(args.broker))
    result["system"] = runtime.observed_system(args.go, args.prepared.resolve(strict=True) / "repository")


def run(args, work, plan, result):
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    source = profiles.load(prepared / "source.json")
    if source.get("corpus") != CORPUS:
        raise Blocked("the prepared source is not the pinned Kubernetes corpus")
    result["sourceRevision"] = source.get("revision")
    sections = result["sections"]
    supplied = {"full": (args.scope, args.oracle), "testExcluded": (args.test_excluded_scope, args.test_excluded_oracle),
                "narrowed": (args.narrowed_scope, args.narrowed_oracle)}
    lanes = {}
    for key, (scope, record) in supplied.items():
        if scope is None:
            sections[key] = {"status": "BLOCKED", "reason": f"no {LANES[key]} profile was supplied; "
                                                            "prepare it with prepare-profile and campaign-oracle"}
            continue
        try:
            lanes[key] = bind_lane(args, key, scope, record, prepared, plan)
        except Exception as error:
            sections[key] = {"status": "BLOCKED", "reason": describe(error)}
        else:
            result["inputs"]["lanes"][key]["profile"] = lanes[key].spec["profileID"]
    git_env = git_environment()
    oracle.verify_prepared_checkout(repository, source, git_env)
    try:
        with guard.read_only_checkout(repository) as observed:
            result["checkouts"] = {"repository": observed}
            scenarios(args, work, plan, lanes, prepared, repository, source, git_env, observed, result)
    except guard.EvidenceError as error:
        raise evidence_failure(error, result) from error


def scenarios(args, work, plan, lanes, prepared, repository, source, git_env, observed, result):
    """Run the lanes and scenarios while the caller keeps the prepared checkout guarded."""
    sections = result["sections"]
    for key in list(lanes):
        if lanes[key].record["checkouts"]["source"]["afterSHA256"] != observed["beforeSHA256"]:
            sections[key] = {"status": "BLOCKED", "reason": "source bytes do not match the independent oracle"}
            del lanes[key]
    if "testExcluded" not in lanes:
        sections["hybridTestExcluded"] = {"status": "BLOCKED", "reason": "the test-excluded profile is not bound"}
    if "narrowed" in lanes:
        lane = lanes["narrowed"]
        result["stage"] = "narrowed lane"
        stage(result, ["narrowed"], lambda: narrowed_lifetime(
            args, work / "narrowed", plan, lane, lane_tree(args, lane, lane.spec["original"], work / "narrowed"), result))
    if "full" not in lanes:
        for name in ("vendor", "edits"):
            sections[name] = {"status": "BLOCKED", "reason": "the full workspace profile is not bound"}
        return
    result["stage"] = "worktrees"
    cleanup = result.setdefault("worktreeCleanup", [])
    with worktrees(repository, source["revision"], work / "trees", ["oracle", "product"], git_env, cleanup) as roots:
        if any(guard.snapshot_checkout(root)["sha256"] != observed["beforeSHA256"] for root in roots):
            raise Blocked("a disposable worktree differs from the prepared checkout")
        oracle_root, product_root = roots
        full, trees = lanes["full"], {}

        def select(lane, root, name):
            trees[name] = lane_tree(args, lane, rebase(lane.spec["original"], repository, root), work / name)

        result["stage"] = "selection"
        stage(result, ["full", "vendor", "edits"],
              lambda: (select(full, product_root, "full"), select(full, oracle_root, "oracle")))
        if "testExcluded" in lanes:
            stage(result, ["testExcluded", "hybridTestExcluded"],
                  lambda: select(lanes["testExcluded"], product_root, "testExcluded"))
        if "full" not in trees or "oracle" not in trees:
            return
        stage(result, ["full", "testExcluded", "hybridTestExcluded", "vendor"],
              root_lifetime, args, work, plan, lanes, trees, repository, result)
        result["stage"] = "edits"
        stage(result, ["edits"], edits_stage, args, work, plan, full, trees["oracle"], trees["full"], prepared,
              source, result)
        result["stage"] = "product worktree"
        after = guard.snapshot_checkout(product_root)["sha256"]
        result["checkouts"]["product"] = {"beforeSHA256": observed["beforeSHA256"], "afterSHA256": after}
        if after != observed["beforeSHA256"]:
            raise navigation.CandidateFailure("the product worktree differs from its baseline after the scenarios")


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--prepared", type=Path, required=True, help="prepare-source output with repository/ and source.json")
    parser.add_argument("--scope", type=Path, required=True, help="prepared staging-vendor scope.json")
    parser.add_argument("--oracle", type=Path, required=True, help="campaign-oracle result for --scope")
    for name in ("test-excluded", "narrowed"):
        parser.add_argument(f"--{name}-scope", type=Path)
        parser.add_argument(f"--{name}-oracle", type=Path)
    restart.add_candidate_options(parser)
    parser.add_argument("--go", default="go")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--log-dir", type=Path, help="existing directory for the daemon logs")
    parser.add_argument("--warm-repeats", type=int, default=20, help="warm rounds for the full lane and the edits, 0 to 20")
    parser.add_argument("--navigation-plan", type=Path,
                        help="frozen limits for the full lane, from the calibration that --oracle records")
    parser.add_argument("--recovery-plan", type=Path, help="frozen live-edits recovery plan from campaign-control")
    parser.add_argument("--baseline", type=Path, help="campaign-control --calibrate result named by the plan")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout < ENVELOPE + 60:
        parser.error(f"--timeout must be at least {ENVELOPE + 60} seconds to observe the initialization budget")
    if not 0 <= args.warm_repeats <= 20:
        parser.error("--warm-repeats must be between zero and twenty")
    for name in ("test_excluded", "narrowed"):
        if (getattr(args, name + "_scope") is None) != (getattr(args, name + "_oracle") is None):
            parser.error(f"--{name.replace('_', '-')}-scope and -oracle go together")
    if (args.recovery_plan is None) != (args.baseline is None):
        parser.error("--recovery-plan and --baseline go together")
    if args.log_dir is not None and not args.log_dir.is_dir():
        parser.error("--log-dir must be an existing directory")
    # The checkout guard ends before the result is written, so it could not report these files.
    repository = (args.prepared / "repository").resolve()
    for name in ("output", "log_dir"):
        destination = getattr(args, name)
        if destination is not None and destination.resolve().is_relative_to(repository):
            parser.error(f"--{name.replace('_', '-')} must be outside the prepared checkout")
    restart.check_workspace_options(parser, args)
    return args


def main(argv):
    args = parse_args(argv)
    args.frontend, args.extended, args.mode = "indexed", False, "wall"
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "sections": {}, "lifetimes": {}}
    plan = error = None
    try:
        with tempfile.TemporaryDirectory(prefix="si-k8s-") as directory:
            work = Path(directory).resolve()
            with restart.workspace_candidate(args, work, result):
                preflight(args, result)
                plan = load_plan()
                run(args, work, plan, result)
    except navigation.CandidateFailure as caught:
        error = {"status": "FAIL", "reason": str(caught)}
    except (restart.Blocked, *TYPED_ERRORS) as caught:
        error = {"status": "BLOCKED", "reason": scale.error_text(caught)}
    except Exception as caught:  # A malformed reply must still leave a result file.
        error = {"status": unexpected_status(result), "reason": describe(caught)}
    try:
        verdict = reduce_result(result, plan) if plan else {"status": "BLOCKED", "reason": None, "criteria": {}}
    except Exception as caught:
        verdict = {"status": "BLOCKED", "reason": f"the recorded evidence could not be judged: {describe(caught)}",
                   "criteria": {}}
    if error:
        result["error"] = error
        if error["status"] == "FAIL" or verdict["status"] == "PASS":
            verdict["status"] = error["status"]
        verdict["reason"] = "; ".join(filter(None, (error["reason"], verdict["reason"])))
    result.update(verdict)
    result["stage"] = "complete" if result["status"] == "PASS" else result["stage"]
    recorded = datetime.now(timezone.utc).isoformat()
    try:
        try:
            write_result(args.output, dict(result, recordedAt=recorded))
        except (TypeError, ValueError) as caught:
            # Evidence that cannot be written cannot support a PASS.
            result.update(status="FAIL" if result["status"] == "FAIL" else "BLOCKED",
                          reason="; ".join(filter(None, (f"the full result could not be written: {caught}",
                                                         result["reason"]))))
            write_result(args.output, {key: result.get(key) for key in (
                "status", "reason", "stage", "startedAt", "corpus", "candidateSHA256", "criteria")} | {"recordedAt": recorded})
    except OSError as caught:
        # An earlier result at this path is still whole; say that it is not this run's.
        print(f"no result was written for this {result['status']} run: {caught}", file=sys.stderr)
        return 1
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
