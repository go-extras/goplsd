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

import acceptance_freshness as freshness
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_overlays as overlays
import acceptance_profiles as profiles
import acceptance_restart as restart
import acceptance_runtime as runtime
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
CHANGES = ("removeUse", "unavailable", "checksums", "sibling")
HIDDEN = ".hidden-by-acceptance"


class Blocked(restart.Blocked):
    """The prepared fixture or environment cannot exercise this scenario."""


# Fixture loading.

def relative_path(name):
    if not isinstance(name, str) or not name:
        return False
    path = Path(name)
    return not path.is_absolute() and ".." not in path.parts and path.as_posix() == name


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


def retired_verdict(outcome, expected):
    """An existing connection after a change may follow the new state or fail as retired, never answer from the old one."""
    if outcome.get("kind") == "ok":
        if outcome.get("answers") == expected:
            return "PASS", None
        return "FAIL", "the existing connection answered from a previous configuration"
    if outcome.get("code") in freshness.RETIRED:
        return "PASS", None
    return "FAIL", f"the existing connection ended with {outcome.get('code')!r}, not a retired-binding error"


def refusal_verdict(row, codes):
    if row.get("code") in codes:
        return "PASS", None
    if row.get("code") is None and row.get("answered"):
        return "FAIL", "the product answered a state that must be refused"
    return "FAIL", f"the product refused with {row.get('code')!r}, not {', '.join(codes)}"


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


def performance_verdict(budget, observed, candidate):
    """Compare recorded metrics with a frozen budget; a missing budget or metric blocks the verdict."""
    if budget is None:
        return {"status": "BLOCKED", "reason": "no frozen etcd performance budget was supplied", "observed": observed}
    limits = budget.get("limits")
    if (budget.get("format") != 1 or not isinstance(budget.get("frozenAt"), str) or not budget["frozenAt"]
            or budget.get("candidateSHA256") != candidate or not isinstance(limits, dict) or not limits
            or any(key not in BUDGET_METRICS or not metric(value) for key, value in limits.items())):
        return {"status": "BLOCKED", "reason": "the budget is invalid or frozen for another candidate",
                "observed": observed}
    missing = [key for key in limits if not metric(observed.get(key))]
    if missing:
        return {"status": "BLOCKED", "reason": "unrecorded budget metrics: " + ", ".join(missing), "observed": observed}
    exceeded = [key for key, value in limits.items() if observed[key] > value]
    return {"status": "FAIL" if exceeded else "PASS", "observed": observed, "limits": limits,
            "reason": "exceeded: " + ", ".join(exceeded) if exceeded else None}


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


@contextmanager
def worktrees(repository, revision, parent, names, env):
    """Add detached linked worktrees outside the prepared checkout and always remove them again."""
    parent.mkdir(parents=True)
    added = {}
    try:
        for name in names:
            root = parent / name
            scale.git(repository, "worktree", "add", "--quiet", "--detach", str(root), revision, env=env)
            added[name] = root.resolve(strict=True)
        yield added
    finally:
        for root in reversed(list(added.values())):
            try:
                scale.git(repository, "worktree", "remove", "--force", str(root), env=env)
            except (OSError, subprocess.SubprocessError):
                pass
        try:
            scale.git(repository, "worktree", "prune", env=env)
        except (OSError, subprocess.SubprocessError):
            pass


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
    """An overlay that pins go.work.sum to its current bytes, as the product's guard does."""
    directory.mkdir(parents=True, exist_ok=True)
    copy = directory / "go.work.sum"
    copy.write_bytes(sums.read_bytes())
    overlay = directory / "overlay.json"
    scale.dump(overlay, {"Replace": {str(sums): str(copy)}})
    return overlay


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


def native_answers(args, tree):
    """Answer the tree's queries through an independent private gopls over the same profile."""
    settings = {"buildFlags": ["-tags=" + ",".join(tree.spec["tags"])], "directoryFilters": tree.filters}
    with runtime.Trace() as trace:
        with guard.read_only_checkout(tree.checkout), \
                scale.lsp(args, tree.env, tree.root, "independent", None, trace.tree, profile_env={}) as peer:
            trace.call("initialize", peer.initialize, tree.root, options=settings)
            answers = {query["id"]: navigation.query(peer, tree.checkout, query, tree.scope, tree.files, trace)
                       for query in tree.queries}
    return answers, trace.record()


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
    def retrying(attempt, deadline, label):
        """Repeat attempt while it fails transiently; return its value and the codes that were retried."""
        retries = []
        while True:
            try:
                return attempt(), retries
            except (scale.RPCError, ValueError, RuntimeError, EOFError) as error:
                if isinstance(error, navigation.CandidateFailure) or failure_code(error) not in TRANSIENT:
                    raise
                retries.append(failure_code(error))
            if time.monotonic() >= deadline:
                raise navigation.CandidateFailure(f"{label} did not become ready: {retries[-5:]}")
            time.sleep(.2)

    def measure(self, tree, profile, expected, repeats, stack):
        """Attach one kept client and record its first correct answer and warm rounds."""
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            peer = stack.enter_context(self.client(tree.root, profile, trace))
            answers, context = self.read(peer, tree, trace)
            if answers != expected:
                raise navigation.CandidateFailure(f"{tree.label} differs from its independent oracle")
            self.check_scope(context, tree)
            navigation.repeat_navigation(repeats, trace, (answers, context), lambda: self.read(peer, tree, trace))
        recorded = trace.record()
        metrics = dict(runtime.navigation_metrics(recorded, answers, repeats),
                       steadySampledMemoryBytes=steady_memory(recorded))
        return peer, {"context": context, "mainModules": context["scope"].get("mainModules"), "metrics": metrics,
                      "runtime": recorded}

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

    def existing(self, peer, tree, queries=None):
        """Ask an existing connection once a change is on disk; wait only while it reports not_ready."""
        deadline = time.monotonic() + self.args.timeout
        with runtime.Trace() as trace:
            while True:
                try:
                    answers, _ = self.read(peer, tree, trace, queries)
                    return {"kind": "ok", "answers": answers}
                except (scale.RPCError, ValueError, RuntimeError, EOFError) as error:
                    code = failure_code(error)
                    if code not in ("not_ready", "timeout") or time.monotonic() >= deadline:
                        return {"kind": "error", "code": code, "detail": str(error)[:300]}
                time.sleep(.2)

    @contextmanager
    def agent(self, root, profile):
        agent = overlays.Agent(self.args, self.directory, self.env, root,
                               ["--root", root, "--hybrid", "--profile", profile])
        try:
            deadline = time.monotonic() + self.args.timeout
            while (refused := agent.open()) in ("timeout", "not_ready") and time.monotonic() < deadline:
                time.sleep(.2)
            if refused is not None:
                raise navigation.CandidateFailure(f"the hybrid {profile} attach was refused: {refused}")
            yield agent
        finally:
            agent.close()


class Unaffected:
    """Sessions on the prepared checkout that must keep their answers and contexts while other checkouts change."""

    def __init__(self, product, sessions):
        self.product, self.sessions, self.checks = product, sessions, []

    def check(self, label, mutation=True):
        row = {"during": label, "mutation": mutation, "sessions": {}, "status": "PASS"}
        self.checks.append(row)
        for name, (peer, tree, expected, identity) in self.sessions.items():
            try:
                observed = self.product.awaited(peer, tree, expected, same_context=identity)
            except navigation.CandidateFailure as error:
                row.update(status="FAIL", reason=f"{name}: {error}")
                raise navigation.CandidateFailure(f"the unaffected {name} session failed during {label}: {error}") \
                    from error
            row["sessions"][name] = {key: observed["context"]["identity"][key] for key in ("contextId", "generation")}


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
        self.product = self.unaffected = self.restore_restart = None

    # Preflight: inputs, the prepared checkout and the oracles of every valid state.

    def bind(self, stack):
        args, fixture = self.args, self.fixture
        prepared = args.prepared.resolve(strict=True)
        repository = (prepared / "repository").resolve(strict=True)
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
        self.result["system"] = runtime.observed_system(args.go, repository)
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
        self.repository, self.source, self.base, self.observed = repository, source, base, observed
        (self.work / "env").mkdir()
        self.env, self.fixed = oracle.campaign_environment(args.go, base, self.work / "env", args.timeout)
        self.workspace_queries = catalog + [seeds[name] for name in fixture["workspace"]["seeds"]]
        self.lane_queries = lane_catalog + [seeds[name] for name in fixture["clientLane"]["seeds"]]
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
                                              ("c", "w", "s"), git_environment()))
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

    def external_states(self):
        args, fixture, checkout = self.args, self.fixture, self.trees["c"]
        external = fixture["externalReplacement"]
        restore_replacement, restore_probe = retarget(checkout, fixture, self.external)
        state = {}
        try:
            try:
                state["moduleGraph"] = go_status(args.go, checkout / fixture["clientLane"]["root"],
                                                 self.offline(None, "external"),
                                                 ["list", "-m", "-json", "-e=false", "-mod=readonly", "all"],
                                                 args.timeout)
                if state["moduleGraph"]["exitCode"]:
                    raise Blocked("the external API replacement lacks offline module inputs or checksums")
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
        self.result["oracle"]["external"] = {key: state[key] for key in ("answers", "runtime", "moduleGraph",
                                                                         "cleanDiagnostics", "restoredDiagnostics")}

    def membership_states(self):
        args, changes, checkout = self.args, self.fixture["workspaceChanges"], self.trees["w"]
        work = checkout / "go.work"
        remove = changes["removeUse"]
        original = replace_once(work, remove["before"], "")
        try:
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
                                               "removedMainModules": tree.mainModules, "unavailableSDK": unavailable,
                                               "checksumSDK": checksums}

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
        except (Blocked, subprocess.SubprocessError) as error:
            row.update(status="BLOCKED", reason=str(error))
        except (EOFError, TimeoutError, RuntimeError, KeyError, TypeError, ValueError) as error:
            # After the oracle preflight, a protocol or payload error belongs to the candidate.
            row.update(status="FAIL", reason=f"{type(error).__name__}: {error}")
        except OSError as error:
            row.update(status="BLOCKED", reason=f"{type(error).__name__}: {error}")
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
        peer = stack.enter_context(product.client(self.lane.root, LANE_PROFILE))
        observed = product.awaited(peer, self.lane, self.lane_oracle)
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
        with product.client(self.c_lane.root, LANE_PROFILE) as old:
            row["baseline"] = product.awaited(old, self.c_lane, self.lane_oracle)
            self.check_unaffected("external baseline", mutation=False)
            restore_replacement, restore_probe = retarget(self.trees["c"], fixture, self.external)
            restored = False
            try:
                # A replacement change is configuration: the old connection retires, a new one sees it.
                outcome = product.existing(old, state.tree, self.lane_queries)
                row["oldConnection"] = {key: outcome.get(key) for key in ("kind", "code")}
                status, reason = retired_verdict(outcome, pick(state.answers, lane_ids))
                if status != "PASS":
                    raise navigation.CandidateFailure(f"after the replacement change: {reason}")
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
        with product.client(state.tree.root, LANE_PROFILE) as peer:
            first = product.awaited(peer, state.tree, state.answers)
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
            (kind, code, result), closed = agent.tool("go_diagnostics", {"files": [str(probe)]})
            if kind != "ok" or closed:
                raise navigation.CandidateFailure(f"native diagnostics failed: {kind} {code}")
            text = diagnostics_text(result)
            if external["diagnostic"] in text:
                raise navigation.CandidateFailure("native diagnostics still report the sentinel as undefined")
            before = overlays.tree_digest(self.trees["c"]), overlays.tree_digest(self.external)
            source, code, detail = overlays.tool_failure(agent.call_tool("go_rename_symbol", {
                "file": str(sentinel), "symbol": external["rename"]["symbol"],
                "new_name": external["rename"]["newName"]}))
            after = overlays.tree_digest(self.trees["c"]), overlays.tree_digest(self.external)
        refusal = {"source": source, "code": code, "text": detail}
        if not overlays.permission_refused(refusal):
            raise navigation.CandidateFailure(f"a rename inside the external dependency root was not refused: {refusal}")
        if before != after:
            raise navigation.CandidateFailure("the refused dependency rename changed a file")
        self.product.count("refused")
        return {"diagnosticsSHA256": hashlib.sha256(text.encode()).hexdigest(), "rename": refusal}

    def workspace_membership(self, row):
        product, changes, state = self.product, self.fixture["workspaceChanges"], self.states["membership"]
        checkout = self.trees["w"]
        work = checkout / "go.work"
        with product.client(checkout, WORKSPACE_PROFILE) as old:
            row["baseline"] = product.awaited(old, self.w_ws, self.ws_oracle)
            if "workspace" in self.sessions and \
                    row["baseline"]["context"]["identity"]["contextId"] == self.sessions["workspace"][3]["contextId"]:
                raise navigation.CandidateFailure("a linked worktree shares the prepared checkout's context")
            original = replace_once(work, changes["removeUse"]["before"], "")
            try:
                outcome = product.existing(old, state.removed)
                row["oldConnection"] = {key: outcome.get(key) for key in ("kind", "code")}
                status, reason = retired_verdict(outcome, state.removedAnswers)
                if status != "PASS":
                    raise navigation.CandidateFailure(f"after removing a use entry: {reason}")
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
        budget = json.loads(self.args.budget.read_text(encoding="utf-8")) if self.args.budget else None
        self.result["metrics"] = {"lifetimes": self.result["lifetimes"], "recoveryMs": self.recovery}
        self.result[PERFORMANCE] = performance_verdict(budget, observed, scale.digest(self.args.broker))
        verdicts = dict(self.result["scenarios"], **{UNAFFECTED: self.result["unaffected"],
                                                     PERFORMANCE: self.result[PERFORMANCE]})
        self.result["criteria"] = criteria(verdicts)
        self.result["semanticStatus"] = combine(
            [self.result["scenarios"].get(name, {}).get("status") for name in SCENARIOS] + [status])
        failed = {name: row["reason"] for name, row in self.result["criteria"].items() if row["status"] != "PASS"}
        self.result.update(status=combine(row["status"] for row in self.result["criteria"].values()),
                           reason="; ".join(f"{name}: {text}" for name, text in failed.items()) or None)


def run(args, work, result):
    fixture = load_fixture()
    modules = check_catalog(fixture)
    result["fixture"] = {"sha256": scale.digest(FIXTURE)}
    campaign = Campaign(args, work, fixture, modules, result)
    with ExitStack() as stack:
        campaign.bind(stack)
        campaign.disposable(stack)
        campaign.state_oracles()
        campaign.run_product()
        result["checkouts"]["disposable"] = {name: {"baselineSHA256": digest,
                                                    "afterSHA256": guard.snapshot_checkout(campaign.trees[name])["sha256"]}
                                             for name, digest in campaign.baselines.items()}
    campaign.finish()
    result.update(stage="complete", corpus=fixture["corpus"], sourceRevision=fixture["revision"],
                  candidateSHA256=scale.digest(args.broker), scopeSHA256=scale.digest(args.scope),
                  oracleSHA256=scale.digest(args.oracle), serviceLimits={"maxContexts": 24, "maxInitializing": 6})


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
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    return args


def main(argv):
    args = parse_args(argv)
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.manifest = args.manifest.resolve(strict=True)
    if args.log_dir:
        args.log_dir.mkdir(parents=True, exist_ok=True)
    # Raised limits keep retired contexts of the mutation steps from turning into capacity refusals.
    args.frontend, args.extended, args.mode = "indexed", True, "wall"
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "scenarios": {}}
    try:
        with tempfile.TemporaryDirectory(prefix="si-etcd-") as directory:
            run(args, Path(directory).resolve(), result)
    except (navigation.CandidateFailure, guard.EvidenceError) as error:
        result.update(status="FAIL", reason=str(error))
    except (restart.Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError,
            subprocess.SubprocessError) as error:
        result.update(status="BLOCKED", reason=f"{result['stage']}: {error}")
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
