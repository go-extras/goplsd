"""Qualify Tailscale platform and feature-profile isolation (#248).

The driver binds the pinned Tailscale source to one prepared campaign profile
per analysis target and feature setting, each with its independent private
gopls oracle. Every supplied profile must pass an offline whole-module native
preflight before any agent starts; a missing or incomplete profile is BLOCKED
with the preparation command that supplies it. The profiles then share one
module cache, so two registered profiles differ only in target, tags, feature
level or SDK. One daemon serves all profiles at once on the read-only
prepared checkout and on disposable worktrees: clean attach and warm rounds,
alternating batches, architecture feature levels, an unsupported target, a
platform-file edit and an intentional type error in one worktree, a
one-profile registration change, and a cache-preserving restart. Each cell
keeps its raw evidence, and each acceptance criterion of the issue is reduced
from named cells. Anything that goes wrong before the product phase is
BLOCKED; after it, a wrong answer or an unexplained error is FAIL. A
criterion without evidence is BLOCKED, never PASS.

With --calibrate the driver never starts goplsd. It measures the budgeted
metrics with each profile's independent private gopls on the same prepared
inputs, writes the raw samples, and freezes the performance budget for the
candidate digest: time limits are twice the oracle's measurement, memory 1.5
times, recovery twice, each rounded up. A calibration that misses a metric
writes no budget.
"""

import argparse
from collections import Counter
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

import acceptance_edits as edits
import acceptance_freshness as freshness
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_overlays as overlays
import acceptance_profiles as profiles
from acceptance_ptah import write_result
import acceptance_restart as restart
import acceptance_runtime as runtime
import acceptance_verdict
import oracle_test_scope
import scale
import scale_indexed_mcp
import scale_request_path
import shared_index_oracle as oracle


CORPUS = "tailscale"
REVISION = "6081a9209617fdb44ed6549bede042162f2814da"
TARGET_PROFILES = {"linux-amd64": "linux/amd64", "linux-arm64": "linux/arm64", "darwin-amd64": "darwin/amd64",
                   "darwin-arm64": "darwin/arm64", "windows-amd64": "windows/amd64"}
OMIT_SSH = "no-ssh"
PROFILES = (*TARGET_PROFILES, OMIT_SSH)
PLATFORM_QUERY, FEATURE_QUERY, SDK_QUERY = "atomic-platform-rename", "ssh-feature-flag", "atomic-standard-stat"
DISTINGUISHING = (PLATFORM_QUERY, FEATURE_QUERY, SDK_QUERY)
PLATFORM_FILES = {True: "atomicfile/atomicfile_windows.go", False: "atomicfile/atomicfile_notwindows.go"}
FEATURE_FILES = {True: "feature/buildfeatures/feature_ssh_enabled.go",
                 False: "feature/buildfeatures/feature_ssh_disabled.go"}
CONDREGISTER, MAYBE_SSH, SSH_IMPORT = "tailscale.com/feature/condregister", "maybe_ssh.go", "tailscale.com/feature/ssh"
REPOSITORY = "repository"
# (worktree, profile). The Windows worktree also carries a Linux context, so
# its platform edit has an unaffected profile inside the same checkout.
WORKTREE_CONTEXTS = (("linux", "linux-amd64"), ("darwin", "darwin-arm64"), ("windows", "windows-amd64"),
                     ("windows", "linux-amd64"))
EDITED_WORKTREE, EDITED_PROFILE, BYSTANDER = "windows", "windows-amd64", "linux-amd64"
EDITED_FILE, SHARED_FILE = PLATFORM_FILES[True], "atomicfile/atomicfile.go"
PACKAGE_LINE = b"package atomicfile\n"
# The undefined name goes after the import block: a declaration before it is a syntax error, not a type error.
IMPORTS_END = b'\t"golang.org/x/sys/windows"\n)\n'
COMMENT_LINE = b"// goplsd tailscale platform edit\n"
UNDEFINED = "goplsdTailscaleUndefined"
LOAD_FAILURE = restart.LOAD_FAILURE
# Non-default feature levels; the SDK default is recorded with each.
FEATURE_LEVELS = {"linux-amd64": ("GOAMD64", "v3"), "linux-arm64": ("GOARM64", "v8.1")}
UNSUPPORTED = {"profile": "freebsd-amd64", "goos": "freebsd", "goarch": "amd64",
               "errorCode": "unsupported_index_profile"}
# The registration change gives this profile name the no-ssh settings.
CHANGED_PROFILE = "linux-amd64"
ALTERNATE_SDK = "linux-amd64-alternate-sdk"
TRANSIENT = ("not_ready", "stale_generation", "timeout")
# docs/runtime.md: a timed-out or not yet ready attach is retried through a new
# `goplsd mcp` process, never by sending initialize again on the same session.
ATTACH_RETRY = ("timeout", "not_ready")
# After a retired-binding error the old connection is watched this long, and
# at least once more, so a later answer from the old state is still caught.
RETIRED_WATCH_SECONDS = 10
# mcp_answers requires one generation per pass; an edit observed between two
# queries of the same pass is retried like a transient refusal.
GENERATION_RACES = ("changed index generation", "generation changed during")
# Typed codes a refused launcher may print instead of answering initialize.
STDERR_CODES = re.compile(r"\b(workspace_load_failed|unsupported_index_profile|invalid_configuration|not_ready|"
                          r"timeout|stale_generation)\b")
# The pause before a resident context that has not followed an edit or a restore is asked again. The calibration
# asks private gopls with the same pause.
POLL_SECONDS = .2
# Processes are idle when they use less than this share of one core for the whole window.
QUIET_CORES, QUIET_WINDOW_SECONDS, QUIET_LIMIT_SECONDS = .2, 2, 120
FILE_CHANGED = 2  # LSP FileChangeType.Changed
ALTERNATING_ROUNDS = 3
NAVIGATION_METRICS = ("firstCorrectAnswerMs", "warmDefinitionP95Ms", "warmReferencesP95Ms", "peakSampledMemoryBytes")
RECOVERY_CASES = ("platformEdit", "intentionalFailure")
BUDGET_METRICS = (*NAVIGATION_METRICS, "recoveryMs")
# The owner's rule for freezing a budget from the oracle-only calibration, and the factor of each metric.
RULE = {"timeFactor": 2.0, "memoryFactor": 1.5, "recoveryFactor": 2.0}
FACTORS = {"firstCorrectAnswerMs": "timeFactor", "warmDefinitionP95Ms": "timeFactor",
           "warmReferencesP95Ms": "timeFactor", "peakSampledMemoryBytes": "memoryFactor",
           "recoveryMs": "recoveryFactor"}
COMMIT_ENV = {"GIT_AUTHOR_NAME": "acceptance", "GIT_AUTHOR_EMAIL": "acceptance@example.invalid",
              "GIT_COMMITTER_NAME": "acceptance", "GIT_COMMITTER_EMAIL": "acceptance@example.invalid",
              "GIT_AUTHOR_DATE": "2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE": "2000-01-01T00:00:00Z"}
CELLS = ("profiles", "sdk", "platform", "feature", "concurrent", "worktrees", "featureLevels", "unsupportedTarget",
         "alternateSDK", "platformEdit", "intentionalFailure", "profileChange", "restart", "checkouts", "performance")
# Each acceptance criterion of #248 and the cells whose evidence decides it.
CRITERIA = {
    "platformAndFeatureMembership": ("profiles", "platform", "feature"),
    "noCrossIdentityCache": ("profiles", "concurrent", "worktrees", "featureLevels", "alternateSDK", "profileChange",
                             "restart"),
    "verifiedSDK": ("sdk",),
    "analysisNotExecution": ("profiles", "concurrent"),
    "oracleAgreement": ("profiles", "concurrent", "worktrees", "featureLevels", "unsupportedTarget", "platformEdit",
                        "intentionalFailure", "profileChange", "restart"),
    "checkoutPaths": ("concurrent", "worktrees", "checkouts"),
    "measuredLifecycle": ("concurrent", "platformEdit", "intentionalFailure", "restart", "performance"),
    "perCellEvidence": CELLS,
}


class Blocked(restart.Blocked):
    """The prepared fixture or host cannot exercise this cell."""


class LauncherExit(ValueError):
    """The MCP launcher exited before it answered; failure is the typed code it printed, if any."""

    def __init__(self, message):
        super().__init__(message)
        self.failure = stderr_code(message)


def remedy(name):
    return (f"prepare it with `shared_index_oracle.py prepare-profile --prepared PREPARED --profile {name} "
            "--native-preflight --go GO --directory NEW_DIRECTORY`, capture its oracle with `shared_index_oracle.py "
            "campaign-oracle` over the recorded query IDs, and pass both with --scope and --oracle")


def expected_recipe(name):
    """The target, tags, definition files and membership the story pins for one profile."""
    target = TARGET_PROFILES.get(name, "linux/amd64")
    windows, omit = target.startswith("windows/"), name == OMIT_SSH
    ssh = not (windows or omit)
    return {"target": target, "tags": ["ts_omit_ssh"] if omit else [],
            "definitionFiles": {PLATFORM_QUERY: ["checkout", PLATFORM_FILES[windows]],
                                FEATURE_QUERY: ["checkout", FEATURE_FILES[not omit]]},
            "packageMembership": {CONDREGISTER: {"directory": "feature/condregister", "goFiles": {MAYBE_SSH: ssh},
                                                 "imports": {SSH_IMPORT: ssh}}}}


def check_catalog():
    """Require the pinned profile and query catalogs to hold the probes this story names."""
    catalog = {query["id"]: query for query in profiles.corpus_queries(CORPUS)}
    if any(name not in catalog or "definition" not in catalog[name]["operations"] for name in DISTINGUISHING):
        raise ValueError("the Tailscale query catalog lacks a distinguishing definition probe")
    recipes = {}
    for name in PROFILES:
        recipe, modules, selected = profiles.load_recipe({"corpus": CORPUS}, name)
        wanted = expected_recipe(name)
        if (recipe["target"] != wanted["target"] or recipe["tags"] != wanted["tags"] or modules != ["."]
                or recipe["workspace"] != "off" or recipe["cgo"] or recipe["selection"] != "main-modules"
                or recipe["moduleMode"] != "readonly" or recipe["indexTests"] is not True
                or recipe.get("directoryFilters") or recipe.get("indexedAdmission")
                or {key: recipe.get("definitionFiles", {}).get(key) for key in wanted["definitionFiles"]}
                != wanted["definitionFiles"]
                or recipe.get("packageMembership") != wanted["packageMembership"]
                or not set(DISTINGUISHING) <= {query["id"] for query in selected}):
            raise ValueError(f"the pinned {name} profile differs from the platform and feature story")
        recipes[name] = recipe
    return recipes


def definition_file(answers, query):
    """Return the one [root, path] that a query's definitions name, or None."""
    paths = {tuple(span[:2]) for span in (answers.get(query) or {}).get("definition") or ()}
    return list(paths.pop()) if len(paths) == 1 else None


def selection_verdict(observed, recipes, query):
    """Judge one distinguishing definition in every profile against its pinned file and oracle.

    observed maps a profile to its oracle and product answers.
    """
    for name, row in sorted(observed.items()):
        wanted = recipes[name]["definitionFiles"][query]
        if definition_file(row["oracle"], query) != wanted:
            return "BLOCKED", f"the {name} oracle does not resolve {query} to {wanted[1]}"
        if (row["product"] or {}).get(query) != row["oracle"].get(query):
            return "FAIL", f"{name} resolved {query} to {definition_file(row['product'] or {}, query)}, not {wanted[1]}"
    missing = [name for name in PROFILES if name not in observed]
    if missing:
        return "BLOCKED", "no product evidence for " + ", ".join(missing)
    return "PASS", None


def combine(*verdicts):
    """FAIL over BLOCKED over PASS, keeping the first reason of the deciding status."""
    for status in ("FAIL", "BLOCKED"):
        for verdict, reason in verdicts:
            if verdict == status:
                return status, reason
    return "PASS", None


def membership_verdict(observed, recipes):
    """Judge the frozen positive and negative condregister membership probes in every profile.

    Both sides come from Go itself, the oracle record and the driver's own
    listing, not from goplsd, so a disagreement means the inputs moved:
    BLOCKED, never FAIL. goplsd's tag selection is judged by the SSH
    definition probe.
    """
    for name, row in sorted(observed.items()):
        wanted = recipes[name]["packageMembership"]
        if row.get("oracle") != wanted:
            return "BLOCKED", f"the {name} oracle records different condregister membership"
        if row.get("profile") != wanted:
            return "BLOCKED", f"the driver's {name} listing selects different condregister files or imports"
    selected = {row["profile"][CONDREGISTER]["goFiles"][MAYBE_SSH] for row in observed.values()}
    missing = [name for name in PROFILES if name not in observed]
    if missing or selected != {True, False}:
        return "BLOCKED", "the positive and negative membership probes need " + ", ".join(missing or PROFILES)
    return "PASS", None


def isolation_problem(contexts):
    """Return why distinct identities share a cache key or context, or None.

    contexts maps a label to the registered profile and the provenance it
    reported. One profile may keep one key across checkouts; two profiles with
    different effective inputs may never share one, and two (checkout, profile)
    pairs may never share a context.
    """
    keys, identities = {}, {}
    for label, row in sorted(contexts.items()):
        owner = keys.setdefault(row["profileKey"], row["profile"])
        if owner != row["profile"]:
            return f"{label} shares its profile key with profile {owner}"
        other = identities.setdefault(row["contextId"], label)
        if other != label:
            return f"{label} shares its context with {other}"
    return None


def refusal_verdict(row, code):
    if not isinstance(row, dict):
        return "FAIL", "no refusal was recorded"
    if row.get("outcome") == "REFUSED" and row.get("errorCode") == code and row.get("fallback") is False:
        if row.get("late"):
            return "FAIL", f"refused with {code} only after the deadline"
        return "PASS", None
    if row.get("outcome") == "ACCEPTED":
        return "FAIL", "an answer was returned where the profile or source state must be refused"
    return "FAIL", f"refused with {row.get('errorCode')!r}, not {code}"


def retired_verdict(outcomes, allow_answer=True):
    """Judge every reply of an existing connection after a change.

    The connection may wait while not ready, follow the current state (only
    when allow_answer), or end with a retired-binding error. After such an
    error every later reply must be another retired-binding error or the
    current answer, and there must be at least one later reply. An answer
    from an old state, or from a connection whose profile was replaced,
    always fails. So does a first answer or retired-binding error that came
    only after the deadline.
    """
    if not outcomes:
        return "FAIL", "the existing connection was not asked"
    retired_at = None
    for index, outcome in enumerate(outcomes):
        kind, code = outcome.get("kind"), outcome.get("code")
        if kind == "ok":
            if not allow_answer:
                return "FAIL", "the existing connection answered after its registered profile changed"
            if outcome.get("matches") is not True:
                return "FAIL", "the existing connection answered from a previous state"
        elif kind == "invalid":
            return "FAIL", f"the existing connection returned an answer outside its profile: {outcome.get('message')}"
        elif code in freshness.RETIRED:
            retired_at = index if retired_at is None else retired_at
        elif code is None:
            return "FAIL", f"the existing connection failed without a typed code: {outcome.get('message')}"
        elif retired_at is not None:
            return "FAIL", f"the existing connection reported {code!r} after a retired-binding error"
        elif code not in ATTACH_RETRY:
            return "FAIL", f"the existing connection ended with {code!r}, not a retired-binding error"
    if outcomes[-1].get("late") and outcomes[-1].get("code") not in ATTACH_RETRY:
        return "FAIL", "the existing connection settled only after the deadline"
    if outcomes[-1].get("kind") == "ok":
        return "PASS", None
    if retired_at is None:
        return "FAIL", "the existing connection was still not ready at the deadline"
    if retired_at == len(outcomes) - 1:
        return "FAIL", "the existing connection was asked only once after a retired-binding error"
    return "PASS", None


def existing_connection(probe, deadline, watch=RETIRED_WATCH_SECONDS):
    """Probe an existing connection after a change and return every outcome.

    It waits while the connection is not ready and stops at the first answer.
    After the first retired-binding error it keeps asking until the deadline,
    cut to watch seconds, and at least once more. A reply that ends the wait
    after the deadline is marked late.
    """
    outcomes, retired = [], False
    while True:
        outcome = probe()
        late = not retired and time.monotonic() >= deadline
        outcomes.append(dict(outcome, late=True) if late else outcome)
        if late or outcome["kind"] != "error":
            return outcomes
        code = outcome["code"]
        if code in freshness.RETIRED:
            if not retired:
                retired, deadline = True, min(deadline, time.monotonic() + watch)
            elif time.monotonic() >= deadline:
                return outcomes
        elif retired or code not in ATTACH_RETRY:
            return outcomes
        time.sleep(.2)


def diagnostics_verdict(observed, oracle_states):
    """The edited Windows build reports the type error; the Linux build and the other checkout do not."""
    wanted = {"edited": True, "bystander": False, "otherCheckout": False, "restored": False}
    if (oracle_states or {}).get("edited", {}).get("marker") is not True:
        return "BLOCKED", "private gopls did not report the frozen Windows type error"
    for key, marker in wanted.items():
        row = observed.get(key)
        if not isinstance(row, dict) or type(row.get("marker")) is not bool:
            return "BLOCKED", f"no native diagnostics were recorded for {key}"
        if row["marker"] is not marker:
            return "FAIL", f"native diagnostics for {key} {'lack' if marker else 'report'} the Windows type error"
    return "PASS", None


def shift_answers(answers, relative, line):
    """The oracle answers after one whole line is inserted at zero-based line in relative."""
    def moved(span):
        root, path, start, column, end, end_column = span
        here = root == "checkout" and path == relative
        return [root, path, start + (here and start >= line), column, end + (here and end >= line), end_column]

    return {query: {operation: sorted(moved(span) for span in spans) for operation, spans in operations.items()}
            for query, operations in answers.items()}


def edit_point(original, after, line, name):
    """Return the byte offset and zero-based line number at which line goes after the unique whole line after."""
    index = original.find(after)
    if (not line.endswith(b"\n") or not after.endswith(b"\n") or original.count(after) != 1
            or index > 0 and original[index - 1:index] != b"\n"):
        raise Blocked(f"the frozen edit anchor is not one whole line in {name}")
    offset = index + len(after)
    return offset, original[:offset].count(b"\n")


def insert_line(path, after, line):
    """Insert line after the unique whole line after; return the original bytes and the inserted line number."""
    original = path.read_bytes()
    offset, number = edit_point(original, after, line, path.name)
    path.write_bytes(original[:offset] + line + original[offset:])
    return original, number


def steady_memory(recorded):
    """Median whole-tree memory from the first warm round on, or None when the series cannot show it."""
    kind = recorded.get("memoryKind")
    starts = [row["startMs"] for row in recorded["operations"] if row["round"] > 0]
    if not kind or not starts or recorded.get("resourceSampleLimitReached"):
        return None
    values = [row[kind] for row in recorded["ownedProcessSamples"]
              if row["startMs"] >= min(starts) and row.get(kind) is not None]
    return statistics.median(values) if values else None


def worst_metrics(navigation, recovery):
    """Keep measured breaches visible even when another required row is incomplete."""
    measured, missing = {}, []

    def include(name, row, keys):
        for key in keys:
            value = row.get(key) if isinstance(row, dict) else None
            if not acceptance_verdict.metric(value):
                missing.append(f"{name}.{key}")
            else:
                measured[key] = max(measured.get(key, value), value)

    for name in PROFILES:
        row = navigation.get(name)
        include(name, row.get("metrics") if isinstance(row, dict) else None, NAVIGATION_METRICS)
    for name in RECOVERY_CASES:
        include(name, recovery.get(name), ("recoveryMs",))
    return measured, missing


def performance_verdict(measured, budget, candidate, started, missing_rows=()):
    """Judge measured metrics against a budget frozen for this candidate before timing began."""
    if budget is None:
        return "BLOCKED", ("no frozen Tailscale performance budget; freeze one from an oracle-only calibration "
                           "before candidate timing and pass it with --budget")
    maxima = budget.get("max") if isinstance(budget, dict) else None
    try:
        frozen = acceptance_verdict.parse_timestamp(budget["frozenAt"])
    except (KeyError, TypeError, ValueError):
        return "BLOCKED", "the budget lacks a time-zone-qualified frozenAt"
    if (budget.get("format") != 1 or budget.get("candidateSHA256") != candidate or not isinstance(maxima, dict)
            or maxima.keys() != set(BUDGET_METRICS)
            or not all(acceptance_verdict.metric(value) for value in maxima.values())):
        return "BLOCKED", "the budget does not name this candidate with finite limits for known metrics"
    if frozen >= started:
        return "BLOCKED", "the budget was frozen after candidate timing began"
    missing = sorted(key for key in maxima if not acceptance_verdict.metric(measured.get(key)))
    # A measured breach stands even when another metric is missing.
    exceeded = sorted(key for key, limit in maxima.items() if key not in missing and measured[key] > limit)
    if exceeded:
        return "FAIL", "performance limit exceeded: " + ", ".join(exceeded)
    if missing_rows:
        return "BLOCKED", "no measurement for " + ", ".join(missing_rows)
    if missing:
        return "BLOCKED", "no measurement for " + ", ".join(missing)
    return "PASS", None


def sdk_verdict(evidence):
    """The verified SDK answers every profile; no toolchain is switched or downloaded during the run."""
    version, path = evidence["resolved"]["version"], evidence["resolved"]["path"]
    if any(value != version for field in ("profileVersions", "pinnedVersions") for value in evidence[field].values()):
        return "BLOCKED", "a prepared profile pins or selects a different Go version than the resolved SDK"
    if any(evidence["toolchainModules"]["before"].values()):
        return "BLOCKED", "a module cache already holds a downloaded Go toolchain"
    if "after" not in evidence["toolchainModules"] or evidence.get("sdkSHA256After") is None:
        return "BLOCKED", "the SDK was not checked after the run"
    if any(evidence["toolchainModules"]["after"].values()):
        return "FAIL", "a Go toolchain module appeared in a module cache during the run"
    if evidence["sdkSHA256After"] != evidence["resolved"]["sha256"]:
        return "BLOCKED", "the SDK executable changed during the run"
    environment = evidence.get("serviceEnvironment") or {}
    if environment.get("GOTOOLCHAIN") != "local" or environment.get("GOPROXY") != "off":
        return "BLOCKED", "the service did not run with GOTOOLCHAIN=local and GOPROXY=off"
    doctor = evidence.get("doctor") or {}
    for name, row in sorted(doctor.items()):
        # A wrong selection stands even when doctor did not report another profile.
        wanted = row.get("expected") or {"version": version, "path": path}
        if (set(row.get("goVersions") or ()) - {wanted["version"]} or set(row.get("goPaths") or ()) - {wanted["path"]}):
            return "FAIL", f"{name} selected another Go executable than the verified SDK"
    if not doctor:
        return "BLOCKED", "the service never reported its selected Go executable"
    unreported = sorted(set(evidence["profileVersions"]) - set(doctor))
    if unreported:
        return "BLOCKED", "doctor was not asked for " + ", ".join(unreported)
    for name, row in sorted(doctor.items()):
        if not row.get("goVersions") or not row.get("goPaths"):
            return "BLOCKED", f"doctor did not report the selected Go executable for {name}"
    return "PASS", None


def cell_status(row):
    """A cell without recorded evidence cannot pass."""
    if not isinstance(row, dict) or row.get("status") not in ("PASS", "FAIL", "BLOCKED"):
        return "BLOCKED"
    if row["status"] == "PASS" and not row.get("evidence"):
        return "BLOCKED"
    return row["status"]


def reduce_cells(cells):
    """Reduce each criterion from its named cells; a missing or unproved cell blocks it."""
    criteria = {}
    for name, needed in CRITERIA.items():
        statuses = {cell: cell_status(cells.get(cell)) for cell in needed}
        failed = [cell for cell, status in statuses.items() if status == "FAIL"]
        blocked = [cell for cell, status in statuses.items() if status == "BLOCKED"]
        criteria[name] = {"status": "FAIL" if failed else "BLOCKED" if blocked else "PASS", "cells": list(needed),
                          "failed": failed, "blocked": blocked}
    statuses = {row["status"] for row in criteria.values()}
    return "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS", criteria


def failure_code(error):
    """Return the typed refusal code of an RPC or indexed-tool failure, or None."""
    if isinstance(error, (scale.RPCError, LauncherExit)):
        return error.failure
    text = str(error)
    prefix = "indexed query failed: "
    if text.startswith(prefix):
        return text.removeprefix(prefix)
    if any(marker in text for marker in GENERATION_RACES):
        return "not_ready"
    return None


def stderr_code(text):
    match = STDERR_CODES.search(text)
    return match.group(1) if match else None


def attach_code(error):
    """The typed code of a failed attach, or None."""
    return failure_code(error) if isinstance(error, (scale.RPCError, LauncherExit)) else None


def quiet_wait(cpu_seconds, limit=QUIET_LIMIT_SECONDS):
    """Wait until sampled processes use almost no processor time, and record how that went.

    cpu_seconds reads their total processor time. A wait that reaches the limit is recorded as not quiet, and the
    caller goes on: processes that stay busy must not keep a measurement from being taken.
    """
    started = since = time.monotonic()
    used = cpu_seconds()
    while True:
        time.sleep(QUIET_WINDOW_SECONDS / 4)
        now, total = time.monotonic(), cpu_seconds()
        if (total - used) / (now - since) > QUIET_CORES:
            since, used = now, total
        elif now - since >= QUIET_WINDOW_SECONDS:
            return {"quiet": True, "waitedMs": (now - started) * 1000}
        if now - started >= limit:
            return {"quiet": False, "waitedMs": (now - started) * 1000}


def process_ticks(root):
    """Processor ticks and command name of root and each descendant by pid; empty where /proc is absent."""
    seen, pending = {}, [root]
    while pending:
        pid = pending.pop()
        if pid in seen:
            continue
        base = Path(f"/proc/{pid}")
        try:
            name, _, rest = (base / "stat").read_text().rpartition(")")
            fields = rest.split()
            seen[pid] = (name.split("(", 1)[1], int(fields[11]) + int(fields[12]))
            for task in (base / "task").iterdir():
                pending.extend(int(child) for child in (task / "children").read_text().split())
        except (OSError, ValueError, IndexError):
            continue
    return seen


def busiest(before, after, seconds, ticks_per_second, count=8):
    """The processes that used the most processor time between two process_ticks results, as cores.

    A process that started in between counts from zero; one that ended is missing. Only the command name is kept,
    because the arguments can hold private paths.
    """
    if seconds <= 0:
        return []
    rows = [{"pid": pid, "name": name, "cores": round((ticks - before.get(pid, (name, 0))[1]) / ticks_per_second / seconds, 3)}
            for pid, (name, ticks) in after.items()]
    return sorted(rows, key=lambda row: (-row["cores"], row["pid"]))[:count]


def in_time(deadline, what):
    """Refuse a success that came only after its deadline."""
    if time.monotonic() >= deadline:
        raise navigation.CandidateFailure(f"{what} only after the deadline")


@contextmanager
def product_phase(result):
    """Mark the start of the product phase and treat an unexplained error inside it as a candidate failure.

    The mark stays set afterward, so a checkout guard that trips on exit is
    attributed to the product, not to the oracles.
    """
    result["phase"] = "product"
    try:
        yield
    except (restart.Blocked, navigation.CandidateFailure):
        raise
    except Exception as error:
        raise navigation.CandidateFailure(scale.failure_reason(error)) from error


def evidence_failure(error, result):
    """A guarded checkout changed: FAIL once the product ran, BLOCKED while preflight or the oracles ran."""
    if result.get("phase") == "product":
        return {"status": "FAIL", "reason": f"a guarded checkout changed: {error}"}
    return {"status": "BLOCKED", "reason": f"preflight or an oracle changed a guarded checkout: {error}"}


def unexpected_status(result):
    """The status of an error no handler expected: BLOCKED before the product phase, FAIL after."""
    return "FAIL" if result.get("phase") == "product" else "BLOCKED"


def safe_digest(path):
    try:
        return scale.digest(Path(path)) if path is not None and Path(path).is_file() else None
    except OSError:
        return None


def safe_entry_digest(path):
    """Digest Tailscale's own entry of a shared manifest, so another corpus's edits keep this record valid."""
    try:
        return scale.manifest_entry_digest(path, CORPUS)
    except (OSError, ValueError):
        return None


def input_digests(args):
    """Digests of every supplied input, recorded first so that a BLOCKED result carries them."""
    return {"scopes": [safe_digest(path) for path in args.scope],
            "oracles": [safe_digest(path) for path in args.oracle],
            "source": safe_digest(Path(args.prepared) / "source.json"), "backendManifest": safe_digest(args.manifest),
            "backend": safe_digest(args.backend), "broker": safe_digest(args.broker),
            "budget": safe_digest(args.budget)}


def check_profile_options(parser, args):
    """Protect inputs in both modes, even when a result records a blocked run."""
    restart.check_candidate_flags(parser, args)
    programs = ((args.archive, args.oracle_backend, args.oracle_backend_manifest) if args.engine
                else (args.broker, args.backend, args.manifest))
    inputs = {path.resolve() for path in (*args.scope, *args.oracle, *programs, args.prepared / "source.json",
                                         scale.absolute_program(args.go))}
    if alternate := getattr(args, "alternate_go", None):
        inputs.add(scale.absolute_program(alternate).resolve())
    if args.budget:
        inputs.add(args.budget.resolve())
    repository = (args.prepared / "repository").resolve()
    for name in ("output", "budget_output", "log_dir"):
        destination = getattr(args, name)
        if destination is None:
            continue
        path = destination.resolve()
        flag = "--" + name.replace("_", "-")
        if path in inputs:
            parser.error(f"{flag} must not name an input file")
        if path.is_relative_to(repository):
            parser.error(f"{flag} must be outside the prepared checkout")


def resolve_profile_sdk(args):
    """A wrapper may select a different program. Check it before any result can be written."""
    try:
        args.go = scale.resolve_go(scale.absolute_program(args.go))
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        print(f"cannot resolve the analysis SDK: {error}", file=sys.stderr)
        return False
    for name in ("output", "budget_output"):
        path = getattr(args, name)
        if path is not None and path.resolve() == args.go.resolve():
            print(f"--{name.replace('_', '-')} must not name the analysis SDK executable", file=sys.stderr)
            return False
    return True


@contextmanager
def bound_candidate(args, result):
    """Keep the isolated broker through the final integrity check, including during calibration."""
    with tempfile.TemporaryDirectory(prefix="si-profile-", ignore_cleanup_errors=True) as directory:
        work = Path(directory).resolve()
        if not args.engine:
            result["inputs"] = input_digests(args)
            args.manifest = args.manifest.resolve(strict=True)
        restart.bind_candidate(args, work, result)
        if args.engine:
            result["inputs"] = input_digests(args)
        yield work
        restart.verify_candidate(args, result)


def native_preflight(go, root, env, tags, timeout, *, scratch, tests=True):
    """Check offline that goplsd's attach preflight can load this target and tags.

    It runs what the product runs per module root: the module graph listing
    (`go list -m -json all`) when go.mod declares a local replacement, then
    the whole-module `go list -e -json ./...`. A failure names the command.
    GOWORK is off for every profile here, so scratch receives no files.
    """
    offline = dict(env, **oracle_test_scope.OFFLINE, GOVCS="*:off")
    try:
        modules = profiles.prepare_module_metadata(go, scratch, root, root, ["."], offline, offline, timeout,
                                                   test_excluded=not tests)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        return {"status": "BLOCKED", "reason": f"offline `go list -m -json all` failed: {error}"}
    command = ["list", "-e", "-json=ImportPath,Error,DepsErrors,Incomplete", "-tags=" + ",".join(tags), "./..."]
    try:
        rows = list(oracle_test_scope.go_json(go, command, root, offline, timeout, "offline native package inputs"))
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        return {"status": "BLOCKED", "reason": f"offline `go list -e -json ./...` failed: {error}"}
    broken = sorted(row.get("ImportPath") or "?" for row in rows
                    if not row.get("ImportPath") or row.get("Error") or row.get("DepsErrors") or row.get("Incomplete"))
    if broken or not rows:
        return {"status": "BLOCKED", "reason": "incomplete native package metadata: " + ", ".join(broken[:5] or ["none"])}
    return {"status": "PASS", "packages": len(rows),
            "moduleGraph": "not listed: no local replacement" if modules is None else modules}


def toolchain_modules(cache):
    """Names of downloaded Go toolchain modules in a module cache."""
    found = []
    for parent in (Path(cache) / "golang.org", Path(cache) / "cache" / "download" / "golang.org"):
        if parent.is_dir():
            found.extend(sorted(entry.name for entry in parent.iterdir() if entry.name.startswith("toolchain")))
    return found


def doctor_values(value, key):
    """Collect every string under key in a nested doctor result."""
    if isinstance(value, dict):
        found = [value[key]] if isinstance(value.get(key), str) and value[key] else []
        return found + [item for child in value.values() for item in doctor_values(child, key)]
    if isinstance(value, list):
        return [item for child in value for item in doctor_values(child, key)]
    return []


def git_environment():
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    return dict(env, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


def git(repository, *words, env, timeout, index=None):
    extra = dict(COMMIT_ENV, GIT_INDEX_FILE=str(index)) if index else COMMIT_ENV
    return subprocess.run(["git", "-C", str(repository), *words], env=dict(env, **extra), check=True,
                          capture_output=True, text=True, timeout=timeout).stdout.strip()


def base_commit(repository, revision, env, timeout):
    """Commit the prepared checkout's exact bytes, including a staged fixture patch, for the worktrees.

    A copy of the index takes the staged and untracked files, and only objects
    are written, so the prepared checkout and its index stay as the oracle saw
    them. A clean checkout yields the pinned revision itself.
    """
    if git(repository, "rev-parse", "HEAD", env=env, timeout=timeout) != revision:
        raise Blocked("the prepared checkout is not at the pinned revision")
    with tempfile.TemporaryDirectory(prefix="ts-index-") as scratch:
        index = Path(scratch) / "index"
        shutil.copyfile(Path(git(repository, "rev-parse", "--absolute-git-dir", env=env, timeout=timeout)) / "index",
                        index)
        git(repository, "add", "--all", env=env, timeout=timeout, index=index)
        tree = git(repository, "write-tree", env=env, timeout=timeout, index=index)
    if tree == git(repository, "rev-parse", "HEAD^{tree}", env=env, timeout=timeout):
        return revision
    return git(repository, "commit-tree", tree, "-p", revision, "-m", "tailscale acceptance base", env=env,
               timeout=timeout)


STORE_COUNTERS = ("storeHits", "storeMisses", "storeErrors", "typeChecks")


def store_counters(state):
    """The artifact-store counters of a service state; a missing or malformed counter is the candidate's failure."""
    counters = {key: state.get(key) for key in STORE_COUNTERS}
    if any(type(value) is not int for value in counters.values()):
        raise navigation.CandidateFailure(f"the service did not report its artifact-store counters: {counters}")
    return counters


def drained_store(saved):
    """Check the first lifetime's artifact store once its saves have drained.

    A failed or dropped save is the candidate's failure; a store that saved
    nothing leaves nothing to restore, which blocks the restart cell.
    """
    if saved.get("failed") or saved.get("dropped"):
        raise navigation.CandidateFailure(f"the artifact store reported failed or dropped saves: {saved}")
    if not saved.get("saved"):
        raise Blocked(f"the first lifetime saved no artifacts: {saved}")
    return saved


def diagnostic_text(result):
    """Return the text items of a go_diagnostics result, or "" when it carries none."""
    content = result.get("content") if isinstance(result, dict) else None
    if not isinstance(content, list):
        return ""
    return "".join(item["text"] for item in content if isinstance(item, dict) and isinstance(item.get("text"), str))


def registered_worktrees(repository, directory, env, timeout):
    """List the worktrees of repository that are registered below directory."""
    directory = directory.resolve()
    # -z keeps a path with a newline in one field.
    listed = git(repository, "worktree", "list", "--porcelain", "-z", env=env, timeout=timeout)
    roots = [field.removeprefix("worktree ") for field in listed.split("\0") if field.startswith("worktree ")]
    # Git prints forward slashes on Windows too, so compare paths rather than text.
    return [root for root in roots if Path(root).is_relative_to(directory)]


@contextmanager
def worktrees(repository, base, names, directory, env, timeout, problems):
    """Add one detached worktree per name outside the prepared checkout and always remove them.

    Cleanup problems are appended to problems instead of replacing the run's
    own outcome.
    """
    directory.mkdir()
    added = {}
    try:
        for name in names:
            git(repository, "worktree", "add", "--quiet", "--detach", str(directory / name), base, env=env,
                timeout=timeout)
            added[name] = (directory / name).resolve(strict=True)
        yield added
    finally:
        for name, root in added.items():
            try:
                git(repository, "worktree", "remove", "--force", str(root), env=env, timeout=timeout)
            except (OSError, subprocess.SubprocessError) as error:
                problems.append(f"git worktree remove {name} failed: {error}")
        for name in names:
            if (directory / name).exists():
                try:
                    shutil.rmtree(directory / name)
                except OSError as error:
                    problems.append(f"could not delete worktree {name}: {error.strerror or error}")
        # A failed or partial command can leave an entry without a directory, locked when add was interrupted.
        # git worktree prune would also drop entries of worktrees this run does not own.
        try:
            for root in registered_worktrees(repository, directory, env, timeout):
                git(repository, "worktree", "remove", "--force", "--force", root, env=env, timeout=timeout)
            stale = registered_worktrees(repository, directory, env, timeout)
        except (OSError, subprocess.SubprocessError) as error:
            problems.append(f"could not remove the remaining worktree entries: {error}")
        else:
            if stale:
                problems.append(f"{len(stale)} worktree entries remain after the cleanup")


def union_module_cache(caches, target):
    """Link every profile's module cache into one directory and return the number of files.

    Module cache entries are content addressed by module and version, so two
    caches never hold different bytes under one name. Files are hard-linked
    where the file system allows it and copied otherwise. An interrupted
    extraction cannot be merged safely and blocks the run.
    """
    target.mkdir()
    files = 0
    for cache in caches:
        for directory, names, entries in os.walk(cache):
            base = Path(directory)
            relative = base.relative_to(cache)
            (target / relative).mkdir(parents=True, exist_ok=True)
            for name in names:
                if (base / name).is_symlink():
                    raise Blocked(f"the module cache {cache} holds a symbolic link: {(relative / name).as_posix()}")
            for name in entries:
                source, destination = base / name, target / relative / name
                if restart.interrupted_cache_entry(relative / name) or source.is_symlink():
                    raise Blocked(f"the module cache {cache} holds an interrupted or linked entry: "
                                  f"{(relative / name).as_posix()}")
                if destination.exists():
                    continue
                try:
                    os.link(source, destination)
                except OSError:
                    shutil.copy2(source, destination)
                files += 1
    return files


def cache_state(cache):
    """Map each module-cache file to its type, size, identity and times, without reading it.

    The change time moves with every write, so a file that is overwritten in
    place differs even when its size and modification time are kept.
    """
    state = {}
    for directory, _, names in os.walk(cache):
        for name in names:
            path = Path(directory) / name
            info = path.lstat()
            state[path.relative_to(cache).as_posix()] = (info.st_mode, info.st_size, info.st_ino, info.st_mtime_ns,
                                                         info.st_ctime_ns)
    return state


def changed_files(before, after):
    """Name up to five files of before that were changed, replaced or removed.

    New files are left out: an offline Go command may add its lock file.
    """
    return sorted(path for path, row in before.items() if after.get(path) != row)[:5]


def rebind_aliases(aliases, repository, root):
    """Move the selected checkout aliases of the prepared checkout to the same paths in another checkout.

    Aliases into the SDK or module cache stay where they are.
    """
    def moved(path):
        return root / path.relative_to(repository) if path.is_relative_to(repository) else path

    return {moved(alias): moved(physical) for alias, physical in aliases.items()}


def checkout_scope(source, repository, root):
    """The scope of one profile in one checkout.

    Symlink aliases selected in the prepared checkout exist again in each worktree.
    """
    scope = oracle_test_scope.Scope({"checkout": root}, source.fixed)
    scope.selected_aliases = rebind_aliases(source.aliases, repository, root)
    return scope


def native_check(args, root, env, relative):
    """Run private gopls check on one file and record whether it reports the frozen undefined name."""
    checked = subprocess.run([str(args.backend), "check", "-severity=error", relative], cwd=root, env=env,
                             capture_output=True, text=True, timeout=args.timeout, check=False)
    output = checked.stdout + checked.stderr
    if checked.returncode != 0:
        # It exits with 0 when it reports diagnostics too, so any other status says nothing about them.
        raise Blocked(f"gopls check ended with status {checked.returncode} for {relative}")
    return {"file": relative, "exitCode": checked.returncode, "marker": UNDEFINED in output,
            "outputSHA256": hashlib.sha256(output.encode()).hexdigest()}


@contextmanager
def private_gopls(args, env, root, sampler):
    """Start independent private gopls as scale.lsp does and yield its process ID and LSP peer.

    The process ID lets a later trace sample a process that keeps running.
    """
    with scale.process([str(args.backend), "serve"], env, root, "backend", sampler) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout)
        yield proc.pid, peer
        peer.close()


@contextmanager
def oracle_client(args, profile, repository, root, build, trace):
    """One initialized private gopls for a profile in one checkout, started inside trace.

    It yields the process ID, the LSP peer and ask, which asks every query of the profile once and records the
    calls in the trace it is given, because the process may outlive the trace it started in. build is the Go
    build cache the calibration's oracle processes share.
    """
    env = dict(profile.env, GOCACHE=str(build))
    scope = checkout_scope(profile, repository, root)
    options = {"buildFlags": ["-tags=" + ",".join(profile.spec["tags"])], "directoryFilters": []}
    with private_gopls(args, env, root, trace.tree) as (pid, peer):
        trace.call("initialize", peer.initialize, root, options=options)
        yield SimpleNamespace(pid=pid, peer=peer, ask=lambda trace: {
            query["id"]: navigation.query(peer, root, query, scope, profile.files, trace) for query in profile.queries})


def settings(spec, go, cache, extra=None):
    """The registered profile for one prepared scope, bound to the verified SDK and the shared module cache."""
    goos, goarch = spec["target"].split("/")
    return {"go": str(go), "goos": goos, "goarch": goarch, "cgo": "0", "gowork": "off",
            "indexTests": spec["indexTests"], "tags": list(spec["tags"]), "buildFlags": ["-mod=" + spec["moduleMode"]],
            "env": dict({"GOMODCACHE": str(cache)}, **(extra or {}))}


def navigation_profile(spec):
    return {key: spec[key] for key in ("target", "indexTests", "cgo", "tags")}


def metrics_row(recorded, answers, repeats):
    measured = runtime.navigation_metrics(recorded, answers, repeats)
    measured["steadySampledMemoryBytes"] = steady_memory(recorded)
    return measured


def whole_module(spec):
    """Report whether a scope selects every package of the main module with its tests, as the catalog does."""
    return (spec.get("moduleMode") == "readonly" and spec.get("indexTests") is True
            and spec["original"].get("patterns") == ["./..."])


def bind_profile(args, prepared, repository, scope_path, oracle_path, work):
    """Bind one prepared scope to its oracle and check its offline native inputs before any agent starts."""
    spec = json.loads(scope_path.read_text(encoding="utf-8"))
    record = json.loads(oracle_path.read_text(encoding="utf-8"))
    name = spec.get("profileID")
    wanted = expected_recipe(name) if name in PROFILES else None
    if wanted is None:
        raise Blocked(f"the scope names profile {name!r}, which is not part of this story")
    _, queries = restart.verify_inputs(args, record, prepared, scope_path)
    if (spec["target"] != wanted["target"] or spec["tags"] != wanted["tags"] or spec["cgo"] is not False
            or spec.get("directoryFilters") or spec["original"]["workspace"] != "off" or not whole_module(spec)
            or {identity: Path(path).resolve() for identity, path in spec["original"]["roots"].items()}
            != {"checkout": repository}):
        raise Blocked(f"the {name} scope is not the pinned profile over the prepared repository")
    if record["analysisTarget"] != spec["target"] or record["indexTests"] is not spec["indexTests"]:
        raise Blocked(f"the {name} oracle reports a different source profile")
    if not set(DISTINGUISHING) <= set(record["answers"]):
        raise Blocked(f"the {name} oracle lacks a distinguishing probe")
    navigation.verify_definition_files(wanted["definitionFiles"], record["answers"])
    if {span[0] for span in record["answers"][SDK_QUERY]["definition"]} != {"sdk"}:
        raise Blocked(f"the {name} oracle does not resolve {SDK_QUERY} into the SDK")
    if record.get("packageMembership") != wanted["packageMembership"]:
        raise Blocked(f"the {name} oracle records different condregister membership")
    work.mkdir()
    (work / "environment").mkdir()
    env, fixed = oracle.campaign_environment(args.go, spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(spec["original"], env, work / "build")
    version = scale.run(args.go, "env", "GOVERSION", env=env, timeout=args.timeout)
    preflight = native_preflight(args.go, repository, env, spec["tags"], args.timeout, scratch=work,
                                 tests=spec["indexTests"])
    if preflight["status"] != "PASS":
        raise Blocked(f"{name} lacks complete offline native inputs ({preflight['reason']}); {remedy(name)}")
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(args.go, repository, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                       spec["tags"], args.timeout, tests=spec["indexTests"])
    files = scope.selected_sources(packages, spec["indexTests"])
    membership = oracle_test_scope.package_membership(scope, packages, wanted["packageMembership"])
    inactive = [query["id"] for query in queries if scope.identify(repository / query["file"]) not in files]
    if inactive:
        raise Blocked(f"the {name} selection omits query sources: {', '.join(inactive)}")
    cache = Path(spec["moduleCache"]).resolve(strict=True)
    return SimpleNamespace(name=name, spec=spec, record=record, queries=queries, expected=record["answers"], env=env,
                           fixed=fixed, patterns=patterns, files=files, membership=membership, version=version,
                           cache=cache, ownCache=cache, aliases=dict(scope.selected_aliases), preflight=preflight,
                           packages=len(packages), scopePath=scope_path, oraclePath=oracle_path, work=work,
                           profile=navigation_profile(spec))


def share_module_cache(args, bound, repository, work):
    """Give every bound profile one module cache and check that each still loads offline and selects the same files.

    With one cache per prepared profile the profile keys would differ through
    GOMODCACHE alone, and a key that ignored the target or the tags could
    never be caught. The union holds every profile's entries, so each
    profile's oracle stays valid; the checks prove it before any agent starts.
    """
    shared = work / "module-cache"
    evidence = {"files": union_module_cache(sorted({profile.ownCache for profile in bound.values()}), shared),
                "profiles": {}}
    for name, profile in bound.items():
        env = dict(profile.env, GOMODCACHE=str(shared))
        fixed = dict(profile.fixed, modcache=shared)
        preflight = native_preflight(args.go, repository, env, profile.spec["tags"], args.timeout,
                                     scratch=profile.work, tests=profile.spec["indexTests"])
        if preflight["status"] != "PASS":
            raise Blocked(f"{name} cannot load from the shared module cache: {preflight['reason']}")
        scope = oracle_test_scope.Scope({"checkout": repository}, fixed)
        packages = oracle_test_scope.graph(args.go, repository, dict(env, GOCACHE=str(profile.work / "shared-build")),
                                           profile.patterns, profile.spec["tags"], args.timeout,
                                           tests=profile.spec["indexTests"])
        if scope.selected_sources(packages, profile.spec["indexTests"]) != profile.files:
            raise Blocked(f"{name} selects other files from the shared module cache")
        oracle_test_scope.package_membership(scope, packages, expected_recipe(name)["packageMembership"])
        profile.env, profile.fixed, profile.cache = env, fixed, shared
        profile.aliases = dict(scope.selected_aliases)
        evidence["profiles"][name] = {"nativePreflight": preflight, "ownModuleCache": str(profile.ownCache)}
    return shared, evidence


def feature_level(args, profile, repository, key, level, work):
    """Record the SDK default and require the non-default level to select the same sources.

    Identical selected files, target and tags give identical navigation, so
    the profile's oracle remains the truth; otherwise the level needs its own
    oracle and the variant is BLOCKED.
    """
    row = {"base": profile.name, "key": key, "level": level, "registered": f"{profile.name}-{key.lower()}-{level}",
           "sameSelection": False}
    try:
        row["sdkDefault"] = scale.run(args.go, "env", key, env=profile.env, timeout=args.timeout)
        if row["sdkDefault"] == level:
            # goplsd keys the effective level, so the variant would be the base profile itself.
            return dict(row, reason=f"{key}={level} is the SDK default and cannot distinguish a profile")
        env = dict(profile.env, GOCACHE=str(work / f"{key.lower()}-build"), **{key: level})
        packages = oracle_test_scope.graph(args.go, repository, env, profile.patterns, profile.spec["tags"],
                                           args.timeout, tests=profile.spec["indexTests"])
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        return dict(row, reason=f"{key}={level} cannot be listed offline: {error}")
    scope = oracle_test_scope.Scope({"checkout": repository}, profile.fixed)
    row["sameSelection"] = scope.selected_sources(packages, profile.spec["indexTests"]) == profile.files
    if not row["sameSelection"]:
        row["reason"] = f"{key}={level} selects other sources than {profile.name} and needs its own oracle"
    return row


def alternate_verdict(answers, primary, definition_files):
    """Return why the alternate SDK oracle disagrees with the frozen fixture or the primary oracle, or None.

    Only the SDK may differ: the checkout probes must resolve exactly as the
    primary oracle and the pinned files say.
    """
    try:
        navigation.verify_definition_files(definition_files, answers)
    except ValueError as error:
        return str(error)
    if {span[0] for span in (answers.get(SDK_QUERY) or {}).get("definition") or ()} != {"sdk"}:
        return "the alternate SDK oracle does not resolve the standard-library probe into its SDK"
    differing = sorted(query for query in answers if query != SDK_QUERY and answers[query] != primary.get(query))
    if differing:
        return "the alternate SDK oracle resolves checkout probes differently: " + ", ".join(differing)
    return None


def alternate_oracle(args, profile, repository, work):
    """Bind a second verified SDK and capture its own private-gopls answers for the distinguishing probes."""
    alternate = scale.resolve_go(scale.absolute_program(args.alternate_go))
    (work / "environment").mkdir(parents=True)
    env, fixed = oracle.campaign_environment(alternate, profile.spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(profile.spec["original"], env, work / "build")
    # The product profile uses the shared module cache, so the oracle does too.
    env["GOMODCACHE"], fixed["modcache"] = str(profile.cache), profile.cache
    version = scale.run(alternate, "env", "GOVERSION", env=env, timeout=args.timeout)
    if version == profile.version:
        raise Blocked("the alternate SDK has the same Go version as the verified SDK")
    preflight = native_preflight(alternate, repository, env, profile.spec["tags"], args.timeout, scratch=work,
                                 tests=profile.spec["indexTests"])
    if preflight["status"] != "PASS":
        raise Blocked(f"the alternate SDK cannot load {profile.name} offline: {preflight['reason']}")
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(alternate, repository, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                       profile.spec["tags"], args.timeout, tests=profile.spec["indexTests"])
    files = scope.selected_sources(packages, profile.spec["indexTests"])
    aliases = dict(scope.selected_aliases)
    queries = [query for query in profile.queries if query["id"] in DISTINGUISHING]
    options = {"buildFlags": ["-tags=" + ",".join(profile.spec["tags"])], "directoryFilters": []}
    with runtime.Trace() as trace, \
            scale.lsp(args, env, repository, "independent", None, trace.tree, profile_env={}) as peer:
        trace.call("initialize", peer.initialize, repository, options=options)
        answers = {query["id"]: navigation.query(peer, repository, query, scope, files, trace) for query in queries}
    problem = alternate_verdict(answers, profile.expected, expected_recipe(profile.name)["definitionFiles"])
    if problem:
        raise Blocked(problem)
    return SimpleNamespace(go=alternate, version=version, env=env, fixed=fixed, files=files, queries=queries,
                           aliases=aliases, expected=answers, preflight=preflight, sha256=scale.digest(alternate),
                           runtime=trace.record(), sdkDiffers=answers[SDK_QUERY] != profile.expected[SDK_QUERY])


def oracle_failure_states(args, root, windows, linux):
    """Capture private gopls diagnostics for the intentional Windows type error in one worktree."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    path = root / EDITED_FILE
    original, _ = insert_line(path, IMPORTS_END, f"var _ = {UNDEFINED}\n".encode())
    try:
        states = {"edited": native_check(args, root, windows.env, EDITED_FILE),
                  "bystander": native_check(args, root, linux.env, SHARED_FILE)}
    finally:
        path.write_bytes(original)
    states["restored"] = native_check(args, root, windows.env, EDITED_FILE)
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the oracle edit did not restore the Windows worktree")
    if not states["edited"]["marker"] or states["bystander"]["marker"] or states["restored"]["marker"]:
        raise Blocked("private gopls does not separate the Windows type error from the Linux build")
    return states


class Story:
    """One daemon serving every bound profile on the prepared checkout and its worktrees."""

    def __init__(self, args, work, repository, trees, bound, extras, result):
        self.args, self.work, self.repository, self.trees = args, work, repository, trees
        self.bound, self.extras, self.result, self.cells = bound, extras, result, result["cells"]
        self.clients, self.views, self.contexts, self.scopes, self.batch_limits = {}, {}, {}, {}, {}
        self.directory = self.daemon = self.project = None
        self.env = scale.environment(work / "service", args.go, offline=True)
        Path(self.env["HOME"]).mkdir(parents=True)
        self.env.update(GOCACHE=str(work / "service-build"))
        self.env.pop("GOWORK", None)
        self.store = work / "store"
        self.store.mkdir(mode=0o700)
        self.doctor = {}
        self.alternate_source = None
        if alternate := extras.get("alternate"):
            # Linux amd64 settings answered by the second SDK and its own oracle.
            self.alternate_source = SimpleNamespace(name=ALTERNATE_SDK, fixed=alternate.fixed, files=alternate.files,
                                                    aliases=alternate.aliases, profile=bound["linux-amd64"].profile,
                                                    queries=alternate.queries, expected=alternate.expected)

    # Views and clients.

    def root(self, checkout):
        return self.repository if checkout == REPOSITORY else self.trees[checkout]

    def view(self, checkout, registered, profile=None):
        """What one (checkout, registered profile) client must answer, in which scope."""
        source = self.bound[registered] if profile is None else profile
        root = self.root(checkout)
        key = (checkout, source.name)
        if key not in self.scopes:
            self.scopes[key] = checkout_scope(source, self.repository, root)
        return SimpleNamespace(label=f"{checkout}/{registered}", checkout=checkout, registered=registered, root=root,
                               scope=self.scopes[key], files=source.files, profile=source.profile,
                               queries=source.queries, expected=source.expected)

    @contextmanager
    def launched(self, view, frontend="indexed"):
        """One initialized `goplsd mcp` launcher; an exit before initialize ends is reported with its typed code."""
        command = [self.args.broker, "mcp", "--root", view.root, "--runtime-dir", self.directory, "--" + frontend,
                   "--profile", view.registered]
        attached = False
        try:
            with scale.process(command, self.env, view.root, "tailscale-" + view.registered, None) as proc:
                peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), self.args.timeout, lsp=False)
                peer.initialize(view.root)
                attached = True
                yield peer
        except (EOFError, RuntimeError) as error:
            if attached:
                raise
            raise LauncherExit(f"the {view.label} launcher exited before it attached: {error}") from error

    def open_client(self, view, deadline=None):
        """Attach one client, retrying a documented transient attach refusal through a new launcher."""
        deadline = time.monotonic() + self.args.timeout if deadline is None else deadline
        retries = []
        while True:
            stack = ExitStack()
            try:
                peer = stack.enter_context(self.launched(view))
            except (scale.RPCError, LauncherExit) as error:
                stack.close()
                code = attach_code(error)
                if code not in ATTACH_RETRY or time.monotonic() >= deadline:
                    raise
                retries.append(code)
            else:
                if time.monotonic() < deadline:
                    return SimpleNamespace(peer=peer, stack=stack, retries=retries)
                stack.close()
                raise navigation.CandidateFailure(f"{view.label} attached only after the deadline")
            time.sleep(.5)

    def keep(self, view, client):
        self.close_client(view.label)
        self.clients[view.label], self.views[view.label] = client, view

    def close_client(self, label):
        client = self.clients.pop(label, None)
        if client is not None:
            client.stack.close()

    def close_clients(self):
        for label in list(self.clients):
            self.close_client(label)

    def read(self, view, trace, queries=None, peer=None):
        peer = self.clients[view.label].peer if peer is None else peer
        return navigation.mcp_answers(peer, view.profile, "indexed", view.scope, view.files, view.root,
                                      view.queries if queries is None else queries, trace)

    def ready_read(self, view, trace, deadline):
        """Read once the client stops reporting transient refusals.

        The rows of a refused attempt leave the trace, so the timing reduction
        sees one answered pass per round and the first correct answer is
        timed from the start of the trace.
        """
        retries, refused = [], []
        while True:
            mark = len(trace.operations)
            try:
                answers, context = self.read(view, trace)
                in_time(deadline, f"{view.label} first answered")
                return answers, context, {"codes": retries, "operations": refused}
            except (scale.RPCError, ValueError) as error:
                refused.extend(trace.operations[mark:])
                del trace.operations[mark:]
                code = failure_code(error)
                if code not in TRANSIENT or time.monotonic() >= deadline:
                    raise
                retries.append(code)
            time.sleep(.2)

    def remember(self, view, context):
        self.contexts[view.label] = {"profile": view.registered, "profileKey": context["profileKey"],
                                     "contextId": context["identity"]["contextId"]}

    def await_answers(self, view, expected, *, successor=None, same_context=None, deadline=None, since=None,
                      read=None):
        """Retry transient refusals until the deadline; a wrong success or a missing successor generation fails."""
        started, retries = time.monotonic(), []
        deadline = started + self.args.timeout if deadline is None else deadline
        read = self.read if read is None else read
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            while True:
                try:
                    answers, context = read(view, trace)
                    answered = time.monotonic()
                    if answered >= deadline:
                        raise navigation.CandidateFailure(f"{view.label} became ready only after the deadline")
                    break
                except (scale.RPCError, ValueError) as error:
                    code = failure_code(error)
                    if code not in TRANSIENT:
                        raise
                    retries.append(code)
                if time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(f"{view.label} did not become ready: {retries[-5:]}")
                time.sleep(POLL_SECONDS)
        identity = context["identity"]
        if answers != expected:
            raise navigation.CandidateFailure(f"{view.label} answered differently from its independent oracle")
        if successor is not None and (identity["contextId"] != successor["contextId"]
                                      or identity["generation"] <= successor["generation"]):
            raise navigation.CandidateFailure(f"{view.label} did not publish a successor generation")
        if same_context is not None and identity["contextId"] != same_context["contextId"]:
            raise navigation.CandidateFailure(f"{view.label} moved to another context")
        elapsed = time.monotonic() - started if since is None else answered - since
        return {"status": "PASS", "context": context, "elapsedMs": elapsed * 1000,
                "retries": retries, "runtime": trace.record()}

    def attach_answers(self, view, since=None, tolerated=TRANSIENT, keep=True):
        """Attach new clients until one answers correctly; return the time since `since`.

        With keep the client replaces the view's stored client. Otherwise it
        is closed after its answer and a stored client stays untouched, so a
        repair can be timed while the resident connection is still watched.
        """
        if keep:
            self.close_client(view.label)
        since = time.monotonic() if since is None else since
        deadline, retries, refused = time.monotonic() + self.args.timeout, [], []
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            while True:
                mark, client = len(trace.operations), None
                try:
                    client = self.open_client(view, deadline)
                    answers, context = self.read(view, trace, peer=client.peer)
                    in_time(deadline, f"a new {view.label} connection recovered")
                    break
                except (scale.RPCError, ValueError) as error:
                    refused.extend(trace.operations[mark:])
                    del trace.operations[mark:]
                    if client is not None:
                        client.stack.close()
                    code = failure_code(error)
                    if code not in tolerated:
                        raise
                    retries.append(code)
                except BaseException:
                    if client is not None:
                        client.stack.close()
                    raise
                if time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(f"a new {view.label} connection did not recover: {retries[-5:]}")
                time.sleep(POLL_SECONDS)
            elapsed = (time.monotonic() - since) * 1000
        if keep:
            self.keep(view, client)
        else:
            client.stack.close()
        if answers != view.expected:
            raise navigation.CandidateFailure(f"a new {view.label} connection differs from its independent oracle")
        self.remember(view, context)
        return {"status": "PASS", "context": context, "elapsedMs": elapsed, "retries": retries,
                "attachRetries": client.retries, "refusedOperations": len(refused), "runtime": trace.record()}

    def reconnect(self, view, since=None, tolerated=TRANSIENT):
        """Replace a view's client and wait for its first correct answer."""
        return self.attach_answers(view, since, tolerated, keep=True)

    def outcome(self, view, trace):
        """Ask an existing connection once and classify the reply for retired_verdict."""
        try:
            answers, _ = self.read(view, trace)
        except scale.RPCError as error:
            return {"kind": "error", "code": error.failure, "message": str(error)}
        except ValueError as error:
            code = failure_code(error)
            if code is None:
                # A location or profile outside this view, such as the old settings' answer.
                return {"kind": "invalid", "message": str(error)}
            return {"kind": "error", "code": code, "message": str(error)}
        except (EOFError, OSError) as error:
            return {"kind": "error", "code": None, "message": scale.failure_reason(error)}
        return {"kind": "ok", "matches": answers == view.expected}

    def existing(self, view):
        """Watch an existing connection after a change; see existing_connection."""
        with runtime.Trace() as trace:
            return existing_connection(lambda: self.outcome(view, trace), time.monotonic() + self.args.timeout)

    def refusal(self, view, query, peer=None):
        """Ask every operation of one query and classify the replies as accepted or refused."""
        peer = peer or self.clients[view.label].peer
        offset, _ = oracle.query_point(view.root, query)
        rows = {}
        for operation in query["operations"]:
            arguments = {"uri": (view.root / query["file"]).as_uri(), "byteOffset": offset}
            if operation == "references":
                arguments["includeDeclaration"] = query["includeDeclaration"]
            try:
                response = peer.call("tools/call", {"name": "goplsd_index_" + operation, "arguments": arguments})
            except scale.RPCError as error:
                rows[operation] = {"outcome": "REFUSED", "errorCode": error.failure, "fallback": False}
                continue
            payload = response.get("structuredContent") or {}
            code = (response.get("_meta") or {}).get(scale_indexed_mcp.ERROR_META, {}).get("code")
            refused = response.get("isError") is True and not payload.get("locations")
            rows[operation] = {"outcome": "REFUSED" if refused else "ACCEPTED", "errorCode": code,
                               "fallback": payload.get("engine") in (navigation.NATIVE_ENGINE, navigation.EMBEDDED_ENGINE)}
        outcome = next(iter(rows.values()))
        if any(row != outcome for row in rows.values()):
            outcome = {"outcome": "MIXED", "errorCode": None, "fallback": any(row["fallback"] for row in rows.values())}
        return dict(outcome, operations=rows)

    def attach_refusal(self, view, query):
        """Attach a new client and ask one query; a refused attach is recorded with its typed code.

        One deadline covers the attach and the query, so a refusal is late
        when the two together take longer than --timeout, whichever refused.
        """
        deadline = time.monotonic() + self.args.timeout
        try:
            client = self.open_client(view)
        except (scale.RPCError, LauncherExit) as error:
            row = {"outcome": "REFUSED", "errorCode": attach_code(error), "fallback": False, "stage": "attach",
                   "message": str(error)[:300]}
        else:
            try:
                row = dict(self.refusal(view, query, client.peer), attachRetries=client.retries)
            finally:
                client.stack.close()
        return dict(row, late=time.monotonic() >= deadline)

    def settled(self, probe):
        """Repeat a refusal probe while it reports a transient state, and record whether it ended too late."""
        deadline, attempts = time.monotonic() + self.args.timeout, []
        while True:
            row = probe()
            attempts.append(row.get("errorCode"))
            late = time.monotonic() >= deadline
            if row.get("errorCode") not in TRANSIENT or late:
                return dict(row, attempts=attempts, late=late)
            time.sleep(.2)

    def quiet(self):
        """Wait for the daemon and its children to stop working; return None where they cannot be sampled."""
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            if not trace.tree:
                return None
            before = process_ticks(self.daemon.pid)
            waited = quiet_wait(trace.tree.cpu_seconds)
            # Name the processes that kept the tree busy, so a wait that ends without quiet can be explained.
            waited["processes"] = busiest(before, process_ticks(self.daemon.pid), waited["waitedMs"] / 1000,
                                          os.sysconf("SC_CLK_TCK") if hasattr(os, "sysconf") else 100)
            return waited

    def diagnose(self, checkout, registered, relative):
        """Ask a hybrid client for native diagnostics of one file; record whether the type error appears."""
        root = self.root(checkout)
        deadline, retries = time.monotonic() + self.args.timeout, []
        while True:
            # A timed-out or not yet ready attach is retried through a new launcher.
            agent = overlays.Agent(self.args, self.directory, self.env, root,
                                   ["--root", root, "--hybrid", "--profile", registered])
            # The launcher runs from construction, so a malformed reply during initialize must not leak it.
            try:
                refused = agent.open()
            except BaseException:
                agent.close()
                raise
            if refused is None:
                break
            agent.close()
            if refused not in ATTACH_RETRY or time.monotonic() >= deadline:
                raise navigation.CandidateFailure(f"the {checkout}/{registered} hybrid attach was refused: {refused}")
            retries.append(refused)
            time.sleep(.5)
        try:
            while True:
                (kind, code, result), closed = agent.tool("go_diagnostics", {"files": [str(root / relative)]})
                if kind == "ok":
                    in_time(deadline, f"native diagnostics for {checkout}/{registered} arrived")
                    break
                if closed or code != "not_ready" or time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(
                        f"native diagnostics for {checkout}/{registered} ended with {kind} {code!r}")
                retries.append(code)
                time.sleep(.5)
        finally:
            agent.close()
        text = diagnostic_text(result)
        if not text:
            # An empty or missing payload says nothing about the error, so it cannot count as its absence.
            raise navigation.CandidateFailure(f"native diagnostics for {checkout}/{registered} returned no text")
        return {"file": relative, "profile": registered, "checkout": checkout, "marker": UNDEFINED in text,
                "retries": retries, "textSHA256": hashlib.sha256(text.encode()).hexdigest()}

    # Registration and service.

    def registration(self, changed=False):
        bound, go = self.bound, self.args.go
        registered = {name: settings(profile.spec, go, profile.cache) for name, profile in bound.items()}
        for row in self.extras["featureLevels"].values():
            if row["sameSelection"]:
                base = bound[row["base"]]
                registered[row["registered"]] = settings(base.spec, go, base.cache, {row["key"]: row["level"]})
        first = next(iter(bound.values()))
        registered[UNSUPPORTED["profile"]] = dict(settings(first.spec, go, first.cache), goos=UNSUPPORTED["goos"],
                                                  goarch=UNSUPPORTED["goarch"])
        if alternate := self.extras.get("alternate"):
            base = bound["linux-amd64"]
            registered[ALTERNATE_SDK] = settings(base.spec, alternate.go, base.cache)
        if changed:
            omit = bound[OMIT_SSH]
            registered[CHANGED_PROFILE] = settings(omit.spec, go, omit.cache)
        # goplsd refuses a configuration whose default profile is not registered, and none is named default.
        return {"root": str(self.repository), "discovery": "git", "directoryFilters": [], "defaultProfile": first.name,
                "profiles": registered}

    def control(self, *words):
        return scale_request_path.control(self.args, self.directory, self.env, *words)

    def register(self):
        config = self.work / "project.json"
        scale.dump(config, self.registration())
        self.project = self.control("project", "add", "--config", config)

    def engine_status(self, status, phase):
        try:
            navigation.require_engine_command(self.daemon.args)
            check = navigation.verify_engine_session(status, navigation.process_tree(self.daemon.pid))
            if check["candidateSHA256"] != self.args.candidate_sha256:
                raise ValueError("the running engine differs from the standalone archive")
            return check
        except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
            raise navigation.CandidateFailure(f"{phase}: {error}") from error

    def check_engine(self, number, phase):
        if getattr(self.args, "engine", False):
            check = self.engine_status(self.control("status"), f"lifetime {number} {phase}")
            self.result.setdefault("engineChecks", []).append(dict(check, lifetime=number, phase=phase))

    @contextmanager
    def service(self, number):
        with self._service(number) as owner:
            self.check_engine(number, "start")
            yield owner
            self.check_engine(number, "finish")

    @contextmanager
    def _service(self, number):
        options = SimpleNamespace(**vars(self.args), artifact_store=self.store)
        with (self.args.log_dir / f"service-{number}.log").open("xb") as log, \
                runtime.Trace() as owner, \
                scale_request_path.serve(options, self.directory, self.env, log) as daemon, \
                owner.own(daemon.pid, "broker"):
            self.daemon = daemon
            try:
                yield owner
            finally:
                self.close_clients()

    def phase(self, cell, method, record=True):
        """Run one product step for a cell and return its value.

        A product failure or an unexplained error records the cell as FAIL and
        stops the run; a fixture limitation blocks only this cell. With
        record, the value is the cell's result.
        """
        self.result["stage"] = cell
        try:
            value = method()
        except navigation.CandidateFailure as error:
            self.cells[cell] = {"status": "FAIL", "reason": str(error)}
            raise
        except restart.Blocked as error:
            self.cells[cell] = {"status": "BLOCKED", "reason": str(error)}
            return None
        except Exception as error:
            # As in campaign-replay, an error after oracle preflight is a candidate failure.
            reason = scale.failure_reason(error)
            self.cells[cell] = {"status": "FAIL", "reason": reason}
            raise navigation.CandidateFailure(f"{cell}: {reason}") from error
        if record:
            self.cells[cell] = value
        return value

    def missing(self, *names):
        return [name for name in names if name not in self.bound]

    def require(self, *names):
        if missing := self.missing(*names):
            raise Blocked("needs the prepared profiles " + ", ".join(missing))

    def unchanged_worktree(self, root, baseline, what):
        """After the driver restored its edit, any other difference was written by the product."""
        if guard.snapshot_checkout(root)["sha256"] != baseline:
            raise navigation.CandidateFailure(f"{what} left the Windows worktree changed")

    # Cells.

    def concurrent(self):
        """Attach every profile to the prepared checkout, time its first and warm answers, then keep it open."""
        rows = {}
        for name, profile in self.bound.items():
            view = self.view(REPOSITORY, name)
            deadline = time.monotonic() + self.args.timeout
            with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
                client = trace.call("attach", self.open_client, view, deadline)
                self.keep(view, client)
                answers, context, retried = self.ready_read(view, trace, deadline)
                if answers != view.expected:
                    raise navigation.CandidateFailure(f"{view.label} differs from its independent oracle")
                navigation.repeat_navigation(self.args.warm_repeats, trace, (answers, context),
                                             lambda view=view, trace=trace: self.read(view, trace))
            recorded = trace.record()
            self.remember(view, context)
            rows[name] = {"answers": answers, "context": context, "runtime": recorded,
                          "analysisTarget": profile.spec["target"], "attachRetries": client.retries,
                          "readRetries": retried, "metrics": metrics_row(recorded, answers, self.args.warm_repeats),
                          "probes": {"accepted": sum(len(operations) for operations in answers.values()),
                                     "refused": 0, "fallbacks": 0}}
            self.doctor[name] = self.doctor_row(name)
        alternation = self.alternate_batches([f"{REPOSITORY}/{name}" for name in self.bound])
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        status, reason = ("BLOCKED", "no prepared profile for " + ", ".join(self.missing(*PROFILES))) \
            if self.missing(*PROFILES) else ("PASS", None)
        return {"status": status, "reason": reason, "evidence": {"profiles": rows, "alternation": alternation,
                                                                 "contexts": dict(self.contexts),
                                                                 "execution": "source analysis only"}}

    def doctor_row(self, registered, expected=None):
        try:
            report = self.control("doctor", "--root", self.repository, "--profile", registered)
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            return {"error": scale.error_text(error)[:300], "expected": expected}
        return {"goVersions": sorted(set(doctor_values(report, "goVersion"))), "expected": expected,
                "goPaths": sorted({str(Path(path).resolve()) for path in doctor_values(report, "goPath")})}

    def batch_answers(self, view, trace):
        peer = self.clients[view.label].peer
        if view.label not in self.batch_limits:
            self.batch_limits[view.label] = edits.batch_limit(peer, view.profile, trace)
        return navigation.indexed_batches(peer, view.profile, view.scope, view.files, view.root,
                                          view.queries, trace, self.batch_limits[view.label])

    def alternate_batches(self, labels):
        """Send each open client's complete query set in batches, rotating the profile order each round."""
        order = []
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            for number in range(ALTERNATING_ROUNDS):
                shift = number % len(labels)
                for label in labels[shift:] + labels[:shift]:
                    view = self.views[label]
                    answers, context = self.batch_answers(view, trace)
                    if answers != view.expected:
                        raise navigation.CandidateFailure(
                            f"{label} answered another identity's result in round {number}")
                    order.append({"round": number, "label": label, "generation": context["identity"]["generation"]})
        return {"rounds": ALTERNATING_ROUNDS, "batches": order, "runtime": trace.record()}

    def worktrees(self):
        """Attach Linux, Darwin and Windows contexts to distinct worktrees next to the prepared checkout's."""
        rows = {}
        for checkout, name in WORKTREE_CONTEXTS:
            if name not in self.bound:
                continue
            view = self.view(checkout, name)
            # Locations outside this worktree fail normalization against its own scope.
            rows[view.label] = self.reconnect(view)
        alternation = self.alternate_batches(list(self.clients))
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = sorted({name for _, name in WORKTREE_CONTEXTS} - set(self.bound))
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"contexts": rows, "alternation": alternation, "isolation": dict(self.contexts)}}

    def feature_levels(self):
        """Non-default architecture levels keep their own profile key and the profile's answers."""
        rows, blocked = {}, []
        for base in FEATURE_LEVELS:
            row = self.extras["featureLevels"].get(base)
            if row is None or not row["sameSelection"]:
                blocked.append(row["reason"] if row else f"{base} is not prepared")
                continue
            view = self.view(REPOSITORY, row["registered"], profile=self.bound[base])
            observed = self.reconnect(view)
            rows[row["registered"]] = dict(row, observed=observed)
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        if not rows:
            raise Blocked("; ".join(blocked))
        return {"status": "BLOCKED" if blocked else "PASS", "reason": "; ".join(blocked) or None,
                "evidence": {"levels": rows}}

    def unsupported_target(self):
        """A target outside the indexed profile is refused with the documented code, before any answer."""
        first = next(iter(self.bound.values()))
        view = self.view(REPOSITORY, UNSUPPORTED["profile"], profile=first)
        query = next(query for query in first.queries if query["id"] == PLATFORM_QUERY)
        row = self.attach_refusal(view, query)
        status, reason = refusal_verdict(row, UNSUPPORTED["errorCode"])
        return {"status": status, "reason": reason, "evidence": {"profile": UNSUPPORTED, "observed": row}}

    def alternate_sdk(self):
        """A second verified SDK keeps its own profile key and its own standard-library answers."""
        alternate = self.extras.get("alternate")
        if alternate is None:
            raise Blocked(self.extras.get("alternateReason") or "pass --alternate-go with a second verified SDK")
        observed = self.reconnect(self.view(REPOSITORY, ALTERNATE_SDK, profile=self.alternate_source))
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        self.doctor[ALTERNATE_SDK] = self.doctor_row(ALTERNATE_SDK, {"version": alternate.version,
                                                                     "path": str(alternate.go)})
        return {"status": "PASS", "reason": None,
                "evidence": {"sdk": {"version": alternate.version, "sha256": alternate.sha256},
                             "oracle": {"answers": alternate.expected, "runtime": alternate.runtime,
                                        "sdkAnswerDiffers": alternate.sdkDiffers},
                             "observed": observed}}

    def platform_edit(self):
        """Move the Windows declaration in one worktree; only that worktree's Windows context follows."""
        self.require(EDITED_PROFILE, BYSTANDER)
        root = self.trees[EDITED_WORKTREE]
        edited = self.view(EDITED_WORKTREE, EDITED_PROFILE)
        bystanders = [self.view(EDITED_WORKTREE, BYSTANDER), self.view(REPOSITORY, EDITED_PROFILE)]
        _, line = edit_point((root / EDITED_FILE).read_bytes(), PACKAGE_LINE, COMMENT_LINE, EDITED_FILE)
        moved = shift_answers(edited.expected, EDITED_FILE, line)
        if moved == edited.expected:
            raise Blocked("the platform edit moves no frozen Windows answer")
        before = {view.label: self.await_answers(view, view.expected)["context"]["identity"]
                  for view in (edited, *bystanders)}
        baseline = guard.snapshot_checkout(root)
        original, _ = insert_line(root / EDITED_FILE, PACKAGE_LINE, COMMENT_LINE)
        try:
            checked = guard.compare_checkouts(baseline, guard.snapshot_checkout(root), [EDITED_FILE])
            if checked["status"] != "PASS" or [row["path"] for row in checked["changes"]] != [EDITED_FILE]:
                raise navigation.CandidateFailure("files other than the edited one changed in the Windows worktree")
            following = self.await_answers(edited, moved, successor=before[edited.label])
            unaffected = {view.label: self.await_answers(view, view.expected, same_context=before[view.label])
                          for view in bystanders}
        finally:
            (root / EDITED_FILE).write_bytes(original)
            restored_at = time.monotonic()
        restored = self.await_answers(edited, edited.expected, successor=following["context"]["identity"])
        recovery = (time.monotonic() - restored_at) * 1000
        self.unchanged_worktree(root, baseline["sha256"], "the platform edit")
        return {"status": "PASS", "reason": None,
                "evidence": {"insertedLine": line, "edited": following, "bystanders": unaffected, "restored": restored,
                             "recoveryMs": recovery}}

    def intentional_failure(self):
        """A Windows type error in one worktree fails only that worktree's Windows build, natively and indexed."""
        self.require(EDITED_PROFILE, BYSTANDER)
        states = self.extras.get("failureOracle")
        if states is None:
            raise Blocked(self.extras.get("failureOracleReason") or "no oracle diagnostics for the type error")
        root = self.trees[EDITED_WORKTREE]
        edited = self.view(EDITED_WORKTREE, EDITED_PROFILE)
        bystanders = [self.view(EDITED_WORKTREE, BYSTANDER), self.view(REPOSITORY, EDITED_PROFILE)]
        before = {view.label: self.await_answers(view, view.expected)["context"]["identity"] for view in bystanders}
        query = next(query for query in edited.queries if query["id"] == PLATFORM_QUERY)
        baseline = guard.snapshot_checkout(root)["sha256"]
        original, _ = insert_line(root / EDITED_FILE, IMPORTS_END, f"var _ = {UNDEFINED}\n".encode())
        try:
            refusals = {"resident": self.settled(lambda: self.refusal(edited, query)),
                        "new": self.settled(lambda: self.attach_refusal(edited, query))}
            unaffected = {view.label: self.await_answers(view, view.expected, same_context=before[view.label])
                          for view in bystanders}
            diagnostics = {"edited": self.diagnose(EDITED_WORKTREE, EDITED_PROFILE, EDITED_FILE),
                           "bystander": self.diagnose(EDITED_WORKTREE, BYSTANDER, SHARED_FILE),
                           "otherCheckout": self.diagnose(REPOSITORY, EDITED_PROFILE, EDITED_FILE)}
            # The diagnostics started three private gopls under the daemon, which go on working after they answered.
            # The oracle's recovery starts with idle processes, so this one does too.
            before_repair = self.quiet()
        finally:
            (root / EDITED_FILE).write_bytes(original)
            repaired_at = time.monotonic()
        # A new client times the repair first; the resident one is watched after it, as in the Ptah story.
        repair = self.attach_answers(edited, since=repaired_at, tolerated=(*TRANSIENT, LOAD_FAILURE), keep=False)
        resident = self.existing(edited)
        status, reason = retired_verdict(resident)
        if status != "PASS":
            raise navigation.CandidateFailure(f"after the repair: {reason}")
        self.reconnect(edited)
        diagnostics["restored"] = self.diagnose(EDITED_WORKTREE, EDITED_PROFILE, EDITED_FILE)
        self.unchanged_worktree(root, baseline, "the intentional type error")
        for frontend, row in refusals.items():
            status, reason = refusal_verdict(row, LOAD_FAILURE)
            if status != "PASS":
                raise navigation.CandidateFailure(f"the {frontend} Windows client during the type error: {reason}")
        status, reason = diagnostics_verdict(diagnostics, states)
        return {"status": status, "reason": reason,
                "evidence": {"refusals": refusals, "bystanders": unaffected, "diagnostics": diagnostics,
                             "oracle": states, "resident": resident, "beforeRepair": before_repair, "repair": repair,
                             "recoveryMs": repair["elapsedMs"]}}

    def update_project(self, name, changed):
        config = self.work / name
        scale.dump(config, self.registration(changed=changed))
        update = self.control("project", "update", "--id", self.project["id"], "--revision",
                              str(self.project["revision"]), "--config", config)
        self.project = update["project"]
        return {key: update.get(key) for key in ("committed", "affectedLeases", "detachedLeases", "action",
                                                 "drainError")}

    def profile_change(self):
        """Give one registered profile name the no-ssh settings, reconnect it, then change it back."""
        self.require(CHANGED_PROFILE, OMIT_SSH)
        omit = self.bound[OMIT_SSH]
        open_views = [self.views[label] for label in self.clients]
        changed_views = [self.view(view.checkout, CHANGED_PROFILE, profile=omit)
                         for view in open_views if view.registered == CHANGED_PROFILE]
        others = [self.view(REPOSITORY, name) for name in self.bound if name != CHANGED_PROFILE]
        original_key = self.contexts[f"{REPOSITORY}/{CHANGED_PROFILE}"]["profileKey"]
        changed = self.update_project("project-changed.json", True)
        existing = {}
        for view in open_views:
            # Every open connection is watched; the one whose profile changed must retire, never answer.
            outcomes = self.existing(view)
            existing[view.label] = outcomes
            status, reason = retired_verdict(outcomes, allow_answer=view.registered != CHANGED_PROFILE)
            if status != "PASS":
                raise navigation.CandidateFailure(f"{view.label} after the registration change: {reason}")
        self.close_clients()
        for view in changed_views:
            self.contexts.pop(view.label, None)
        followed = {view.label: self.reconnect(view) for view in changed_views}
        changed_key = self.contexts[f"{REPOSITORY}/{CHANGED_PROFILE}"]["profileKey"]
        if changed_key == original_key:
            raise navigation.CandidateFailure("the changed profile kept the profile key of its previous settings")
        retained = {view.label: self.reconnect(view) for view in others}
        restored = self.update_project("project-restored.json", False)
        self.close_clients()
        reverted = {}
        for view in changed_views:
            original = self.view(view.checkout, CHANGED_PROFILE)
            reverted[original.label] = self.reconnect(original)
        return {"status": "PASS", "reason": None,
                "evidence": {"update": changed, "restore": restored, "existing": existing, "followed": followed,
                             "retained": retained, "reverted": reverted,
                             "profileKeys": {"original": original_key, "changed": changed_key}}}

    def restart(self, saved):
        """After a cache-preserving restart every distinguishing profile restores its own answers."""
        rows = {}
        views = [self.view(REPOSITORY, name) for name in self.bound]
        for row in self.extras["featureLevels"].values():
            if row["sameSelection"]:
                views.append(self.view(REPOSITORY, row["registered"], profile=self.bound[row["base"]]))
        if self.alternate_source is not None:
            views.append(self.view(REPOSITORY, ALTERNATE_SDK, profile=self.alternate_source))
        before = store_counters(scale_indexed_mcp.service_state(self.args, self.directory, self.env))
        for view in views:
            observed = self.reconnect(view)
            observed["metrics"] = runtime.metrics(observed["runtime"], view.expected)
            after = store_counters(scale_indexed_mcp.service_state(self.args, self.directory, self.env))
            # The views reconnect one at a time, so each difference belongs to one view.
            observed["store"] = {key: after[key] - before[key] for key in STORE_COUNTERS}
            if observed["store"]["storeErrors"] or observed["store"]["typeChecks"]:
                raise navigation.CandidateFailure(
                    f"after the restart {view.label} did not answer from restored artifacts: {observed['store']}")
            rows[view.label], before = observed, after
        store = before
        if store["storeHits"] <= 0:
            raise navigation.CandidateFailure(f"the cache-preserving restart did not restore clean artifacts: {store}")
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = self.missing(*PROFILES)
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"saved": saved, "store": store, "contexts": rows}}

    def run(self):
        with restart.owned_runtime() as directory:
            self.directory = directory
            self.result["serviceEnvironment"] = {key: self.env.get(key) for key in ("GOTOOLCHAIN", "GOPROXY", "GOSUMDB",
                                                                                      "GOFLAGS")}
            with self.service(1) as owner:
                self.phase("concurrent", self.register, record=False)
                self.phase("concurrent", self.concurrent)
                self.phase("worktrees", self.worktrees)
                self.phase("featureLevels", self.feature_levels)
                self.phase("unsupportedTarget", self.unsupported_target)
                self.phase("alternateSDK", self.alternate_sdk)
                self.phase("platformEdit", self.platform_edit)
                self.phase("intentionalFailure", self.intentional_failure)
                self.phase("profileChange", self.profile_change)
                self.close_clients()
                saved = self.phase("restart", lambda: drained_store(
                    scale_indexed_mcp.wait_for_saves(self.args, directory, self.env)), record=False)
            self.result["lifetimes"] = {"first": owner.record()}
            if self.cells.get("restart", {}).get("status") == "BLOCKED":
                return
            with self.service(2) as owner:
                self.phase("restart", lambda: self.restart(saved))
            self.result["lifetimes"]["second"] = owner.record()


def bind_profiles(args, prepared, repository, work, system):
    """Bind every supplied profile; report each pinned profile that is missing or incomplete with its remedy."""
    bound, blocked = {}, {}
    for index, (scope_path, oracle_path) in enumerate(zip(args.scope, args.oracle, strict=True)):
        try:
            profile = bind_profile(args, prepared, repository, scope_path.resolve(strict=True),
                                   oracle_path.resolve(strict=True), work / f"profile-{index}")
        except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as error:
            blocked[str(scope_path)] = {"reason": scale.error_text(error)}
            continue
        if profile.name in bound:
            raise ValueError(f"the profile {profile.name} was supplied twice")
        bound[profile.name] = profile
    for name in PROFILES:
        if name not in bound:
            blocked.setdefault(name, {"reason": "not supplied or not bound", "remedy": remedy(name)})
    rows = {name: {"analysisTarget": profile.spec["target"], "tags": profile.spec["tags"],
                   "mode": "host-target analysis" if profile.spec["target"] == system["target"]
                   else "cross-target analysis", "execution": "none", "nativePreflight": profile.preflight,
                   "packages": profile.packages, "selectedGoFiles": len(profile.files), "goVersion": profile.version,
                   "scopeSHA256": scale.digest(profile.scopePath), "oracleSHA256": scale.digest(profile.oraclePath)}
            for name, profile in bound.items()}
    cell = {"status": "BLOCKED" if blocked else "PASS",
            "reason": "; ".join(f"{name}: {row['reason']}" for name, row in blocked.items()) or None,
            "evidence": {"host": system, "profiles": rows, "blocked": blocked}}
    return bound, cell


def pre_agent(args, bound, repository, work):
    """Feature-level selections and the alternate SDK oracle, captured before the daemon starts."""
    extras = {"featureLevels": {base: feature_level(args, bound[base], repository, key, level, work / f"feature-{base}")
                                for base, (key, level) in FEATURE_LEVELS.items() if base in bound}}
    if args.alternate_go and "linux-amd64" in bound:
        try:
            extras["alternate"] = alternate_oracle(args, bound["linux-amd64"], repository, work / "alternate-sdk")
        except (EOFError, OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
            extras["alternateReason"] = f"the alternate SDK cannot serve as an oracle: {error}"
    elif args.alternate_go:
        extras["alternateReason"] = "the alternate SDK needs the prepared linux-amd64 profile"
    return extras


def module_caches(bound):
    """Every prepared module cache and the shared one the product uses."""
    caches = {name: profile.ownCache for name, profile in bound.items()}
    caches.update(shared=next(iter(bound.values())).cache)
    return caches


def run(args, work, result):
    cells = result["cells"]
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    # Host and SDK identity come first, so that a BLOCKED result carries them.
    try:
        result["system"] = dict(runtime.observed_system(args.go, repository), goVersion=scale.run(args.go, "version"))
    except (AttributeError, ImportError, OSError, ValueError, subprocess.SubprocessError) as error:
        # A host without POSIX resource limits, for example, still records
        # why its identity is missing before the source is checked.
        result["system"] = {"error": scale.failure_reason(error)}
    recipes = check_catalog()
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    if source.get("corpus") != CORPUS or source.get("revision") != REVISION:
        raise Blocked("the prepared source is not the pinned Tailscale revision")
    git_env = git_environment()
    oracle.verify_prepared_checkout(repository, source, git_env)
    system = result["system"]
    if "error" in system:
        raise Blocked(f"the host identity could not be recorded: {system['error']}")
    bound, sdk, story = {}, None, None
    cleanup = result.setdefault("worktreeCleanup", [])
    try:
        with ExitStack() as stack:
            upstream = stack.enter_context(guard.read_only_checkout(repository))
            result["checkouts"] = {"repository": upstream}
            result["stage"] = "profiles"
            bound, cells["profiles"] = bind_profiles(args, prepared, repository, work, system)
            if not bound:
                raise Blocked("no prepared Tailscale profile passed its offline preflight; " + remedy("linux-amd64"))
            if {profile.record["checkouts"]["source"]["afterSHA256"] for profile in bound.values()} \
                    != {upstream["beforeSHA256"]}:
                raise Blocked("source bytes do not match the independent oracles")
            result["stage"] = "shared module cache"
            shared, result["moduleCache"] = share_module_cache(args, bound, repository, work)
            sdk = {"resolved": {"path": str(args.go), "sha256": scale.digest(args.go),
                                "version": next(iter(bound.values())).version,
                                "goVersionOutput": scale.run(args.go, "version")},
                   "label": "standard Go SDK pinned by the campaign profiles; the repository's tool/go is not run",
                   "repositoryWrapper": {name: scale.digest(repository / name)
                                         for name in ("tool/go", "go.toolchain.rev") if (repository / name).is_file()},
                   "profileVersions": {name: profile.version for name, profile in bound.items()},
                   "pinnedVersions": {name: recipes[name]["sdk"] for name in bound},
                   "toolchainModules": {"before": {name: toolchain_modules(cache)
                                                   for name, cache in module_caches(bound).items()}}}
            result["stage"] = "pre-agent checks"
            extras = pre_agent(args, bound, repository, work)
            alternate = extras.get("alternate")
            result["preAgent"] = {"featureLevels": extras["featureLevels"], "alternateSDK": {
                "version": alternate.version, "sha256": alternate.sha256, "nativePreflight": alternate.preflight}
                if alternate else extras.get("alternateReason")}
            result["stage"] = "worktrees"
            base = base_commit(repository, REVISION, git_env, args.timeout)
            names = sorted({checkout for checkout, name in WORKTREE_CONTEXTS if name in bound})
            trees = stack.enter_context(worktrees(repository, base, names, work / "trees", git_env, args.timeout,
                                                  cleanup))
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the {name} worktree differs from the checkout the oracles saw")
            result["checkouts"]["base"] = base
            if EDITED_WORKTREE in trees and {EDITED_PROFILE, BYSTANDER} <= bound.keys():
                result["stage"] = "oracle diagnostics"
                try:
                    extras["failureOracle"] = oracle_failure_states(args, trees[EDITED_WORKTREE],
                                                                    bound[EDITED_PROFILE], bound[BYSTANDER])
                except (OSError, ValueError, subprocess.SubprocessError) as error:
                    extras["failureOracleReason"] = scale.error_text(error)
            # The read-only guard reports only on exit; a change made by preflight or an oracle is not the product's.
            result["stage"] = "pre-product checks"
            if guard.snapshot_checkout(repository)["sha256"] != upstream["beforeSHA256"]:
                raise Blocked("preflight or an oracle changed the prepared checkout")
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the oracle diagnostics left the {name} worktree changed")
            cached = cache_state(shared)
            story = Story(args, work, repository, trees, bound, extras, result)
            try:
                with product_phase(result):
                    story.run()
            except navigation.CandidateFailure as error:
                result.update(reason=str(error), failedStage=result["stage"], productFailure=True)
            finally:
                result["checkouts"]["worktrees"] = {name: guard.snapshot_checkout(root)["sha256"]
                                                    for name, root in trees.items()}
                result["checkouts"]["moduleCacheChanges"] = changed_files(cached, cache_state(shared))
    except guard.EvidenceError as error:
        cells["checkouts"] = evidence_failure(error, result)
    if sdk is not None:
        sdk["doctor"] = story.doctor if story else {}
        reduce_story(args, result, bound, recipes, sdk)


def checkouts_verdict(observed):
    """The prepared checkout, every worktree and the module cache must end as the oracles saw them.

    A record made before the module cache was compared lacks moduleCacheChanges, and is not judged on it.
    """
    before = observed["repository"]["beforeSHA256"]
    if observed["repository"].get("afterSHA256") != before:
        return {"status": "FAIL", "reason": "the prepared checkout changed"}
    if observed.get("moduleCacheChanges"):
        return {"status": "FAIL", "reason": "module-cache files changed during the product phase: "
                                            + ", ".join(observed["moduleCacheChanges"])}
    if not observed.get("worktrees"):
        return {"status": "BLOCKED", "reason": "the worktrees were not checked after the product phase"}
    changed = sorted(name for name, digest in observed["worktrees"].items() if digest != before)
    if changed:
        return {"status": "FAIL", "reason": "worktrees changed during the product phase: " + ", ".join(changed)}
    return {"status": "PASS", "reason": None, "evidence": observed}


def reduce_story(args, result, bound, recipes, sdk):
    """Derive the cells that judge evidence recorded across phases."""
    cells = result["cells"]
    if "checkouts" not in cells:
        cells["checkouts"] = checkouts_verdict(result["checkouts"])

    sdk["toolchainModules"]["after"] = {name: toolchain_modules(cache) for name, cache in module_caches(bound).items()}
    sdk["sdkSHA256After"] = scale.digest(args.go)
    sdk["serviceEnvironment"] = result.get("serviceEnvironment") or {}
    status, reason = sdk_verdict(sdk)
    cells["sdk"] = {"status": status, "reason": reason, "evidence": sdk}

    concurrent = (cells.get("concurrent") or {}).get("evidence", {}).get("profiles", {})
    product = {name: {"oracle": bound[name].expected, "product": row["answers"]} for name, row in concurrent.items()}
    definitions = {}
    for cell, query in (("platform", PLATFORM_QUERY), ("feature", FEATURE_QUERY)):
        verdict = selection_verdict(product, recipes, query) if product else ("BLOCKED", "no product answers")
        definitions[cell] = {name: {arm: definition_file(row[arm], query) for arm in ("oracle", "product")}
                             for name, row in product.items()}
        cells[cell] = {"status": verdict[0], "reason": verdict[1], "evidence": definitions[cell]}
    membership = {name: {"oracle": profile.record.get("packageMembership"), "profile": profile.membership}
                  for name, profile in bound.items()}
    status, reason = combine((cells["feature"]["status"], cells["feature"]["reason"]),
                             membership_verdict(membership, recipes))
    cells["feature"] = {"status": status, "reason": reason,
                        "evidence": {"definitions": definitions["feature"], "membership": membership}}

    recoveries = {cell: (cells.get(cell) or {}).get("evidence") for cell in RECOVERY_CASES}
    worst, missing = worst_metrics(concurrent, recoveries)
    status, reason = performance_verdict(worst, args.budget, scale.digest(args.broker),
                                         datetime.fromisoformat(result["startedAt"]), missing)
    cells["performance"] = {"status": status, "reason": reason,
                            "evidence": {"measured": worst, "budget": args.budget} if worst else {}}
    result["probes"] = probe_counts(cells)


def probe_counts(cells):
    """Accepted navigation operations by profile, preregistered refusals and native fallbacks."""
    concurrent = (cells.get("concurrent") or {}).get("evidence", {}).get("profiles", {})
    refusals = [(cells.get("unsupportedTarget") or {}).get("evidence", {}).get("observed")]
    refusals += list((cells.get("intentionalFailure") or {}).get("evidence", {}).get("refusals", {}).values())
    return {"acceptedByProfile": {name: row["probes"]["accepted"] for name, row in concurrent.items()},
            "refused": sum(1 for row in refusals if isinstance(row, dict) and row.get("outcome") == "REFUSED"),
            "fallbacks": sum(1 for row in refusals if isinstance(row, dict) and row.get("fallback")),
            "navigation": "indexed; hybrid clients are used only for native diagnostics"}


# Oracle-only calibration.


RECOVERY_NOTE = ("one resident private gopls serves the edited profile on the Windows worktree while every profile's "
                 "private gopls stays loaded on the prepared checkout; it returns the frozen answers, is told about "
                 "the edit through workspace/didChangeWatchedFiles and must show it, and is told about the restore "
                 "the same way; the time runs from the restore to the end of the first complete pass that returns "
                 "every frozen answer")


@contextmanager
def sampled_oracles(running):
    """A trace that samples every private gopls in running, as a product trace samples the one daemon."""
    with runtime.Trace() as trace, ExitStack() as owned:
        for pid in running:
            owned.enter_context(trace.own(pid, "backend"))
        yield trace


def oracle_navigation(args, bound, repository, build, processes):
    """Time one private gopls per profile on the prepared checkout as `concurrent` times each client.

    Each trace starts before its process, so the first correct answer includes the start and the initial
    load, as the product's includes the attach. An oracle keeps running while the later profiles are
    measured, and every trace samples all running oracles, as each `concurrent` trace samples the one
    daemon that keeps every earlier profile attached. The oracles stay in processes, which the caller
    closes after the recoveries; closing asks each one to shut down, so one that died earlier is an error.
    Returns the measurements and the profile of each running process ID.
    """
    rows, running = {}, {}
    for name, profile in bound.items():
        with sampled_oracles(running) as trace:
            client = processes.enter_context(oracle_client(args, profile, repository, repository, build, trace))
            answers = client.ask(trace)
            if answers != profile.expected:
                raise Blocked(f"the {name} private gopls differs from its frozen oracle record")
            navigation.repeat_navigation(args.warm_repeats, trace, answers,
                                         lambda client=client, trace=trace: client.ask(trace))
        running[client.pid] = name
        recorded = trace.record()
        rows[name] = {"analysisTarget": profile.spec["target"], "runningOracles": len(running),
                      "runtime": recorded, "metrics": metrics_row(recorded, answers, args.warm_repeats)}
    return rows, running


def resident_until(resident, trace, accept, deadline, failure):
    """Ask complete passes until accept takes one; return when that pass ended and the rejected attempts.

    As in the product's repair, a failed pass counts as rejected and the next one follows after POLL_SECONDS,
    until the deadline. The peer's own timeout bounds each request.
    """
    attempts = Counter()
    while time.monotonic() < deadline:
        try:
            answers = resident.ask(trace)
        except TimeoutError as error:
            raise Blocked(f"{failure}: {error}") from error
        except ValueError as error:  # scale.RPCError is a ValueError.
            reason = scale.failure_reason(error)[:200]
        else:
            answered = time.monotonic_ns()
            if answered / 1e9 >= deadline:
                raise Blocked(f"{failure}: response reached the deadline")
            if accept(answers):
                return answered, dict(attempts)
            reason = "other answers"
        attempts[reason] += 1
        remaining = deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(POLL_SECONDS, remaining))
    raise Blocked(f"{failure}: {dict(attempts)}")


def published_error(peer, path, line, deadline):
    """Read what the resident private gopls publishes until it reports the undefined name at line of path."""
    while True:
        try:
            message = peer.receive(deadline)
        except TimeoutError as error:
            raise Blocked("the resident private gopls did not publish the frozen Windows type error") from error
        parameters = message.get("params") or {}
        if message.get("method") == "textDocument/publishDiagnostics" and oracle.location_path(parameters) == path:
            for item in parameters["diagnostics"]:
                if (item.get("severity") == 1 and item["range"]["start"]["line"] == line
                        and UNDEFINED in item["message"]):
                    return {key: item[key] for key in ("message", "range", "severity")}
        peer.observe(message)


def oracle_recovery(args, profile, root, resident, running, after, line, follow):
    """Time the resident private gopls from the restore of one edit until it returns every frozen answer.

    The edit, the restore and the end, a complete correct pass, are those of the product cell. The daemon
    finds both writes itself; gopls leaves file watching to its client, so it is notified of them. follow gets
    the trace, the inserted line number and a deadline, and must show that the resident process saw the
    edited state.
    """
    path = root / EDITED_FILE
    changed = {"changes": [{"uri": path.as_uri(), "type": FILE_CHANGED}]}
    baseline = guard.snapshot_checkout(root)["sha256"]
    with sampled_oracles(running) as trace:
        if resident.ask(trace) != profile.expected:
            raise Blocked("the resident private gopls differs from its frozen oracle record before the edit")
        original, inserted = insert_line(path, after, line)
        try:
            resident.peer.send(method="workspace/didChangeWatchedFiles", params=changed)
            edited = follow(trace, inserted, time.monotonic() + args.timeout)
        finally:
            path.write_bytes(original)
            restored = time.monotonic_ns()
            deadline = time.monotonic() + args.timeout
        resident.peer.send(method="workspace/didChangeWatchedFiles", params=changed)
        answered, attempts = resident_until(
            resident, trace, lambda answers: answers == profile.expected, deadline,
            "the resident private gopls did not return the frozen answers after the restore")
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the oracle edit did not restore the Windows worktree")
    return {"edited": edited, "restoredAtMs": trace.millis(restored), "answeredAtMs": trace.millis(answered),
            "recoveryMs": (answered - restored) / 1e6, "rejectedPasses": attempts, "runningOracles": len(running),
            "runtime": trace.record()}


def oracle_recoveries(args, profile, repository, root, build, running):
    """The private gopls counterparts of the platformEdit and intentionalFailure recoveries.

    One resident private gopls serves the worktree for both edits, as the daemon keeps one context for it,
    and the processes in running stay loaded next to it. Returns the recoveries and the trace of its start.
    """
    def follows(trace, inserted, deadline):
        moved = shift_answers(profile.expected, EDITED_FILE, inserted)
        if moved == profile.expected:
            raise Blocked("the platform edit moves no frozen Windows answer")
        _, attempts = resident_until(resident, trace, lambda answers: answers == moved, deadline,
                                     "the resident private gopls did not follow the platform edit")
        return {"answers": "shifted by the inserted line", "rejectedPasses": attempts}

    def reports(trace, inserted, deadline):
        published = published_error(resident.peer, root / EDITED_FILE, inserted, deadline)
        # The inserted line moves the answers here too. Without that a stale pass could end the recovery.
        _, attempts = resident_until(resident, trace, lambda answers: answers != profile.expected, deadline,
                                     "the resident private gopls kept the frozen answers during the type error")
        checked = native_check(args, root, dict(profile.env, GOCACHE=str(build)), EDITED_FILE)
        if not checked["marker"]:
            raise Blocked("gopls check did not confirm the frozen Windows type error")
        return {"published": published, "answers": "differ from the frozen answers", "rejectedPasses": attempts,
                "independentCheck": checked}

    with ExitStack() as processes:
        with sampled_oracles(running) as trace:
            resident = processes.enter_context(oracle_client(args, profile, repository, root, build, trace))
        loaded = {**running, resident.pid: f"{profile.name} on the {EDITED_WORKTREE} worktree"}
        rows = {"platformEdit": oracle_recovery(args, profile, root, resident, loaded, PACKAGE_LINE, COMMENT_LINE,
                                                follows),
                "intentionalFailure": oracle_recovery(args, profile, root, resident, loaded, IMPORTS_END,
                                                      f"var _ = {UNDEFINED}\n".encode(), reports)}
    return rows, {"loaded": sorted(loaded.values()), "runtime": trace.record()}


def calibrated_values(samples):
    """Reduce the samples as reduce_story reduces the product's; every budgeted metric must be measured."""
    values, missing = worst_metrics(samples.get("navigation", {}), samples.get("recovery", {}))
    if missing:
        raise Blocked("the calibration did not measure " + ", ".join(missing))
    return values


def frozen_limits(values):
    """Apply the owner's rule to each calibrated metric and round every limit up to an integer."""
    return {key: math.ceil(RULE[FACTORS[key]] * value) for key, value in values.items()}


def freeze_budget(values, baseline, candidate, frozen_at):
    """The budget performance_verdict accepts, with the raw calibration digest, the rule and the oracle values."""
    return {"format": 1, "candidateSHA256": candidate, "frozenAt": frozen_at.isoformat(), "max": frozen_limits(values),
            "baselineSHA256": baseline, "rule": dict(RULE), "oracle": dict(values)}


def load_average():
    return list(os.getloadavg()) if hasattr(os, "getloadavg") else None


def calibrate(args, work, result):
    """Measure the budgeted metrics with each profile's independent private gopls; goplsd is never started."""
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    result["system"] = dict(runtime.observed_system(args.go, repository), goVersion=scale.run(args.go, "version"))
    check_catalog()
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    if source.get("corpus") != CORPUS or source.get("revision") != REVISION:
        raise Blocked("the prepared source is not the pinned Tailscale revision")
    git_env = git_environment()
    oracle.verify_prepared_checkout(repository, source, git_env)
    result["oracle"] = dict(navigation.native_tools(args.go, args.backend, args.manifest),
                            engine="independent private gopls", command="gopls serve")
    samples = result["samples"]
    with ExitStack() as stack:
        upstream = stack.enter_context(guard.read_only_checkout(repository))
        result["checkouts"] = {"repository": upstream}
        result["stage"] = "profiles"
        bound, cell = bind_profiles(args, prepared, repository, work, result["system"])
        result["profiles"] = {key: cell["evidence"][key] for key in ("profiles", "blocked")}
        if cell["status"] != "PASS":
            raise Blocked("the calibration needs every pinned profile: " + cell["reason"])
        if {profile.record["checkouts"]["source"]["afterSHA256"] for profile in bound.values()} \
                != {upstream["beforeSHA256"]}:
            raise Blocked("source bytes do not match the independent oracles")
        result["stage"] = "shared module cache"
        _, result["moduleCache"] = share_module_cache(args, bound, repository, work)
        # One empty Go build cache for every oracle process, as the service starts with one for every profile.
        build = work / "calibration-build"
        result["cacheStates"] = {"module": "prepared, shared by every profile",
                                 "goBuild": "empty at the start, shared by every oracle process"}
        result["warmRepeats"] = args.warm_repeats
        result["loadBefore"] = load_average()
        result["recoveryMethod"] = {"resident": EDITED_PROFILE, "pollSeconds": POLL_SECONDS, "note": RECOVERY_NOTE}
        # The profile oracles stay loaded through the recoveries, as the daemon keeps its contexts.
        with ExitStack() as oracles:
            result["stage"] = "navigation"
            samples["navigation"], running = oracle_navigation(args, bound, repository, build, oracles)
            result["stage"] = "worktrees"
            base = base_commit(repository, REVISION, git_env, args.timeout)
            trees = stack.enter_context(worktrees(repository, base, [EDITED_WORKTREE], work / "trees", git_env,
                                                  args.timeout, result.setdefault("worktreeCleanup", [])))
            root = trees[EDITED_WORKTREE]
            if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                raise Blocked(f"the {EDITED_WORKTREE} worktree differs from the checkout the oracles saw")
            result["stage"] = "recovery"
            samples["recovery"], samples["recoveryResident"] = oracle_recoveries(
                args, bound[EDITED_PROFILE], repository, root, build, running)
        result["loadAfter"] = load_average()


def save_result(output, result):
    """Write the whole result with its time; return whether that succeeded."""
    try:
        write_result(output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    except OSError as error:
        # An earlier result at this path is still whole; say that it is not this run's.
        print(f"no result was written for this {result['status']} run: {error}", file=sys.stderr)
        return False
    return True


def write_budget(path, budget):
    """Publish the budget file whole; an existing budget is never replaced.

    The budget is written to a temporary file beside path and linked into
    place, so a failed write leaves no partial budget that a retry would
    refuse as existing.
    """
    descriptor, temporary = tempfile.mkstemp(prefix=f".{path.name}.", suffix=".tmp", dir=path.parent)
    try:
        with os.fdopen(descriptor, "w", encoding="utf-8") as stream:
            stream.write(json.dumps(budget, sort_keys=True, indent=2) + "\n")
            stream.flush()
            os.fsync(stream.fileno())
        os.link(temporary, path)
    finally:
        os.unlink(temporary)


def calibration_main(args):
    """Write the raw calibration and, only when every budgeted metric was measured, the frozen budget."""
    result = {"status": "BLOCKED", "stage": "preflight", "mode": "calibration",
              "scope": "independent private gopls calibration", "startedAt": datetime.now(timezone.utc).isoformat(),
              "samples": {}}
    try:
        # Check where the budget goes before anything is measured.
        if args.budget_output.exists() or not args.budget_output.parent.is_dir():
            raise Blocked("--budget-output must name a new file in an existing directory; "
                          "a frozen budget is never replaced")
        with bound_candidate(args, result) as work:
            calibrate(args, work, result)
        result["measured"] = calibrated_values(result["samples"])
        result.update(status="PASS", stage="complete")
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        # Blocked and a changed checkout are ValueErrors; without a product phase every error blocks.
        result["reason"] = scale.error_text(error)
    except Exception as error:  # A malformed reply must still leave a result file.
        result["reason"] = scale.failure_reason(error)
    result.setdefault("candidateSHA256", safe_digest(args.broker))
    profile_catalog = safe_entry_digest(profiles.PROFILES)
    query_catalog = safe_entry_digest(oracle.ACCEPTANCE_QUERIES)
    result.update(tool={"name": "acceptance_tailscale.py", "mode": "calibrate",
                        "driverSHA256": safe_digest(Path(__file__))},
                  corpus=CORPUS, sourceRevision=REVISION, profileCatalogSHA256=profile_catalog,
                  queryCatalogSHA256=query_catalog)
    if not save_result(args.output, result) or result["status"] != "PASS":
        return 1
    try:
        write_budget(args.budget_output, freeze_budget(result["measured"], scale.digest(args.output),
                                                       result["candidateSHA256"], datetime.now(timezone.utc)))
    except OSError as error:
        print(f"no budget was published: {error}", file=sys.stderr)
        return 1
    return 0


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True, help="prepared Tailscale source (repository/, source.json)")
    parser.add_argument("--scope", type=Path, action="append", required=True,
                        help="a prepared profile's scope.json; repeat once per profile")
    parser.add_argument("--oracle", type=Path, action="append", required=True,
                        help="the campaign-oracle result for the --scope in the same position")
    restart.add_candidate_options(parser)
    parser.add_argument("--go", default="go")
    parser.add_argument("--alternate-go", help="a second verified Go SDK for the SDK-identity cell")
    parser.add_argument("--budget", type=Path, help="a performance budget frozen for this candidate")
    parser.add_argument("--calibrate", action="store_true",
                        help="measure the budgeted metrics with independent private gopls only and freeze a budget")
    parser.add_argument("--budget-output", type=Path, help="with --calibrate, the new budget file to write")
    parser.add_argument("--warm-repeats", type=int, default=5)
    parser.add_argument("--output", type=Path, required=True,
                        help="the result file; with --calibrate, the raw calibration")
    parser.add_argument("--log-dir", type=Path, help="a new directory for the service logs")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or not 1 <= args.warm_repeats <= 20:
        parser.error("--timeout must be positive and --warm-repeats between 1 and 20")
    if len(args.scope) != len(args.oracle):
        parser.error("give one --oracle for each --scope")
    if args.calibrate:
        if args.budget or args.alternate_go or args.log_dir:
            parser.error("--calibrate starts no service and freezes a new budget; it takes no --budget, "
                         "--alternate-go or --log-dir")
        # Compare resolved paths, so a link to the same directory cannot name one file twice.
        if args.budget_output is None or args.budget_output.resolve() == args.output.resolve():
            parser.error("--calibrate needs --budget-output, a file other than --output")
    elif args.budget_output or args.log_dir is None:
        parser.error("--budget-output needs --calibrate, and a candidate run needs --log-dir")
    check_profile_options(parser, args)
    return args


def main(argv):
    args = parse_args(argv)
    if not resolve_profile_sdk(args):
        return 2
    if args.calibrate:
        return calibration_main(args)
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "cells": {}}
    try:
        with bound_candidate(args, result) as work:
            args.budget = json.loads(args.budget.read_text(encoding="utf-8")) if args.budget else None
            args.log_dir.mkdir(parents=True)
            args.frontend, args.extended, args.mode = "indexed", True, "wall"
            run(args, work, result)
        result["stage"] = "complete"
    except navigation.CandidateFailure as error:
        result.update(reason=str(error), productFailure=True)
    except restart.Blocked as error:
        # A fixture or host limitation, such as an unusable runtime directory, blocks in either phase.
        result["reason"] = str(error)
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result.update(reason=scale.error_text(error), productFailure=unexpected_status(result) == "FAIL")
    except Exception as error:  # A malformed reply must still leave a result file.
        result.update(reason=scale.failure_reason(error), productFailure=unexpected_status(result) == "FAIL")
    status, criteria = reduce_cells(result["cells"])
    if result.get("productFailure"):
        status = "FAIL"
    elif status == "PASS" and result.get("reason"):
        status = "BLOCKED"
    profile_catalog = safe_entry_digest(profiles.PROFILES)
    query_catalog = safe_entry_digest(oracle.ACCEPTANCE_QUERIES)
    result.setdefault("candidateSHA256", safe_digest(args.broker))
    result.update(status=status, criteria=criteria, corpus=CORPUS, sourceRevision=REVISION,
                  driverSHA256=safe_digest(Path(__file__)),
                  profileCatalogSHA256=profile_catalog, queryCatalogSHA256=query_catalog)
    return 0 if save_result(args.output, result) and status == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
