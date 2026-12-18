"""Qualify Ptah's released and local nested-module workspaces (#241).

The driver binds the pinned Ptah source to its qualified released-profile
oracle and creates two disposable worktrees at that revision. Worktree A gets
the recorded three-module go.work; sibling B keeps the released graph. Both
belong to one Git-discovered project whose profile discovers go.work per
worktree, so the registration stays frozen while workspace membership
changes. Steps over A's workspace read one union of the released and nested
profiles' prepared module caches, which the driver first fills online with
the modules A's selection needs; everything after that runs offline.
Independent private-gopls oracles are captured for every valid source state
before the daemon starts. The product then has to match them through one
daemon across body-only, rename and invalid exported-API edits, the repair,
workspace removal and an artifact-store restart. Nested modules are opened
as their own contexts with tests included and excluded. A wrong successful
answer is FAIL; a fixture or environment that cannot exercise the story is
BLOCKED, never PASS.
"""

import argparse
from contextlib import ExitStack, contextmanager
from copy import deepcopy
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

import acceptance_capacity as capacity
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


FIXTURE = oracle.ACCEPTANCE_SOURCES.with_name("acceptance-ptah-workspace.json")
TRANSIENT = ("not_ready", "stale_generation", "timeout")
# mcp_answers requires one generation per pass; an edit observed between two
# queries of the same pass is retried like a transient refusal.
GENERATION_RACES = ("changed index generation", "generation changed during")
LOAD_FAILURE = restart.LOAD_FAILURE
NESTED = {"providerSDK": "provider-sdk", "sqlsyntax": "sqlsyntax"}
PROFILE_KEYS = ("released", "providerSDK", "providerSDKWithoutTests", "sqlsyntax", "sqlsyntaxWithoutTests")
WORKSPACE_MODULES = [".", "provider-sdk", "sqlsyntax"]
PHASES = ("baseline", "dependencyEdit", "bodyEdit", "rename", "invalidAPI", "repair", "workspaceRemoved", "restart",
          "workspaceRepeat")
REVISION = re.compile(r"[0-9a-f]{40}")
# After a retired-binding error the old connection is watched this long, and
# at least once more, so a later answer from the old state is still caught.
# Every request in the watch ends by its cutoff.
RETIRED_WATCH_SECONDS = 10
# An MCP client must exit with status 0 this long after its input closes.
CLIENT_EXIT_SECONDS = 2
# Offline Go commands read neither VCS mirrors nor the checksum database cache
# (GOPROXY and GOSUMDB are off), and both hold files that change in place.
UNSHARED_CACHE = (("cache", "vcs"), ("cache", "download", "sumdb"))


class Blocked(restart.Blocked):
    """The prepared fixture cannot exercise this story."""


def relative_path(name):
    if not isinstance(name, str) or not name:
        return False
    path = Path(name)
    return not path.is_absolute() and ".." not in path.parts and path.as_posix() == name


def frozen_edit(edit, authority):
    return (isinstance(edit, dict) and edit.get("file") in authority and isinstance(edit.get("before"), str)
            and isinstance(edit.get("after"), str) and bool(edit["before"]) and edit["before"] != edit["after"])


def load_fixture(path=FIXTURE):
    """Read the frozen fixture and check it against the pinned profile and query catalogs."""
    fixture = json.loads(path.read_text(encoding="utf-8"))
    if (fixture.get("format") != 1 or fixture.get("corpus") != "ptah-current"
            or not isinstance(fixture.get("revision"), str) or not REVISION.fullmatch(fixture["revision"])
            or type(fixture.get("maxRecoveryMs")) is not int or fixture["maxRecoveryMs"] <= 0
            or type(fixture.get("warmRepeats")) is not int or not 1 <= fixture["warmRepeats"] <= 20):
        raise ValueError("invalid Ptah workspace fixture manifest")
    authority = fixture.get("editAuthority")
    if (not isinstance(authority, list) or not authority or authority != sorted(set(authority))
            or not all(relative_path(name) for name in authority)):
        raise ValueError("invalid Ptah workspace edit authority")
    workspace = fixture.get("workspace")
    if (not isinstance(workspace, dict) or workspace.get("file") != "go.work" or "go.work" not in authority
            or workspace.get("modules") != WORKSPACE_MODULES or not isinstance(workspace.get("content"), str)
            or not workspace["content"].endswith("\n")):
        raise ValueError("the Ptah fixture must record the complete generated workspace")
    queries = fixture.get("queries")
    if not isinstance(queries, dict) or queries.keys() != {"root", *NESTED}:
        raise ValueError("the Ptah fixture must name root and nested-module queries")
    if not all(isinstance(group, list) and group and all(isinstance(name, str) for name in group)
               for group in queries.values()):
        raise ValueError("the Ptah fixture queries must be nonempty lists of identifiers")
    names = [name for group in queries.values() for name in group]
    if len(names) != len(set(names)):
        raise ValueError("the Ptah fixture queries must be distinct")
    for field in ("releasedDefinitions", "localDefinitions"):
        definitions = fixture.get(field)
        if (not isinstance(definitions, dict) or definitions.keys() != set(queries["root"])
                or any(not isinstance(value, list) or len(value) != 2 or not relative_path(value[1])
                       for value in definitions.values())):
            raise ValueError(f"the Ptah fixture must pin {field} for every root query")
    if (any(value[0] != "modcache" for value in fixture["releasedDefinitions"].values())
            or any(value[0] != "checkout" for value in fixture["localDefinitions"].values())):
        raise ValueError("released definitions must name the module cache and local ones the checkout")
    if not frozen_edit(fixture.get("bodyEdit"), authority):
        raise ValueError("invalid frozen body-only edit")
    invalid = fixture.get("invalidAPIEdit")
    if (not frozen_edit(invalid, authority) or not relative_path(invalid.get("diagnosticFile"))
            or not isinstance(invalid.get("diagnostic"), str) or not invalid["diagnostic"]
            or not isinstance(invalid.get("errorCodes"), list) or not invalid["errorCodes"]
            or set(invalid["errorCodes"]) & set(TRANSIENT)):
        raise ValueError("invalid frozen exported-API edit")
    rename = fixture.get("rename")
    if (not isinstance(rename, dict) or rename.get("file") not in authority
            or rename.get("query") not in queries["providerSDK"]
            or not isinstance(rename.get("token"), str) or not isinstance(rename.get("anchor"), str)
            or not rename["token"] or rename["anchor"].count(rename["token"]) != 1
            or not isinstance(rename.get("newName"), str) or rename["newName"] in ("", rename["token"])
            or not isinstance(rename.get("expectedFiles"), list)
            or rename["expectedFiles"] != sorted(set(rename["expectedFiles"]))
            or not set(rename["expectedFiles"]) <= set(authority) or rename["file"] not in rename["expectedFiles"]):
        raise ValueError("invalid frozen rename proposal")
    dependency = fixture.get("dependencyRename")
    if (not isinstance(dependency, dict) or dependency.get("query") not in queries["root"]
            or not isinstance(dependency.get("newName"), str) or not dependency["newName"]):
        raise ValueError("invalid frozen dependency rename")
    check_catalog(fixture)
    return fixture


def check_catalog(fixture):
    """Require the fixture's profiles and queries to be the pinned campaign cells they name."""
    named = fixture.get("profiles")
    if not isinstance(named, dict) or named.keys() != set(PROFILE_KEYS):
        raise ValueError("the Ptah fixture must name its released and nested-module profiles")
    source = {"corpus": fixture["corpus"]}
    catalog = {query["id"]: query for query in profiles.corpus_queries(fixture["corpus"])}
    queries = fixture["queries"]
    if any(name not in catalog for group in queries.values() for name in group):
        raise ValueError("the Ptah fixture names an unknown campaign query")
    recipe, modules, selected = profiles.load_recipe(source, named["released"])
    if (modules != ["."] or recipe["workspace"] != "off"
            or not set(queries["root"]) <= {query["id"] for query in selected}
            or any(catalog[name]["module"] != "." or catalog[name]["operations"] != ["definition"]
                   for name in queries["root"])):
        raise ValueError("the root queries must be released-profile dependency definitions")
    if catalog[fixture["rename"]["query"]]["scope"] == "test":
        raise ValueError("the rename query must be a nested SDK workspace query")
    refusals = fixture.get("testRefusals")
    if not isinstance(refusals, dict):
        raise ValueError("the Ptah fixture must preregister its test-source refusals")
    for key, module in NESTED.items():
        included, nested_modules, selected = profiles.load_recipe(source, named[key])
        excluded, _, excluded_selected = profiles.load_recipe(source, named[key + "WithoutTests"])
        tests = [name for name in queries[key] if catalog[name]["scope"] == "test"]
        if (nested_modules != [module] or included["root"] != module or included["workspace"] != "off"
                or not included["indexTests"] or excluded["indexTests"] or excluded["root"] != module
                or {query["id"] for query in selected} != set(queries[key]) or len(tests) != 1
                or {query["id"] for query in excluded_selected} != set(queries[key]) - set(tests)
                or any(catalog[name]["module"] != module for name in queries[key])):
            raise ValueError(f"the {module} profiles must select exactly the fixture's nested-module queries")
        wanted = {tests[0]: refusals.get(tests[0])}
        if (wanted[tests[0]] != "unsupported_index_query" or excluded.get("indexedRefusals") != wanted
                or excluded.get("hybridRefusals") != wanted):
            raise ValueError(f"the {module} test-excluded profile must preregister the test refusal")
    if set(refusals) != {name for key in NESTED for name in queries[key] if catalog[name]["scope"] == "test"}:
        raise ValueError("the Ptah fixture refuses a query outside the nested-module tests")


def replace_once(path, before, after):
    """Apply one frozen byte replacement and return the original bytes."""
    original = path.read_bytes()
    old, new = before.encode(), after.encode()
    if not old or old == new or original.count(old) != 1:
        raise ValueError(f"the frozen mutation does not occur exactly once in {path.name}")
    path.write_bytes(original.replace(old, new))
    return original


def restore(path, original):
    path.write_bytes(original)


def restore_files(root, files):
    for name, content in files.items():
        restore(root / name, content)


def selection_filters(directories):
    """Directory filters for an anchor-package selection, as prepare-profile writes them."""
    return ["-", *(f"+{item}" for item in directories)] if directories and directories != ["."] else []


def pick(answers, names):
    return {name: answers.get(name) for name in names}


def expected_definition_paths(answers):
    """Return the one definition path for each query that asks for one."""
    result = {}
    for query, operations in answers.items():
        if "definition" not in operations:
            continue
        paths = {tuple(span[:2]) for span in operations["definition"]}
        if len(paths) != 1:
            raise ValueError(f"{query} has {len(paths)} definition paths")
        result[query] = list(paths.pop())
    return result


def boundary_verdict(released, local, sibling, fixture):
    """Judge released and local resolution and the sibling's isolation on the root queries."""
    names = fixture["queries"]["root"]
    released, local, sibling = (pick(answers, names) for answers in (released, local, sibling))
    if any(value is None for answers in (released, local, sibling) for value in answers.values()):
        return "FAIL", "a root query has no recorded answer"
    try:
        released_paths = expected_definition_paths(released)
        local_paths = expected_definition_paths(local)
    except ValueError as error:
        return "FAIL", str(error)
    for query, wanted in fixture["releasedDefinitions"].items():
        if released_paths.get(query) != wanted:
            return "FAIL", f"{query} did not resolve to the released dependency: {released_paths.get(query)}"
    for query, wanted in fixture["localDefinitions"].items():
        if local_paths.get(query) != wanted:
            return "FAIL", f"{query} did not resolve to the local workspace: {local_paths.get(query)}"
    if sibling != released:
        return "FAIL", "the released sibling did not keep the released dependency graph"
    return "PASS", None


def refusal_verdict(rows, fixture):
    """Judge the resident, new indexed and hybrid results during the invalid exported-API state."""
    allowed = set(fixture["invalidAPIEdit"]["errorCodes"])
    for frontend in ("resident", "indexed", "hybrid"):
        observed = rows.get(frontend)
        if not isinstance(observed, dict):
            return "FAIL", f"no {frontend} result was recorded for the invalid workspace"
        if observed.get("fallback"):
            return "FAIL", f"{frontend} fell back to native navigation for a loading failure"
        if observed.get("outcome") != "REFUSED" or observed.get("errorCode") not in allowed:
            return "FAIL", f"{frontend} returned an unexpected invalid-workspace result: {observed}"
    return "PASS", None


def test_scope_verdict(observed, fixture):
    """Judge each nested module's test-inclusive answers and its test-excluded refusals."""
    if not isinstance(observed, dict) or observed.keys() != set(NESTED):
        return "FAIL", "the nested-module evidence does not cover provider-sdk and sqlsyntax"
    catalog = {query["id"]: query for query in profiles.corpus_queries(fixture["corpus"])}
    for module, rows in observed.items():
        tests = [name for name in fixture["queries"][module] if catalog[name]["scope"] == "test"]
        if [rows.get("query")] != tests:
            return "FAIL", f"{module} recorded a different test query"
        included = rows.get("included") or {}
        if included.get("matchesOracle") is not True or included.get("mainModules") != 1:
            return "FAIL", f"{module}'s test-inclusive context differs from its oracle or main module"
        wanted = {"outcome": "REFUSED", "errorCode": fixture["testRefusals"][rows["query"]], "fallback": False}
        for frontend in ("indexed", "hybrid"):
            row = rows.get(frontend) or {}
            if any(row.get(key) != value for key, value in wanted.items()):
                return "FAIL", f"{module}'s {frontend} test refusal differs: {row}"
    return "PASS", None


def retired_verdict(outcomes):
    """Judge every reply of an existing connection after a change.

    The connection may wait while not ready, follow the new state, or end with
    a retired-binding error. After such an error every later reply must be
    another retired-binding error or the current answer, and there must be at
    least one later reply. An answer from the old state always fails. A
    request that is still open at the cutoff ends the outcomes unanswered;
    that is FAIL unless a reply already followed the retired-binding error.
    """
    if not outcomes:
        return "FAIL", "the existing connection was not asked"
    retired_at = None
    for index, outcome in enumerate(outcomes):
        kind, code = outcome.get("kind"), outcome.get("code")
        if kind == "ok":
            if outcome.get("matches") is not True:
                return "FAIL", "the existing connection answered from a previous source state"
        elif kind == "unanswered":
            if retired_at is None:
                return "FAIL", "the existing connection did not reply before the deadline"
            if index == retired_at + 1:
                return "FAIL", "the existing connection did not reply within the watch after a retired-binding error"
        elif kind == "invalid":
            return "FAIL", ("the existing connection returned an answer outside the current source state: "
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


def repaired_verdict(outcomes, before, repaired):
    """Judge the existing connection after the repair restored the bytes it last answered from.

    The repaired answers equal the pre-edit ones, so a matching answer alone
    could come from the pre-edit generation. An answer from the pre-edit
    context must come from a later generation, as after the body edit and
    the rename. An answer from another context must come from the context
    that served the new connection after the repair; generations of
    different contexts are not compared. The retired-binding path of
    retired_verdict stays valid.
    """
    status, reason = retired_verdict(outcomes)
    if status != "PASS" or outcomes[-1].get("kind") != "ok":
        return status, reason
    identity = outcomes[-1].get("identity") or {}
    if identity.get("contextId") == before["contextId"]:
        if type(identity.get("generation")) is not int or identity["generation"] <= before["generation"]:
            return "FAIL", "the existing connection answered from its generation before the exported-API edit"
    elif identity.get("contextId") != repaired["contextId"]:
        return "FAIL", "the existing connection answered from a context that the repaired connection does not use"
    return "PASS", None


def proposed_changes(edit):
    """Return the entries of a WorkspaceEdit that would change a file; an empty edit proposes nothing."""
    return [entry for entry in overlays.edit_entries(edit) if entry[0] != "text" or entry[3]]


def dependency_edit_verdict(reply, unchanged):
    """A rename whose declaration lives in the released module cache must not produce a proposal."""
    if not unchanged:
        return "FAIL", "the dependency rename changed the checkout or module cache"
    if not isinstance(reply, dict) or ("error" not in reply and "result" not in reply):
        return "FAIL", "the dependency rename got no reply"
    if "error" in reply or reply.get("result") is None:
        return "PASS", None
    result = reply["result"]
    if not isinstance(result, dict):
        return "FAIL", "the dependency rename returned a result that is not a WorkspaceEdit"
    if proposed_changes(result):
        return "FAIL", "the dependency rename returned an edit proposal"
    return "PASS", None


def renamed_queries(queries, fixture):
    """Move the frozen rename query's anchor to the renamed symbol."""
    saved = fixture["rename"]
    result = deepcopy(queries)
    hits = 0
    for query in result:
        if query["id"] == saved["query"]:
            if query["token"] != saved["token"] or query["anchor"].count(saved["token"]) != 1:
                raise ValueError("the rename query does not name the renamed symbol once")
            query["anchor"] = query["anchor"].replace(saved["token"], saved["newName"])
            query["token"] = saved["newName"]
            hits += 1
    if hits != 1:
        raise ValueError("the rename query is not part of the selected queries")
    return result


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


def reduce_result(result, fixture):
    """Recheck the recorded semantic evidence before a PASS is written."""
    missing = [name for name in ("releasedOracle", "localOracle", "nestedModules", "checkouts", *PHASES)
               if name not in result]
    if missing:
        return {"status": "BLOCKED", "reason": "missing evidence: " + ", ".join(missing), "checks": {}}
    checks = {
        "boundary": boundary_verdict(result["releasedOracle"], result["localOracle"],
                                     result["baseline"].get("sibling", {}).get("answers", {}), fixture),
        "nestedModules": test_scope_verdict(result["nestedModules"], fixture),
        "invalidAPI": refusal_verdict(result["invalidAPI"].get("refusals", {}), fixture),
    }
    for phase in PHASES:
        if result[phase].get("status") != "PASS":
            checks[phase] = ("FAIL", result[phase].get("reason") or f"{phase} did not pass")
    elapsed = result["repair"].get("elapsedMs")
    if type(elapsed) not in (int, float) or not 0 <= elapsed <= fixture["maxRecoveryMs"]:
        checks["recovery"] = ("FAIL", "the repair exceeded the frozen recovery budget")
    store = result["restart"]
    if type(store.get("storeHits")) is not int or store["storeHits"] <= 0 or store.get("storeErrors") != 0:
        checks["restartStore"] = ("FAIL", "the cache-preserving restart did not restore clean artifacts")
    checkouts = result["checkouts"]
    for name in ("repository", "sibling"):
        observed = checkouts.get(name) or {}
        if not observed.get("beforeSHA256") or observed.get("beforeSHA256") != observed.get("afterSHA256"):
            checks[name + "Checkout"] = ("FAIL", f"the {name} checkout changed")
    generated = checkouts.get("generated") or []
    removed = {"status": "PASS", "changes": dict.fromkeys(generated, "removed"), "remaining": []}
    if "go.work" not in generated or checkouts.get("worktreeA") != removed:
        checks["worktreeA"] = ("FAIL", "worktree A changed outside the generated workspace inputs, "
                                       "or a generated input was rewritten or left in place instead of removed")
    failed = {name: reason for name, (status, reason) in checks.items() if status != "PASS"}
    return {"status": "FAIL" if failed else "PASS",
            "reason": "; ".join(f"{key}: {value}" for key, value in failed.items()) or None,
            "checks": {name: status for name, (status, _) in checks.items()}}


def git_environment():
    """The caller's environment for git, without system or global configuration.

    Every GIT_ variable is dropped: a caller's GIT_DIR, GIT_WORK_TREE or
    GIT_INDEX_FILE, as during a bisect, would point git at another repository.
    """
    environment = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    return dict(environment, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


def nested_scope(path, fixture, key, source, repository, base):
    """Read a nested profile's prepared scope and bind it to this source, its fixture profile and the catalog."""
    name, module = fixture["profiles"][key], NESTED[key]
    spec = json.loads(path.read_text(encoding="utf-8"))
    preparation = json.loads((path.parent / "preparation.json").read_text(encoding="utf-8"))
    original = spec.get("original") if isinstance(spec.get("original"), dict) else {}
    roots = original.get("roots")
    if isinstance(roots, dict) and all(isinstance(value, str) for value in roots.values()):
        roots = {identity: Path(value).resolve() for identity, value in roots.items()}
    cache = spec.get("moduleCache")
    problems = []
    if preparation.get("status") != "PASS" or preparation.get("scopeSHA256") != scale.digest(path):
        problems.append("its preparation record did not pass or describes another scope")
    if preparation.get("corpus") != source["corpus"]:
        problems.append(f"it was prepared for corpus {preparation.get('corpus')!r}")
    if preparation.get("sourceRevision") != source["revision"]:
        problems.append(f"it was prepared at revision {preparation.get('sourceRevision')!r}")
    if spec.get("profileID") != name or preparation.get("profile") != name:
        problems.append(f"it is profile {spec.get('profileID')!r}, not {name!r}")
    if spec.get("profileManifestSHA256") != scale.manifest_entry_digest(profiles.PROFILES, source["corpus"]):
        problems.append("its profile digest differs from the current catalog")
    if roots != {"checkout": (repository / module).resolve(), "repository": repository}:
        problems.append("it reads another prepared checkout")
    if original.get("workspace") != "off" or spec.get("target") != base.get("target"):
        problems.append("its workspace or target differs from the released profile's")
    if not isinstance(cache, str) or not Path(cache).is_dir():
        problems.append("its module cache is missing")
    if problems:
        raise Blocked(f"the {name} scope does not belong to this run: {'; '.join(problems)}")
    return spec


def module_caches(base, scopes):
    """The released profile's module cache, then each nested profile's, without repeats."""
    caches = []
    for spec in (base, *scopes.values()):
        cache = Path(spec["moduleCache"]).resolve(strict=True)
        if not cache.is_dir():
            raise Blocked(f"a prepared module cache is not a directory: {cache.name}")
        if cache not in caches:
            caches.append(cache)
    return caches


def same_bytes(first, second):
    if os.path.samefile(first, second):
        return True
    if first.stat().st_size != second.stat().st_size:
        return False
    with first.open("rb") as left, second.open("rb") as right:
        while True:
            chunk = left.read(1 << 20)
            if chunk != right.read(1 << 20):
                return False
            if not chunk:
                return True


def linkable(relative):
    """Whether the union may hard-link this module cache file.

    Go never writes an extracted module file or a downloaded zip in place:
    it extracts a module once and saves a zip under a temporary name that it
    renames. In cache/download it edits each version list in place, rewrites
    a missing or damaged zip hash in place (checkMod, then hashZip), and
    opens lock files for writing. Those files are small, so every file there
    except the zip is copied instead of being judged one by one.
    """
    parts = relative.parts
    return parts[0] != "cache" or (parts[:2] == ("cache", "download") and relative.suffix == ".zip")


def union_module_cache(caches, target):
    """Merge prepared module caches into the new directory target without changing them.

    Extracted module files and zips are hard-linked where the file system
    allows it and copied otherwise. The download metadata next to the zips
    is always copied, so a Go command that rewrites it in place changes only
    the union. Module path and version name every entry, so a file present
    in several caches must have the same bytes. Different bytes, a symbolic
    link or an interrupted extraction is BLOCKED. Each module's version list
    names the versions its cache holds, so the lists are merged instead.
    """
    target.mkdir()
    counts = {"linked": 0, "copied": 0, "metadata": 0, "shared": 0, "versionLists": 0}
    lists = {}
    for cache in caches:
        for directory, names, entries in os.walk(cache):
            base = Path(directory)
            relative = base.relative_to(cache)
            names[:] = [name for name in names if (relative / name).parts not in UNSHARED_CACHE]
            (target / relative).mkdir(exist_ok=True)
            for name in (*names, *entries):
                if (base / name).is_symlink() or restart.interrupted_cache_entry(relative / name):
                    raise Blocked(f"a prepared module cache holds a linked or interrupted entry: "
                                  f"{(relative / name).as_posix()}")
            for name in entries:
                source, destination = base / name, target / relative / name
                if name == "list" and base.name == "@v":
                    lines = source.read_text(encoding="utf-8").splitlines()
                    lists.setdefault(destination, set()).update(line.strip() for line in lines if line.strip())
                elif destination.exists():
                    if not same_bytes(source, destination):
                        raise Blocked(f"the prepared module caches hold different bytes for "
                                      f"{(relative / name).as_posix()}")
                    counts["shared"] += 1
                elif not linkable(relative / name):
                    shutil.copy2(source, destination)
                    counts["metadata"] += 1
                else:
                    try:
                        os.link(source, destination)
                        counts["linked"] += 1
                    except OSError:
                        shutil.copy2(source, destination)
                        counts["copied"] += 1
    for destination, versions in lists.items():
        # A new file, never a link, so a later rewrite cannot reach a prepared cache.
        # Go sorts the versions when it reads the list.
        destination.write_text("".join(version + "\n" for version in sorted(versions)), encoding="utf-8")
        counts["versionLists"] += 1
    return counts


def private_caches(caches, work):
    """Copy each prepared module cache as the union is made, so Go's in-place writes reach only the copy.

    Any Go command that loads a module's packages can rewrite its zip hash
    in place (checkMod), so no step reads a prepared cache directly.
    """
    copies, counts = {}, []
    for index, cache in enumerate(caches):
        copies[cache] = work / f"modcache-{index}"
        counts.append(union_module_cache([cache], copies[cache]))
    return copies, counts


@contextmanager
def read_only_caches(caches):
    """Require every prepared module cache to keep its files, sizes, identities and times while the caller runs.

    Link counts are not compared, since the union and the private copies
    link the files. The caller gets a function that lists the paths changed
    so far, to check before the guard reports on exit.
    """
    before = [cache_files(cache) for cache in caches]

    def changed():
        paths = []
        for cache, files in zip(caches, before):
            after = cache_files(cache)
            paths += sorted(relative for relative in files.keys() | after.keys()
                            if relative not in files or relative not in after
                            or files[relative][:2] + files[relative][3:] != after[relative][:2] + after[relative][3:])
        return paths[:5]
    try:
        yield changed
    finally:
        if paths := changed():
            raise guard.EvidenceError(f"a prepared module cache changed: {paths}")


def served_tree(tree, cache):
    """The same selection as the daemon sees it, through the union module cache.

    Selected sources are identified relative to their root, so the oracle's
    answers and files still apply.
    """
    old = tree.scope.fixed["modcache"]

    def moved(path):
        return cache / path.relative_to(old) if path.is_relative_to(old) else path

    scope = oracle_test_scope.Scope(tree.scope.owned, dict(tree.scope.fixed, modcache=cache))
    scope.selected_aliases = {moved(alias): moved(physical) for alias, physical in tree.scope.selected_aliases.items()}
    return SimpleNamespace(**dict(vars(tree), env=dict(tree.env, GOMODCACHE=str(cache)), scope=scope))


@contextmanager
def worktrees(repository, revision, work, env, problems):
    """Add worktrees A and B outside the prepared checkout and always remove them again.

    Only A and B are removed, each by its exact path, so the repository's
    other worktree registrations, stale or not, are left alone. Cleanup
    problems are appended to problems instead of replacing the scenario's
    own outcome.
    """
    work.mkdir()
    added = []
    try:
        for name in ("a", "b"):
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
        for name in ("a", "b"):
            if (work / name).exists():
                try:
                    shutil.rmtree(work / name)
                except OSError as error:
                    problems.append(f"could not delete worktree {name}: {error.strerror or error}")
        try:
            listed = scale.git(repository, "worktree", "list", "--porcelain", "-z", env=env)
        except (OSError, subprocess.SubprocessError) as error:
            problems.append(f"git worktree list failed: {error}")
            listed = ""
        # A registration left by a failed remove or add is dropped by its exact path; with the
        # directory gone, git removes just that entry. Fields end with NUL, so a path may hold a
        # newline. Git may print a path differently from how it was given, such as C:/ on
        # Windows, so resolved paths are compared.
        owned = {(work / name).resolve() for name in ("a", "b")}
        for field in listed.split("\0"):
            left = field.removeprefix("worktree ")
            if field.startswith("worktree ") and Path(left).resolve() in owned:
                try:
                    scale.git(repository, "worktree", "remove", "--force", left, env=env)
                except (OSError, subprocess.SubprocessError) as error:
                    problems.append(f"the registration of worktree {Path(left).name} remains: {error}")


def relative_queries(prepared, names, prefix=Path(".")):
    _, selected = oracle.read_campaign_queries(prepared, names)
    result = deepcopy(selected)
    if prefix != Path("."):
        for query in result:
            query["file"] = Path(query["file"]).relative_to(prefix).as_posix()
    return result


def build_tree(args, base, work, repository, root, queries, gowork, modules, *, profile_id, tests=True):
    """Select one offline, dependency-closed profile over an owned checkout."""
    work.mkdir(parents=True)
    # campaign_environment creates its home inside this directory, not the directory itself.
    (work / "environment").mkdir()
    environment, fixed = oracle.campaign_environment(args.go, base, work / "environment", args.timeout)
    environment.update(GOWORK=str(gowork) if gowork else "off", GOCACHE=str(work / "build"))
    positive = [query for query in queries if tests or query["scope"] != "test"]
    origins = {Path(query["file"]).parent for query in positive}
    patterns, directories = profiles.local_dependency_scope(args.go, root, environment, origins, args.timeout,
                                                            tags=base["tags"], tests=tests)
    packages = oracle_test_scope.graph(args.go, root, dict(environment, GOCACHE=str(work / "scope-build")), patterns,
                                       base["tags"], args.timeout, tests=tests)
    scope = oracle_test_scope.Scope({"checkout": root}, fixed)
    files = scope.selected_sources(packages, tests)
    inactive = [query["id"] for query in positive if scope.identify(root / query["file"]) not in files]
    if inactive:
        raise Blocked(f"the {profile_id} selection omits query sources: {', '.join(inactive)}")
    main = profiles.main_modules(args.go, root, repository, environment, modules, args.timeout)
    spec = {key: base[key] for key in ("target", "moduleMode", "cgo", "tags")}
    spec.update(profileID=profile_id, indexTests=tests, warmRepeats=0, directoryFilters=selection_filters(directories),
                original={"roots": {"checkout": str(root)}, "workspace": environment["GOWORK"], "patterns": patterns})
    return SimpleNamespace(root=root, env=environment, scope=scope, files=files, queries=positive, spec=spec,
                           directories=directories, mainModules=main, packages=len(packages))


def lsp_settings(tree):
    tags = tree.spec["tags"]
    return {"buildFlags": ["-tags=" + ",".join(tags)] if tags else [], "directoryFilters": tree.spec["directoryFilters"]}


def native_answers(args, tree, trace, queries=None, repeats=0):
    """Answer the queries through an independent private gopls over the tree's profile."""
    queries = tree.queries if queries is None else queries
    with guard.read_only_checkout(tree.root), \
            scale.lsp(args, tree.env, tree.root, "independent", None, trace.tree, profile_env={}) as peer:
        trace.call("initialize", peer.initialize, tree.root, options=lsp_settings(tree))

        def query_all():
            return {query["id"]: navigation.query(peer, tree.root, query, tree.scope, tree.files, trace)
                    for query in queries}

        first = query_all()
        navigation.repeat_navigation(repeats, trace, first, query_all)
        return first


def native_rename(args, tree, fixture):
    """Request the frozen rename from an independent private gopls without applying it."""
    saved = fixture["rename"]
    query = {"file": saved["file"], "anchor": saved["anchor"], "token": saved["token"]}
    _, position = oracle.query_point(tree.root, query)
    with guard.read_only_checkout(tree.root), \
            scale.lsp(args, tree.env, tree.root, "independent", None, None, profile_env={}) as peer:
        peer.initialize(tree.root, options=lsp_settings(tree))
        return peer.call("textDocument/rename", {"textDocument": {"uri": (tree.root / saved["file"]).as_uri()},
                                                 "position": position, "newName": saved["newName"]})


def proposal_files(proposal, root, fixture):
    """Check a rename proposal's shape and return the files it edits, or a problem."""
    if not isinstance(proposal, dict) or not proposed_changes(proposal):
        return None, "the rename proposal is empty"
    digest = overlays.tree_digest(root)
    problem = overlays.proposal_verdict(proposal, root, {}, digest, digest)
    if problem is not None:
        return None, f"the rename proposal is invalid: {problem}"
    entries = overlays.edit_entries(proposal)
    if any(kind != "text" for kind, _, _, _ in entries):
        return None, "the rename proposal carries a resource operation"
    names = sorted({overlays.uri_path(uri).relative_to(root.resolve()).as_posix() for _, uri, _, _ in entries})
    if names != fixture["rename"]["expectedFiles"]:
        return None, f"the rename proposal edits {names}, not {fixture['rename']['expectedFiles']}"
    return names, None


def apply_proposal(root, proposal, fixture):
    """Apply a checked rename proposal; return the original bytes and the resulting file digests."""
    names, problem = proposal_files(proposal, root, fixture)
    if problem is not None:
        raise navigation.CandidateFailure(problem)
    originals = {name: (root / name).read_bytes() for name in names}
    if not all(content.isascii() for content in originals.values()):
        raise Blocked("the harness applies LSP edits only to ASCII files")
    try:
        changed = overlays.apply_edit(root, proposal)
        if sorted(set(changed)) != names:
            raise navigation.CandidateFailure(f"applying the rename changed {changed}")
    except BaseException:
        restore_files(root, originals)
        raise
    return originals, {name: scale.digest(root / name) for name in names}


def native_check(args, tree, relative):
    checked = subprocess.run([str(args.backend), "check", "-severity=error", relative], cwd=tree.root, env=tree.env,
                             capture_output=True, text=True, timeout=args.timeout, check=False)
    return checked.returncode, checked.stdout, checked.stderr


def clean_check(args, tree, relative, diagnostic=None):
    """Require private gopls to report no error, or not the frozen one, for one file."""
    code, stdout, stderr = native_check(args, tree, relative)
    if code != 0 or (stdout.strip() if diagnostic is None else diagnostic in stdout + stderr):
        raise Blocked(f"private gopls reported an error diagnostic in {relative} for a valid source state")
    return {"file": relative, "exitCode": code, "errorDiagnostics": 0}


def frozen_diagnostic(args, tree, relative, text):
    code, stdout, stderr = native_check(args, tree, relative)
    output = stdout + stderr
    if text not in output:
        raise Blocked("private gopls did not report the frozen consumer diagnostic")
    return {"file": relative, "message": text, "exitCode": code,
            "outputSHA256": hashlib.sha256(output.encode()).hexdigest()}


def changes(before, after, allowances):
    """Return the comparison status and each changed path with its kind: added, removed or changed."""
    checked = guard.compare_checkouts(before, after, allowances)
    return checked["status"], {item["path"]: item["change"] for item in checked["changes"]}


def capture_states(args, fixture, local, baseline):
    """Capture private-gopls answers and diagnostics for each frozen edit, restoring A after each."""
    root, authority = local.root, fixture["editAuthority"]
    states = {}
    body = fixture["bodyEdit"]
    original = replace_once(root / body["file"], body["before"], body["after"])
    try:
        status, changed = changes(baseline, guard.snapshot_checkout(root), authority)
        if status != "PASS" or changed != {body["file"]: "changed"}:
            raise Blocked("the body-only edit changed unexpected files")
        with runtime.Trace() as trace:
            answers = native_answers(args, local, trace)
        states["bodyEdit"] = {"answers": answers, "diagnostics": clean_check(args, local, body["file"]),
                              "runtime": trace.record()}
    finally:
        restore(root / body["file"], original)
    proposal = native_rename(args, local, fixture)
    try:
        originals, digests = apply_proposal(root, proposal, fixture)
    except navigation.CandidateFailure as error:
        # This is the oracle's own proposal, so a mismatch blocks the run instead of failing goplsd.
        raise Blocked(f"private gopls rename differs from the frozen fixture: {error}") from error
    try:
        queries = renamed_queries(local.queries, fixture)
        with runtime.Trace() as trace:
            answers = native_answers(args, local, trace, queries)
        diagnostics = [clean_check(args, local, name) for name in fixture["rename"]["expectedFiles"]]
        states["rename"] = {"answers": answers, "files": digests, "diagnostics": diagnostics, "runtime": trace.record(),
                            "proposalSHA256": hashlib.sha256(json.dumps(proposal, sort_keys=True).encode()).hexdigest()}
    finally:
        restore_files(root, originals)
    invalid = fixture["invalidAPIEdit"]
    original = replace_once(root / invalid["file"], invalid["before"], invalid["after"])
    try:
        states["invalidAPI"] = {"diagnostic": frozen_diagnostic(args, local, invalid["diagnosticFile"],
                                                                invalid["diagnostic"])}
    finally:
        restore(root / invalid["file"], original)
    states["invalidAPI"]["restored"] = clean_check(args, local, invalid["diagnosticFile"], invalid["diagnostic"])
    if guard.snapshot_checkout(root)["sha256"] != baseline["sha256"]:
        raise Blocked("the oracle edits did not restore worktree A")
    return states


def options(args, store):
    return SimpleNamespace(**vars(args), artifact_store=store)


@contextmanager
def running_service(args, directory, environment, store, trace):
    with tempfile.TemporaryFile() as log, \
            scale_request_path.serve(options(args, store), directory, environment, log) as daemon, \
            trace.own(daemon.pid, "broker"):
        yield daemon


def profile_settings(tree, gowork, tests):
    return {"goos": tree.env["GOOS"], "goarch": tree.env["GOARCH"], "cgo": tree.env["CGO_ENABLED"], "gowork": gowork,
            "indexTests": tests, "tags": tree.spec["tags"], "buildFlags": [tree.env["GOFLAGS"]], "env": {}}


def register(args, directory, env, root, filters, profile_map, name):
    config = directory / f"project-{name}.json"
    scale.dump(config, {"root": str(root), "discovery": "git", "directoryFilters": filters, "profiles": profile_map})
    return scale_request_path.control(args, directory, env, "project", "add", "--config", config)


class ClientExit(RuntimeError):
    """An MCP client did not exit with status 0 once its input closed."""


@contextmanager
def client(args, directory, tree, frontend="indexed", profile="default"):
    """Attach one MCP client; after a body that completes, the client must exit cleanly.

    Closing its input asks the client to exit. scale.process terminates a
    client that has not exited after its own grace period and returns
    normally, so the exit is checked here: a client still running after
    CLIENT_EXIT_SECONDS, or one that exits with another status, raises
    ClientExit once it has been stopped.
    """
    role = f"ptah-{frontend}-{profile}"
    command = [args.broker, "mcp", "--root", tree.root, "--runtime-dir", directory, "--" + frontend,
               "--profile", profile]
    with scale.process(command, tree.env, tree.root, role, None) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=False)
        peer.initialize(tree.root)
        yield peer
        proc.stdin.close()
        try:
            proc.wait(timeout=CLIENT_EXIT_SECONDS)
        except subprocess.TimeoutExpired:
            pass
        code = proc.returncode
    if code is None:
        raise ClientExit(f"the {role} client was still running {CLIENT_EXIT_SECONDS} s after its input closed "
                         "and had to be terminated")
    if code != 0:
        raise ClientExit(f"the {role} client exited with status {code}")


def attached_client(stack, args, directory, tree, deadline, frontend="indexed", profile="default"):
    """Enter a client on stack, retrying the transient refusals (such as the init timeout) a cold daemon reports."""
    retries = []
    while True:
        try:
            return stack.enter_context(client(args, directory, tree, frontend, profile)), retries
        except (scale.RPCError, ValueError) as error:
            code = failure_code(error)
            if code not in TRANSIENT or time.monotonic() >= deadline:
                raise
            retries.append(code)
        time.sleep(.2)


def read_answers(peer, tree, trace, queries=None, frontend="indexed"):
    return navigation.mcp_answers(peer, tree.spec, frontend, tree.scope, tree.files, tree.root,
                                  tree.queries if queries is None else queries, trace)


def ready_answers(peer, tree, trace, deadline):
    """Read once the connection stops reporting transient refusals; the answer is judged by the caller."""
    retries = []
    while True:
        try:
            answers, context = read_answers(peer, tree, trace)
            return answers, context, retries
        except (scale.RPCError, ValueError) as error:
            code = failure_code(error)
            if code not in TRANSIENT or time.monotonic() >= deadline:
                raise
            retries.append(code)
        time.sleep(.2)


def check_scope(context, tree):
    reported = context["scope"].get("mainModules")
    if reported != len(tree.mainModules):
        raise navigation.CandidateFailure(f"{tree.spec['profileID']} reports {reported} main modules, "
                                          f"not {len(tree.mainModules)}")


def measure_profile(daemon, peer, tree, expected, repeats, deadline):
    """Record the first correct answer and warm rounds of one attached client."""
    with runtime.Trace() as trace, trace.own(daemon.pid, "broker"):
        answers, context, retries = ready_answers(peer, tree, trace, deadline)
        if answers != expected:
            raise navigation.CandidateFailure(f"{tree.spec['profileID']} differs from its independent oracle")
        check_scope(context, tree)
        navigation.repeat_navigation(repeats, trace, (answers, context), lambda: read_answers(peer, tree, trace))
    recorded = trace.record()
    return {"status": "PASS", "answers": answers, "context": context, "retries": retries,
            "metrics": runtime.navigation_metrics(recorded, answers, repeats), "runtime": recorded}


def await_answers(daemon, peer, tree, expected, deadline, *, queries=None, successor=None, same_context=None):
    """Retry transient refusals until the deadline; a wrong success or a missing successor generation fails.

    elapsedMs ends when the answer arrives, not when the trace stops sampling.
    """
    started, retries = time.monotonic(), []
    with runtime.Trace() as trace, trace.own(daemon.pid, "broker"):
        while True:
            try:
                answers, context = read_answers(peer, tree, trace, queries)
                answered = time.monotonic()
                break
            except (scale.RPCError, ValueError) as error:
                code = failure_code(error)
                if code not in TRANSIENT:
                    raise
                retries.append(code)
            if time.monotonic() >= deadline:
                raise navigation.CandidateFailure(f"saved navigation did not become ready: {retries[-5:]}")
            time.sleep(.2)
    identity = context["identity"]
    if answers != expected:
        raise navigation.CandidateFailure(f"a latest {tree.spec['profileID']} answer differs from the independent oracle")
    if successor is not None and (identity["contextId"] != successor["contextId"]
                                  or identity["generation"] <= successor["generation"]):
        raise navigation.CandidateFailure(f"{tree.spec['profileID']} did not publish a successor generation")
    if same_context is not None and identity["contextId"] != same_context["contextId"]:
        raise navigation.CandidateFailure(f"{tree.spec['profileID']} moved to another context")
    check_scope(context, tree)
    return {"status": "PASS", "context": context, "elapsedMs": (answered - started) * 1000,
            "retries": retries, "runtime": trace.record()}


def attach_answers(args, directory, daemon, tree, expected, since, deadline, tolerated=TRANSIENT):
    """Attach new clients until one answers; return the time from since to the first correct answer.

    The time is taken when the answer arrives, so the client's shutdown is
    not part of it. A client that answered and then failed to shut down is
    reported as such once its answer has been judged; it is never retried
    as a refusal.
    """
    retries = []
    with runtime.Trace() as trace, trace.own(daemon.pid, "broker"):
        while True:
            try:
                with ExitStack() as attached:
                    peer = attached.enter_context(client(args, directory, tree))
                    answers, context = read_answers(peer, tree, trace)
                    answered = time.monotonic()
                    # An error while reading still closes the client here; after an answer it closes below.
                    shutdown = attached.pop_all()
                break
            except (scale.RPCError, ValueError) as error:
                code = failure_code(error)
                if code not in tolerated:
                    raise
                retries.append(code)
            if time.monotonic() >= deadline:
                raise navigation.CandidateFailure(
                    f"a new {tree.spec['profileID']} connection did not recover: {retries[-5:]}")
            time.sleep(.2)
        try:
            shutdown.close()
            teardown = None
        except (EOFError, OSError, RuntimeError, subprocess.SubprocessError) as error:
            teardown = error
    if answers != expected:
        raise navigation.CandidateFailure(f"a new {tree.spec['profileID']} connection differs from the independent oracle")
    check_scope(context, tree)
    if teardown is not None:
        raise navigation.CandidateFailure(
            f"a new {tree.spec['profileID']} connection answered but did not shut down: {teardown}") from teardown
    return {"status": "PASS", "context": context, "elapsedMs": (answered - since) * 1000, "retries": retries,
            "runtime": trace.record()}


def refusal(peer, tree, query, frontend):
    """Ask every operation of one query and classify the replies as accepted or refused."""
    offset, _ = oracle.query_point(tree.root, query)
    prefix = "goplsd_index_" if frontend == "indexed" else "goplsd_"
    rows = {}
    for operation in query["operations"]:
        arguments = {"uri": (tree.root / query["file"]).as_uri(), "byteOffset": offset}
        if operation == "references":
            arguments["includeDeclaration"] = query["includeDeclaration"]
        try:
            response = peer.call("tools/call", {"name": prefix + operation, "arguments": arguments})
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


def attach_refusal(args, directory, tree, query, frontend):
    try:
        with client(args, directory, tree, frontend) as peer:
            return refusal(peer, tree, query, frontend)
    except scale.RPCError as error:
        return {"outcome": "REFUSED", "errorCode": error.failure, "fallback": False, "stage": "attach"}


def settled_refusal(probe, deadline):
    """Repeat a refusal probe while it reports a transient state."""
    attempts = []
    while True:
        row = probe()
        attempts.append(row.get("errorCode"))
        if row.get("errorCode") not in TRANSIENT or time.monotonic() >= deadline:
            return dict(row, attempts=attempts)
        time.sleep(.2)


class BoundedPeer:
    """Ends every call of peer by the monotonic time cutoff, sooner than the peer's own timeout if need be."""

    def __init__(self, peer, cutoff):
        self.peer, self.cutoff = peer, cutoff

    def call(self, method, params):
        timeout = self.peer.timeout
        self.peer.timeout = min(timeout, max(self.cutoff - time.monotonic(), 0))
        try:
            return self.peer.call(method, params)
        finally:
            self.peer.timeout = timeout


def connection_outcome(peer, tree, trace, expected, cutoff):
    """Ask an existing connection once, by cutoff; classify the reply and its context identity for retired_verdict."""
    try:
        answers, context = read_answers(BoundedPeer(peer, cutoff), tree, trace)
    except TimeoutError as error:
        return {"kind": "unanswered", "message": str(error)}
    except scale.RPCError as error:
        return {"kind": "error", "code": error.failure, "message": str(error)}
    except ValueError as error:
        code = failure_code(error)
        if code is None:
            # Locations outside the expected profile, such as the removed workspace's modules.
            return {"kind": "invalid", "message": str(error)}
        return {"kind": "error", "code": code, "message": str(error)}
    return {"kind": "ok", "matches": answers == expected, "identity": context.get("identity")}


def existing_connection(probe, deadline, watch=RETIRED_WATCH_SECONDS):
    """Probe an existing connection after a change and return every outcome.

    It waits while the connection is not ready and stops at the first answer.
    The first retired-binding error replaces the deadline with a cutoff watch
    seconds later, even past the deadline; the connection is asked until then,
    and at least once more. probe takes the current cutoff and must end its
    request by then, so the watch is a hard limit and a request still open at
    the cutoff ends the outcomes unanswered.
    """
    outcomes, retired = [], False
    while True:
        outcome = probe(deadline)
        outcomes.append(outcome)
        if outcome["kind"] != "error":
            return outcomes
        code = outcome["code"]
        if code in freshness.RETIRED:
            if not retired:
                retired, deadline = True, time.monotonic() + watch
            elif time.monotonic() >= deadline:
                return outcomes
        elif retired or code not in ("not_ready", "timeout") or time.monotonic() >= deadline:
            return outcomes
        time.sleep(.2)


def nested_module(args, work, tree, expected, test_query):
    """Open one nested module as its own context with tests included and excluded."""
    env = dict(tree.env, GOCACHE=str(work / "service-build"))
    observed = {"query": test_query["id"]}
    with restart.owned_runtime() as directory, runtime.Trace() as trace:
        with running_service(args, directory, env, None, trace):
            register(args, directory, env, tree.root, tree.spec["directoryFilters"],
                     {"default": profile_settings(tree, "off", True),
                      "without-tests": profile_settings(tree, "off", False)}, "nested")
            deadline = time.monotonic() + args.timeout
            with ExitStack() as clients:
                peer, attach = attached_client(clients, args, directory, tree, deadline)
                answers, context, retries = ready_answers(peer, tree, trace, deadline)
            observed["included"] = {"outcome": "ACCEPTED", "matchesOracle": answers == expected,
                                    "mainModules": context["scope"].get("mainModules"), "context": context,
                                    "retries": attach + retries}
            excluded = SimpleNamespace(**vars(tree))
            excluded.spec = dict(tree.spec, indexTests=False)
            for frontend in ("indexed", "hybrid"):
                with ExitStack() as clients:
                    peer, _ = attached_client(clients, args, directory, excluded, deadline, frontend, "without-tests")
                    observed[frontend] = refusal(peer, excluded, test_query, frontend)
    observed["runtime"] = trace.record()
    return observed


def dependency_rename(args, directory, tree, query, fixture, protected):
    """Ask B's editor to rename a symbol declared in the released module cache."""
    _, position = oracle.query_point(tree.root, query)
    before = guard.snapshot_checkout(tree.root)["sha256"], {str(path): scale.digest(path) for path in protected}
    editor = overlays.Editor(args, directory, tree.env, tree.root, "ptah-released-editor")
    try:
        editor.initialize()
        number = capacity.send_request(editor.peer, "textDocument/rename", {
            "textDocument": {"uri": (tree.root / query["file"]).as_uri()}, "position": position,
            "newName": fixture["dependencyRename"]["newName"]})
        replies, _ = capacity.await_replies(editor.peer, [number], args.timeout)
    finally:
        editor.close()
    reply = replies.get(number) or {}
    after = guard.snapshot_checkout(tree.root)["sha256"], {str(path): scale.digest(path) for path in protected}
    status, reason = dependency_edit_verdict(reply, before == after)
    error = reply.get("error") or {}
    return {"status": status, "reason": reason,
            "error": {key: error.get(key) for key in ("code", "message")} if error else None,
            "guardRefused": error.get("code") == -32603 and "workspace/version validation" in str(error.get("message"))}


def remove_workspace(root, generated):
    for name in generated:
        (root / name).unlink(missing_ok=True)


def recreate_workspace(root, inputs):
    for name, content in inputs.items():
        (root / name).write_bytes(content)


def remaining_entries(root, names):
    """The names that still have a file system entry below root of any kind, such as a directory or a dangling link.

    A checkout snapshot lists files and links only, so an empty directory
    left at a removed path would look removed there.
    """
    return [name for name in names if os.path.lexists(root / name)]


def worktree_a_after(baseline, root, generated):
    """Compare A with its baseline after the scenario and list generated paths that still exist.

    reduce_result requires every generated input removed and nothing left at its path.
    """
    status, changed = changes(baseline, guard.snapshot_checkout(root), generated)
    return {"status": status, "changes": changed, "remaining": remaining_entries(root, generated)}


def check_a(snapshot, baseline, allowances, expected, label):
    """Require exactly the expected changes in A, each path with its change kind."""
    status, changed = changes(baseline, snapshot, allowances)
    if status != "PASS" or changed != expected:
        raise navigation.CandidateFailure(f"{label} changed {changed} in worktree A")


def check_removed(root, baseline, allowances, generated):
    """Require the generated inputs removed from A, not rewritten or replaced by another kind of entry."""
    # Removed, not rewritten: a go.work with other bytes is still a workspace.
    check_a(guard.snapshot_checkout(root), baseline, allowances, dict.fromkeys(generated, "removed"),
            "the workspace removal")
    if remaining := remaining_entries(root, generated):
        raise navigation.CandidateFailure(f"the workspace removal left an entry at {remaining} in worktree A")


def first_lifetime(args, directory, daemon, fixture, trees, oracles, states, inputs, result):
    """Measure A and B, apply the frozen edits through one daemon, then remove A's workspace."""
    local, released, local_off = trees["local"], trees["released"], trees["localOff"]
    local_oracle, released_oracle = oracles["local"], oracles["released"]
    authority, baseline, timeout = fixture["editAuthority"], trees["baselineA"], args.timeout
    with ExitStack() as stack:
        deadline = time.monotonic() + timeout
        peer_a, attach_a = attached_client(stack, args, directory, local, deadline)
        peer_b, attach_b = attached_client(stack, args, directory, released, deadline)
        result["stage"] = "baseline"
        result["baseline"] = {"status": "PASS", "attachRetries": {"local": attach_a, "sibling": attach_b},
                              "local": measure_profile(daemon, peer_a, local, local_oracle, fixture["warmRepeats"],
                                                       deadline),
                              "sibling": measure_profile(daemon, peer_b, released, released_oracle,
                                                         fixture["warmRepeats"], deadline)}
        last_a = result["baseline"]["local"]["context"]["identity"]
        context_b = result["baseline"]["sibling"]["context"]["identity"]

        def sibling():
            return await_answers(daemon, peer_b, released, released_oracle, time.monotonic() + timeout,
                                 same_context=context_b)

        result["stage"] = "dependency edit"
        name = fixture["dependencyRename"]["query"]
        dependency = next(query for query in released.queries if query["id"] == name)
        # The daemon reads the union cache; with copies instead of links the released file is a separate one.
        targets = sorted({Path(cache) / fixture["releasedDefinitions"][name][1] for cache in trees["moduleCaches"]})
        result["dependencyEdit"] = dependency_rename(args, directory, released, dependency, fixture, targets)

        result["stage"] = "body edit"
        body = fixture["bodyEdit"]
        original = replace_once(local.root / body["file"], body["before"], body["after"])
        try:
            check_a(guard.snapshot_checkout(local.root), baseline, authority, {body["file"]: "changed"},
                    "the body-only edit")
            edited = await_answers(daemon, peer_a, local, states["bodyEdit"]["answers"], time.monotonic() + timeout,
                                   successor=last_a)
            unaffected = sibling()
        finally:
            restore(local.root / body["file"], original)
        restored = await_answers(daemon, peer_a, local, local_oracle, time.monotonic() + timeout,
                                 successor=edited["context"]["identity"])
        result["bodyEdit"] = {"status": "PASS", "edited": edited, "sibling": unaffected, "restored": restored}
        last_a = restored["context"]["identity"]

        result["stage"] = "rename"
        saved = fixture["rename"]
        _, position = oracle.query_point(local.root, {"file": saved["file"], "anchor": saved["anchor"],
                                                      "token": saved["token"]})
        editor = overlays.Editor(args, directory, local.env, local.root, "ptah-workspace-editor")
        try:
            editor.initialize()
            before = overlays.tree_digest(local.root)
            proposal = editor.peer.call("textDocument/rename", {
                "textDocument": {"uri": (local.root / saved["file"]).as_uri()}, "position": position,
                "newName": saved["newName"]})
            if overlays.tree_digest(local.root) != before:
                raise navigation.CandidateFailure("requesting the rename proposal changed worktree A")
        finally:
            editor.close()
        originals, digests = apply_proposal(local.root, proposal, fixture)
        try:
            if digests != states["rename"]["files"]:
                raise navigation.CandidateFailure("the goplsd rename proposal differs from the private gopls proposal")
            check_a(guard.snapshot_checkout(local.root), baseline, authority,
                    dict.fromkeys(saved["expectedFiles"], "changed"), "the applied rename")
            renamed = await_answers(daemon, peer_a, local, states["rename"]["answers"], time.monotonic() + timeout,
                                    queries=renamed_queries(local.queries, fixture), successor=last_a)
            unaffected = sibling()
        finally:
            restore_files(local.root, originals)
        restored = await_answers(daemon, peer_a, local, local_oracle, time.monotonic() + timeout,
                                 successor=renamed["context"]["identity"])
        result["rename"] = {"status": "PASS", "files": digests, "renamed": renamed, "sibling": unaffected,
                            "restored": restored,
                            "proposalSHA256": hashlib.sha256(json.dumps(proposal, sort_keys=True).encode()).hexdigest()}
        last_a = restored["context"]["identity"]

        result["stage"] = "invalid exported API"
        invalid = fixture["invalidAPIEdit"]
        probe = local.queries[0]
        original = replace_once(local.root / invalid["file"], invalid["before"], invalid["after"])
        try:
            check_a(guard.snapshot_checkout(local.root), baseline, authority, {invalid["file"]: "changed"},
                    "the exported-API edit")
            deadline = time.monotonic() + timeout
            rows = {"resident": settled_refusal(lambda: refusal(peer_a, local, probe, "indexed"), deadline)}
            for frontend in ("indexed", "hybrid"):
                rows[frontend] = settled_refusal(
                    lambda frontend=frontend: attach_refusal(args, directory, local, probe, frontend), deadline)
            unaffected = sibling()
        finally:
            restore(local.root / invalid["file"], original)
            repaired_at = time.monotonic()
        status, reason = refusal_verdict(rows, fixture)
        result["invalidAPI"] = {"status": status, "reason": reason, "probe": probe["id"], "refusals": rows,
                                "sibling": unaffected, "diagnostic": states["invalidAPI"]}
        if status != "PASS":
            raise navigation.CandidateFailure(reason)

        result["stage"] = "repair"
        repair = attach_answers(args, directory, daemon, local, local_oracle, repaired_at,
                                repaired_at + fixture["maxRecoveryMs"] / 1000, (*TRANSIENT, LOAD_FAILURE))
        with runtime.Trace() as trace:
            resident = existing_connection(
                lambda cutoff: connection_outcome(peer_a, local, trace, local_oracle, cutoff),
                time.monotonic() + timeout)
        status, reason = repaired_verdict(resident, last_a, repair["context"]["identity"])
        in_budget = repair["elapsedMs"] <= fixture["maxRecoveryMs"]
        repair.update(status="PASS" if in_budget and status == "PASS" else "FAIL", reason=reason,
                      maxRecoveryMs=fixture["maxRecoveryMs"], resident=resident, residentBefore=last_a)
        result["repair"] = repair
        if status != "PASS":
            raise navigation.CandidateFailure(f"after the repair: {reason}")
        check_a(guard.snapshot_checkout(local.root), baseline, authority, {}, "the restored scenario")

        result["stage"] = "workspace removal"
        remove_workspace(local.root, inputs)
        with runtime.Trace() as trace:
            old = existing_connection(
                lambda cutoff: connection_outcome(peer_a, local_off, trace, released_oracle, cutoff),
                time.monotonic() + timeout)
        status, reason = retired_verdict(old)
        if status != "PASS":
            result["workspaceRemoved"] = {"status": "FAIL", "reason": reason, "oldConnection": old}
            raise navigation.CandidateFailure(f"after workspace removal: {reason}")
        now = time.monotonic()
        reconnected = attach_answers(args, directory, daemon, local_off, released_oracle, now, now + timeout)
        result["workspaceRemoved"] = {"status": "PASS", "oldConnection": old, "reconnected": reconnected,
                                      "sibling": sibling()}
        check_removed(local.root, baseline, authority, inputs)


def second_lifetime(args, directory, daemon, env, trees, oracles, inputs, result):
    """After a cache-preserving restart, the original resolution returns and the workspace switch repeats."""
    local, released, local_off = trees["local"], trees["released"], trees["localOff"]
    now = time.monotonic()
    worktree_a = attach_answers(args, directory, daemon, local_off, oracles["released"], now, now + args.timeout)
    worktree_b = attach_answers(args, directory, daemon, released, oracles["released"], now, now + args.timeout)
    counters = scale_indexed_mcp.service_state(args, directory, env)
    result["restart"] = {"status": "PASS", "worktreeA": worktree_a, "worktreeB": worktree_b,
                         "storeHits": counters.get("storeHits"), "storeMisses": counters.get("storeMisses"),
                         "storeErrors": counters.get("storeErrors"), "typeChecks": counters.get("typeChecks")}
    result["stage"] = "workspace repeat"
    recreate_workspace(local.root, inputs)
    try:
        now = time.monotonic()
        restored = attach_answers(args, directory, daemon, local, oracles["local"], now, now + args.timeout)
    finally:
        remove_workspace(local.root, inputs)
    now = time.monotonic()
    removed = attach_answers(args, directory, daemon, local_off, oracles["released"], now, now + args.timeout)
    result["workspaceRepeat"] = {"status": "PASS", "workspace": restored, "removed": removed}


def drained_store(saved):
    """Judge the artifact store counters once the first daemon's saves have drained.

    The daemon reports these counters only while its store writer runs; it
    reports none when the store is unavailable, and that setup cannot
    exercise the restart: BLOCKED. A write the writer failed or dropped is
    a product failure, whether or not any write succeeded. A writer that
    was given no artifacts at all is BLOCKED.
    """
    if not saved:
        raise Blocked("the daemon reported no artifact store writer, so this store setup cannot exercise the restart")
    if saved.get("failed") or saved.get("dropped"):
        raise navigation.CandidateFailure(f"the first lifetime failed {saved.get('failed', 0)} and dropped "
                                          f"{saved.get('dropped', 0)} of its artifact writes")
    if not saved.get("saved"):
        raise Blocked("the first lifetime attempted no artifact writes, "
                      "so this store setup cannot exercise the restart")


def run_scenario(args, work, repository, fixture, trees, oracles, states, inputs, result):
    """Serve A and B through one daemon, then restart it over the same store and registration.

    The daemon has one GOMODCACHE for both worktrees: the union cache that A's
    workspace needs. B's go.mod and go.sum still select the released versions,
    and B's answers are compared with oracles taken over the released cache.
    """
    released = trees["released"]
    env = dict(released.env, GOCACHE=str(work / "service-build"))
    # The profile discovers go.work per worktree; a daemon GOWORK would override it.
    env.pop("GOWORK", None)
    store = work / "store"
    store.mkdir(mode=0o700)
    filters = selection_filters(sorted(set(trees["local"].directories) | set(released.directories)))
    with restart.owned_runtime() as directory:
        with runtime.Trace() as owner:
            with running_service(args, directory, env, store, owner) as daemon:
                result["project"] = register(args, directory, env, repository, filters,
                                             {"default": profile_settings(released, "", released.spec["indexTests"])},
                                             "repository")
                first_lifetime(args, directory, daemon, fixture, trees, oracles, states, inputs, result)
                saved = scale_indexed_mcp.wait_for_saves(args, directory, env)
                result["lifetimes"] = {"first": {"saved": saved}}
                drained_store(saved)
        result["lifetimes"]["first"]["runtime"] = owner.record()
        result["stage"] = "restart"
        with runtime.Trace() as restarted:
            with running_service(args, directory, env, store, restarted) as daemon:
                second_lifetime(args, directory, daemon, env, trees, oracles, inputs, result)
        result["lifetimes"]["second"] = {"runtime": restarted.record()}


@contextmanager
def product_phase(result):
    """Treat an error after oracle preflight as a candidate failure, as campaign-replay does.

    The phase mark stays set afterward, so a checkout guard that trips on
    exit is attributed to the product, not to the oracles.
    """
    result["phase"] = "product"
    try:
        yield
    except (restart.Blocked, navigation.CandidateFailure):
        raise
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        raise navigation.CandidateFailure(scale.error_text(error)) from error


def evidence_failure(error, result):
    """A guarded checkout changed: FAIL once the product ran, BLOCKED while preflight or the oracles ran."""
    if result.get("phase") == "product":
        return navigation.CandidateFailure(str(error))
    return Blocked(f"preflight or an oracle changed a guarded checkout: {error}")


def unexpected_status(result):
    """The status of an error no handler expected: BLOCKED before the product phase, FAIL after."""
    return "FAIL" if result.get("phase") == "product" else "BLOCKED"


def selected_workspace(go, root, env, timeout):
    """Return the workspace file Go discovers from root, as the product profile does."""
    observed = scale.run(go, "env", "GOWORK", cwd=root,
                         env={key: value for key, value in env.items() if key != "GOWORK"}, timeout=timeout)
    return Path(observed).resolve() if observed else None


def prepare_workspace(args, fixture, work, root_a, root_b):
    """Run go work init in A, offline, and require the frozen bytes and per-worktree discovery."""
    tools = scale.environment(work, args.go, offline=True)
    Path(tools["HOME"]).mkdir()
    modules = [module if module == "." else "./" + module for module in fixture["workspace"]["modules"]]
    subprocess.run([str(args.go), "work", "init", *modules], cwd=root_a, env=dict(tools, GOWORK="off"),
                   capture_output=True, text=True, timeout=args.timeout, check=True)
    workspace = root_a / fixture["workspace"]["file"]
    if workspace.read_text(encoding="utf-8") != fixture["workspace"]["content"]:
        raise Blocked("Go generated different Ptah workspace bytes")
    if (selected_workspace(args.go, root_a, tools, args.timeout) != workspace.resolve()
            or selected_workspace(args.go, root_b, tools, args.timeout) is not None):
        raise Blocked("Go does not discover the generated workspace in A and only there")
    return workspace


def note_workspace_sum(root, observed, origin):
    """Record the first step after which go.work.sum exists in worktree A."""
    if observed.get("origin") is None and (root / "go.work.sum").exists():
        observed["origin"] = origin


def local_replacements(go, root, workspace, modules, env, timeout):
    """Return the workspace files that declare a replacement by a directory, as goplsd reads them."""
    declared = []
    for kind, path in (("work", workspace), *(("mod", root / module / "go.mod") for module in modules)):
        document = json.loads(scale.run(go, kind, "edit", "-json", str(path), cwd=root, env=env, timeout=timeout))
        if any(not (replacement.get("New") or {}).get("Version") for replacement in document.get("Replace") or ()):
            declared.append(path.relative_to(root).as_posix())
    return declared


def check_workspace_modules(args, base, work, root, workspace, fixture, observed, selection):
    """Check A's workspace offline as goplsd will resolve and load it, before any oracle reads A.

    base must name the filled union module cache. A missing module or
    checksum is BLOCKED here instead of surfacing as a product refusal.
    goplsd lists the whole module graph only to select local replacements,
    so that listing runs only when a workspace file declares one. The
    whole-workspace load always runs and writes any go.work.sum entries
    before the baseline snapshot, so private gopls has nothing left to add.
    goplsd keeps go.work.sum read-only during its listing; it reads the file
    this check completed. The whole-workspace load tolerates package errors,
    so the selection the oracles and the daemon load, with its tests, must
    then load without -e.
    """
    (work / "environment").mkdir(parents=True)
    environment, _ = oracle.campaign_environment(args.go, base, work / "environment", args.timeout)
    environment.update(GOWORK=str(workspace), GOCACHE=str(work / "build"))
    note_workspace_sum(root, observed, "go work init")
    modules = fixture["workspace"]["modules"]
    replacements = local_replacements(args.go, root, workspace, modules, environment, args.timeout)
    patterns = ["./..." if module == "." else f"./{module}/..." for module in modules]
    steps = [("go list -m all", ["list", "-m", "-json", "-e=false", "-mod=readonly", "all"])] if replacements else []
    tags = "-tags=" + ",".join(base["tags"])
    steps.append(("workspace load", ["list", "-deps", "-test", "-e", tags, *patterns]))
    steps.append(("selection load", ["list", "-deps", "-test", "-pgo=off", tags, *selection]))
    for origin, command in steps:
        checked = subprocess.run([str(args.go), *command], cwd=root, env=environment, capture_output=True,
                                 text=True, timeout=args.timeout, check=False)
        if checked.returncode != 0:
            raise Blocked(f"{origin} failed offline in worktree A: {checked.stderr.strip()[-500:]}")
        note_workspace_sum(root, observed, origin)
    observed["commands"] = [origin for origin, _ in steps]
    return {"localReplacements": replacements, "moduleGraphListed": bool(replacements)}


def online_environment(environment):
    """prepare-profile's online settings: the offline campaign environment without its proxy, checksum and VCS switches.

    Go then uses its default proxy and checksum database, so every download
    is verified against go.sum, go.work.sum or the checksum database.
    """
    return {key: value for key, value in environment.items() if key not in ("GOPROXY", "GOSUMDB", "GOVCS")}


def run_go(go, command, root, env, timeout, purpose, commands):
    """Run and record one Go command; a failure is BLOCKED naming the command."""
    line = "go " + shlex.join(command)
    commands.append(line)
    checked = subprocess.run([str(go), *command], cwd=root, env=env, capture_output=True, text=True, timeout=timeout,
                             check=False)
    if checked.returncode != 0:
        shown = line if len(line) <= 400 else line[:400] + " ..."
        raise Blocked(f"{purpose} failed: {shown}: {checked.stderr.strip()[-500:]}")
    return checked.stdout


def online_selection(go, root, env, origins, tags, timeout, commands):
    """Close origins under A's local imports with tests, online, and return the package patterns.

    This is acceptance_profiles.local_dependency_scope, which builds the
    oracles' selection, run with captured errors. Go downloads every module
    the listed packages and their tests need on the way.
    """
    directories = {Path(origin) for origin in origins}
    while True:
        patterns = profiles.package_patterns(directories)
        output = run_go(go, ["list", "-deps", "-test", "-pgo=off", "-tags=" + ",".join(tags), "-f", "{{.Dir}}",
                             *patterns], root, env, timeout, "the online workspace fill", commands)
        closure = set(directories)
        for line in output.splitlines():
            if line.strip():
                directory = Path(line.strip()).resolve(strict=True)
                if directory.is_relative_to(root):
                    closure.add(directory.relative_to(root))
        reduced = {directory for directory in closure if not any(parent in closure for parent in directory.parents)}
        if reduced == directories:
            return patterns
        directories = reduced


def cache_files(cache):
    """Map each file below a module cache to its size and identity, without following links."""
    files = {}
    for directory, _, entries in os.walk(cache):
        for name in entries:
            path = Path(directory) / name
            info = path.lstat()
            files[path.relative_to(cache).as_posix()] = (info.st_size, info.st_ino, info.st_nlink, info.st_mtime_ns)
    return files


def cache_inventory(cache):
    """Digest every file's path and size, and the bytes of each module's go.mod, info and zip hash record."""
    rows, total = [], 0
    for relative, (size, *_) in sorted(cache_files(cache).items()):
        content = scale.digest(cache / relative) if relative.endswith((".mod", ".info", ".ziphash")) else ""
        rows.append(f"{relative}\t{size}\t{content}\n")
        total += size
    return {"files": len(rows), "bytes": total, "sha256": hashlib.sha256("".join(rows).encode()).hexdigest()}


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


def fill_workspace_cache(args, base, work, root, workspace, origins, observed):
    """Download what A's workspace selection needs into the union cache, online, as prepare-profile fills a profile.

    No prepared profile covers the generated workspace: in workspace mode
    the local modules pull further root-module packages and their tests into
    the selection. Only the driver-owned union is written. The download
    metadata that Go may write in place, such as version lists, zip hashes
    and lock files, is the union's own copy, and checksum database state is
    left out. Zips and extracted files are links; Go writes a new zip under
    a temporary name and renames it, which replaces the link. A linked file
    that still changed, or a change in A other than go.work.sum, is BLOCKED.
    """
    (work / "environment").mkdir(parents=True)
    offline, _ = oracle.campaign_environment(args.go, base, work / "environment", args.timeout)
    if offline["GOFLAGS"] != "-mod=readonly":
        raise Blocked("the online workspace fill needs a readonly module-mode profile")
    env = dict(online_environment(offline), GOWORK=str(workspace), GOCACHE=str(work / "build"))
    union = Path(env["GOMODCACHE"])
    before = cache_files(union)
    checkout = guard.snapshot_checkout(root)
    commands = []
    try:
        settings = json.loads(run_go(args.go, ["env", "-json", "GOPROXY", "GOSUMDB", "GONOSUMDB", "GOPRIVATE",
                                               "GOFLAGS"], root, env, args.timeout, "the online workspace fill",
                                     commands))
        patterns = online_selection(args.go, root, env, origins, base["tags"], args.timeout, commands)
    finally:
        # Checked even after a failed download, since the prepared cache is what would have changed.
        after = cache_files(union)
        rewritten = [relative for relative, (size, inode, links, mtime) in before.items()
                     if links > 1 and relative in after and after[relative][1] == inode
                     and (after[relative][0], after[relative][3]) != (size, mtime)]
        if rewritten:
            raise Blocked(f"the online workspace fill rewrote a file linked to a prepared cache: {rewritten[0]}")
    note_workspace_sum(root, observed, "workspace fill")
    status, changed = changes(checkout, guard.snapshot_checkout(root), ["go.work.sum"])
    if status != "PASS":
        raise Blocked(f"the online workspace fill changed {sorted(changed)} in worktree A")
    added = {relative: row[0] for relative, row in after.items() if relative not in before}
    return {"online": True, "environment": settings, "commands": commands, "patterns": patterns,
            "added": {"modules": added_modules(added), "files": len(added), "bytes": sum(added.values())},
            "inventory": cache_inventory(union)}


def scenario(args, work, stack, fixture, prepared, repository, source, base, scopes, record, result):
    """Capture every oracle, then run the product phases; the caller's stack keeps the checkouts guarded.

    Worktree A's workspace uses the local provider-sdk and sqlsyntax modules,
    whose requirements only their own profiles' caches hold, so every step
    over that workspace reads one union of the three prepared caches. The
    union is then filled online with what the workspace selection needs; it
    is the only online step, and everything after it runs offline. The
    released and nested selections read private copies of their own
    profiles' caches, so no step reads a prepared cache.
    """
    result["stage"] = "module cache"
    caches = module_caches(base, scopes)
    changed_caches = stack.enter_context(read_only_caches(caches))
    union = work / "modcache"
    result["moduleCache"] = union_module_cache(caches, union)
    workspace_base = dict(base, moduleCache=str(union))
    copies, result["moduleCacheCopies"] = private_caches(caches, work)

    def private(spec):
        return dict(spec, moduleCache=str(copies[Path(spec["moduleCache"]).resolve(strict=True)]))

    result["stage"] = "nested-module oracles"
    nested = {}
    for key, module in NESTED.items():
        recipe, _, _ = profiles.load_recipe(source, fixture["profiles"][key])
        queries = relative_queries(prepared, fixture["queries"][key], Path(module))
        # The nested profiles read the prepared checkout, as the campaign's nested cells do.
        tree = build_tree(args, private(scopes[key]), work / f"nested-{module}", repository, repository / module,
                          queries, None, [module], profile_id=fixture["profiles"][key])
        with runtime.Trace() as trace:
            expected = native_answers(args, tree, trace)
        navigation.verify_definition_files(recipe.get("definitionFiles", {}), expected)
        test_query = next(query for query in tree.queries if query["scope"] == "test")
        nested[key] = (tree, expected, test_query, trace.record())

    result["stage"] = "worktrees"
    cleanup = result.setdefault("worktreeCleanup", [])
    root_a, root_b = stack.enter_context(worktrees(repository, source["revision"], work / "trees", git_environment(),
                                                   cleanup))
    result["checkouts"]["sibling"] = stack.enter_context(guard.read_only_checkout(root_b))
    workspace = prepare_workspace(args, fixture, work, root_a, root_b)

    result["stage"] = "released selection"
    root_queries = relative_queries(prepared, fixture["queries"]["root"])
    sdk_queries = [query for query in relative_queries(prepared, fixture["queries"]["providerSDK"])
                   if query["scope"] != "test"]
    released = build_tree(args, private(base), work / "released", root_b, root_b, root_queries, None, ["."],
                          profile_id="ptah-released-sibling")
    local_off = build_tree(args, private(base), work / "local-off", root_a, root_a, root_queries, None, ["."],
                           profile_id="ptah-workspace-removed")
    if local_off.files != released.files:
        raise Blocked("worktree A without its workspace selects different sources than B")

    result["stage"] = "workspace fill"
    workspace_sum = {"origin": None}
    note_workspace_sum(root_a, workspace_sum, "go work init")
    # The daemon loads A through the union of both selections' filters, so the fill covers both.
    origins = {Path(query["file"]).parent for query in root_queries + sdk_queries}
    origins |= set(map(Path, released.directories))
    result["workspaceFill"] = fill_workspace_cache(args, workspace_base, work / "workspace-fill", root_a, workspace,
                                                   origins, workspace_sum)

    result["stage"] = "workspace modules"
    result["workspaceModules"] = check_workspace_modules(args, workspace_base, work / "workspace-check", root_a,
                                                         workspace, fixture, workspace_sum,
                                                         result["workspaceFill"]["patterns"])

    result["stage"] = "workspace oracles"
    local = build_tree(args, workspace_base, work / "local", root_a, root_a, root_queries + sdk_queries, workspace,
                       fixture["workspace"]["modules"], profile_id="ptah-local-workspace")
    note_workspace_sum(root_a, workspace_sum, "workspace selection")
    # One registration serves both worktrees, so the oracles use its union of filters.
    filters = selection_filters(sorted(set(local.directories) | set(released.directories)))
    for tree in (local, released, local_off):
        tree.spec["directoryFilters"] = filters
    with runtime.Trace() as local_trace:
        local_oracle = native_answers(args, local, local_trace)
    with runtime.Trace() as released_trace:
        released_oracle = native_answers(args, released, released_trace)
    if pick(record["answers"], fixture["queries"]["root"]) != released_oracle:
        raise Blocked("the sibling's direct oracle differs from the qualified released-profile oracle")
    navigation.verify_definition_files(fixture["releasedDefinitions"], released_oracle)
    navigation.verify_definition_files(fixture["localDefinitions"], local_oracle)
    generated = sorted(name for name in ("go.work", "go.work.sum") if (root_a / name).exists())
    if not set(generated) <= set(fixture["editAuthority"]):
        raise Blocked("Go generated workspace inputs outside the fixture's edit authority")
    inputs = {name: (root_a / name).read_bytes() for name in generated}
    baseline_a = guard.snapshot_checkout(root_a)
    status, changed = changes(guard.snapshot_checkout(root_b), baseline_a, generated)
    if status != "PASS" or changed != dict.fromkeys(generated, "added"):
        raise Blocked("worktree A differs from B outside the generated workspace inputs")
    result["checkouts"]["generated"] = generated
    result["workspace"] = {name: hashlib.sha256(content).hexdigest() for name, content in inputs.items()}
    result["workspaceSum"] = {"sha256": result["workspace"].get("go.work.sum"), **workspace_sum}
    result.update(releasedOracle=released_oracle, localOracle=local_oracle, directoryFilters=filters,
                  mainModules={"local": local.mainModules, "released": released.mainModules,
                               "workspaceRemoved": local_off.mainModules})

    result["stage"] = "edit oracles"
    states = capture_states(args, fixture, local, baseline_a)
    result["oracle"] = {"local": local_trace.record(), "released": released_trace.record(),
                        "nested": {key: row[3] for key, row in nested.items()}, "states": states}

    trees = {"local": local, "released": served_tree(released, union), "localOff": served_tree(local_off, union),
             "baselineA": baseline_a, "moduleCaches": (caches[0], union)}
    oracles = {"local": local_oracle, "released": released_oracle}
    # The read-only guards report only on exit; a change made by the oracles must not be charged to the product.
    for name, root in (("repository", repository), ("sibling", root_b)):
        if guard.snapshot_checkout(root)["sha256"] != result["checkouts"][name]["beforeSHA256"]:
            raise Blocked(f"capturing the oracles changed the {name} checkout")
    if changed := changed_caches():
        raise Blocked(f"capturing the oracles changed a prepared module cache: {changed}")
    with product_phase(result):
        result["stage"] = "nested modules"
        result["nestedModules"] = {key: nested_module(args, work / f"nested-{NESTED[key]}", tree, expected, test_query)
                                   for key, (tree, expected, test_query, _) in nested.items()}
        run_scenario(args, work, repository, fixture, trees, oracles, states, inputs, result)
        result["checkouts"]["worktreeA"] = worktree_a_after(baseline_a, root_a, generated)


def tool_identity(args):
    """The private gopls and Go SDK the oracles were bound to: digests, Go's version output and the backend variant."""
    tools = navigation.native_tools(args.go, args.backend, args.manifest)
    # native_tools has checked that this manifest describes the backend binary.
    manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    return dict(tools, backendVersion=manifest["variant"])


def output_problem(output, prepared, work):
    """Name why the result may not be written at the resolved path output, or return None.

    The result is written after the checkout guards have run. A path in the
    prepared checkout would change it unchecked, and the driver's directory,
    which holds both disposable worktrees, is deleted before the write.
    """
    for root, name in (((prepared / "repository").resolve(), "the prepared checkout"),
                       (work, "the driver's directory, which holds the disposable worktrees")):
        if output.is_relative_to(root):
            return f"--output must be outside {name}"
    return None


def destination_problem(output):
    """Name why no result file can be created at output, or return None, before the run starts.

    A late write can still fail, for example on a full disk; main reports that separately.
    """
    if not output.parent.is_dir():
        return "the directory of --output does not exist"
    if output.is_dir():
        return "--output names a directory"
    if not os.access(output.parent, os.W_OK | os.X_OK):
        return "the directory of --output is not writable"
    return None


def write_result(output, result):
    """Write result to a new file beside output, then move it into place.

    Replacing the directory entry never writes through an existing file,
    so another hard link to it, such as one to a checkout file, keeps its
    bytes.
    """
    descriptor, temporary = tempfile.mkstemp(prefix=f".{output.name}.", suffix=".tmp", dir=output.parent)
    try:
        with os.fdopen(descriptor, "wb") as stream:
            stream.write((json.dumps(result, sort_keys=True, indent=2) + "\n").encode())
        os.replace(temporary, output)
    except BaseException:
        Path(temporary).unlink(missing_ok=True)
        raise


def run(args, work, result):
    fixture = load_fixture()
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    base = json.loads(args.scope.read_text(encoding="utf-8"))
    record = json.loads(args.oracle.read_text(encoding="utf-8"))
    if source.get("corpus") != fixture["corpus"] or source.get("revision") != fixture["revision"]:
        raise Blocked("the prepared source differs from the pinned Ptah workspace fixture")
    if base.get("profileID") != fixture["profiles"]["released"] or base.get("original", {}).get("workspace") != "off":
        raise Blocked("the supplied scope is not the prepared released Ptah profile")
    restart.verify_inputs(args, record, prepared, args.scope)
    if not set(fixture["queries"]["root"]) <= set(record["answers"]):
        raise Blocked("the released oracle lacks the fixture's root queries")
    scopes = {key: nested_scope(getattr(args, key + "_scope"), fixture, key, source, repository, base)
              for key in NESTED}
    catalog = scale.manifest_entry_digest(profiles.PROFILES, source["corpus"])
    oracle.verify_prepared_checkout(repository, source, git_environment())
    result.update(fixture={"sha256": scale.digest(FIXTURE), "editAuthority": fixture["editAuthority"]},
                  corpus=source["corpus"], sourceRevision=source["revision"],
                  candidateSHA256=scale.digest(args.broker), fixtureSHA256=scale.digest(FIXTURE),
                  scopeSHA256=scale.digest(args.scope), oracleSHA256=scale.digest(args.oracle),
                  nestedScopeSHA256={key: scale.digest(getattr(args, key + "_scope")) for key in NESTED},
                  profileManifestSHA256=catalog, tools=tool_identity(args),
                  maxRecoveryMs=fixture["maxRecoveryMs"], system=runtime.observed_system(args.go, repository))
    try:
        with ExitStack() as stack:
            upstream = stack.enter_context(guard.read_only_checkout(repository))
            if upstream["beforeSHA256"] != record["checkouts"]["source"]["afterSHA256"]:
                raise Blocked("source bytes do not match the independent oracle")
            result["checkouts"] = {"repository": upstream}
            scenario(args, work, stack, fixture, prepared, repository, source, base, scopes, record, result)
    except guard.EvidenceError as error:
        raise evidence_failure(error, result) from error
    result.update(reduce_result(result, fixture), stage="complete")


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("prepared", "scope", "oracle", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    for key, module in NESTED.items():
        parser.add_argument(f"--{module}-scope", dest=key + "_scope", type=Path, required=True,
                            help=f"scope.json of the prepared {module} profile, next to its preparation.json")
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    return args


def main(argv):
    args = parse_args(argv)
    args.frontend, args.extended, args.mode = "indexed", False, "wall"
    # Resolved once, so a symbolic link cannot move the result into a checked path later.
    output = args.output.resolve()
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "driverSHA256": scale.digest(Path(__file__))}
    try:
        with tempfile.TemporaryDirectory(prefix="si-ptah-") as directory:
            work = Path(directory).resolve()
            problem = output_problem(output, args.prepared, work) or destination_problem(output)
            if problem is not None:
                print(f"{Path(__file__).name}: error: {problem}", file=sys.stderr)
                return 2
            args.go = scale.resolve_go(scale.absolute_program(args.go))
            args.manifest = args.manifest.resolve(strict=True)
            run(args, work, result)
    except navigation.CandidateFailure as error:
        result.update(status="FAIL", reason=str(error))
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result.update(status="BLOCKED", reason=scale.error_text(error))
    except Exception as error:  # A malformed reply must still leave a result file.
        result.update(status=unexpected_status(result), reason=scale.failure_reason(error))
    try:
        write_result(output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    except OSError as error:
        print(f"{Path(__file__).name}: error: the {result['status']} result could not be written: {error}; "
              f"reason: {result.get('reason')}", file=sys.stderr)
        return 1
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
