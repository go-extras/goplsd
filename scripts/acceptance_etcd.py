"""Qualify etcd's nested roots, go.work membership and local replacements (#243).

The driver binds the prepared etcd source to its qualified committed-workspace
oracle and serves three lanes through one owned daemon and one Git-discovered
registration: the repository root with its committed go.work, the nested
client/v3 module with GOWORK=off, and that lane with its API replacement
pointed at a non-sibling external copy. Independent private-gopls answers are
captured for every valid source state before the daemon starts. Mutations run
only in disposable linked worktrees and in the external copy; the prepared
checkout stays byte-identical, and sessions on it must keep their answers and
contexts throughout. A wrong successful answer is FAIL; a fixture or
environment that cannot exercise a scenario is BLOCKED, never PASS.

The client lane selects its own module versions, which the workspace profile's
module cache does not hold. Before any offline check, the driver builds a
hard-linked union over that cache in its work directory and fills it online
for the client lane only; every later step, the daemon included, reads the
union, and the prepared cache stays unchanged.

With --calibrate the driver runs the same preflight, times only the
independent private gopls with the candidate's metric definitions, and
freezes the performance budget from it by the owner's rule. goplsd never
starts; the broker is only digested.
"""

import argparse
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import hashlib
import json
import math
import os
from pathlib import Path, PureWindowsPath
import re
import shlex
import shutil
import stat
import statistics
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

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


FIXTURE = oracle.ACCEPTANCE_SOURCES.with_name("acceptance-etcd-workspace.json")
SCENARIOS = ("root-workspace", "nested-lanes", "external-replacement", "workspace-membership", "sibling-module",
             "restart")
UNAFFECTED = "unaffected-session"
PERFORMANCE = "performance"
# Each acceptance criterion of #243 and the verdicts that carry its evidence.
CRITERIA = {
    "distinctScopes": ("root-workspace", "nested-lanes", "external-replacement"),
    "reconnectAndFreshness": ("external-replacement", "workspace-membership"),
    "explicitRefusalsRecover": ("workspace-membership",),
    "readOnlyDependencyRoots": ("external-replacement",),
    "oracleAgreement": ("root-workspace", "nested-lanes", "external-replacement", "workspace-membership", "restart"),
    "returnPaths": ("root-workspace", "nested-lanes", "external-replacement", "sibling-module", UNAFFECTED),
    "lifecycleMeasurements": ("root-workspace", "restart", PERFORMANCE),
}
WORKSPACE_PROFILE = "default"
LANE_PROFILE = "client-off"
EXTERNAL = "externalAPI"
TRANSIENT = ("not_ready", "stale_generation", "timeout")
# mcp_answers requires one generation per pass; an edit observed between two
# queries of the same pass is retried like a transient refusal.
GENERATION_RACES = ("changed index generation", "generation changed during")
# The typed failure categories of docs/contracts.md.
CODES = ("invalid_configuration", "unsupported_backend", "unavailable_root", "unknown_context", "ambiguous_context",
         "stale_generation", "not_ready", "workspace_load_failed", "cache_unavailable", "module_inputs_unavailable",
         "workspace_checksum_missing", "backend_failure", "permission_denied", "timeout", "cancelled",
         "resource_exhausted", "overloaded", "unsupported_index_profile", "unsupported_index_query")
CODE = re.compile(r"\b(" + "|".join(CODES) + r")\b")
REVISION = re.compile(r"[0-9a-f]{40}")
BUDGET_METRICS = ("firstCorrectAnswerMs", "warmDefinitionP95Ms", "warmReferencesP95Ms", "peakSampledMemoryBytes",
                  "steadySampledMemoryBytes", "recoveryMs")
RECOVERIES = ("externalRestore", "unavailableRepair", "checksumRepair")
# The owner's rule for freezing a budget after the oracle-only calibration (#240): each limit is the
# independent oracle's value on the same host times the factor of its kind, rounded up.
CALIBRATION_RULE = {"timeFactor": 2.0, "memoryFactor": 1.5, "recoveryFactor": 2.0}
FACTORS = {"firstCorrectAnswerMs": "timeFactor", "warmDefinitionP95Ms": "timeFactor",
           "warmReferencesP95Ms": "timeFactor", "peakSampledMemoryBytes": "memoryFactor",
           "steadySampledMemoryBytes": "memoryFactor", "recoveryMs": "recoveryFactor"}
CHANGES = ("removeUse", "unavailable", "checksums", "sibling")
HIDDEN = ".hidden-by-acceptance"
# After a retired-binding error the old connection is watched this long, and
# at least once more, so a later answer from the old state is still caught.
RETIRED_WATCH_SECONDS = 10
# Offline Go commands read neither VCS mirrors nor the checksum database cache,
# and Go changes both in place, so the union module cache leaves them out.
UNSHARED_CACHE = (("cache", "vcs"), ("cache", "download", "sumdb"))
# The client lane's online fill uses Go's module proxy and checksum database only; GOVCS stays off.
ONLINE = {"GOPROXY": "https://proxy.golang.org", "GOSUMDB": "sum.golang.org", "GOFLAGS": "-mod=readonly",
          "GOTOOLCHAIN": "local"}
# Each of these would exempt modules from the proxy or the checksum database.
EXEMPTIONS = ("GONOSUMDB", "GOPRIVATE", "GONOPROXY", "GOINSECURE")
FILL_SETTINGS = ("GOPROXY", "GOSUMDB", "GONOSUMDB", "GOPRIVATE", "GONOPROXY", "GOFLAGS", "GOTOOLCHAIN", "GOWORK",
                 "GOVCS")


class Blocked(restart.Blocked):
    """The prepared fixture or environment cannot exercise this scenario."""


# Fixture loading.

def relative_path(name):
    if not isinstance(name, str) or not name:
        return False
    # Fixture paths use forward slashes on every host. Reject both a root
    # without a drive (/api) and a drive without a root (C:api).
    path = PureWindowsPath(name)
    return not path.anchor and ".." not in path.parts and path.as_posix() == name


def error_codes(codes):
    return (isinstance(codes, list) and bool(codes) and len(set(codes)) == len(codes)
            and all(code in CODES and code not in TRANSIENT for code in codes))


def check_query(query, label):
    if (not isinstance(query, dict) or not isinstance(query.get("id"), str) or not query["id"]
            or not relative_path(query.get("file")) or not query["file"].endswith(".go")
            or not isinstance(query.get("anchor"), str) or not isinstance(query.get("token"), str)
            or not query["token"] or query["anchor"].count(query["token"]) != 1
            or not isinstance(query.get("operations"), list) or not query["operations"]
            or len(set(query["operations"])) != len(query["operations"])
            or not set(query["operations"]) <= set(oracle.OPERATIONS)
            or type(query.get("includeDeclaration")) is not bool):
        raise ValueError(f"invalid {label} query")


def under(path, directory):
    return path.startswith(directory + "/")


def load_fixture(path=FIXTURE):
    """Read the frozen fixture and check its internal consistency."""
    fixture = json.loads(path.read_text(encoding="utf-8"))
    if (fixture.get("format") != 1 or fixture.get("corpus") != "etcd"
            or not isinstance(fixture.get("revision"), str) or not REVISION.fullmatch(fixture["revision"])
            or not isinstance(fixture.get("workspaceProfile"), str)
            or type(fixture.get("warmRepeats")) is not int or not 1 <= fixture["warmRepeats"] <= 20):
        raise ValueError("invalid etcd workspace fixture manifest")
    seeds = fixture.get("seeds")
    if not isinstance(seeds, list) or not seeds:
        raise ValueError("the etcd fixture must freeze its seed queries")
    for seed in seeds:
        check_query(seed, "seed")
        into = seed.get("referencesInto", [])
        if (not relative_path(seed.get("definition")) or "definition" not in seed["operations"]
                or not isinstance(into, list) or into and "references" not in seed["operations"]
                or any(not isinstance(item, str) or not item.endswith("/") or not relative_path(item[:-1])
                       for item in into)):
            raise ValueError(f"invalid pinned seed definition: {seed['id']}")
    named = {seed["id"]: seed for seed in seeds}
    if len(named) != len(seeds):
        raise ValueError("the etcd fixture repeats a seed query")
    workspace, lane = fixture.get("workspace"), fixture.get("clientLane")
    if (not isinstance(workspace, dict) or not isinstance(workspace.get("seeds"), list) or not workspace["seeds"]
            or not set(workspace["seeds"]) <= named.keys() or len(set(workspace["seeds"])) != len(workspace["seeds"])
            or type(workspace.get("mainModules")) is not int or workspace["mainModules"] < 2):
        raise ValueError("invalid etcd workspace lane")
    if (not isinstance(lane, dict) or not relative_path(lane.get("root")) or lane["root"] == "."
            or not isinstance(lane.get("seeds"), list) or not lane["seeds"] or not set(lane["seeds"]) <= named.keys()
            or len(set(lane["seeds"])) != len(lane["seeds"])
            or not isinstance(lane.get("queries"), list) or not lane["queries"]
            or len(set(lane["queries"])) != len(lane["queries"])
            or any(not under(named[name]["file"], lane["root"]) for name in lane["seeds"])):
        raise ValueError("invalid nested client lane")
    external = fixture.get("externalReplacement")
    if not isinstance(external, dict):
        raise ValueError("the etcd fixture must freeze its external replacement")
    sentinel, probe, moved = external.get("sentinel"), external.get("probe"), external.get("movedDefinitions")
    if (external.get("goMod") != lane["root"] + "/go.mod" or not isinstance(external.get("module"), str)
            or not isinstance(external.get("before"), str)
            or not external["before"].startswith(external["module"] + " => ")
            or not relative_path(external.get("copy")) or not isinstance(sentinel, dict)
            or not relative_path(sentinel.get("file")) or not sentinel["file"].endswith(".go")
            or not isinstance(sentinel.get("header"), str) or not sentinel["header"].startswith("package ")
            or not sentinel["header"].endswith("\n\n") or not isinstance(sentinel.get("body"), str)
            or not sentinel["body"].endswith("\n") or not isinstance(sentinel.get("sourceEdit"), str)
            or sentinel["sourceEdit"].count("\n") != 1 or not sentinel["sourceEdit"].endswith("\n")):
        raise ValueError("invalid external API replacement")
    check_query(probe, "sentinel probe")
    if (not under(probe["file"], lane["root"]) or probe["id"] in named
            or not isinstance(probe.get("content"), str) or probe["content"].count(probe["anchor"]) != 1
            or not isinstance(moved, dict) or moved.get(probe["id"]) != sentinel["file"]
            or not set(moved) <= set(lane["seeds"]) | {probe["id"]} or not all(map(relative_path, moved.values()))
            or not isinstance(external.get("diagnostic"), str) or not external["diagnostic"]
            or not error_codes(external.get("restoredErrorCodes"))):
        raise ValueError("invalid external API sentinel probe")
    rename = external.get("rename")
    if (not isinstance(rename, dict) or not isinstance(rename.get("symbol"), str) or not rename["symbol"]
            or rename["symbol"] not in sentinel["body"] or not isinstance(rename.get("newName"), str)
            or rename["newName"] in ("", rename["symbol"])):
        raise ValueError("invalid dependency-root rename")
    changes = fixture.get("workspaceChanges")
    if (not isinstance(changes, dict) or set(changes) != set(CHANGES)
            or any(not isinstance(change, dict) for change in changes.values())):
        raise ValueError("the etcd fixture must freeze its workspace changes")
    for key in ("removeUse", "sibling"):
        change = changes[key]
        if not relative_path(change.get("module")) or change.get("before") != f"\t./{change['module']}\n":
            raise ValueError(f"invalid workspace change: {key}")
    remove = changes["removeUse"]
    excluded = remove.get("excludedSeeds")
    if (not isinstance(excluded, list) or not set(excluded) <= set(workspace["seeds"])
            or any(under(named[name]["file"], remove["module"]) != (name in excluded) for name in workspace["seeds"])):
        raise ValueError("the removed workspace module must exclude exactly its own query origins")
    if (not relative_path(changes["unavailable"].get("module")) or changes["checksums"].get("file") != "go.work.sum"
            or not all(error_codes(changes[key].get("errorCodes")) for key in ("unavailable", "checksums", "sibling"))):
        raise ValueError("invalid preregistered workspace refusals")
    return fixture


def check_catalog(fixture):
    """Bind the fixture to the pinned workspace profile, query catalog and committed go.work; return its modules."""
    recipe, modules, _ = profiles.load_recipe({"corpus": fixture["corpus"]}, fixture["workspaceProfile"])
    if (recipe["workspace"] != "committed" or recipe["root"] != "."
            or len(modules) != fixture["workspace"]["mainModules"] or not recipe["indexTests"] or recipe["cgo"]
            or recipe["moduleMode"] != "readonly"):
        raise ValueError("the etcd fixture must name the committed readonly workspace profile")
    catalog = {query["id"]: query for query in profiles.corpus_queries(fixture["corpus"])}
    lane = fixture["clientLane"]
    if lane["root"] not in modules or any(catalog.get(name, {}).get("module") != lane["root"]
                                          for name in lane["queries"]):
        raise ValueError("the client lane must select catalog queries of its own nested module")
    local = {seed["id"] for seed in fixture["seeds"]} | {fixture["externalReplacement"]["probe"]["id"]}
    if local & catalog.keys():
        raise ValueError("a driver seed shadows a campaign query")
    changes = fixture["workspaceChanges"]
    if any(changes[key]["module"] not in modules or changes[key]["module"] in (".", lane["root"])
           for key in ("removeUse", "unavailable", "sibling")):
        raise ValueError("workspace changes must name committed modules outside the root and the client lane")
    if fixture["externalReplacement"]["copy"] != changes["removeUse"]["module"]:
        raise ValueError("the external copy and the removed use entry must name the same API module")
    return list(modules)


def query_spec(item):
    """The fields navigation helpers read; scope follows the file name, as in the campaign catalog."""
    spec = {key: item[key] for key in ("id", "file", "anchor", "token", "operations", "includeDeclaration")}
    spec["scope"] = "test" if item["file"].endswith("_test.go") else "workspace"
    return spec


def pinned(fixture, names, identity=None, moved=None):
    """Pinned definition files of seeds, with moved entries resolving into another root identity."""
    definitions = {seed["id"]: seed["definition"] for seed in fixture["seeds"]}
    result = {name: ["checkout", definitions[name]] for name in names}
    result.update({name: [identity, path] for name, path in (moved or {}).items()})
    return result


def without_module(patterns, module):
    """Package patterns that stay inside the workspace once module leaves its use list."""
    return [pattern for pattern in patterns if pattern != f"./{module}/..." and not pattern.startswith(f"./{module}/")]


# Pure verdicts and reducers.

def pick(answers, names):
    return {name: answers.get(name) for name in names}


def references_into(answers, query, prefixes):
    """Return the prefixes no checkout reference of query falls under."""
    paths = [span[1] for span in answers.get(query, {}).get("references", ()) if span[0] == "checkout"]
    return [prefix for prefix in prefixes if not any(path.startswith(prefix) for path in paths)]


def shifted(answers, identity, path, lines=1):
    """The answers after lines are inserted above every declaration in one file of one root."""
    return {query: {operation: [[root, name, line + lines * (root == identity and name == path), column,
                                 end + lines * (root == identity and name == path), end_column]
                                for root, name, line, column, end, end_column in spans]
                    for operation, spans in operations.items()}
            for query, operations in answers.items()}


def failure_code(error):
    """Return the typed refusal code of an RPC, indexed-tool or exited-frontend failure, or None."""
    if isinstance(error, scale.RPCError):
        return error.failure
    text = str(error)
    prefix = "indexed query failed: "
    if text.startswith(prefix):
        return text.removeprefix(prefix)
    if any(marker in text for marker in GENERATION_RACES):
        return "not_ready"
    if isinstance(error, (EOFError, RuntimeError)):
        # A refused frontend may exit before replying and report its code on stderr.
        match = CODE.search(text)
        return match.group(1) if match else None
    return None


def retired_verdict(outcomes):
    """Judge every reply of an existing connection after a configuration change.

    The connection may wait while not ready, follow the new state, or end with
    a retired-binding error. After such an error every later reply must be
    another retired-binding error or the current answer, and there must be at
    least one later reply. An answer from the previous configuration fails.
    """
    if not outcomes:
        return "FAIL", "the existing connection was not asked"
    retired_at = None
    for index, outcome in enumerate(outcomes):
        kind, code = outcome.get("kind"), outcome.get("code")
        if kind == "ok":
            if outcome.get("matches") is not True:
                return "FAIL", "the existing connection answered from a previous configuration"
            if outcome.get("late"):
                return "FAIL", "the existing connection followed the change only after the deadline"
        elif kind == "invalid":
            return "FAIL", ("the existing connection returned an answer outside the current configuration: "
                            f"{outcome.get('message')}")
        elif code in freshness.RETIRED:
            retired_at = index if retired_at is None else retired_at
        elif code is None:
            return "FAIL", f"the existing connection failed without a typed code: {outcome.get('message')}"
        elif retired_at is not None:
            return "FAIL", f"the existing connection reported {code!r} after a retired-binding error"
        elif code not in ("not_ready", "timeout"):
            return "FAIL", f"the existing connection ended with {code!r}, not a retired-binding error"
    if outcomes[-1].get("kind") == "ok":
        return "PASS", None
    if retired_at is None:
        return "FAIL", "the existing connection was still not ready at the deadline"
    if retired_at == len(outcomes) - 1:
        return "FAIL", "the existing connection was asked only once after a retired-binding error"
    return "PASS", None


def existing_connection(probe, deadline, watch=RETIRED_WATCH_SECONDS):
    """Probe an existing connection after a change and return every outcome.

    It waits while the connection is not ready and stops at the first answer,
    which is late when the connection was still waiting at the deadline.
    After the first retired-binding error it keeps asking until the deadline,
    cut to watch seconds, and at least once more.
    """
    outcomes, retired = [], False
    while True:
        outcome = probe()
        outcomes.append(outcome)
        if outcome["kind"] != "error":
            if not retired and time.monotonic() >= deadline:
                outcome["late"] = True
            return outcomes
        code = outcome["code"]
        if code in freshness.RETIRED:
            if not retired:
                retired, deadline = True, min(deadline, time.monotonic() + watch)
            elif time.monotonic() >= deadline:
                return outcomes
        elif retired or code not in ("not_ready", "timeout") or time.monotonic() >= deadline:
            return outcomes
        time.sleep(.2)


def in_time(deadline, label):
    """Fail a success that arrived only after its deadline."""
    if time.monotonic() >= deadline:
        raise navigation.CandidateFailure(f"{label} succeeded only after its deadline")


def rename_verdict(outcome, unchanged):
    """A rename of a symbol declared in a read-only dependency root must be refused by goplsd and write nothing."""
    if not unchanged:
        return "FAIL", "the refused dependency rename changed a file"
    if overlays.permission_refused(outcome):
        return "PASS", None
    if outcome.get("source") == "proposal" and not (outcome.get("text") or "").strip():
        # An empty proposal edits nothing, but it is not the documented refusal either.
        return "FAIL", "a rename inside the external dependency root returned an empty proposal, not permission_denied"
    return "FAIL", f"a rename inside the external dependency root was not refused: {outcome}"


def refusal_verdict(row, codes):
    if row.get("code") in codes:
        return "PASS", None
    if row.get("code") is None and row.get("answered"):
        return "FAIL", "the product answered a state that must be refused"
    return "FAIL", f"the product refused with {row.get('code')!r}, not {', '.join(codes)}"


@contextmanager
def product_phase(result):
    """Treat an unexplained error after the oracle preflight as a candidate failure.

    The phase mark stays set afterward, so a checkout guard that trips on
    exit is attributed to the product, not to the oracles.
    """
    result["phase"] = "product"
    try:
        yield
    except (restart.Blocked, navigation.CandidateFailure):
        raise
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        raise navigation.CandidateFailure(f"{type(error).__name__}: {error}") from error


def evidence_failure(error, result):
    """A guarded checkout changed: FAIL once the product ran, BLOCKED while preflight or the oracles ran."""
    if result.get("phase") == "product":
        return navigation.CandidateFailure(str(error))
    return Blocked(f"preflight or an oracle changed a guarded checkout: {error}")


def unexpected_status(result):
    """The status of an error no handler expected: BLOCKED before the product phase, FAIL after."""
    return "FAIL" if result.get("phase") == "product" else "BLOCKED"


def combine(statuses):
    statuses = list(statuses)
    if "FAIL" in statuses:
        return "FAIL"
    return "PASS" if statuses and all(status == "PASS" for status in statuses) else "BLOCKED"


def unaffected_verdict(checks):
    """Sessions on the prepared checkout must keep answering while other checkouts change."""
    if any(row.get("status") != "PASS" for row in checks):
        return "FAIL", "an unaffected session followed another session's change"
    if not any(row.get("mutation") for row in checks):
        return "BLOCKED", "no unaffected session was queried while a mutation was on disk"
    return "PASS", None


def criteria(verdicts):
    """Map every acceptance criterion to its evidence; a criterion without passing evidence is BLOCKED."""
    rows = {}
    for name, evidence in CRITERIA.items():
        statuses = [(verdicts.get(item) or {}).get("status") for item in evidence]
        reasons = [f"{item}: {(verdicts.get(item) or {}).get('reason') or 'no evidence'}"
                   for item, status in zip(evidence, statuses) if status != "PASS"]
        rows[name] = {"status": combine(statuses), "evidence": list(evidence), "reason": "; ".join(reasons) or None}
    return rows


def metric(value):
    return type(value) in (int, float) and value >= 0 and value == value and value != float("inf")


def performance_verdict(budget, observed, candidate, started, partial=None):
    """Compare recorded metrics with a budget frozen for this candidate before the run started.

    A missing, malformed or late budget, or an unrecorded limited metric, blocks the verdict.
    A measured breach fails even when other metrics are missing. partial holds the worst
    value measured so far of an incomplete metric: it can prove a breach, never a PASS.
    """
    if budget is None:
        return {"status": "BLOCKED", "reason": "no frozen etcd performance budget was supplied", "observed": observed}
    limits = budget.get("limits") if isinstance(budget, dict) else None
    if (not isinstance(limits, dict) or budget.get("format") != 1 or budget.get("candidateSHA256") != candidate
            or not limits or any(key not in BUDGET_METRICS or not metric(value) for key, value in limits.items())):
        return {"status": "BLOCKED", "reason": "the budget is invalid or frozen for another candidate",
                "observed": observed}
    try:
        frozen = acceptance_verdict.parse_timestamp(budget.get("frozenAt"))
        begun = acceptance_verdict.parse_timestamp(started)
    except (TypeError, ValueError):
        return {"status": "BLOCKED", "reason": "the budget or the run lacks a time-zone-qualified time",
                "observed": observed}
    if frozen >= begun:
        return {"status": "BLOCKED", "reason": "the budget was not frozen before this run started", "observed": observed}
    missing = [key for key in limits if not metric(observed.get(key))]
    worst = {key: (partial or {}).get(key) if key in missing else observed[key] for key in limits}
    exceeded = [key for key, value in limits.items() if metric(worst[key]) and worst[key] > value]
    if missing and not exceeded:
        return {"status": "BLOCKED", "reason": "unrecorded budget metrics: " + ", ".join(missing), "observed": observed}
    return {"status": "FAIL" if exceeded else "PASS", "observed": observed, "limits": limits,
            "reason": "exceeded: " + ", ".join(exceeded) if exceeded else None}


def frozen_budget(values, candidate, baseline, frozen_at, rule=CALIBRATION_RULE):
    """The budget performance_verdict reads, with every limit frozen from the oracle's values by rule.

    Limits are whole milliseconds or bytes, rounded up. A value the
    calibration did not measure blocks the budget instead of leaving a limit out.
    """
    missing = [key for key in BUDGET_METRICS if not metric(values.get(key))]
    if missing:
        raise Blocked("the calibration did not measure " + ", ".join(missing))
    oracle_values = {key: values[key] for key in BUDGET_METRICS}
    return {"format": 1, "frozenAt": frozen_at, "candidateSHA256": candidate, "baselineSHA256": baseline,
            "rule": dict(rule), "oracle": oracle_values,
            "limits": {key: math.ceil(value * rule[FACTORS[key]]) for key, value in oracle_values.items()}}


def steady_memory(record):
    """Median whole-tree memory sampled during the warm rounds; None when the series is clipped or empty."""
    kind = record.get("memoryKind")
    if not kind or record.get("resourceSampleLimitReached"):
        return None
    warm = [row for row in record.get("operations", ()) if row.get("round", 0) > 0 and row.get("status") == "returned"]
    if not warm:
        return None
    start = min(row["startMs"] for row in warm)
    end = max(row["startMs"] + row["elapsedMs"] for row in warm)
    values = [row[kind] for row in record.get("ownedProcessSamples", ())
              if row.get(kind) is not None and start <= row["startMs"] <= end]
    return statistics.median(values) if values else None


def observed_metrics(scenarios, lifetimes, recovery):
    """The budgeted values of one run; an unmeasured value stays None and blocks its budget."""
    root = scenarios.get("root-workspace") or {}
    clean = root.get("metrics", {}) if root.get("status") == "PASS" else {}
    peaks = [life.get("peakSampledMemoryBytes") for life in lifetimes.values()]
    observed = {key: clean.get(key) for key in ("firstCorrectAnswerMs", "warmDefinitionP95Ms", "warmReferencesP95Ms",
                                                "steadySampledMemoryBytes")}
    observed["peakSampledMemoryBytes"] = max(peaks) if peaks and all(map(metric, peaks)) else None
    observed["recoveryMs"] = max(recovery[key] for key in RECOVERIES) if set(RECOVERIES) <= recovery.keys() else None
    return observed


def partial_metrics(lifetimes, recovery):
    """The worst measured value of each metric that needs several measurements, even when some are missing."""
    measured = {"peakSampledMemoryBytes": [life.get("peakSampledMemoryBytes") for life in lifetimes.values()],
                "recoveryMs": list(recovery.values())}
    return {key: max(filter(metric, values), default=None) for key, values in measured.items()}


# Disposable checkouts and SDK checks.

def replace_once(path, before, after):
    """Apply one frozen byte replacement and return the original bytes."""
    original = path.read_bytes()
    old, new = before.encode(), after.encode()
    if not old or old == new or original.count(old) != 1:
        raise Blocked(f"the frozen mutation does not occur exactly once in {path.name}")
    path.write_bytes(original.replace(old, new))
    return original


def git_environment():
    return dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


def registered_worktrees(repository, parent, env):
    """List the worktrees of repository that are registered under parent."""
    parent = parent.resolve()
    listed = scale.git(repository, "worktree", "list", "--porcelain", "-z", env=env)
    roots = [field.removeprefix("worktree ") for field in listed.split("\0") if field.startswith("worktree ")]
    # Git prints forward slashes on Windows too, so compare paths rather than text.
    return [root for root in roots if Path(root) != parent and Path(root).is_relative_to(parent)]


@contextmanager
def worktrees(repository, revision, parent, names, env, problems):
    """Add detached linked worktrees outside the prepared checkout and always remove them again.

    Cleanup problems are appended to problems instead of replacing the run's
    own outcome. Worktree entries left in the prepared repository would
    outlive the run, so a leftover directory and its entry are removed.
    """
    parent.mkdir(parents=True)
    added = {}
    try:
        for name in names:
            root = parent / name
            scale.git(repository, "worktree", "add", "--quiet", "--detach", str(root), revision, env=env)
            added[name] = root.resolve(strict=True)
        yield added
    finally:
        for name, root in reversed(list(added.items())):
            try:
                scale.git(repository, "worktree", "remove", "--force", str(root), env=env)
            except (OSError, subprocess.SubprocessError) as error:
                problems.append(f"git worktree remove {name} failed: {error}")
        for name in names:
            if (parent / name).exists():
                try:
                    shutil.rmtree(parent / name)
                except OSError as error:
                    problems.append(f"could not delete worktree {name}: {error.strerror or error}")
        # A failed or partial command can leave an entry without a directory, locked when add was interrupted.
        # git worktree prune would also drop entries of worktrees this run does not own.
        try:
            for root in registered_worktrees(repository, parent, env):
                scale.git(repository, "worktree", "remove", "--force", "--force", root, env=env)
            stale = registered_worktrees(repository, parent, env)
        except (OSError, subprocess.SubprocessError) as error:
            problems.append(f"could not remove the remaining worktree entries: {error}")
        else:
            if stale:
                problems.append(f"{len(stale)} worktree entries remain after the cleanup")


def external_copy(repository, fixture, destination):
    """Copy the API module outside every worktree and add the distinctive exported sentinel."""
    external = fixture["externalReplacement"]
    shutil.copytree(repository / external["copy"], destination, symlinks=True)
    sentinel = destination / external["sentinel"]["file"]
    if sentinel.exists() or not sentinel.parent.is_dir():
        raise Blocked("the external API copy cannot take the sentinel file")
    sentinel.write_text(external["sentinel"]["header"] + external["sentinel"]["body"], encoding="utf-8")
    return destination.resolve(strict=True)


def retarget(checkout, fixture, destination):
    """Point the nested lane's API replacement at the external copy and add the probe; return both restorers."""
    external = fixture["externalReplacement"]
    go_mod, probe = checkout / external["goMod"], checkout / external["probe"]["file"]
    if probe.exists() or probe.is_symlink():
        raise Blocked("the sentinel probe already exists in the disposable checkout")
    original = replace_once(go_mod, external["before"], f"{external['module']} => {destination}")
    probe.write_text(external["probe"]["content"], encoding="utf-8")

    def restore_replacement():
        go_mod.write_bytes(original)

    def restore_probe():
        probe.unlink(missing_ok=True)

    return restore_replacement, restore_probe


def sentinel_edit(destination, fixture):
    """Insert one line above the external sentinel; return the file and its original bytes."""
    sentinel = fixture["externalReplacement"]["sentinel"]
    path = destination / sentinel["file"]
    original = path.read_bytes()
    path.write_text(sentinel["header"] + sentinel["sourceEdit"] + sentinel["body"], encoding="utf-8")
    return path, original


def break_workspace(checkout, key, change):
    """Hide one committed module or empty go.work.sum; return the repair."""
    if key == "unavailable":
        module = checkout / change["module"]
        hidden = module.with_name(module.name + HIDDEN)
        module.rename(hidden)

        def repair():
            hidden.rename(module)
    else:
        sums = checkout / change["file"]
        if not sums.is_file():
            raise Blocked("the checkout has no go.work.sum to remove entries from")
        original = sums.read_bytes()
        sums.write_bytes(b"")

        def repair():
            sums.write_bytes(original)
    return repair


def sibling_use(checkout, sibling, module):
    """The go.work use line that selects the sibling worktree's module from checkout."""
    return "\t" + Path(os.path.relpath(sibling / module, checkout)).as_posix() + "\n"


def go_status(go, cwd, env, arguments, timeout):
    """Run one SDK command; record its status and a bounded diagnostic excerpt."""
    completed = subprocess.run([str(go), *arguments], cwd=cwd, env=env, capture_output=True, text=True,
                               timeout=timeout, check=False)
    return {"arguments": arguments[:2], "exitCode": completed.returncode,
            "stderrSHA256": hashlib.sha256(completed.stderr.encode()).hexdigest(),
            "stderrHead": completed.stderr.strip().splitlines()[:4]}


def listed_main_modules(go, cwd, env, timeout):
    rows = oracle_test_scope.go_json(go, ["list", "-m", "-json"], cwd, env, timeout, "workspace modules")
    return sorted(str(Path(row["Dir"]).resolve()) for row in rows if row.get("Main"))


def checksum_overlay(directory, sums):
    """An overlay that pins go.work.sum to its current bytes, as the product's guard does.

    Go may update go.work.sum even in readonly module mode; with the overlay
    a missing entry fails instead of being written into the checkout.
    """
    directory.mkdir(parents=True, exist_ok=True)
    copy = directory / "go.work.sum"
    copy.write_bytes(sums.read_bytes() if sums.exists() else b"")
    overlay = directory / "overlay.json"
    scale.dump(overlay, {"Replace": {str(sums): str(copy)}})
    return overlay


def whole_modules(modules):
    """Package patterns that cover every package of the named main modules."""
    return ["./..." if module == "." else f"./{module}/..." for module in modules]


def input_steps(patterns, tags, overlay=None):
    """The module-input commands: the whole module graph, then whole modules with their tests."""
    pin = [f"-overlay={overlay}"] if overlay else []
    # go_status reads the exit code. With -e the package list can succeed
    # even when an import used only by a test is missing.
    return (("go list -m all", ["list", "-m", "-json", "-e=false", "-mod=readonly", *pin, "all"]),
            ("whole-module load", ["list", "-deps", "-test", "-e=false", "-pgo=off", "-json=ImportPath", *pin,
                                   "-tags=" + ",".join(tags), *patterns]))


def module_inputs(go, root, env, patterns, tags, timeout, label, overlay=None):
    """Resolve the module graph and load whole modules offline before any oracle reads the state.

    The broker resolves local replacements across the whole module graph, and
    a missing module or checksum must block the scenario here instead of
    surfacing as a product refusal. With overlay, go.work.sum stays pinned.
    """
    observed = []
    for name, arguments in input_steps(patterns, tags, overlay):
        row = dict(go_status(go, root, env, arguments, timeout), step=name)
        observed.append(row)
        if row["exitCode"]:
            raise Blocked(f"{name} failed offline in the {label} state: {' '.join(row['stderrHead'][:2])}")
    return observed


def native_preflight(go, checkout, modules, env, tags, timeout, label):
    """Run goplsd's whole-module native preflight offline; a hybrid attach needs it to pass for every module root."""
    observed = profiles.prepare_native_inputs(go, checkout, modules, env, env, tags, timeout)
    if observed["status"] != "PASS":
        raise Blocked(f"the native whole-module preflight fails in the {label} state: {observed['reason']}")
    return observed


# The union module cache and the client lane's online fill.

def linkable(relative):
    """Whether the union may hard-link this module cache file.

    Go never writes an extracted module file or a downloaded zip in place:
    it extracts a module once and saves a zip under a temporary name that it
    renames. In cache/download it edits each version list in place, rewrites
    a missing or damaged zip hash in place and opens lock files for writing.
    Those files are small, so every file there except the zip is copied.
    """
    parts = relative.parts
    return parts[0] != "cache" or (parts[:2] == ("cache", "download") and relative.suffix == ".zip")


def union_module_cache(prepared, target):
    """Build a module cache at the new directory target over the prepared one without changing it.

    Extracted module files and zips are hard-linked where the file system
    allows it and copied otherwise. The download metadata next to the zips
    is always copied, so a Go command that rewrites it in place changes only
    the union. A symbolic link or an interrupted download is BLOCKED.
    """
    target.mkdir()
    counts = {"linked": 0, "copied": 0, "metadata": 0}
    for directory, names, entries in os.walk(prepared):
        base = Path(directory)
        relative = base.relative_to(prepared)
        names[:] = [name for name in names if (relative / name).parts not in UNSHARED_CACHE]
        for name in (*names, *entries):
            if (base / name).is_symlink() or restart.interrupted_cache_entry(relative / name):
                raise Blocked(f"the prepared module cache holds a linked or interrupted entry: "
                              f"{(relative / name).as_posix()}")
        for name in names:
            (target / relative / name).mkdir()
        for name in entries:
            source, destination = base / name, target / relative / name
            if not linkable(relative / name):
                shutil.copy2(source, destination)
                counts["metadata"] += 1
                continue
            try:
                os.link(source, destination)
                counts["linked"] += 1
            except OSError:
                shutil.copy2(source, destination)
                counts["copied"] += 1
    return counts


def remove_union(union):
    """Delete the union module cache, giving only its directories owner write permission first.

    Go leaves extracted modules read-only, and unlinking needs a writable
    directory. A file may be a hard link into the prepared cache, whose mode
    it shares, so no file mode changes.
    """
    if not union.exists():
        return
    for directory, _, _ in os.walk(union):
        base = Path(directory)
        base.chmod(base.stat().st_mode | stat.S_IWUSR)
    shutil.rmtree(union)


def cache_files(cache):
    """Map each file below a module cache to its size, mode, identity and times, without following links.

    The change time is last and moves with every write, also when the
    modification time is set back. The link count is left out: the union
    adds links to prepared files.
    """
    files = {}
    for directory, _, entries in os.walk(cache):
        for name in entries:
            path = Path(directory) / name
            info = path.lstat()
            files[path.relative_to(cache).as_posix()] = (info.st_size, info.st_mode, info.st_ino, info.st_mtime_ns,
                                                           info.st_ctime_ns)
    return files


def changed_files(before, after, relinked=False):
    """The paths added, removed or changed between two cache_files maps.

    Adding or removing a hard link moves the change time too, so relinked leaves it out.
    """
    end = -1 if relinked else None
    return sorted(relative for relative in before.keys() | after.keys()
                  if before.get(relative, ())[:end] != after.get(relative, ())[:end])


def cache_inventory(cache, files=None):
    """Digest every file's path and size, and the bytes of each module's go.mod, info and zip hash record."""
    files = cache_files(cache) if files is None else files
    rows, total = [], 0
    for relative, (size, *_) in sorted(files.items()):
        content = scale.digest(cache / relative) if relative.endswith((".mod", ".info", ".ziphash")) else ""
        rows.append(f"{relative}\t{size}\t{content}\n")
        total += size
    return {"files": len(rows), "bytes": total, "sha256": hashlib.sha256("".join(rows).encode()).hexdigest()}


@contextmanager
def module_cache(prepared, union, record):
    """Yield a union over the prepared module cache; on exit delete it and require the prepared cache unchanged.

    Every prepared file must keep its path, size, mode, identity and
    modification time, its change time while the union is in use, and its
    download metadata its bytes. A change is a guard error: BLOCKED before
    the product phase, FAIL after it.
    """
    before, changed = cache_files(prepared), []
    record["prepared"] = {"before": cache_inventory(prepared, before)}
    try:
        record["union"] = union_module_cache(prepared, union)
        linked = cache_files(prepared)
        try:
            yield union
        finally:
            changed = changed_files(linked, cache_files(prepared))
    finally:
        try:
            remove_union(union)
        except OSError as error:
            record.setdefault("cleanup", []).append(f"could not delete the union module cache: "
                                                    f"{error.strerror or error}")
        after = cache_files(prepared)
        record["prepared"]["after"] = cache_inventory(prepared, after)
        changed = changed or changed_files(before, after, relinked=True)
        if changed or record["prepared"]["after"] != record["prepared"]["before"]:
            raise guard.EvidenceError(f"the prepared module cache changed: {changed[:5]}")


def unescape_module(text):
    """Undo the module cache's case encoding, where !x stands for X."""
    return re.sub(r"!([a-z])", lambda match: match.group(1).upper(), text)


def added_modules(added):
    """Return path@version with the sizes of the go.mod and zip files the fill downloaded."""
    modules = {}
    for relative, size in sorted(added.items()):
        prefix, separator, name = relative.partition("/@v/")
        stem, _, extension = name.rpartition(".")
        if (separator and prefix.startswith("cache/download/") and not prefix.startswith("cache/download/sumdb/")
                and extension in ("mod", "zip")):
            module = unescape_module(prefix.removeprefix("cache/download/")) + "@" + unescape_module(stem)
            modules.setdefault(module, {})[extension] = size
    return modules


def online_environment(env):
    """The offline campaign environment switched to Go's module proxy and checksum database, in GOWORK=off mode.

    GOVCS stays off and no setting exempts a module, so every download comes
    from the proxy and is checked against go.sum or the checksum database.
    """
    online = {key: value for key, value in env.items() if key not in EXEMPTIONS}
    online.update(ONLINE, GOWORK="off")
    return online


def fill_client_lane(go, root, env, prepared, tags, timeout, record):
    """Download what the client lane's offline gate reads into the union module cache, online.

    env is the offline campaign environment over the union. In the GOWORK=off
    lane MVS selects the client module's own versions, which the committed
    workspace profile does not hold. The fill runs the gate's commands in the
    lane through the proxy, so it downloads exactly what the gate needs, and
    readonly module mode never writes go.mod or go.sum. Only the union is
    written; a change to the prepared cache is BLOCKED. record receives the
    settings and each command as it runs, so a failed fill names its command.
    """
    union = Path(env["GOMODCACHE"])
    online = online_environment(env)
    before, cached = cache_files(prepared), cache_files(union)
    record.update(online=True, commands=[])
    try:
        settings = subprocess.run([str(go), "env", "-json", *FILL_SETTINGS], cwd=root, env=online,
                                  capture_output=True, text=True, timeout=timeout, check=False)
        if settings.returncode:
            raise Blocked(f"the online client-lane fill cannot read its Go settings: {settings.stderr.strip()[-300:]}")
        record["environment"] = json.loads(settings.stdout)
        for name, arguments in input_steps(["./..."], tags):
            row = dict(go_status(go, root, online, arguments, timeout), step=name,
                       command="go " + shlex.join(arguments))
            record["commands"].append(row)
            if row["exitCode"]:
                raise Blocked(f"the online client-lane fill failed: {name}: {' '.join(row['stderrHead'][:2])}")
    finally:
        # Checked after a failed download too, since the prepared cache is what would have changed.
        changed = changed_files(before, cache_files(prepared))
        if changed:
            raise Blocked(f"the online client-lane fill changed the prepared module cache: {changed[0]}")
    added = {relative: row[0] for relative, row in cache_files(union).items() if relative not in cached}
    record.update(added={"modules": added_modules(added), "files": len(added), "bytes": sum(added.values())},
                  inventory=cache_inventory(union))
    return record


# Trees and the independent oracle.

def build_tree(args, base, fixed, env, work, label, checkout, lane, gowork, patterns, filters, modules, queries,
               extra_roots=None):
    """Select one offline profile over a checkout, check its query origins and its main modules."""
    root = checkout if lane == "." else checkout / lane
    environment = dict(env, GOWORK=str(gowork) if gowork else "off", GOCACHE=str(work / f"{label}-build"))
    scope = oracle_test_scope.Scope({"checkout": checkout, **(extra_roots or {})}, fixed)
    packages = oracle_test_scope.graph(args.go, root, dict(environment, GOCACHE=str(work / f"{label}-scope")),
                                       patterns, base["tags"], args.timeout, tests=base["indexTests"])
    files = scope.selected_sources(packages, base["indexTests"])
    outside = [query["id"] for query in queries if scope.identify(checkout / query["file"]) not in files]
    if outside:
        raise Blocked(f"the {label} selection omits query sources: {', '.join(outside)}")
    main = profiles.main_modules(args.go, root, checkout, environment, modules, args.timeout)
    spec = {key: base[key] for key in ("target", "cgo", "tags", "indexTests")}
    return SimpleNamespace(label=label, checkout=checkout, root=root, env=environment, scope=scope, files=files,
                           queries=queries, filters=filters, spec=spec, mainModules=main, packages=len(packages))


@contextmanager
def private_gopls(args, tree, trace, env=None):
    """Start an independent private gopls over the tree's profile; yield a function that answers its queries.

    The process tree belongs to trace, so its memory is sampled like the candidate's.
    """
    settings = {"buildFlags": ["-tags=" + ",".join(tree.spec["tags"])], "directoryFilters": tree.filters}
    with scale.lsp(args, tree.env if env is None else env, tree.root, "independent", None, trace.tree,
                   profile_env={}) as peer:
        trace.call("initialize", peer.initialize, tree.root, options=settings)
        yield lambda: {query["id"]: navigation.query(peer, tree.checkout, query, tree.scope, tree.files, trace)
                       for query in tree.queries}


def native_answers(args, tree):
    """Answer the tree's queries through an independent private gopls over the same profile."""
    with runtime.Trace() as trace:
        with guard.read_only_checkout(tree.checkout), private_gopls(args, tree, trace) as answer:
            answers = answer()
    return answers, trace.record()


# The verbose progress title of gopls for the diagnosis of a didOpen.
OPENED_DIAGNOSIS = "diagnosing opened files"


def oracle_timing(args, tree, env, expected, repeats=0, since=None):
    """Time a new private gopls over the tree as the candidate's attach is timed.

    The trace starts just before the process, so its first correct answer
    counts from process start. elapsedMs runs from since, by default the
    trace start, to the first complete answer set, as the candidate's
    recovery does. The answers must equal the preflight oracle's; the warm
    rounds repeat them.
    """
    with runtime.Trace() as trace:
        since = time.monotonic() if since is None else since
        with private_gopls(args, tree, trace, env) as answer:
            answers = answer()
            elapsed = (time.monotonic() - since) * 1000
            if answers != expected:
                raise Blocked(f"the timed {tree.label} oracle differs from its preflight answers")
            navigation.repeat_navigation(repeats, trace, answers, answer)
    return {"elapsedMs": elapsed, "runtime": trace.record()}


def diagnostics_timing(args, tree, env, relative):
    """Time a new private gopls over the tree until it has diagnosed the whole workspace and one opened file.

    This is the oracle of the candidate's go_diagnostics of the same file in
    the same state, which computes the diagnostics of every workspace package
    and then those of the file. initialize returns once the initial workspace
    diagnosis has ended. The opened file's own diagnosis is then awaited by
    its verbose progress: the run ends when that diagnosis and every one
    begun after it have ended, and only a publication of the file after it
    began counts; the last one must carry no error. The whole process tree is
    sampled from process start.
    """
    path = tree.checkout / relative
    uri = path.as_uri()
    settings = {"buildFlags": ["-tags=" + ",".join(tree.spec["tags"])], "directoryFilters": tree.filters}
    with runtime.Trace() as trace:
        started = time.monotonic()
        with scale.lsp(args, env, tree.root, "independent", None, trace.tree, profile_env={}) as peer:
            trace.call("initialize", peer.initialize, tree.root, options=settings)
            peer.send(method="textDocument/didOpen", params={"textDocument": {
                "uri": uri, "languageId": "go", "version": 1, "text": path.read_text(encoding="utf-8")}})
            deadline, opened, active, published = started + args.timeout, None, set(), None
            while opened is None or active or published is None:
                message = peer.receive(deadline)
                method, parameters = message.get("method"), message.get("params") or {}
                if method == "$/progress":
                    token, value = parameters.get("token"), parameters.get("value") or {}
                    if value.get("kind") == "begin" and str(value.get("title", "")).startswith("diagnosing"):
                        if opened is None and value.get("title") == OPENED_DIAGNOSIS:
                            opened = token
                        if opened is not None:
                            active.add(token)
                    elif value.get("kind") == "end":
                        active.discard(token)
                if method == "textDocument/publishDiagnostics" and parameters.get("uri") == uri and opened is not None:
                    published = parameters.get("diagnostics") or []
                peer.observe(message)
        elapsed = (time.monotonic() - started) * 1000
    if any(item.get("severity") == 1 for item in published):
        raise Blocked(f"the private gopls reports an error in {relative} of the timed {tree.label} state")
    return {"elapsedMs": elapsed, "runtime": trace.record()}


def native_check(args, tree, relative):
    """Private gopls diagnostics of one file at error severity."""
    checked = subprocess.run([str(args.backend), "check", "-severity=error", str(tree.checkout / relative)],
                             cwd=tree.root, env=tree.env, capture_output=True, text=True, timeout=args.timeout,
                             check=False)
    return {"file": relative, "exitCode": checked.returncode,
            "stdoutSHA256": hashlib.sha256(checked.stdout.encode()).hexdigest(),
            "stdoutLines": len(checked.stdout.splitlines())}, checked.stdout, checked.stderr


def diagnostics_text(result):
    return "".join(item.get("text", "") for item in (result or {}).get("content") or [] if isinstance(item, dict))


# The product.

class Product:
    """One daemon lifetime: owned clients, retry policy and coverage accounting."""

    def __init__(self, args, directory, env, daemon, ledger):
        self.args, self.directory, self.env, self.daemon, self.ledger = args, directory, env, daemon, ledger
        self.scenario = None

    def count(self, kind, value=1):
        row = self.ledger.setdefault(self.scenario or "setup", {"accepted": 0, "refused": 0, "fallback": 0})
        row[kind] += value

    @contextmanager
    def client(self, root, profile, trace=None):
        command = [self.args.broker, "mcp", "--root", root, "--runtime-dir", self.directory, "--indexed",
                   "--profile", profile]
        with scale.process(command, self.env, root, f"etcd-indexed-{profile}", None) as proc:
            peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), self.args.timeout, lsp=False)
            if trace is None:
                peer.initialize(root)
            else:
                trace.call("initialize", peer.initialize, root)
            yield peer

    def attach(self, stack, root, profile, deadline, trace=None):
        """Enter a kept client on stack; a transient refusal such as the initialization timeout is retried.

        docs/runtime.md: retry initialize through a new goplsd mcp process
        while the daemon keeps the build, never on the refused session.
        """
        retries = []
        while True:
            try:
                peer = stack.enter_context(self.client(root, profile, trace))
                in_time(deadline, f"the {profile} attach at {Path(root).name}")
                return peer, retries
            except (scale.RPCError, ValueError, RuntimeError, EOFError) as error:
                code = failure_code(error)
                if isinstance(error, navigation.CandidateFailure) or code not in TRANSIENT:
                    raise
                retries.append(code)
            if time.monotonic() >= deadline:
                raise navigation.CandidateFailure(f"the {profile} attach at {Path(root).name} did not become ready: "
                                                  f"{retries[-5:]}")
            time.sleep(.2)

    def read(self, peer, tree, trace, queries=None):
        queries = tree.queries if queries is None else queries
        answers, context = navigation.mcp_answers(peer, tree.spec, "indexed", tree.scope, tree.files, tree.checkout,
                                                  queries, trace)
        self.count("accepted", sum(len(query["operations"]) for query in queries))
        return answers, context

    @staticmethod
    def check_scope(context, tree):
        reported = context["scope"].get("mainModules")
        if reported != len(tree.mainModules):
            raise navigation.CandidateFailure(f"{tree.label} reports {reported} main modules, "
                                              f"not {len(tree.mainModules)}")

    @staticmethod
    def retrying(attempt, deadline, label, trace=None):
        """Repeat attempt while it fails transiently; return its value and the codes that were retried.

        With a trace, the timing rows of a refused attempt are dropped, so the
        first round keeps one returned timing per operation and the first
        correct answer still counts from the start of the trace.
        """
        retries = []
        while True:
            mark = len(trace.operations) if trace is not None else 0
            try:
                value = attempt()
                in_time(deadline, label)
                return value, retries
            except (scale.RPCError, ValueError, RuntimeError, EOFError) as error:
                if isinstance(error, navigation.CandidateFailure) or failure_code(error) not in TRANSIENT:
                    raise
                retries.append(failure_code(error))
                if trace is not None:
                    del trace.operations[mark:]
            if time.monotonic() >= deadline:
                raise navigation.CandidateFailure(f"{label} did not become ready: {retries[-5:]}")
            time.sleep(.2)

    def measure(self, tree, profile, expected, repeats, stack):
        """Attach one kept client and record its first correct answer and warm rounds."""
        deadline = time.monotonic() + self.args.timeout
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            peer, attach = self.attach(stack, tree.root, profile, deadline, trace)
            (answers, context), retries = self.retrying(lambda: self.read(peer, tree, trace), deadline, tree.label,
                                                        trace)
            if answers != expected:
                raise navigation.CandidateFailure(f"{tree.label} differs from its independent oracle")
            self.check_scope(context, tree)
            navigation.repeat_navigation(repeats, trace, (answers, context), lambda: self.read(peer, tree, trace))
        recorded = trace.record()
        metrics = dict(runtime.navigation_metrics(recorded, answers, repeats),
                       steadySampledMemoryBytes=steady_memory(recorded))
        return peer, {"context": context, "mainModules": context["scope"].get("mainModules"), "metrics": metrics,
                      "retries": attach + retries, "runtime": recorded}

    def awaited(self, peer, tree, expected, *, successor=None, same_context=None):
        """Ask until a non-transient answer; a wrong success or a missing successor generation fails."""
        started = time.monotonic()
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            (answers, context), retries = self.retrying(lambda: self.read(peer, tree, trace),
                                                        started + self.args.timeout, tree.label)
        identity = context["identity"]
        if answers != expected:
            raise navigation.CandidateFailure(f"a latest {tree.label} answer differs from the independent oracle")
        if successor is not None and (identity["contextId"] != successor["contextId"]
                                      or identity["generation"] <= successor["generation"]):
            raise navigation.CandidateFailure(f"{tree.label} did not publish a successor generation")
        if same_context is not None and identity["contextId"] != same_context["contextId"]:
            raise navigation.CandidateFailure(f"{tree.label} moved to another context")
        self.check_scope(context, tree)
        return {"context": context, "elapsedMs": (time.monotonic() - started) * 1000, "retries": retries,
                "runtime": trace.record()}

    def attached(self, tree, profile, expected, since=None):
        """Attach new clients until one answers; return the time from since to the first correct answer."""
        since = time.monotonic() if since is None else since

        def attempt():
            with self.client(tree.root, profile) as peer:
                return self.read(peer, tree, trace)

        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            (answers, context), retries = self.retrying(attempt, since + self.args.timeout, f"a new {tree.label}")
            elapsed = (time.monotonic() - since) * 1000
        if answers != expected:
            raise navigation.CandidateFailure(f"a new {tree.label} connection differs from the independent oracle")
        self.check_scope(context, tree)
        return {"context": context, "mainModules": context["scope"].get("mainModules"), "elapsedMs": elapsed,
                "retries": retries, "runtime": trace.record()}

    def refused(self, tree, profile, codes):
        """Attach and ask once until a non-transient outcome; the preregistered refusal is the only PASS."""
        deadline, attempts = time.monotonic() + self.args.timeout, []
        while True:
            row = {"code": None, "answered": False}
            with runtime.Trace() as trace:
                try:
                    with self.client(tree.root, profile) as peer:
                        self.read(peer, tree, trace, tree.queries[:1])
                    row["answered"] = True
                except (scale.RPCError, ValueError, RuntimeError, EOFError) as error:
                    row.update(code=failure_code(error), detail=str(error)[:300])
            attempts.append(row["code"])
            if row["code"] not in TRANSIENT or time.monotonic() >= deadline:
                break
            time.sleep(.2)
        status, reason = refusal_verdict(row, codes)
        if status == "PASS":
            self.count("refused")
        return dict(row, status=status, reason=reason, attempts=attempts, expected=codes)

    def outcome(self, peer, tree, trace, queries, expected):
        """Ask an existing connection once and classify the reply for retired_verdict."""
        try:
            answers, context = self.read(peer, tree, trace, queries)
        except (scale.RPCError, ValueError, RuntimeError, EOFError, OSError) as error:
            code = failure_code(error)
            if code is None and isinstance(error, ValueError) and not isinstance(error, scale.RPCError):
                # Locations outside the current state, such as the previous API module's files.
                return {"kind": "invalid", "message": str(error)[:300]}
            return {"kind": "error", "code": code, "message": f"{type(error).__name__}: {str(error)[:300]}"}
        # The answers can be the same before and after the change, so the module count must be current too.
        return {"kind": "ok", "matches": answers == expected
                and context["scope"].get("mainModules") == len(tree.mainModules)}

    def existing(self, peer, tree, expected, queries=None):
        """Watch an existing connection once a change is on disk and judge every reply."""
        deadline = time.monotonic() + self.args.timeout
        with runtime.Trace() as trace:
            outcomes = existing_connection(lambda: self.outcome(peer, tree, trace, queries, expected), deadline)
        status, reason = retired_verdict(outcomes)
        return {"status": status, "reason": reason,
                "outcomes": [{key: row.get(key) for key in ("kind", "code", "matches")} for row in outcomes]}

    @contextmanager
    def agent(self, root, profile):
        """Open one hybrid client; a transient refusal is retried through a new frontend process."""
        deadline, retries = time.monotonic() + self.args.timeout, []
        while True:
            agent = overlays.Agent(self.args, self.directory, self.env, root,
                                   ["--root", root, "--hybrid", "--profile", profile])
            try:
                refused = agent.open()
                if refused is None:
                    in_time(deadline, f"the hybrid {profile} attach")
            except BaseException:
                agent.close()
                raise
            if refused is None:
                break
            agent.close()
            if refused not in TRANSIENT or time.monotonic() >= deadline:
                raise navigation.CandidateFailure(f"the hybrid {profile} attach was refused: {refused} "
                                                  f"after {retries[-5:]}")
            retries.append(refused)
            time.sleep(.2)
        try:
            yield agent
        finally:
            agent.close()

    def diagnostics(self, agent, files):
        """Native diagnostics of files, waiting out transient refusals of a backend that is still loading."""
        deadline, retries = time.monotonic() + self.args.timeout, []
        while True:
            (kind, code, result), closed = agent.tool("go_diagnostics", {"files": [str(path) for path in files]})
            if kind == "ok" and not closed:
                in_time(deadline, "native diagnostics")
                return diagnostics_text(result), retries
            if closed or code not in TRANSIENT or time.monotonic() >= deadline:
                raise navigation.CandidateFailure(f"native diagnostics failed: {kind} {code} after {retries[-5:]}")
            retries.append(code)
            time.sleep(.2)


class Unaffected:
    """Sessions on the prepared checkout that must keep their answers and contexts while other checkouts change."""

    def __init__(self, product, sessions):
        self.product, self.sessions, self.checks = product, sessions, []

    def check(self, label, mutation=True):
        # A check that ends with any error must not stay recorded as passing.
        row = {"during": label, "mutation": mutation, "sessions": {}, "status": "FAIL", "reason": "not completed"}
        self.checks.append(row)
        for name, (peer, tree, expected, identity) in self.sessions.items():
            try:
                observed = self.product.awaited(peer, tree, expected, same_context=identity)
            except Exception as error:
                reason = str(error) if isinstance(error, navigation.CandidateFailure) else \
                    f"{type(error).__name__}: {error}"
                row.update(reason=f"{name}: {reason}")
                raise navigation.CandidateFailure(f"the unaffected {name} session failed during {label}: {reason}") \
                    from error
            row["sessions"][name] = {key: observed["context"]["identity"][key] for key in ("contextId", "generation")}
        row.update(status="PASS", reason=None)


def project_config(repository, base):
    """One Git-discovered registration: the committed workspace per worktree and the nested GOWORK=off lane."""
    goos, goarch = base["target"].split("/")
    profile = {"goos": goos, "goarch": goarch, "cgo": str(int(base["cgo"])), "indexTests": base["indexTests"],
               "tags": base["tags"], "buildFlags": ["-mod=" + base["moduleMode"]],
               "env": dict(base.get("compilerEnvironment", {}), GOMODCACHE=base["moduleCache"])}
    # Filters are relative to the selected root, so the frozen workspace filters are a profile setting and the
    # nested lane keeps none. An empty gowork finds each worktree's own go.work; a path would bind every worktree
    # to the prepared checkout's.
    workspace = dict(profile, gowork="")
    if base.get("directoryFilters"):
        workspace["settings"] = {"directoryFilters": base["directoryFilters"]}
    return {"root": str(repository), "discovery": "git", "defaultProfile": WORKSPACE_PROFILE,
            "profiles": {WORKSPACE_PROFILE: workspace, LANE_PROFILE: dict(profile, gowork="off")}}


@contextmanager
def lifetime(args, directory, env, store, label):
    """One daemon over the shared runtime and store; logs go to --log-dir when it is given."""
    log = (args.log_dir / f"broker-{label}.log").open("w+b") if args.log_dir else tempfile.TemporaryFile()
    options = SimpleNamespace(**vars(args), artifact_store=store)
    # A daemon that did not unlink its socket would pass for the new one.
    stale = restart.socket_identity(directory / "broker.sock")
    with log, runtime.Trace() as trace:
        with scale_request_path.serve(options, directory, env, log) as daemon, trace.own(daemon.pid, "broker"):
            if stale is not None:
                restart.await_rebind(directory / "broker.sock", stale, daemon, args.timeout)
            yield daemon, trace


# The scenarios.

class Campaign:
    def __init__(self, args, work, fixture, modules, result):
        self.args, self.work, self.fixture, self.modules, self.result = args, work, fixture, modules, result
        self.blocked, self.states, self.ledger, self.sessions, self.recovery = {}, {}, {}, {}, {}
        self.product = self.unaffected = self.restore_restart = self.budget = None

    # Preflight: inputs, the prepared checkout and the oracles of every valid state.

    def bind(self, stack):
        args, fixture = self.args, self.fixture
        prepared = args.prepared.resolve(strict=True)
        repository = (prepared / "repository").resolve(strict=True)
        # Recorded first, so a BLOCKED result still names the host and toolchain.
        self.result["system"] = dict(runtime.observed_system(args.go, repository),
                                     goVersion=scale.run(args.go, "version"))
        source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
        base = json.loads(args.scope.read_text(encoding="utf-8"))
        record = json.loads(args.oracle.read_text(encoding="utf-8"))
        if source.get("corpus") != fixture["corpus"] or source.get("revision") != fixture["revision"]:
            raise Blocked("the prepared source differs from the pinned etcd fixture")
        original = base.get("original") or {}
        if (base.get("profileID") != fixture["workspaceProfile"] or base.get("indexedAdmission")
                or set(original.get("roots", {})) != {"checkout"}
                or Path(original["roots"]["checkout"]).resolve() != repository
                or Path(original.get("workspace", "")).resolve() != repository / "go.work"):
            raise Blocked("the supplied scope is not the prepared committed etcd workspace")
        _, catalog = restart.verify_inputs(args, record, prepared, args.scope)
        _, lane_catalog = oracle.read_campaign_queries(prepared, fixture["clientLane"]["queries"])
        oracle.verify_prepared_checkout(repository, source, git_environment())
        observed = stack.enter_context(guard.read_only_checkout(repository))
        if observed["beforeSHA256"] != record["checkouts"]["source"]["afterSHA256"]:
            raise Blocked("source bytes do not match the independent oracle")
        self.result["checkouts"] = {"repository": observed}
        seeds = {seed["id"]: query_spec(seed) for seed in fixture["seeds"]}
        for query in seeds.values():
            try:
                oracle.query_point(repository, query)
            except (OSError, ValueError) as error:
                raise Blocked(f"seed {query['id']} does not resolve once at the pinned revision: {error}") from error
        self.repository, self.source, self.observed = repository, source, observed
        self.tools = record["tools"]
        self.prepare_module_cache(stack, base)
        self.workspace_queries = catalog + [seeds[name] for name in fixture["workspace"]["seeds"]]
        self.lane_queries = lane_catalog + [seeds[name] for name in fixture["clientLane"]["seeds"]]
        # The strict offline gate, over the filled union: a module the fill could not provide blocks here.
        self.result["stage"] = "module inputs"
        tags = self.base["tags"]
        self.result["moduleInputs"] = {
            "workspace": module_inputs(args.go, repository, self.offline(repository / "go.work", "workspace-inputs"),
                                       whole_modules(self.modules), tags, args.timeout, "committed workspace",
                                       checksum_overlay(self.work / "pins" / "workspace", repository / "go.work.sum")),
            "clientLane": module_inputs(args.go, repository / fixture["clientLane"]["root"],
                                        self.offline(None, "lane-inputs"), ["./..."], tags, args.timeout,
                                        "client lane")}
        self.result["stage"] = "prepared-checkout oracles"
        self.ws = self.workspace_tree(repository, "workspace")
        self.lane = self.lane_tree(repository, self.lane_queries, "client-lane")
        self.ws_oracle, ws_trace = native_answers(args, self.ws)
        if pick(self.ws_oracle, record["queries"]) != record["answers"]:
            raise Blocked("the driver's workspace oracle differs from the qualified campaign oracle")
        self.lane_oracle, lane_trace = native_answers(args, self.lane)
        try:
            navigation.verify_definition_files(pinned(fixture, fixture["workspace"]["seeds"]), self.ws_oracle)
            navigation.verify_definition_files(pinned(fixture, fixture["clientLane"]["seeds"]), self.lane_oracle)
        except ValueError as error:
            raise Blocked(str(error)) from error
        for name in fixture["workspace"]["seeds"]:
            seed = next(seed for seed in fixture["seeds"] if seed["id"] == name)
            if missing := references_into(self.ws_oracle, name, seed.get("referencesInto", ())):
                raise Blocked(f"the oracle finds no {name} reference under {', '.join(missing)}")
        self.result["oracle"] = {
            "workspace": {"answers": self.ws_oracle, "runtime": ws_trace, "mainModules": self.ws.mainModules,
                          "packages": self.ws.packages},
            "clientLane": {"answers": self.lane_oracle, "runtime": lane_trace, "mainModules": self.lane.mainModules,
                           "packages": self.lane.packages}}

    def prepare_module_cache(self, stack, base):
        """Serve every later step from a union over the prepared module cache, filled for the client lane.

        The committed-workspace profile holds the versions MVS selects across
        the workspace's modules. The GOWORK=off client lane selects its own,
        often older, versions, which are filled into the union online. Every
        later step reads the union: the offline gate, the oracles, the
        calibration, and the daemon with its registration, whose profiles name
        base's module cache. The prepared cache stays unchanged, the union is
        deleted when stack closes, and the prepared checkout must not change.
        """
        args, lane = self.args, self.fixture["clientLane"]["root"]
        self.result["stage"] = "module cache"
        record = self.result["moduleCache"] = {}
        prepared = Path(base["moduleCache"]).resolve(strict=True)
        union = stack.enter_context(module_cache(prepared, self.work / "modcache", record))
        self.base = dict(base, moduleCache=str(union))
        (self.work / "env").mkdir()
        self.env, self.fixed = oracle.campaign_environment(args.go, self.base, self.work / "env", args.timeout)
        self.result["stage"] = "client lane fill"
        record["fill"] = {"lane": lane}
        env = dict(self.env, GOCACHE=str(self.work / "build" / "lane-fill"))
        fill_client_lane(args.go, self.repository / lane, env, prepared, self.base["tags"], args.timeout,
                         record["fill"])
        record["fill"]["checkoutSHA256"] = guard.snapshot_checkout(self.repository)["sha256"]
        if record["fill"]["checkoutSHA256"] != self.observed["beforeSHA256"]:
            raise Blocked("the online client-lane fill changed the prepared checkout")

    def workspace_tree(self, checkout, label, removed=None):
        """The committed workspace of checkout, or that workspace once removed leaves its use list."""
        queries, modules, patterns = self.workspace_queries, self.modules, self.base["original"]["patterns"]
        if removed:
            excluded = self.fixture["workspaceChanges"]["removeUse"]["excludedSeeds"]
            queries = [query for query in queries if query["id"] not in excluded]
            modules = [module for module in modules if module != removed]
            patterns = without_module(patterns, removed)
        return build_tree(self.args, self.base, self.fixed, self.env, self.work / "build", label, checkout, ".",
                          checkout / "go.work", patterns, self.base.get("directoryFilters", []), modules, queries)

    def lane_tree(self, checkout, queries, label, extra_roots=None):
        lane = self.fixture["clientLane"]["root"]
        return build_tree(self.args, self.base, self.fixed, self.env, self.work / "build", label, checkout, lane,
                          None, ["./..."], [], [lane], queries, extra_roots)

    def offline(self, gowork, label):
        return dict(self.env, **oracle_test_scope.OFFLINE, GOVCS="*:off", GOWORK=str(gowork) if gowork else "off",
                    GOCACHE=str(self.work / "build" / f"{label}-sdk"))

    def disposable(self, stack):
        """Linked worktrees c (lane mutations), w (workspace mutations), s (sibling) and the external API copy."""
        self.result["stage"] = "disposable checkouts"
        trees = stack.enter_context(worktrees(self.repository, self.source["revision"], self.work / "trees",
                                              ("c", "w", "s"), git_environment(),
                                              self.result.setdefault("worktreeCleanup", [])))
        baselines = {name: guard.snapshot_checkout(root)["sha256"] for name, root in trees.items()}
        if any(digest != self.observed["beforeSHA256"] for digest in baselines.values()):
            raise Blocked("a disposable worktree differs from the prepared checkout the oracle saw")
        self.trees, self.baselines = trees, baselines
        self.external = external_copy(self.repository, self.fixture, self.work / "external" / "api")
        self.external_baseline = guard.snapshot_checkout(self.external)["sha256"]
        self.c_lane = self.lane_tree(trees["c"], self.lane_queries, "c-lane")
        self.w_ws = self.workspace_tree(trees["w"], "w-workspace")

    def state_oracles(self):
        """Capture each scenario's mutated-state oracle; a failure blocks only the scenarios that need it."""
        for name, method in (("external-replacement", self.external_states),
                             ("workspace-membership", self.membership_states),
                             ("sibling-module", self.sibling_state)):
            self.result["stage"] = "oracle " + name
            try:
                method()
            except (Blocked, guard.EvidenceError, OSError, KeyError, ValueError, RuntimeError, EOFError,
                    subprocess.SubprocessError) as error:
                self.blocked[name] = f"oracle preflight: {error}"
        for name in ("external-replacement", "workspace-membership"):
            if name in self.blocked:
                self.blocked.setdefault("restart", f"the {name} state is unavailable: {self.blocked[name]}")
        for name, root in self.trees.items():
            if guard.snapshot_checkout(root)["sha256"] != self.baselines[name]:
                raise Blocked(f"oracle preflight did not restore worktree {name}")
        # The read-only guard reports only on exit; a change the oracles made must not be charged to the product.
        if guard.snapshot_checkout(self.repository)["sha256"] != self.observed["beforeSHA256"]:
            raise Blocked("capturing the oracles changed the prepared checkout")

    def external_states(self):
        args, fixture, checkout = self.args, self.fixture, self.trees["c"]
        external = fixture["externalReplacement"]
        restore_replacement, restore_probe = retarget(checkout, fixture, self.external)
        state = {}
        try:
            try:
                lane, env = fixture["clientLane"]["root"], self.offline(None, "external")
                state["moduleInputs"] = module_inputs(args.go, checkout / lane, env, ["./..."], self.base["tags"],
                                                      args.timeout, "external replacement")
                # The hybrid attach on this state runs goplsd's native preflight over the whole lane module.
                state["nativePreflight"] = native_preflight(args.go, checkout, [lane], env, self.base["tags"],
                                                            args.timeout, "external replacement")
                tree = self.lane_tree(checkout, self.lane_queries + [query_spec(external["probe"])], "external",
                                      {EXTERNAL: self.external})
                answers, trace = native_answers(args, tree)
                try:
                    navigation.verify_definition_files(
                        pinned(fixture, fixture["clientLane"]["seeds"], EXTERNAL, external["movedDefinitions"]),
                        answers)
                except ValueError as error:
                    raise Blocked(str(error)) from error
                check, stdout, _ = native_check(args, tree, external["probe"]["file"])
                if check["exitCode"] or stdout.strip():
                    raise Blocked("private gopls reports an error for the valid external replacement")
                state.update(tree=tree, answers=answers, runtime=trace, cleanDiagnostics=check)
            finally:
                restore_replacement()
            check, stdout, stderr = native_check(args, self.c_lane, external["probe"]["file"])
            if external["diagnostic"] not in stdout + stderr:
                raise Blocked("private gopls does not report the frozen diagnostic once the replacement is restored")
            state["restoredDiagnostics"] = dict(check, message=external["diagnostic"])
        finally:
            restore_probe()
        state["shifted"] = shifted(state["answers"], EXTERNAL, external["sentinel"]["file"])
        self.states["external"] = SimpleNamespace(**state)
        self.result["oracle"]["external"] = {key: state[key] for key in (
            "answers", "runtime", "moduleInputs", "nativePreflight", "cleanDiagnostics", "restoredDiagnostics")}

    def membership_states(self):
        args, changes, checkout = self.args, self.fixture["workspaceChanges"], self.trees["w"]
        work = checkout / "go.work"
        remove = changes["removeUse"]
        original = replace_once(work, remove["before"], "")
        try:
            # go.work.sum stays pinned: a removed use entry may need checksums the product's guard cannot add.
            inputs = module_inputs(args.go, checkout, self.offline(work, "removed-use"),
                                   whole_modules(module for module in self.modules if module != remove["module"]),
                                   self.base["tags"], args.timeout, "removed use entry",
                                   checksum_overlay(self.work / "pins" / "removed-use", checkout / "go.work.sum"))
            tree = self.workspace_tree(checkout, "removed-use", remove["module"])
            answers, trace = native_answers(args, tree)
            kept = [name for name in self.fixture["workspace"]["seeds"] if name not in remove["excludedSeeds"]]
            try:
                # The module stays reachable through the nested modules' own replacements.
                navigation.verify_definition_files(pinned(self.fixture, kept), answers)
            except ValueError as error:
                raise Blocked(f"the removed module is not reachable as frozen: {error}") from error
        finally:
            work.write_bytes(original)
        repair = break_workspace(checkout, "unavailable", changes["unavailable"])
        try:
            unavailable = go_status(args.go, checkout, self.offline(work, "unavailable"), ["list", "-m", "-json"],
                                    args.timeout)
        finally:
            repair()
        if not unavailable["exitCode"]:
            raise Blocked("the SDK still loads the workspace without the hidden module")
        repair = break_workspace(checkout, "checksums", changes["checksums"])
        try:
            overlay = checksum_overlay(self.work / "checksum-overlay", checkout / changes["checksums"]["file"])
            env = self.offline(work, "checksums")
            checksums = [
                go_status(args.go, checkout, env, ["list", "-m", "-json", "-e=false", "-mod=readonly",
                                                   f"-overlay={overlay}", "all"], args.timeout),
                go_status(args.go, checkout, env, ["list", "-deps", "-test", "-pgo=off", "-json=ImportPath",
                                                   f"-overlay={overlay}", "-tags=" + ",".join(self.base["tags"]),
                                                   *self.base["original"]["patterns"]], args.timeout)]
        finally:
            repair()
        if not any(check["exitCode"] for check in checksums):
            raise Blocked("the selected workspace needs no entry from go.work.sum")
        self.states["membership"] = SimpleNamespace(removed=tree, removedAnswers=answers)
        self.result["oracle"]["membership"] = {"removedAnswers": answers, "removedRuntime": trace,
                                               "removedMainModules": tree.mainModules, "removedInputs": inputs,
                                               "unavailableSDK": unavailable, "checksumSDK": checksums}

    def sibling_state(self):
        change, checkout, sibling = self.fixture["workspaceChanges"]["sibling"], self.trees["w"], self.trees["s"]
        line = sibling_use(checkout, sibling, change["module"])
        original = replace_once(checkout / "go.work", change["before"], line)
        try:
            modules = listed_main_modules(self.args.go, checkout, self.offline(checkout / "go.work", "sibling"),
                                          self.args.timeout)
        finally:
            (checkout / "go.work").write_bytes(original)
        if str((sibling / change["module"]).resolve()) not in modules:
            raise Blocked("the SDK does not select the sibling worktree's module")
        self.states["sibling"] = SimpleNamespace(line=line)
        self.result["oracle"]["sibling"] = {"siblingMainModule": True, "mainModules": len(modules)}

    # Oracle-only calibration.

    def invalid_edits(self):
        """The candidate's recoveries in its order, each with its frozen invalid edit, tree and restored answers.

        Applying an edit returns its repair.
        """
        changes = self.fixture["workspaceChanges"]

        def external():
            # The replacement is restored while the probe still names the sentinel, as before externalRestore.
            restore_replacement, restore_probe = retarget(self.trees["c"], self.fixture, self.external)
            try:
                restore_replacement()
            except BaseException:
                restore_probe()
                raise
            return restore_probe

        return (("externalRestore", external, self.c_lane, self.lane_oracle),
                ("unavailableRepair", lambda: break_workspace(self.trees["w"], "unavailable", changes["unavailable"]),
                 self.w_ws, self.ws_oracle),
                ("checksumRepair", lambda: break_workspace(self.trees["w"], "checksums", changes["checksums"]),
                 self.w_ws, self.ws_oracle))

    def calibrate(self):
        """Measure every budgeted metric with the independent private gopls only; goplsd never starts.

        The metric definitions are the candidate's. The timed runs share one
        fresh build cache, as the daemon's runs do. The daemon also starts
        with an empty store and an empty gopls cache, so the root workspace
        oracle and the recoveries after it share a fresh gopls cache instead of
        the one the preflight oracles filled. Every sample is recorded before a
        missing value blocks the calibration.
        """
        self.result["tool"] = dict(self.tools, driverSHA256=scale.digest(Path(__file__).resolve()))
        blocked = [f"{name}: {self.blocked[name]}" for name in ("external-replacement", "workspace-membership")
                   if name in self.blocked]
        if blocked:
            raise Blocked("the oracles did not confirm the recoveries' invalid states: " + "; ".join(blocked))
        cache, repeats = self.work / "calibration-build", self.fixture["warmRepeats"]
        gopls = self.work / "calibration-gopls"
        gopls.mkdir(mode=0o700)
        row = self.result["calibration"] = {"rule": CALIBRATION_RULE, "warmRepeats": repeats, "recoveries": {}}
        self.result["stage"] = "calibration root workspace"
        row["workspace"] = oracle_timing(self.args, self.ws, dict(self.ws.env, GOCACHE=str(cache),
                                                                  GOPLSCACHE=str(gopls)), self.ws_oracle, repeats)
        recorded = row["workspace"]["runtime"]
        measured = dict(runtime.navigation_metrics(recorded, self.ws_oracle, repeats),
                        steadySampledMemoryBytes=steady_memory(recorded))
        for name, invalid, tree, expected in self.invalid_edits():
            self.result["stage"] = "calibration " + name
            repair = invalid()
            repair()
            repaired = time.monotonic()
            row["recoveries"][name] = oracle_timing(self.args, tree, dict(tree.env, GOCACHE=str(cache),
                                                                          GOPLSCACHE=str(gopls)), expected,
                                                    since=repaired)
        # The candidate also asks for native diagnostics of the external probe: go_diagnostics diagnoses every
        # workspace package while goplsd keeps its own index. Without the same work here, its peak would be
        # compared with navigation only. goplsd passes HOME but no cache override to its backend, so that
        # backend starts with an empty gopls cache; the earlier oracles warmed theirs, so this one gets its own.
        self.result["stage"] = "calibration external diagnostics"
        gopls_cache = self.work / "calibration-diagnostics-gopls"
        gopls_cache.mkdir(mode=0o700)
        restore_replacement, restore_probe = retarget(self.trees["c"], self.fixture, self.external)
        try:
            tree = self.states["external"].tree
            row["externalDiagnostics"] = diagnostics_timing(
                self.args, tree, dict(tree.env, GOCACHE=str(cache), GOPLSCACHE=str(gopls_cache)),
                self.fixture["externalReplacement"]["probe"]["file"])
        finally:
            try:
                restore_replacement()
            finally:
                restore_probe()
        timed = [row["workspace"], *row["recoveries"].values(), row["externalDiagnostics"]]
        peaks = [runtime.metrics(item["runtime"], {}).get("peakSampledMemoryBytes") for item in timed]
        measured.update(peakSampledMemoryBytes=max(peaks) if all(map(metric, peaks)) else None,
                        recoveryMs=max(item["elapsedMs"] for item in row["recoveries"].values()))
        row.update(measured=measured, oracle={key: measured.get(key) for key in BUDGET_METRICS})
        disposable = {name: {"baselineSHA256": self.baselines[name],
                             "afterSHA256": guard.snapshot_checkout(self.trees[name])["sha256"]} for name in ("c", "w")}
        self.result["checkouts"]["disposable"] = disposable
        if any(item["baselineSHA256"] != item["afterSHA256"] for item in disposable.values()):
            raise Blocked("the calibration did not restore its disposable worktrees")
        missing = [key for key in BUDGET_METRICS if not metric(row["oracle"][key])]
        if missing:
            raise Blocked("the calibration did not measure " + ", ".join(missing))

    # Product phases.

    def run_scenario(self, name, method, row=None):
        self.result["stage"] = name
        if name in self.blocked:
            self.result["scenarios"][name] = {"status": "BLOCKED", "reason": self.blocked[name]}
            return
        self.product.scenario = name
        row = dict(row or {}, status="PASS", reason=None)
        try:
            method(row)
        except (navigation.CandidateFailure, guard.EvidenceError) as error:
            row.update(status="FAIL", reason=str(error))
        except restart.Blocked as error:
            # Only an explicit fixture or harness precondition blocks a scenario once the product runs.
            row.update(status="BLOCKED", reason=str(error))
        except Exception as error:
            # After the oracle preflight, an unexplained error belongs to the candidate.
            row.update(status="FAIL", reason=f"{type(error).__name__}: {error}")
        self.result["scenarios"][name] = row

    def check_unaffected(self, label, mutation=True):
        if self.unaffected is not None:
            self.unaffected.check(label, mutation)

    def check_disposable(self, *names, external=False):
        for name in names:
            if guard.snapshot_checkout(self.trees[name])["sha256"] != self.baselines[name]:
                raise navigation.CandidateFailure(f"worktree {name} changed outside the restored harness mutations")
        if external and guard.snapshot_checkout(self.external)["sha256"] != self.external_baseline:
            raise navigation.CandidateFailure("the external API copy changed outside the restored harness mutations")

    def root_workspace(self, row, stack):
        peer, measured = self.product.measure(self.ws, WORKSPACE_PROFILE, self.ws_oracle, self.fixture["warmRepeats"],
                                              stack)
        row.update(measured)
        self.sessions["workspace"] = (peer, self.ws, self.ws_oracle, measured["context"]["identity"])

    def nested_lanes(self, row, stack):
        """The client lane is its own GOWORK=off session; the root session answers the server probes."""
        if "workspace" not in self.sessions:
            raise Blocked("the root workspace session is unavailable")
        product = self.product
        peer, attach = product.attach(stack, self.lane.root, LANE_PROFILE, time.monotonic() + self.args.timeout)
        observed = dict(product.awaited(peer, self.lane, self.lane_oracle), attachRetries=attach)
        workspace, lane = self.sessions["workspace"][3], observed["context"]["identity"]
        if lane["contextId"] == workspace["contextId"]:
            raise navigation.CandidateFailure("the nested GOWORK=off lane shares the root workspace context")
        row.update(clientLane=observed, workspaceContext=workspace["contextId"],
                   replacementDefinitions=pick(self.lane_oracle, self.fixture["clientLane"]["seeds"]))
        self.sessions["clientLane"] = (peer, self.lane, self.lane_oracle, lane)
        self.unaffected = Unaffected(product, dict(self.sessions))

    def external_replacement(self, row):
        product, fixture, state = self.product, self.fixture, self.states["external"]
        external = fixture["externalReplacement"]
        lane_ids = [query["id"] for query in self.lane_queries]
        with ExitStack() as client:
            old, attach = product.attach(client, self.c_lane.root, LANE_PROFILE, time.monotonic() + self.args.timeout)
            row["baseline"] = dict(product.awaited(old, self.c_lane, self.lane_oracle), attachRetries=attach)
            self.check_unaffected("external baseline", mutation=False)
            restore_replacement, restore_probe = retarget(self.trees["c"], fixture, self.external)
            restored = False
            try:
                # A replacement change is configuration: the old connection retires, a new one sees it.
                row["oldConnection"] = product.existing(old, state.tree, pick(state.answers, lane_ids),
                                                        self.lane_queries)
                if row["oldConnection"]["status"] != "PASS":
                    raise navigation.CandidateFailure(f"after the replacement change: {row['oldConnection']['reason']}")
                row["retargeted"] = product.attached(state.tree, LANE_PROFILE, state.answers)
                self.check_unaffected("external replacement")
                row["sourceOnly"] = self.source_only(state)
                row["dependencyRoot"] = self.dependency_root(state)
                restore_replacement()
                restored = True
                # The probe now names a missing symbol: compare native diagnostics with the preregistered refusal.
                refusal = product.refused(self.c_lane, LANE_PROFILE, external["restoredErrorCodes"])
                row["restoredWithProbe"] = {"indexed": refusal, "nativeDiagnostics": state.restoredDiagnostics}
                if refusal["status"] != "PASS":
                    raise navigation.CandidateFailure(f"the restored replacement with the probe: {refusal['reason']}")
                self.check_unaffected("restored replacement with the probe")
            finally:
                if not restored:
                    restore_replacement()
                restore_probe()
                repaired = time.monotonic()
        row["switchedBack"] = product.attached(self.c_lane, LANE_PROFILE, self.lane_oracle, repaired)
        self.recovery["externalRestore"] = row["switchedBack"]["elapsedMs"]
        self.check_disposable("c", external=True)

    def source_only(self, state):
        """A saved edit inside the external replacement root is ordinary freshness on the same connection."""
        product = self.product
        with ExitStack() as client:
            peer, attach = product.attach(client, state.tree.root, LANE_PROFILE, time.monotonic() + self.args.timeout)
            first = dict(product.awaited(peer, state.tree, state.answers), attachRetries=attach)
            path, original = sentinel_edit(self.external, self.fixture)
            try:
                moved = product.awaited(peer, state.tree, state.shifted, successor=first["context"]["identity"])
            finally:
                path.write_bytes(original)
            back = product.awaited(peer, state.tree, state.answers, successor=moved["context"]["identity"])
        return {"first": first, "moved": moved, "restored": back}

    def dependency_root(self, state):
        """The external root contributes read-only results: native diagnostics agree, a rename into it is refused."""
        external = self.fixture["externalReplacement"]
        probe = self.trees["c"] / external["probe"]["file"]
        sentinel = self.external / external["sentinel"]["file"]
        with self.product.agent(state.tree.root, LANE_PROFILE) as agent:
            text, retries = self.product.diagnostics(agent, [probe])
            if external["diagnostic"] in text:
                raise navigation.CandidateFailure("native diagnostics still report the sentinel as undefined")
            before = overlays.tree_digest(self.trees["c"]), overlays.tree_digest(self.external)
            source, code, detail = overlays.tool_failure(agent.call_tool("go_rename_symbol", {
                "file": str(sentinel), "symbol": external["rename"]["symbol"],
                "new_name": external["rename"]["newName"]}))
            after = overlays.tree_digest(self.trees["c"]), overlays.tree_digest(self.external)
        refusal = {"source": source, "code": code, "text": detail}
        status, reason = rename_verdict(refusal, before == after)
        if status != "PASS":
            raise navigation.CandidateFailure(reason)
        self.product.count("refused")
        return {"diagnosticsSHA256": hashlib.sha256(text.encode()).hexdigest(), "diagnosticsRetries": retries,
                "rename": refusal}

    def workspace_membership(self, row):
        product, changes, state = self.product, self.fixture["workspaceChanges"], self.states["membership"]
        checkout = self.trees["w"]
        work = checkout / "go.work"
        with ExitStack() as client:
            old, attach = product.attach(client, checkout, WORKSPACE_PROFILE, time.monotonic() + self.args.timeout)
            row["baseline"] = dict(product.awaited(old, self.w_ws, self.ws_oracle), attachRetries=attach)
            if "workspace" in self.sessions and \
                    row["baseline"]["context"]["identity"]["contextId"] == self.sessions["workspace"][3]["contextId"]:
                raise navigation.CandidateFailure("a linked worktree shares the prepared checkout's context")
            original = replace_once(work, changes["removeUse"]["before"], "")
            try:
                row["oldConnection"] = product.existing(old, state.removed, state.removedAnswers)
                if row["oldConnection"]["status"] != "PASS":
                    raise navigation.CandidateFailure(f"after removing a use entry: {row['oldConnection']['reason']}")
                row["removedUse"] = product.attached(state.removed, WORKSPACE_PROFILE, state.removedAnswers)
                self.check_unaffected("use entry removed")
            finally:
                work.write_bytes(original)
        row["addedUse"] = product.attached(self.w_ws, WORKSPACE_PROFILE, self.ws_oracle)
        for key, label in (("unavailable", "module unavailable"), ("checksums", "workspace checksums missing")):
            repaired = self.refuse_and_repair(row, key, label)
            row[key + "Repaired"] = product.attached(self.w_ws, WORKSPACE_PROFILE, self.ws_oracle, repaired)
        self.recovery.update(unavailableRepair=row["unavailableRepaired"]["elapsedMs"],
                             checksumRepair=row["checksumsRepaired"]["elapsedMs"])
        self.check_disposable("w")

    def refuse_and_repair(self, row, key, label):
        """Break the linked workspace one way, require its preregistered refusal, and repair it; return the repair time."""
        change, checkout = self.fixture["workspaceChanges"][key], self.trees["w"]
        repair = break_workspace(checkout, key, change)
        try:
            row[key] = self.product.refused(self.w_ws, WORKSPACE_PROFILE, change["errorCodes"])
            if row[key]["status"] == "PASS":
                self.check_unaffected(label)
        finally:
            repair()
            repaired = time.monotonic()
        if row[key]["status"] != "PASS":
            raise navigation.CandidateFailure(f"{label}: {row[key]['reason']}")
        return repaired

    def sibling_module(self, row):
        change, work = self.fixture["workspaceChanges"]["sibling"], self.trees["w"] / "go.work"
        original = replace_once(work, change["before"], self.states["sibling"].line)
        try:
            row["refusal"] = self.product.refused(self.w_ws, WORKSPACE_PROFILE, change["errorCodes"])
            if row["refusal"]["status"] == "PASS":
                self.check_unaffected("sibling module selected")
        finally:
            work.write_bytes(original)
        if row["refusal"]["status"] != "PASS":
            raise navigation.CandidateFailure(f"a sibling worktree module: {row['refusal']['reason']}")
        row["restored"] = self.product.attached(self.w_ws, WORKSPACE_PROFILE, self.ws_oracle)
        self.check_disposable("w", "s")

    def restart_probes(self):
        external, membership = self.states["external"], self.states["membership"]
        return (("workspace", self.ws, WORKSPACE_PROFILE, self.ws_oracle),
                ("clientLane", self.lane, LANE_PROFILE, self.lane_oracle),
                ("externalReplacement", external.tree, LANE_PROFILE, external.answers),
                ("removedUse", membership.removed, WORKSPACE_PROFILE, membership.removedAnswers))

    def restart_before(self, row, directory):
        """Leave the replacement and the removed use entry on disk, attach every lane and drain the store."""
        restore_replacement, restore_probe = retarget(self.trees["c"], self.fixture, self.external)
        work = self.trees["w"] / "go.work"
        try:
            original = replace_once(work, self.fixture["workspaceChanges"]["removeUse"]["before"], "")
        except BaseException:
            restore_replacement()
            restore_probe()
            raise

        def restore():
            restore_replacement()
            restore_probe()
            work.write_bytes(original)

        self.restore_restart = restore
        row["before"] = {label: self.product.attached(tree, profile, expected)
                         for label, tree, profile, expected in self.restart_probes()}
        saved = scale_indexed_mcp.wait_for_saves(self.args, directory, self.product.env)
        row["saved"] = saved
        if not saved.get("saved") or saved.get("failed") or saved.get("dropped"):
            raise Blocked("the first lifetime did not leave a drained artifact store")

    def restart_after(self, row, directory):
        """The second lifetime reuses the registration and store; probes match before the states are restored."""
        product = self.product
        try:
            row["after"] = {label: product.attached(tree, profile, expected)
                            for label, tree, profile, expected in self.restart_probes()}
            counters = scale_indexed_mcp.service_state(self.args, directory, product.env)
            row["store"] = {key: counters.get(key) for key in ("storeHits", "storeMisses", "storeErrors", "typeChecks")}
            if type(counters.get("storeHits")) is not int or counters["storeHits"] <= 0 \
                    or counters.get("storeErrors") != 0:
                raise navigation.CandidateFailure("the cache-preserving restart did not restore clean artifacts")
        finally:
            restore, self.restore_restart = self.restore_restart, None
            restore()
        row["restored"] = {"clientLane": product.attached(self.c_lane, LANE_PROFILE, self.lane_oracle),
                           "workspace": product.attached(self.w_ws, WORKSPACE_PROFILE, self.ws_oracle)}
        self.check_disposable("c", "w", external=True)

    def run_product(self):
        args = self.args
        # Each profile chooses its workspace; a daemon GOWORK would override the per-worktree discovery.
        env = {key: value for key, value in self.env.items() if key != "GOWORK"}
        env["GOCACHE"] = str(self.work / "service-build")
        store = self.work / "store"
        store.mkdir(mode=0o700)
        lifetimes = {}
        try:
            with restart.owned_runtime() as directory:
                config = directory / "project.json"
                scale.dump(config, project_config(self.repository, self.base))
                with lifetime(args, directory, env, store, "first") as (daemon, trace):
                    self.product = Product(args, directory, env, daemon, self.ledger)
                    self.result["project"] = scale_request_path.control(args, directory, env, "project", "add",
                                                                        "--config", config)
                    with ExitStack() as sessions:
                        self.run_scenario("root-workspace", lambda row: self.root_workspace(row, sessions))
                        self.run_scenario("nested-lanes", lambda row: self.nested_lanes(row, sessions))
                        self.run_scenario("external-replacement", self.external_replacement)
                        self.run_scenario("workspace-membership", self.workspace_membership)
                        self.run_scenario("sibling-module", self.sibling_module)
                    self.run_scenario("restart", lambda row: self.restart_before(row, directory))
                lifetimes["first"] = runtime.metrics(trace.record(), {})
                first = self.result["scenarios"]["restart"]
                if first["status"] == "PASS":
                    # Only the first half has run; a second lifetime that never starts must not leave a PASS.
                    first = dict(first)
                    self.result["scenarios"]["restart"].update(status="FAIL", reason="the second lifetime did not run")
                    # The registration persists in the runtime's config directory; it is not added again.
                    with lifetime(args, directory, env, store, "second") as (daemon, trace):
                        self.product = Product(args, directory, env, daemon, self.ledger)
                        self.run_scenario("restart", lambda row: self.restart_after(row, directory), first)
                    lifetimes["second"] = runtime.metrics(trace.record(), {})
        finally:
            if self.restore_restart is not None:
                self.restore_restart()
            self.result["lifetimes"] = lifetimes

    def finish(self):
        """Reduce unaffected-session, coverage, performance and criterion evidence into the run's status."""
        checks = self.unaffected.checks if self.unaffected else []
        status, reason = unaffected_verdict(checks)
        self.result["unaffected"] = {"status": status, "reason": reason, "checks": checks}
        self.result["coverage"] = {"byScenario": self.ledger, **{kind: sum(row[kind] for row in self.ledger.values())
                                                                 for kind in ("accepted", "refused", "fallback")}}
        observed = observed_metrics(self.result["scenarios"], self.result["lifetimes"], self.recovery)
        self.result["metrics"] = {"lifetimes": self.result["lifetimes"], "recoveryMs": self.recovery}
        self.result[PERFORMANCE] = performance_verdict(self.budget, observed, scale.digest(self.args.broker),
                                                       self.result.get("startedAt"),
                                                       partial_metrics(self.result["lifetimes"], self.recovery))
        verdicts = dict(self.result["scenarios"], **{UNAFFECTED: self.result["unaffected"],
                                                     PERFORMANCE: self.result[PERFORMANCE]})
        self.result["criteria"] = criteria(verdicts)
        self.result["semanticStatus"] = combine(
            [self.result["scenarios"].get(name, {}).get("status") for name in SCENARIOS] + [status])
        failed = {name: row["reason"] for name, row in self.result["criteria"].items() if row["status"] != "PASS"}
        self.result.update(status=combine(row["status"] for row in self.result["criteria"].values()),
                           reason="; ".join(f"{name}: {text}" for name, text in failed.items()) or None)


def record_inputs(args, result):
    """Digest every supplied input first, so a BLOCKED result still names what it ran with."""
    for key, path in (("candidateSHA256", args.broker), ("backendSHA256", args.backend),
                      ("backendManifestSHA256", args.manifest), ("scopeSHA256", args.scope),
                      ("oracleSHA256", args.oracle), ("fixtureSHA256", FIXTURE), ("budgetSHA256", args.budget)):
        if path is not None and Path(path).is_file():
            result[key] = scale.digest(Path(path))


def run(args, work, result):
    """Qualify the candidate, or with --calibrate time only the independent oracle after the same preflight."""
    record_inputs(args, result)
    if args.calibrate and "candidateSHA256" not in result:
        raise Blocked("the budget must name the candidate, but --broker is not a readable file")
    fixture = load_fixture()
    modules = check_catalog(fixture)
    result.update(fixture={"sha256": scale.digest(FIXTURE)}, corpus=fixture["corpus"],
                  sourceRevision=fixture["revision"])
    if not args.calibrate:
        result["serviceLimits"] = {"maxContexts": 24, "maxInitializing": 6}
    campaign = Campaign(args, work, fixture, modules, result)
    # An unreadable budget blocks the run before the scenarios, not after them.
    campaign.budget = json.loads(args.budget.read_text(encoding="utf-8")) if args.budget else None
    try:
        with ExitStack() as stack:
            campaign.bind(stack)
            campaign.disposable(stack)
            campaign.state_oracles()
            if args.calibrate:
                campaign.calibrate()
            else:
                with product_phase(result):
                    campaign.run_product()
                    result["checkouts"]["disposable"] = {
                        name: {"baselineSHA256": digest,
                               "afterSHA256": guard.snapshot_checkout(campaign.trees[name])["sha256"]}
                        for name, digest in campaign.baselines.items()}
    except guard.EvidenceError as error:
        raise evidence_failure(error, result) from error
    if args.calibrate:
        result.update(status="PASS", reason=None, stage="complete")
        return
    campaign.finish()
    result["stage"] = "complete"


def write_budget(args, result):
    """Freeze the budget from a complete calibration record on disk; any other calibration writes none."""
    if result["status"] != "PASS":
        print(f"etcd calibration {result['status']}: {result.get('reason')}; no budget written", file=sys.stderr)
        return 1
    budget = frozen_budget(result["calibration"]["oracle"], result["candidateSHA256"], scale.digest(args.output),
                           datetime.now(timezone.utc).isoformat())
    created = False
    try:
        with args.budget_output.open("x", encoding="utf-8") as stream:
            created = True
            stream.write(json.dumps(budget, sort_keys=True, indent=2) + "\n")
    except OSError as error:
        if created:
            args.budget_output.unlink(missing_ok=True)
        print(f"etcd calibration: the frozen budget was not written: {error}", file=sys.stderr)
        return 1
    return 0


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("prepared", "scope", "oracle", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--budget", type=Path, help="frozen performance budget for this candidate")
    parser.add_argument("--log-dir", type=Path, help="keep the daemon logs of both lifetimes here")
    parser.add_argument("--calibrate", action="store_true",
                        help="time only the independent private gopls and freeze the budget; goplsd never starts")
    parser.add_argument("--budget-output", type=Path, help="where --calibrate writes the frozen budget")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    if not args.calibrate:
        if args.budget_output:
            parser.error("--budget-output needs --calibrate")
    elif args.budget or args.log_dir:
        parser.error("--calibrate times no candidate; --budget and --log-dir do not apply")
    elif args.budget_output is None:
        parser.error("--calibrate needs --budget-output")
    elif (args.budget_output.exists() or not args.budget_output.parent.is_dir()
          or args.budget_output.resolve() == args.output.resolve()):
        parser.error("--budget-output must name a new file in an existing directory; a frozen budget is never "
                     "replaced")
    # The checkout guard ends before the result is written, so it could not report these files.
    repository = (args.prepared / "repository").resolve()
    for name in ("output", "budget_output", "log_dir"):
        destination = getattr(args, name)
        if destination is not None and destination.resolve().is_relative_to(repository):
            parser.error(f"--{name.replace('_', '-')} must be outside the prepared checkout")
    return args


def main(argv):
    args = parse_args(argv)
    # Raised limits keep retired contexts of the mutation steps from turning into capacity refusals.
    args.frontend, args.extended, args.mode = "indexed", True, "wall"
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              **({"mode": "calibration"} if args.calibrate else {"scenarios": {}})}
    try:
        args.go = scale.resolve_go(scale.absolute_program(args.go))
        args.manifest = args.manifest.resolve(strict=True)
        if args.log_dir:
            args.log_dir.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(prefix="si-etcd-") as directory:
            run(args, Path(directory).resolve(), result)
    except navigation.CandidateFailure as error:
        result.update(status="FAIL", reason=str(error))
    except restart.Blocked as error:
        result.update(status="BLOCKED", reason=f"{result['stage']}: {error}")
    except Exception as error:  # A malformed input or reply must still leave a result file.
        result.update(status=unexpected_status(result), reason=f"{result['stage']}: {type(error).__name__}: {error}")
    try:
        write_result(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    except OSError as error:
        # An earlier result at this path is still whole; say that it is not this run's, and freeze no budget from it.
        print(f"no result was written for this {result['status']} run: {error}", file=sys.stderr)
        return 1
    if args.calibrate:
        return write_budget(args, result)
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
