"""Qualify Tailscale platform and feature-profile isolation (#248).

The driver binds the pinned Tailscale source to one prepared campaign profile
per analysis target and feature setting, each with its independent private
gopls oracle. Every supplied profile must pass an offline whole-module native
preflight before any agent starts; a missing or incomplete profile is BLOCKED
with the preparation command that supplies it. One daemon then serves all
profiles at once on the read-only prepared checkout and on disposable
worktrees: clean attach and warm rounds, alternating batches, architecture
feature levels, an unsupported target, a platform-file edit and an
intentional type error in one worktree, a one-profile registration change,
and a cache-preserving restart. Each cell keeps its raw evidence, and each
acceptance criterion of the issue is reduced from named cells. A wrong
successful answer is FAIL; a criterion without evidence is BLOCKED, never
PASS.
"""

import argparse
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import hashlib
import json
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
GENERATION_RACES = ("changed index generation", "generation changed during")
# Typed codes a refused launcher may print instead of answering initialize.
STDERR_CODES = re.compile(r"\b(workspace_load_failed|unsupported_index_profile|invalid_configuration|not_ready|"
                          r"timeout|stale_generation)\b")
ALTERNATING_ROUNDS = 3
BUDGET_METRICS = ("firstCorrectAnswerMs", "warmDefinitionP95Ms", "warmReferencesP95Ms", "peakSampledMemoryBytes",
                  "recoveryMs")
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
    """Judge the frozen positive and negative condregister membership probes in every profile."""
    for name, row in sorted(observed.items()):
        wanted = recipes[name]["packageMembership"]
        if row.get("oracle") != wanted:
            return "BLOCKED", f"the {name} oracle records different condregister membership"
        if row.get("profile") != wanted:
            return "FAIL", f"{name} selects different condregister files or imports"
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
        return "PASS", None
    if row.get("outcome") == "ACCEPTED":
        return "FAIL", "an answer was returned where the profile or source state must be refused"
    return "FAIL", f"refused with {row.get('errorCode')!r}, not {code}"


def retired_verdict(outcome, expected, allow_answer=True):
    """An existing connection after a change may follow the new state or fail as retired, never answer from the old one."""
    if outcome.get("kind") == "ok":
        if allow_answer and outcome.get("answers") == expected:
            return "PASS", None
        return "FAIL", "the existing connection answered after its profile identity changed or from an old state"
    if outcome.get("code") in freshness.RETIRED:
        return "PASS", None
    return "FAIL", f"the existing connection ended with {outcome.get('code')!r}, not a retired-binding error"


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


def insert_line(path, after, line):
    """Insert line after the unique whole line after; return the original bytes and the inserted line number."""
    original = path.read_bytes()
    index = original.find(after)
    if (not line.endswith(b"\n") or not after.endswith(b"\n") or original.count(after) != 1
            or index > 0 and original[index - 1:index] != b"\n"):
        raise Blocked(f"the frozen edit anchor is not one whole line in {path.name}")
    offset = index + len(after)
    path.write_bytes(original[:offset] + line + original[offset:])
    return original, original[:offset].count(b"\n")


def steady_memory(recorded):
    """Median whole-tree memory from the first warm round on, or None when the series cannot show it."""
    kind = recorded.get("memoryKind")
    starts = [row["startMs"] for row in recorded["operations"] if row["round"] > 0]
    if not kind or not starts or recorded.get("resourceSampleLimitReached"):
        return None
    values = [row[kind] for row in recorded["ownedProcessSamples"]
              if row["startMs"] >= min(starts) and row.get(kind) is not None]
    return statistics.median(values) if values else None


def worst_metrics(rows):
    """The slowest and largest value of each budgeted metric across measured profiles and recoveries."""
    measured = {}
    for row in rows:
        for key in BUDGET_METRICS:
            value = row.get(key)
            if acceptance_verdict.metric(value):
                measured[key] = max(measured.get(key, value), value)
    return measured


def performance_verdict(measured, budget, candidate, started):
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
            or not maxima or not maxima.keys() <= set(BUDGET_METRICS)
            or not all(acceptance_verdict.metric(value) for value in maxima.values())):
        return "BLOCKED", "the budget does not name this candidate with finite limits for known metrics"
    if frozen >= started:
        return "BLOCKED", "the budget was frozen after candidate timing began"
    missing = sorted(key for key in maxima if not acceptance_verdict.metric(measured.get(key)))
    if missing:
        return "BLOCKED", "no measurement for " + ", ".join(missing)
    exceeded = sorted(key for key, limit in maxima.items() if measured[key] > limit)
    if exceeded:
        return "FAIL", "performance limit exceeded: " + ", ".join(exceeded)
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
    if not doctor:
        return "BLOCKED", "the service never reported its selected Go executable"
    for name, row in sorted(doctor.items()):
        wanted = row.get("expected") or {"version": version, "path": path}
        if not row.get("goVersions") or not row.get("goPaths"):
            return "BLOCKED", f"doctor did not report the selected Go executable for {name}"
        if set(row["goVersions"]) != {wanted["version"]} or set(row["goPaths"]) != {wanted["path"]}:
            return "FAIL", f"{name} selected another Go executable than the verified SDK"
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
    if isinstance(error, scale.RPCError):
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


def native_preflight(go, root, env, tags, timeout):
    """Check offline that whole-module native package metadata is complete for this target and tags."""
    command = ["list", "-json=ImportPath,Error,DepsErrors,Incomplete", "-tags=" + ",".join(tags), "./..."]
    offline = dict(env, **oracle_test_scope.OFFLINE, GOVCS="*:off")
    try:
        rows = list(oracle_test_scope.go_json(go, command, root, offline, timeout, "offline native package inputs"))
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        return {"status": "BLOCKED", "reason": str(error)}
    broken = sorted(row.get("ImportPath") or "?" for row in rows
                    if not row.get("ImportPath") or row.get("Error") or row.get("DepsErrors") or row.get("Incomplete"))
    if broken or not rows:
        return {"status": "BLOCKED", "reason": "incomplete native package metadata: " + ", ".join(broken[:5] or ["none"])}
    return {"status": "PASS", "packages": len(rows)}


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


@contextmanager
def worktrees(repository, base, names, directory, env, timeout):
    """Add one detached worktree per name outside the prepared checkout and always remove them."""
    directory.mkdir()
    added = {}
    try:
        for name in names:
            git(repository, "worktree", "add", "--quiet", "--detach", str(directory / name), base, env=env,
                timeout=timeout)
            added[name] = (directory / name).resolve(strict=True)
        yield added
    finally:
        for root in added.values():
            try:
                git(repository, "worktree", "remove", "--force", str(root), env=env, timeout=timeout)
            except (OSError, subprocess.SubprocessError):
                pass
        try:
            git(repository, "worktree", "prune", env=env, timeout=timeout)
        except (OSError, subprocess.SubprocessError):
            pass


def native_check(args, root, env, relative):
    """Run private gopls check on one file and record whether it reports the frozen undefined name."""
    checked = subprocess.run([str(args.backend), "check", "-severity=error", relative], cwd=root, env=env,
                             capture_output=True, text=True, timeout=args.timeout, check=False)
    output = checked.stdout + checked.stderr
    return {"file": relative, "exitCode": checked.returncode, "marker": UNDEFINED in output,
            "outputSHA256": hashlib.sha256(output.encode()).hexdigest()}


def settings(spec, go, cache, extra=None):
    """The registered profile for one prepared scope, bound to the verified SDK and its own module cache."""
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
            or spec.get("directoryFilters") or spec["original"]["workspace"] != "off"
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
    preflight = native_preflight(args.go, repository, env, spec["tags"], args.timeout)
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
    return SimpleNamespace(name=name, spec=spec, record=record, queries=queries, expected=record["answers"], env=env,
                           fixed=fixed, patterns=patterns, files=files, membership=membership, version=version,
                           cache=Path(spec["moduleCache"]).resolve(strict=True), preflight=preflight,
                           packages=len(packages), scopePath=scope_path, oraclePath=oracle_path,
                           profile=navigation_profile(spec))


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


def alternate_oracle(args, profile, repository, work):
    """Bind a second verified SDK and capture its own private-gopls answers for the distinguishing probes."""
    alternate = scale.resolve_go(scale.absolute_program(args.alternate_go))
    (work / "environment").mkdir(parents=True)
    env, fixed = oracle.campaign_environment(alternate, profile.spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(profile.spec["original"], env, work / "build")
    version = scale.run(alternate, "env", "GOVERSION", env=env, timeout=args.timeout)
    if version == profile.version:
        raise Blocked("the alternate SDK has the same Go version as the verified SDK")
    preflight = native_preflight(alternate, repository, env, profile.spec["tags"], args.timeout)
    if preflight["status"] != "PASS":
        raise Blocked(f"the alternate SDK cannot load {profile.name} offline: {preflight['reason']}")
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(alternate, repository, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                       profile.spec["tags"], args.timeout, tests=profile.spec["indexTests"])
    files = scope.selected_sources(packages, profile.spec["indexTests"])
    queries = [query for query in profile.queries if query["id"] in DISTINGUISHING]
    with runtime.Trace() as trace, \
            scale.lsp(args, env, repository, "independent", None, trace.tree, profile_env={}) as peer:
        trace.call("initialize", peer.initialize, repository, options={"buildFlags": ["-tags="], "directoryFilters": []})
        answers = {query["id"]: navigation.query(peer, repository, query, scope, files, trace) for query in queries}
    if {span[0] for span in answers[SDK_QUERY]["definition"]} != {"sdk"}:
        raise Blocked("the alternate SDK oracle does not resolve the standard-library probe into its SDK")
    return SimpleNamespace(go=alternate, version=version, env=env, fixed=fixed, files=files, queries=queries,
                           expected=answers, preflight=preflight, sha256=scale.digest(alternate),
                           runtime=trace.record())


def oracle_failure_states(args, root, windows, linux):
    """Capture private gopls diagnostics for the intentional Windows type error in one worktree."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    path = root / EDITED_FILE
    original, _ = insert_line(path, PACKAGE_LINE, f"var _ = {UNDEFINED}\n".encode())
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
        self.clients, self.contexts, self.scopes, self.batch_limits = {}, {}, {}, {}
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
            self.alternate_source = SimpleNamespace(fixed=alternate.fixed, files=alternate.files,
                                                    profile=bound["linux-amd64"].profile, queries=alternate.queries,
                                                    expected=alternate.expected)

    # Views and clients.

    def root(self, checkout):
        return self.repository if checkout == REPOSITORY else self.trees[checkout]

    def view(self, checkout, registered, profile=None):
        """What one (checkout, registered profile) client must answer, in which scope."""
        source = self.bound[registered] if profile is None else profile
        root = self.root(checkout)
        key = (checkout, tuple(sorted((name, str(path)) for name, path in source.fixed.items())))
        if key not in self.scopes:
            self.scopes[key] = oracle_test_scope.Scope({"checkout": root}, source.fixed)
        return SimpleNamespace(label=f"{checkout}/{registered}", checkout=checkout, registered=registered, root=root,
                               scope=self.scopes[key], files=source.files, profile=source.profile,
                               queries=source.queries, expected=source.expected)

    def open_client(self, view, frontend="indexed"):
        stack = ExitStack()
        try:
            command = [self.args.broker, "mcp", "--root", view.root, "--runtime-dir", self.directory, "--" + frontend,
                       "--profile", view.registered]
            proc = stack.enter_context(scale.process(command, self.env, view.root, "tailscale-" + view.registered, None))
            peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), self.args.timeout, lsp=False)
            deadline = time.monotonic() + self.args.timeout
            while True:
                try:
                    peer.initialize(view.root)
                    break
                except scale.RPCError as error:
                    # An initialization that outlasts its deadline may be retried on the same session.
                    if error.failure not in ("timeout", "not_ready") or time.monotonic() >= deadline:
                        raise
                time.sleep(.5)
        except BaseException:
            stack.close()
            raise
        return SimpleNamespace(peer=peer, stack=stack)

    def close_client(self, label):
        client = self.clients.pop(label, None)
        if client is not None:
            client.stack.close()

    def close_clients(self):
        for label in list(self.clients):
            self.close_client(label)

    def read(self, view, trace, queries=None):
        return navigation.mcp_answers(self.clients[view.label].peer, view.profile, "indexed", view.scope, view.files,
                                      view.root, view.queries if queries is None else queries, trace)

    def remember(self, view, context):
        self.contexts[view.label] = {"profile": view.registered, "profileKey": context["profileKey"],
                                     "contextId": context["identity"]["contextId"]}

    def await_answers(self, view, expected, *, successor=None, same_context=None):
        """Retry transient refusals until the deadline; a wrong success or a missing successor generation fails."""
        started, retries = time.monotonic(), []
        deadline = started + self.args.timeout
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            while True:
                try:
                    answers, context = self.read(view, trace)
                    break
                except (scale.RPCError, ValueError) as error:
                    code = failure_code(error)
                    if code not in TRANSIENT:
                        raise
                    retries.append(code)
                if time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(f"{view.label} did not become ready: {retries[-5:]}")
                time.sleep(.2)
        identity = context["identity"]
        if answers != expected:
            raise navigation.CandidateFailure(f"{view.label} answered differently from its independent oracle")
        if successor is not None and (identity["contextId"] != successor["contextId"]
                                      or identity["generation"] <= successor["generation"]):
            raise navigation.CandidateFailure(f"{view.label} did not publish a successor generation")
        if same_context is not None and identity["contextId"] != same_context["contextId"]:
            raise navigation.CandidateFailure(f"{view.label} moved to another context")
        return {"status": "PASS", "context": context, "elapsedMs": (time.monotonic() - started) * 1000,
                "retries": retries, "runtime": trace.record()}

    def reconnect(self, view, since=None, tolerated=TRANSIENT):
        """Replace a client and wait for its first correct answer; return the time since `since`."""
        self.close_client(view.label)
        since = time.monotonic() if since is None else since
        deadline, retries = time.monotonic() + self.args.timeout, []
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            while True:
                try:
                    self.clients[view.label] = self.open_client(view)
                    answers, context = self.read(view, trace)
                    break
                except (scale.RPCError, ValueError) as error:
                    self.close_client(view.label)
                    code = failure_code(error)
                    if code not in tolerated:
                        raise
                    retries.append(code)
                if time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(f"a new {view.label} connection did not recover: {retries[-5:]}")
                time.sleep(.2)
            elapsed = (time.monotonic() - since) * 1000
        if answers != view.expected:
            raise navigation.CandidateFailure(f"a new {view.label} connection differs from its independent oracle")
        self.remember(view, context)
        return {"status": "PASS", "context": context, "elapsedMs": elapsed, "retries": retries,
                "runtime": trace.record()}

    def existing(self, view):
        """Ask an existing connection after a change; wait only while it reports not_ready."""
        deadline = time.monotonic() + self.args.timeout
        with runtime.Trace() as trace:
            while True:
                try:
                    answers, _ = self.read(view, trace)
                    return {"kind": "ok", "answers": answers}
                except (scale.RPCError, ValueError, EOFError, OSError) as error:
                    code = failure_code(error)
                    if code not in ("not_ready", "timeout") or time.monotonic() >= deadline:
                        return {"kind": "error", "code": code}
                time.sleep(.2)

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
                               "fallback": payload.get("engine") == "native-gopls"}
        outcome = next(iter(rows.values()))
        if any(row != outcome for row in rows.values()):
            outcome = {"outcome": "MIXED", "errorCode": None, "fallback": any(row["fallback"] for row in rows.values())}
        return dict(outcome, operations=rows)

    def attach_refusal(self, view, query):
        """Attach a new client and ask one query; a refused attach is recorded with its typed code."""
        try:
            client = self.open_client(view)
        except scale.RPCError as error:
            return {"outcome": "REFUSED", "errorCode": error.failure, "fallback": False, "stage": "attach"}
        except (EOFError, OSError, RuntimeError) as error:
            # The launcher exited; its stderr names the refusal, if it was typed.
            return {"outcome": "REFUSED", "errorCode": stderr_code(str(error)), "fallback": False, "stage": "attach"}
        try:
            return self.refusal(view, query, client.peer)
        finally:
            client.stack.close()

    def settled(self, probe):
        """Repeat a refusal probe while it reports a transient state."""
        deadline, attempts = time.monotonic() + self.args.timeout, []
        while True:
            row = probe()
            attempts.append(row.get("errorCode"))
            if row.get("errorCode") not in TRANSIENT or time.monotonic() >= deadline:
                return dict(row, attempts=attempts)
            time.sleep(.2)

    def diagnose(self, checkout, registered, relative):
        """Ask a hybrid client for native diagnostics of one file; record whether the type error appears."""
        root = self.root(checkout)
        agent = overlays.Agent(self.args, self.directory, self.env, root,
                               ["--root", root, "--hybrid", "--profile", registered])
        deadline, retries = time.monotonic() + self.args.timeout, []
        try:
            while (refused := agent.open()) in ("timeout", "not_ready") and time.monotonic() < deadline:
                retries.append(refused)
            if refused is not None:
                raise navigation.CandidateFailure(f"the {checkout}/{registered} hybrid attach was refused: {refused}")
            while True:
                (kind, code, result), closed = agent.tool("go_diagnostics", {"files": [str(root / relative)]})
                if kind == "ok":
                    break
                if closed or code != "not_ready" or time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(
                        f"native diagnostics for {checkout}/{registered} ended with {kind} {code!r}")
                retries.append(code)
                time.sleep(.5)
        finally:
            agent.close()
        text = "".join(item.get("text", "") for item in (result or {}).get("content") or [] if isinstance(item, dict))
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
        return {"root": str(self.repository), "discovery": "git", "directoryFilters": [], "profiles": registered}

    def control(self, *words):
        return scale_request_path.control(self.args, self.directory, self.env, *words)

    @contextmanager
    def service(self, number):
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

    def phase(self, cell, method):
        """Run one cell; a product failure stops the run, a fixture limitation blocks only this cell."""
        self.result["stage"] = cell
        try:
            self.cells[cell] = method()
        except navigation.CandidateFailure as error:
            self.cells[cell] = {"status": "FAIL", "reason": str(error)}
            raise
        except Blocked as error:
            self.cells[cell] = {"status": "BLOCKED", "reason": str(error)}
        except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
            # As in campaign-replay, an error after oracle preflight is a candidate failure.
            self.cells[cell] = {"status": "FAIL", "reason": str(error)}
            raise navigation.CandidateFailure(f"{cell}: {error}") from error

    def missing(self, *names):
        return [name for name in names if name not in self.bound]

    def require(self, *names):
        if missing := self.missing(*names):
            raise Blocked("needs the prepared profiles " + ", ".join(missing))

    # Cells.

    def concurrent(self):
        """Attach every profile to the prepared checkout, time its first and warm answers, then keep it open."""
        rows = {}
        for name, profile in self.bound.items():
            view = self.view(REPOSITORY, name)
            with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
                self.clients[view.label] = trace.call("attach", self.open_client, view)
                answers, context = self.read(view, trace)
                if answers != view.expected:
                    raise navigation.CandidateFailure(f"{view.label} differs from its independent oracle")
                navigation.repeat_navigation(self.args.warm_repeats, trace, (answers, context),
                                             lambda view=view, trace=trace: self.read(view, trace))
            recorded = trace.record()
            self.remember(view, context)
            rows[name] = {"answers": answers, "context": context, "runtime": recorded,
                          "analysisTarget": profile.spec["target"],
                          "metrics": metrics_row(recorded, answers, self.args.warm_repeats),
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
            return {"error": str(error)[:300], "expected": expected}
        return {"goVersions": sorted(set(doctor_values(report, "goVersion"))), "expected": expected,
                "goPaths": sorted({str(Path(path).resolve()) for path in doctor_values(report, "goPath")})}

    def alternate_batches(self, labels):
        """Send each open client's complete query set in batches, rotating the profile order each round."""
        order = []
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            for number in range(ALTERNATING_ROUNDS):
                shift = number % len(labels)
                for label in labels[shift:] + labels[:shift]:
                    checkout, registered = label.split("/", 1)
                    view = self.view(checkout, registered)
                    peer = self.clients[label].peer
                    if label not in self.batch_limits:
                        self.batch_limits[label] = edits.batch_limit(peer, view.profile, trace)
                    answers, context = navigation.indexed_batches(peer, view.profile, view.scope, view.files, view.root,
                                                                  view.queries, trace, self.batch_limits[label])
                    if answers != view.expected:
                        raise navigation.CandidateFailure(f"{label} answered another identity's result in round {number}")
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
        labels = [label for label in self.clients]
        alternation = self.alternate_batches(labels)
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
                             "oracle": {"answers": alternate.expected, "runtime": alternate.runtime},
                             "observed": observed}}

    def platform_edit(self):
        """Move the Windows declaration in one worktree; only that worktree's Windows context follows."""
        self.require(EDITED_PROFILE, BYSTANDER)
        root = self.trees[EDITED_WORKTREE]
        edited = self.view(EDITED_WORKTREE, EDITED_PROFILE)
        bystanders = [self.view(EDITED_WORKTREE, BYSTANDER), self.view(REPOSITORY, EDITED_PROFILE)]
        before = {view.label: self.await_answers(view, view.expected)["context"]["identity"]
                  for view in (edited, *bystanders)}
        baseline = guard.snapshot_checkout(root)
        original, line = insert_line(root / EDITED_FILE, PACKAGE_LINE, COMMENT_LINE)
        try:
            checked = guard.compare_checkouts(baseline, guard.snapshot_checkout(root), [EDITED_FILE])
            if checked["status"] != "PASS" or [row["path"] for row in checked["changes"]] != [EDITED_FILE]:
                raise Blocked("the platform edit changed unexpected files")
            moved = shift_answers(edited.expected, EDITED_FILE, line)
            if moved == edited.expected:
                raise Blocked("the platform edit moves no frozen Windows answer")
            following = self.await_answers(edited, moved, successor=before[edited.label])
            unaffected = {view.label: self.await_answers(view, view.expected, same_context=before[view.label])
                          for view in bystanders}
        finally:
            (root / EDITED_FILE).write_bytes(original)
            restored_at = time.monotonic()
        restored = self.await_answers(edited, edited.expected, successor=following["context"]["identity"])
        recovery = (time.monotonic() - restored_at) * 1000
        if guard.snapshot_checkout(root)["sha256"] != baseline["sha256"]:
            raise Blocked("the Windows worktree was not restored")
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
        original, _ = insert_line(root / EDITED_FILE, PACKAGE_LINE, f"var _ = {UNDEFINED}\n".encode())
        try:
            refusals = {"resident": self.settled(lambda: self.refusal(edited, query)),
                        "new": self.settled(lambda: self.attach_refusal(edited, query))}
            unaffected = {view.label: self.await_answers(view, view.expected, same_context=before[view.label])
                          for view in bystanders}
            diagnostics = {"edited": self.diagnose(EDITED_WORKTREE, EDITED_PROFILE, EDITED_FILE),
                           "bystander": self.diagnose(EDITED_WORKTREE, BYSTANDER, SHARED_FILE),
                           "otherCheckout": self.diagnose(REPOSITORY, EDITED_PROFILE, EDITED_FILE)}
        finally:
            (root / EDITED_FILE).write_bytes(original)
            repaired_at = time.monotonic()
        resident = self.existing(edited)
        status, reason = retired_verdict(resident, edited.expected)
        if status != "PASS":
            raise navigation.CandidateFailure(f"after the repair: {reason}")
        repair = self.reconnect(edited, since=repaired_at, tolerated=(*TRANSIENT, LOAD_FAILURE))
        diagnostics["restored"] = self.diagnose(EDITED_WORKTREE, EDITED_PROFILE, EDITED_FILE)
        if guard.snapshot_checkout(root)["sha256"] != baseline:
            raise Blocked("the Windows worktree was not restored")
        for frontend, row in refusals.items():
            status, reason = refusal_verdict(row, LOAD_FAILURE)
            if status != "PASS":
                raise navigation.CandidateFailure(f"the {frontend} Windows client during the type error: {reason}")
        status, reason = diagnostics_verdict(diagnostics, states)
        return {"status": status, "reason": reason,
                "evidence": {"refusals": refusals, "bystanders": unaffected, "diagnostics": diagnostics,
                             "oracle": states, "resident": {key: resident.get(key) for key in ("kind", "code")},
                             "repair": repair, "recoveryMs": repair["elapsedMs"]}}

    def profile_change(self):
        """Give one registered profile name the no-ssh settings, reconnect it, then change it back."""
        self.require(CHANGED_PROFILE, OMIT_SSH)
        omit = self.bound[OMIT_SSH]
        labels = list(self.clients)
        changed_views = [self.view(label.split("/", 1)[0], CHANGED_PROFILE, profile=omit)
                         for label in labels if label.endswith("/" + CHANGED_PROFILE)]
        others = [self.view(REPOSITORY, name) for name in self.bound if name != CHANGED_PROFILE]
        original_key = self.contexts[f"{REPOSITORY}/{CHANGED_PROFILE}"]["profileKey"]
        config = self.work / "project-changed.json"
        scale.dump(config, self.registration(changed=True))
        update = self.control("project", "update", "--id", self.project["id"], "--revision",
                              str(self.project["revision"]), "--config", config)
        self.project = update["project"]
        existing = {}
        for label in labels:
            checkout, registered = label.split("/", 1)
            view = self.view(checkout, registered) if registered in self.bound else None
            outcome = self.existing(view) if view else {"kind": "skipped"}
            if view is not None:
                status, reason = retired_verdict(outcome, view.expected, allow_answer=registered != CHANGED_PROFILE)
                if status != "PASS":
                    raise navigation.CandidateFailure(f"{label} after the registration change: {reason}")
            existing[label] = {key: outcome.get(key) for key in ("kind", "code")}
        self.close_clients()
        for view in changed_views:
            self.contexts.pop(view.label, None)
        followed = {view.label: self.reconnect(view) for view in changed_views}
        changed_key = self.contexts[f"{REPOSITORY}/{CHANGED_PROFILE}"]["profileKey"]
        if changed_key == original_key:
            raise navigation.CandidateFailure("the changed profile kept the profile key of its previous settings")
        retained = {view.label: self.reconnect(view) for view in others}
        config = self.work / "project-restored.json"
        scale.dump(config, self.registration())
        update = self.control("project", "update", "--id", self.project["id"], "--revision",
                              str(self.project["revision"]), "--config", config)
        self.project = update["project"]
        self.close_clients()
        reverted = {}
        for view in changed_views:
            original = self.view(view.checkout, CHANGED_PROFILE)
            reverted[original.label] = self.reconnect(original)
        return {"status": "PASS", "reason": None,
                "evidence": {"update": {key: update.get(key) for key in ("committed", "affectedLeases", "action")},
                             "existing": existing, "followed": followed, "retained": retained, "reverted": reverted,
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
        for view in views:
            observed = self.reconnect(view)
            observed["metrics"] = runtime.metrics(observed["runtime"], view.expected)
            rows[view.label] = observed
        counters = scale_indexed_mcp.service_state(self.args, self.directory, self.env)
        store = {key: counters.get(key) for key in ("storeHits", "storeMisses", "storeErrors", "typeChecks")}
        if type(store["storeHits"]) is not int or store["storeHits"] <= 0 or store["storeErrors"] != 0:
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
                config = self.work / "project.json"
                scale.dump(config, self.registration())
                self.project = self.control("project", "add", "--config", config)
                self.phase("concurrent", self.concurrent)
                self.phase("worktrees", self.worktrees)
                self.phase("featureLevels", self.feature_levels)
                self.phase("unsupportedTarget", self.unsupported_target)
                self.phase("alternateSDK", self.alternate_sdk)
                self.phase("platformEdit", self.platform_edit)
                self.phase("intentionalFailure", self.intentional_failure)
                self.phase("profileChange", self.profile_change)
                self.result["stage"] = "drain"
                self.close_clients()
                saved = scale_indexed_mcp.wait_for_saves(self.args, directory, self.env)
                if not saved.get("saved") or saved.get("failed") or saved.get("dropped"):
                    self.cells["restart"] = {"status": "BLOCKED",
                                             "reason": "the first lifetime did not leave a drained artifact store"}
                    return
            self.result["lifetimes"] = {"first": owner.record()}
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
            blocked[str(scope_path)] = {"reason": str(error)}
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
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            extras["alternateReason"] = f"the alternate SDK cannot serve as an oracle: {error}"
    elif args.alternate_go:
        extras["alternateReason"] = "the alternate SDK needs the prepared linux-amd64 profile"
    return extras


def run(args, work, result):
    cells = result["cells"]
    recipes = check_catalog()
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    if source.get("corpus") != CORPUS or source.get("revision") != REVISION:
        raise Blocked("the prepared source is not the pinned Tailscale revision")
    git_env = git_environment()
    oracle.verify_prepared_checkout(repository, source, git_env)
    result["system"] = system = runtime.observed_system(args.go, repository)
    bound, sdk, story = {}, None, None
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
            sdk = {"resolved": {"path": str(args.go), "sha256": scale.digest(args.go),
                                "version": next(iter(bound.values())).version,
                                "goVersionOutput": scale.run(args.go, "version")},
                   "label": "standard Go SDK pinned by the campaign profiles; the repository's tool/go is not run",
                   "repositoryWrapper": {name: scale.digest(repository / name)
                                         for name in ("tool/go", "go.toolchain.rev") if (repository / name).is_file()},
                   "profileVersions": {name: profile.version for name, profile in bound.items()},
                   "pinnedVersions": {name: recipes[name]["sdk"] for name in bound},
                   "toolchainModules": {"before": {name: toolchain_modules(profile.cache)
                                                   for name, profile in bound.items()}}}
            result["stage"] = "pre-agent checks"
            extras = pre_agent(args, bound, repository, work)
            alternate = extras.get("alternate")
            result["preAgent"] = {"featureLevels": extras["featureLevels"], "alternateSDK": {
                "version": alternate.version, "sha256": alternate.sha256, "nativePreflight": alternate.preflight}
                if alternate else extras.get("alternateReason")}
            result["stage"] = "worktrees"
            base = base_commit(repository, REVISION, git_env, args.timeout)
            names = sorted({checkout for checkout, name in WORKTREE_CONTEXTS if name in bound})
            trees = stack.enter_context(worktrees(repository, base, names, work / "trees", git_env, args.timeout))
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
                    extras["failureOracleReason"] = str(error)
            story = Story(args, work, repository, trees, bound, extras, result)
            try:
                story.run()
            except navigation.CandidateFailure as error:
                result.update(reason=str(error), failedStage=result["stage"])
            finally:
                if EDITED_WORKTREE in trees:
                    result["checkouts"]["editedWorktreeSHA256"] = guard.snapshot_checkout(
                        trees[EDITED_WORKTREE])["sha256"]
    except guard.EvidenceError as error:
        # A read or proposal changed a guarded checkout.
        cells["checkouts"] = {"status": "FAIL", "reason": str(error)}
    if sdk is not None:
        sdk["doctor"] = story.doctor if story else {}
        reduce_story(args, result, bound, recipes, sdk)


def reduce_story(args, result, bound, recipes, sdk):
    """Derive the cells that judge evidence recorded across phases."""
    cells = result["cells"]
    observed = result["checkouts"]
    if "checkouts" in cells:
        pass
    elif observed["repository"].get("afterSHA256") != observed["repository"]["beforeSHA256"]:
        cells["checkouts"] = {"status": "FAIL", "reason": "the prepared checkout changed"}
    elif observed.get("editedWorktreeSHA256") not in (None, observed["repository"]["beforeSHA256"]):
        cells["checkouts"] = {"status": "FAIL", "reason": "the edited worktree was not restored"}
    else:
        cells["checkouts"] = {"status": "PASS", "reason": None, "evidence": observed}

    sdk["toolchainModules"]["after"] = {name: toolchain_modules(profile.cache) for name, profile in bound.items()}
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

    measured = [row["metrics"] for row in concurrent.values()]
    measured += [{"recoveryMs": (cells.get(cell) or {}).get("evidence", {}).get("recoveryMs")}
                 for cell in ("platformEdit", "intentionalFailure")]
    worst = worst_metrics(measured)
    status, reason = performance_verdict(worst, args.budget, scale.digest(args.broker),
                                         datetime.fromisoformat(result["startedAt"]))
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


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True, help="prepared Tailscale source (repository/, source.json)")
    parser.add_argument("--scope", type=Path, action="append", required=True,
                        help="a prepared profile's scope.json; repeat once per profile")
    parser.add_argument("--oracle", type=Path, action="append", required=True,
                        help="the campaign-oracle result for the --scope in the same position")
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--alternate-go", help="a second verified Go SDK for the SDK-identity cell")
    parser.add_argument("--budget", type=Path, help="a performance budget frozen for this candidate")
    parser.add_argument("--warm-repeats", type=int, default=5)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--log-dir", type=Path, required=True, help="a new directory for the service logs")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or not 1 <= args.warm_repeats <= 20:
        parser.error("--timeout must be positive and --warm-repeats between 1 and 20")
    if len(args.scope) != len(args.oracle):
        parser.error("give one --oracle for each --scope")
    return args


def main(argv):
    args = parse_args(argv)
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "cells": {}}
    try:
        # Resolve a wrapper to the real SDK before anything is timed.
        args.go = scale.resolve_go(scale.absolute_program(args.go))
        args.manifest = args.manifest.resolve(strict=True)
        args.budget = json.loads(args.budget.read_text(encoding="utf-8")) if args.budget else None
        args.log_dir.mkdir(parents=True)
        args.frontend, args.extended, args.mode = "indexed", True, "wall"
        with tempfile.TemporaryDirectory(prefix="si-tailscale-") as directory:
            run(args, Path(directory).resolve(), result)
        result["stage"] = "complete"
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result["reason"] = str(error)
    status, criteria = reduce_cells(result["cells"])
    if status == "PASS" and result.get("reason"):
        status = "BLOCKED"
    result.update(status=status, criteria=criteria, corpus=CORPUS, sourceRevision=REVISION,
                  candidateSHA256=scale.digest(args.broker) if args.broker.is_file() else None,
                  driverSHA256=scale.digest(Path(__file__)), profileCatalogSHA256=scale.digest(profiles.PROFILES),
                  queryCatalogSHA256=scale.digest(oracle.ACCEPTANCE_QUERIES))
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if status == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
