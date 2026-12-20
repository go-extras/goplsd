"""Qualify daemon restarts and artifact-store faults against a frozen oracle.

Each scenario runs the packaged candidate in owned runtime directories over a
prepared campaign profile and its independent oracle, the same inputs that
campaign-replay checks. A scenario has its own verdict. A wrong successful
answer is always FAIL; a fixture that cannot exercise a scenario is BLOCKED
or NOT APPLICABLE with the reason, never PASS. See #254 and
docs/semantic-artifact-store.md for the startup policy under test.
"""

import argparse
from contextlib import closing, contextmanager, ExitStack
from datetime import datetime, timezone
import errno
from functools import partial
import hashlib
from itertools import chain
import json
import os
from pathlib import Path
import shutil
import signal
import sqlite3
import stat
import subprocess
import sys
import tempfile
import threading
import time
from types import SimpleNamespace
import zipfile

import acceptance_edits as edits
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_profiles as profiles
import acceptance_restart_pairs as pairs
import acceptance_runtime as runtime
import acceptance_suite
import oracle_test_scope
import scale
import scale_index_restart_store as stores
import scale_indexed_mcp as indexed_scale
import scale_request_path
import shared_index_oracle as oracle


FULL, EVICTED, CORRUPT, UNRELATED, STALE_GRAPH = stores.STORE_STATES
CRASHES = ("crash-active-read", "crash-successor-publication", "crash-queued-save", "crash-shutdown")
# Appended after every declaration, so no frozen answer moves.
SUCCESSOR_EDIT = b"\n// goplsd restart probe\n"
KEY_CHANGES = ("key-change-tags", "key-change-api", "key-change-workspace", "key-change-sdk", "key-change-embedded")
SCENARIOS = ("store-full", "store-evicted", "store-corrupt", "store-unrelated", "store-stale-graph",
             "default-store-unavailable", "explicit-store-invalid", "explicit-store-owned",
             "offline-missing-module", "crash-stale-snapshot", *CRASHES, *KEY_CHANGES, "store-full-filesystem")
# No source selects this tag, so adding it changes every package key and no answer.
PROBE_TAG = "goplsdrestartprobe"
# A file system the scenario fills must be dedicated and small enough to fill quickly.
SMALL_FILESYSTEM_BYTES = 256 << 20
SMALL_IMAGE = "48m"
# The artifact store counters that classify every attempt to save an artifact.
SAVE_OUTCOMES = ("saved", "failed", "dropped")
# A retried artifact was refused once, so its retry adds a second outcome.
# The other two counters record refused artifacts that were not retried.
RETRY_COUNTERS = ("retried", "retryDropped", "retryReleased")
# Owned children of a killed daemon must exit on their own within this bound.
ORPHAN_SECONDS = 30
# A shutdown request must withdraw the listener within this bound to count as begun.
SHUTDOWN_SECONDS = 10
LOAD_FAILURE = "workspace_load_failed"
HIDDEN = ".hidden-by-acceptance"
COUNTERS = ("storeHits", "storeMisses", "storeErrors", "storedGraphs", "storedGraphMisses")
API_QUERY = "restart-added-api"
API_NAME = "GoplsdRestartProbe"
API_USE = "var goplsdRestartProbeUse = " + API_NAME
WORKSPACE_FIXTURE = oracle.ACCEPTANCE_SOURCES.with_name("acceptance-etcd-workspace.json")


class Blocked(ValueError):
    """The fixture or host cannot exercise the scenario."""


def store_state_verdict(state, report, counters):
    """Judge a restart's store counters after prepare_store left the store in state.

    Answers are checked separately. This decides only whether the restart
    observed the state: a damaged store that reports clean hits did not
    exercise recovery, and an unrelated store must not restore anything.
    """
    hits, misses, errors, graphs, graph_misses = (counters.get(key, 0) for key in COUNTERS)
    if state in (EVICTED, CORRUPT) and not report["changed"]:
        return "BLOCKED", "the fixture's store has no payload selected for this state"
    expected = {
        FULL: hits > 0 and errors == 0,
        # Removed payloads and a removed package graph both count as misses.
        EVICTED: hits > 0 and misses + graph_misses > 0 and errors == 0,
        # A damaged artifact fails its checksum; a damaged graph is not restored.
        CORRUPT: errors + graph_misses > 0,
        UNRELATED: hits == 0 and graphs == 0 and misses > 0 and errors == 0,
        STALE_GRAPH: hits > 0 and graph_misses > 0 and errors == 0,
    }[state]
    if not expected:
        return "FAIL", f"the restart's store counters do not reflect a {state} store: {dict(zip(COUNTERS, (hits, misses, errors, graphs, graph_misses)))}"
    return "PASS", None


def stale_graph_precondition(saved, spec):
    """Return the verdict and reason when a filled store holds no package graph to make stale.

    saved is the first lifetime's drained writer counters. The service keeps
    a package graph only for a context without profile settings, among other
    conditions (internal/workspace/resolve.go, internal/semanticindex
    storesGraphs); directoryFilters are such a setting, so a profile that
    selects packages with them cannot reach this state.
    """
    if saved.get("graphsSaved", 0):
        return None
    if saved.get("graphsFailed", 0):
        return "BLOCKED", "the first lifetime failed to save its package graph"
    if spec.get("directoryFilters"):
        return "NOT APPLICABLE", ("the service keeps no package graph for a profile with directoryFilters; "
                                  "the first lifetime saved and failed none")
    return "BLOCKED", "the first lifetime saved no package graph"


def startup_refusal(returncode, bound, stderr):
    """An explicitly configured unusable store must stop startup before the socket exists.

    returncode is None when the service neither exited nor bound before the deadline.
    """
    if bound:
        return "FAIL", "the service started with an unusable explicit artifact store"
    if returncode is None:
        return "FAIL", "the service neither refused the explicit artifact store nor started before the deadline"
    if returncode == 0:
        return "FAIL", "the service exited successfully instead of refusing the explicit artifact store"
    if "artifact store" not in stderr:
        return "FAIL", "the startup failure does not name the artifact store"
    return "PASS", None


def module_root(answers, selected_sources=()):
    """Prefer a dependency named by an answer, then use the resolved source graph."""
    answer_files = ((root, path) for operations in answers.values() for spans in operations.values()
                    for root, path, *_ in spans)
    for root, path in chain(answer_files, sorted(selected_sources)):
        parts = Path(path).parts
        if root == "modcache" and parts and parts[0] != "cache":
            for index, part in enumerate(parts):
                if "@" in part:
                    return Path(*parts[:index + 1])
    return None


def interrupted_cache_entry(relative):
    """Report whether a module cache path is Go's marker of an interrupted download or extraction.

    Go marks an extraction with `<module>@<version>.partial` beside the module
    directory, and a download with a `.partial` file under cache/download. A
    `.partial` file inside an extracted module is module content:
    go-openapi/loads ships testdata/json/bench/path-item.partial.
    """
    parts = Path(relative).parts
    if not parts or not parts[-1].endswith(".partial"):
        return False
    return parts[0] == "cache" or not any("@" in part for part in parts[:-1])


def rename_cache_entry(source, destination):
    """Move an entry in the disposable cache while preserving its mode."""
    mode = source.lstat().st_mode
    if not stat.S_ISDIR(mode) or mode & stat.S_IWUSR:
        source.rename(destination)
        return
    mode = stat.S_IMODE(mode)
    # Some file systems require a writable directory even for a sibling rename.
    source.chmod(mode | stat.S_IWUSR)
    moved = source
    try:
        source.rename(destination)
        moved = destination
    finally:
        moved.chmod(mode)


def hide_module(cache, module):
    """Hide an extracted module and its download zip; return the renames to undo."""
    name, version = module.name.rsplit("@", 1)
    download = cache / "cache" / "download" / module.parent / name / "@v"
    targets = [cache / module, *(download / (version + suffix) for suffix in (".zip", ".ziphash"))]
    if not targets[0].is_dir():
        raise Blocked("the selected dependency is not extracted in the module cache")
    renamed = []
    try:
        for target in targets:
            if target.exists():
                hidden = target.with_name(target.name + HIDDEN)
                rename_cache_entry(target, hidden)
                renamed.append((target, hidden))
    except OSError:
        restore_module(renamed)
        raise
    return renamed


def restore_module(renamed):
    for target, hidden in reversed(renamed):
        rename_cache_entry(hidden, target)


def cache_manifest(cache):
    """List every module-cache entry, so an offline attach cannot hide a download."""
    return sorted(entry.relative_to(cache).as_posix() for entry in cache.rglob("*"))


def crash_point(name, status, reading=False):
    """Whether a daemon status shows the state a crash scenario kills in.

    reading says whether the scenario's own read was still outstanding
    after the status was sampled. Pending work includes queued requests, so
    an active read needs an active request while that read is outstanding.
    """
    if name == "crash-active-read":
        return reading and status.get("manager", {}).get("active", 0) > 0
    return ((status.get("index") or {}).get("artifactStore") or {}).get("pending", 0) > 0


def successor_publication_point(status, predecessor, marker):
    """Require the reconciler's barrier and the still-unpublished predecessor."""
    if not marker.is_file():
        return False
    parts = marker.read_text(encoding="utf-8").split()
    if (len(parts) != 3 or parts[0] != predecessor["contextId"]
            or int(parts[1]) <= predecessor["generation"] or int(parts[2]) != predecessor["backendEpoch"]):
        raise Blocked("the successor publication barrier did not identify the expected generation")
    return any(entry.get("indexed") and entry.get("state") == "loading"
               and entry.get("fresh") is False and entry.get("identity") == predecessor
               for entry in status.get("manager", {}).get("contexts") or [])


def interrupted(error):
    """Whether a candidate failure only shows that the kill cut the client short.

    A different answer or a changed checkout stays a failure; giving up on
    readiness or the deadline is what a killed daemon causes.
    """
    message = str(error)
    return "did not become ready" in message or "exceeded the scenario deadline" in message


def plan_successor_edit(root, name):
    """Freeze the before and after digests without a checkout walk after the edit."""
    manifest = guard.snapshot_checkout(root)
    entry = manifest["entries"].get(name, {})
    if entry.get("type") != "file":
        raise Blocked("the successor edit needs a regular source file")
    original = (root / name).read_bytes()
    if hashlib.sha256(original).hexdigest() != entry["sha256"]:
        raise Blocked("the source changed while planning the successor edit")
    changed = original + SUCCESSOR_EDIT
    entries = manifest["entries"] | {name: dict(entry, sha256=hashlib.sha256(changed).hexdigest())}
    return manifest["sha256"], guard.manifest_digest(entries), changed


def interrupted_client(background):
    return {key: background[key] for key in ("error", "wrong") if key in background} | {"completed": "answers" in background}


def epochs(status):
    return {entry["identity"]["backendEpoch"] for entry in status.get("manager", {}).get("contexts") or []
            if (entry.get("identity") or {}).get("backendEpoch")}


def process_tree(text):
    """Map each parent PID to its children from `ps -Ao pid=,ppid=` output."""
    children = {}
    for line in text.splitlines():
        fields = line.split()
        if len(fields) == 2 and all(field.isdigit() for field in fields):
            children.setdefault(int(fields[1]), []).append(int(fields[0]))
    return children


def descendants(children, pid):
    found, pending = [], [pid]
    while pending:
        for child in children.get(pending.pop(), []):
            found.append(child)
            pending.append(child)
    return found


def process_starts(pids):
    """Map each listed pid that is running to its start time, which tells a reused pid apart."""
    if not pids:
        return {}
    # ps exits with status 1 when a listed pid is gone; the others are still printed.
    listed = subprocess.run(["ps", "-o", "pid=,lstart=", "-p", ",".join(map(str, pids))], capture_output=True,
                            text=True, timeout=30, env=dict(os.environ, LC_ALL="C")).stdout
    starts = {}
    for line in listed.splitlines():
        fields = line.split()
        if len(fields) == 6 and fields[0].isdigit():
            starts[int(fields[0])] = " ".join(fields[1:])
    return starts


def owned_processes(pid):
    """Map each descendant of pid to its start time."""
    listing = subprocess.run(["ps", "-Ao", "pid=,ppid="], capture_output=True, text=True, timeout=30, check=True).stdout
    return process_starts(descendants(process_tree(listing), pid))


def survivors(owned, seconds):
    """Return the owned processes that still run after seconds, matched by pid and start time."""
    deadline = time.monotonic() + seconds
    while True:
        current = process_starts(list(owned))
        remaining = {pid: start for pid, start in owned.items() if current.get(pid) == start}
        if not remaining or time.monotonic() >= deadline:
            return remaining
        time.sleep(.2)


def kill_owned(owned):
    """SIGKILL only the processes that still have the start time they had while owned.

    A bare pid may belong to another process once its owner exited.
    """
    current = process_starts(list(owned))
    for pid, start in owned.items():
        if current.get(pid) == start:
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass


def crash_verdict(name, background, orphans, restarted, before, project, crash_evidence=None):
    """Judge one crash from the interrupted client, owned children, and the next lifetime."""
    if background.get("wrong"):
        return "FAIL", "the interrupted client returned a wrong answer: " + background["wrong"]
    crash_evidence = crash_evidence or {}
    if name == "crash-active-read":
        if "answers" in background:
            return "BLOCKED", "the read completed, so SIGKILL did not interrupt it"
        signal_at = crash_evidence.get("signalAt")
        finished_at = background.get("finishedAt")
        if (not crash_evidence.get("readOutstandingAtKill") or signal_at is None or finished_at is None
                or finished_at <= signal_at):
            return "BLOCKED", "the read was not proven outstanding when SIGKILL interrupted the daemon"
    if name == "crash-queued-save" and (
        not crash_evidence.get("writerHeld") or crash_evidence.get("pendingAtKill", 0) <= 0
    ):
        return "BLOCKED", "the store writer and queued saves were not both held at SIGKILL"
    if orphans:
        return "FAIL", f"owned children survived the killed daemon: {len(orphans)}"
    if restarted["index"].get("artifactStoreUnavailable"):
        return "FAIL", "the store was unavailable after the crash"
    counters = restarted["answers"]["counters"]
    if counters.get("storeErrors", 0):
        return "FAIL", "the restarted daemon restored damaged payloads after the crash"
    if restarted["answers"]["identity"]["backendEpoch"] in before:
        return "FAIL", "the restarted daemon reused a backend epoch from before the crash"
    if restarted["project"] != project:
        return "FAIL", "the project registration did not survive the crash"
    return "PASS", None


def kill_daemon(daemon):
    """Return the daemon's exit code, whether SIGKILL ended it, and signal time."""
    alive = daemon.poll() is None
    signal_at = None
    if alive:
        try:
            os.kill(daemon.pid, signal.SIGKILL)
            signal_at = time.monotonic()
        except ProcessLookupError:
            alive = False
    code = daemon.wait(timeout=30)
    return code, alive and code == -signal.SIGKILL, signal_at


def snapshot_request(root, query, token=None):
    """Use a frozen probe's canonical URI and byte offset for a snapshot call."""
    operation = query["operations"][0]
    offset, _ = oracle.query_point(root, query)
    item = {"operation": operation, "uri": (root / query["file"]).as_uri(), "byteOffset": offset}
    if operation == "references":
        item["includeDeclaration"] = query["includeDeclaration"]
    arguments = {"queries": [item]}
    if token is not None:
        arguments["snapshot"] = token
    return {"name": "goplsd_index_batch", "arguments": arguments}


def stale_snapshot_refusal(result):
    meta = result.get("_meta") or {}
    code = (meta.get(indexed_scale.ERROR_META) or {}).get("code")
    content = result.get("structuredContent") or {}
    if result.get("isError") is not True or code != "stale_generation" or content.get("results"):
        raise navigation.CandidateFailure("the restarted daemon did not refuse the old snapshot as stale_generation")
    return code


def key_change_verdict(baseline, changed, reverted, *, every_key):
    """Judge restarts after an input changed between lifetimes and after the change was reverted.

    Answers are checked against the oracle separately. With every_key, the
    change re-keys every package, so nothing may be restored. Otherwise it
    re-keys only some packages, which must miss where the unchanged baseline
    restart hit. The revert restores the original keys, whose payloads are
    still stored.
    """
    for name, counters in (("changed", changed), ("reverted", reverted)):
        if counters.get("storeErrors", 0):
            return "FAIL", f"the {name} restart read a damaged payload"
    if every_key:
        if changed.get("storeHits", 0):
            return "FAIL", "the restart restored artifacts stored under the previous build tags"
        if not changed.get("storeMisses", 0):
            return "BLOCKED", "the restart looked up no stored artifact"
        if baseline is not None:
            if not baseline.get("storeHits", 0):
                return "BLOCKED", "the unchanged restart restored no artifact"
            floor = baseline["storeHits"]
        else:
            floor = 1
    else:
        if not baseline.get("storeHits", 0):
            return "BLOCKED", "the unchanged restart restored no artifact"
        if (changed.get("storeMisses", 0) <= baseline.get("storeMisses", 0)
                or changed.get("storeHits", 0) >= baseline["storeHits"]):
            return "FAIL", "the changed input did not re-key the packages that select it"
        floor = baseline["storeHits"]
    if reverted.get("storeHits", 0) < floor:
        return "FAIL", "the restart after the revert did not restore the original artifacts"
    return "PASS", None


def embedded_asset(record):
    """Return the checkout-relative path of the first embedded input the oracle recorded."""
    for package in sorted(record.get("embeddedInputs") or {}):
        files = record["embeddedInputs"][package]
        for name in sorted(files):
            return Path(files[name]["path"])
    return None


def api_probe(name, original):
    """Append a previously absent declaration and a use in a selected Go file."""
    if API_NAME.encode() in original or b"goplsdRestartProbeUse" in original:
        raise Blocked("the probe names already occur in the selected source")
    addition = f"\nconst {API_NAME} = 1\n{API_USE}\n".encode()
    query = {"id": API_QUERY, "file": name, "anchor": API_USE, "token": API_NAME,
             "operations": ["definition", "references"], "includeDeclaration": True}
    return original + addition, query


def check_api_oracle(baseline, changed, name):
    """Require the added declaration and use as well as all original answers."""
    probe = changed.get(API_QUERY, {})
    definition, references = probe.get("definition", []), probe.get("references", [])
    original = {key: value for key, value in changed.items() if key != API_QUERY}
    if (original != baseline or len(definition) != 1 or len(references) != 2 or definition[0] not in references
            or {tuple(span[:2]) for span in references} != {("checkout", name)}):
        raise Blocked("the independent API oracle did not see exactly the added declaration and use")
    return probe


def sdk_identity(go, env, timeout):
    """Bind the physical Go SDK selected under the offline environment."""
    settings = json.loads(scale.run(go, "env", "-json", "GOVERSION", "GOROOT", "GOHOSTOS", "GOHOSTARCH",
                                    env=env, timeout=timeout))
    root = Path(settings["GOROOT"]).resolve(strict=True)
    name = "go.exe" if settings["GOHOSTOS"] == "windows" else "go"
    if (root / "bin" / name).resolve(strict=True) != go.resolve(strict=True):
        raise Blocked("pass the actual SDK executable, not a toolchain launcher")
    return root, {"version": settings["GOVERSION"], "sha256": scale.digest(go),
                  "host": settings["GOHOSTOS"] + "/" + settings["GOHOSTARCH"]}


def selected_alternate_sdk(go, env, timeout):
    """Use the verified physical SDK for both direct calls and PATH lookup."""
    root, identity = sdk_identity(go, env, timeout)
    physical = go.resolve(strict=True)
    selected = dict(env, PATH=os.pathsep.join((str(physical.parent), env["PATH"])))
    return root, identity, physical, selected


def workspace_removal(original, patterns, modules, change):
    """Remove exactly one pinned use entry and its directly listed package patterns."""
    module = Path(change["module"])
    line = change["before"].encode()
    if (module.is_absolute() or ".." in module.parts or module.as_posix() != change["module"]
            or module == Path(".") or change["module"] not in modules
            or line != b"\t./" + module.as_posix().encode() + b"\n" or original.count(line) != 1):
        raise Blocked("the workspace lacks the pinned use entry to remove")
    remaining = [pattern for pattern in patterns
                 if not Path(pattern.removeprefix("./").removesuffix("/...")).is_relative_to(module)]
    if not remaining or remaining == patterns:
        raise Blocked("the removed workspace module has no directly listed packages")
    return original.replace(line, b"", 1), remaining, [name for name in modules if name != change["module"]]


def given_artifacts(counts):
    """Return the artifacts the persister was given: every outcome less the second outcome of each retry."""
    return sum(counts[key] for key in SAVE_OUTCOMES) - counts["retried"]


def recovery_evidence(recovered):
    """Return the recovered lifetime's first-load save counts and, after an edit, the counts of its batch.

    The persister's counters are cumulative for the lifetime, so the edit's
    batch is the difference between the two drains. That batch's successful
    commit retries the artifacts the first load could not save, so more
    saves than the edit's own artifacts show that refused artifacts were
    saved in the same lifetime.
    """
    counters = SAVE_OUTCOMES + RETRY_COUNTERS
    first = {key: (recovered["saved"] or {}).get(key, 0) for key in counters}
    evidence = {"firstLoad": dict(first, artifacts=given_artifacts(first)), "edit": None}
    edit = recovered.get("edit")
    if edit is not None:
        after = edit["saved"] or {}
        batch = {key: after.get(key, 0) - first[key] for key in counters}
        own = given_artifacts(batch)
        evidence["edit"] = {"file": edit["file"], "batch": dict(batch, artifacts=own),
                            "retainedSaved": batch["saved"] > own}
    return evidence


def full_filesystem_verdict(full, filling, recovered):
    """Judge the documented capacity policy: memory-only at a full start, rolled-back saves, then recovery.

    A small file system cannot hold the first-load batch of a real corpus,
    but the persister commits a batch in bounded chunks, so after space is
    freed the first load must save the chunks that fit. The batch after an
    edit is evidence of the retry, not a condition of the verdict.
    """
    if not full["index"].get("artifactStoreUnavailable"):
        return "FAIL", "a full file system did not leave memory-only analysis with an artifactStoreUnavailable reason"
    store = filling["index"].get("artifactStore") or {}
    if not (filling["index"].get("artifactStoreUnavailable") or store.get("failed") or store.get("graphsFailed")):
        return "BLOCKED", "every save fit in the space left on the file system"
    if recovered["index"].get("artifactStoreUnavailable"):
        return "FAIL", "the store stayed unavailable after space was freed"
    edit = recovered.get("edit")
    reads = [recovered["answers"]] + ([edit["answers"]] if edit is not None else [])
    if any(answers["counters"].get("storeErrors", 0) for answers in reads):
        return "FAIL", "a restart after the full file system read a damaged payload"
    if recovery_evidence(recovered)["firstLoad"]["saved"] < 1:
        return "FAIL", "the first load saved nothing after space was freed"
    return "PASS", None


def fill(path):
    """Write path until the file system refuses more bytes; return the size written."""
    written = 0
    with open(path, "wb", buffering=0) as filler:
        for chunk in (1 << 20, 4 << 10, 512):
            block = bytes(chunk)
            while True:
                try:
                    written += filler.write(block)
                except OSError as error:
                    if error.errno not in (errno.ENOSPC, errno.EDQUOT):
                        raise
                    break
        try:
            os.fsync(filler.fileno())
        except OSError as error:
            if error.errno not in (errno.ENOSPC, errno.EDQUOT):
                raise
    return written


def dedicated_filesystem(path):
    """Accept only an empty mount point that is small enough to fill."""
    path = path.resolve(strict=True)
    if not os.path.ismount(path):
        raise Blocked("the small file system is not a mount point")
    if shutil.disk_usage(path).total > SMALL_FILESYSTEM_BYTES:
        raise Blocked("the small file system is too large to fill safely")
    if any(path.iterdir()):
        raise Blocked("the small file system is not empty")
    return path


@contextmanager
def small_filesystem(work, given):
    """Yield a dedicated small file system: one the caller mounted, or an owned macOS disk image."""
    if given is not None:
        yield dedicated_filesystem(given)
        return
    if sys.platform != "darwin" or not shutil.which("hdiutil"):
        raise Blocked("no dedicated small file system on this host; pass --small-filesystem")
    image, mount = work / "small.dmg", work / "small"
    mount.mkdir()
    subprocess.run(["hdiutil", "create", "-quiet", "-size", SMALL_IMAGE, "-fs", "APFS", "-volname", "goplsd-small",
                    "-type", "UDIF", str(image)], capture_output=True, timeout=120, check=True)
    subprocess.run(["hdiutil", "attach", "-quiet", "-nobrowse", "-noautoopen", "-noverify", "-owners", "on",
                    "-mountpoint", str(mount), str(image)], capture_output=True, timeout=120, check=True)
    try:
        # A fresh APFS volume holds its own metadata entries.
        for name in (".fseventsd", ".Spotlight-V100", ".Trashes"):
            shutil.rmtree(mount / name, ignore_errors=True)
        yield mount
    finally:
        subprocess.run(["hdiutil", "detach", "-quiet", "-force", str(mount)], capture_output=True, timeout=120)


def store_bytes(store):
    """Total bytes of the store directory: the database, its WAL, and its shared index."""
    if store is None or not store.is_dir():
        return None
    return sum(entry.stat().st_size for entry in store.rglob("*") if entry.is_file())


@contextmanager
def hold_store_writer(store):
    """Keep the disposable SQLite writer queued without changing the database."""
    databases = [path for path in store.iterdir() if stores.STORE_DATABASE.fullmatch(path.name)]
    if len(databases) != 1 or not databases[0].is_file() or databases[0].is_symlink():
        raise Blocked("shutdown needs one existing, owned artifact database")
    uri = databases[0].as_uri() + "?mode=rw"
    try:
        connection = sqlite3.connect(uri, timeout=1, uri=True)
    except sqlite3.Error as error:
        raise Blocked("could not open the owned database to hold its writer") from error
    with closing(connection):
        try:
            connection.execute("BEGIN IMMEDIATE")
        except sqlite3.Error as error:
            raise Blocked("could not hold the owned database writer") from error
        try:
            yield
        finally:
            connection.rollback()


def life_evidence(life, store=None):
    """Keep one lifetime's restore counters, timing, store size, and raw process samples."""
    answers = life["answers"]
    observed = answers["counters"]
    counters = {key: observed.get(key, 0) for key in (*COUNTERS, "typeChecks")}
    counters.update({key: observed[key] for key in ("compilerExportLoads", "compilerExportBytes", "stageNanos")
                     if key in observed})
    return {"counters": counters,
            "firstCorrectAtMs": answers["firstCorrectAtMs"], "elapsedMs": answers["elapsedMs"],
            "retries": answers["retries"], "saved": life.get("saved"), "storeBytes": store_bytes(store),
            "runtime": life.get("runtime")}


def reduce(scenarios):
    statuses = {row["status"] for row in scenarios.values()} - {"NOT APPLICABLE"}
    return "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses or not statuses else "PASS"


@contextmanager
def owned_runtime():
    # Socket paths must stay short; Darwin's temporary directory is long.
    with tempfile.TemporaryDirectory(prefix="rs-", dir=None if os.name == "nt" else "/tmp") as directory:
        yield Path(directory).resolve()


def socket_identity(path):
    try:
        info = os.lstat(path)
    except FileNotFoundError:
        return None
    return info.st_dev, info.st_ino, info.st_ctime_ns


def await_withdrawal(path, listener, daemon, seconds):
    """Wait until the daemon withdraws the listener it had; return whether it still runs then.

    The service closes and unlinks its listener once shutdown has begun, and
    only then drains queued saves. A refused or failed shutdown request
    leaves the listener in place, and a daemon that exited drains nothing.
    """
    if listener is None:
        return False
    deadline = time.monotonic() + seconds
    while daemon.poll() is None:
        if socket_identity(path) != listener:
            return daemon.poll() is None
        if time.monotonic() >= deadline:
            return False
        time.sleep(.01)
    return False


def await_rebind(path, stale, daemon, timeout):
    """Wait until a new daemon replaces the socket a killed one left behind."""
    deadline = time.monotonic() + timeout
    while socket_identity(path) in (None, stale) or not path.is_socket():
        if daemon.poll() is not None:
            raise RuntimeError("the daemon exited instead of replacing the stale socket")
        if time.monotonic() >= deadline:
            raise TimeoutError("the daemon did not replace the stale socket")
        time.sleep(.01)


@contextmanager
def service(args, spec, env, root, trace, directory, store=None, before_attach=None, *, crash=False, registered=None):
    """Run one daemon lifetime and one indexed MCP client in an owned runtime.

    before_attach runs after the daemon has opened its store and registered
    the project, and before a client makes it analyze and save packages.
    A restart with registered set must load the previous registry unchanged.

    This follows navigation.product_session, but the caller keeps the runtime
    directory across lifetimes and may prepare it, as a restarted daemon would.
    """
    options = SimpleNamespace(**vars(args), artifact_store=store)
    # A killed daemon leaves its socket; serve() would take it for the new one.
    stale = socket_identity(directory / "broker.sock")
    with (tempfile.TemporaryFile() as log,
          scale_request_path.serve(options, directory, env, log, inventory_bytes=spec.get("maxInventoryBytes")) as daemon,
          trace.own(daemon.pid, "broker")):
        engine = getattr(args, "engine", False)
        if engine:
            navigation.require_engine_command(daemon.args)
        if stale is not None:
            await_rebind(directory / "broker.sock", stale, daemon, args.timeout)
        if registered is None:
            config = directory / "project.json"
            profile = {"goos": env["GOOS"], "goarch": env["GOARCH"], "cgo": env["CGO_ENABLED"], "gowork": env["GOWORK"],
                       "indexTests": spec["indexTests"], "tags": spec["tags"], "buildFlags": [env["GOFLAGS"]],
                       "env": spec.get("compilerEnvironment", {})}
            scale.dump(config, {"root": str(root), "discovery": "git", "directoryFilters": spec.get("directoryFilters", []),
                                "profiles": {"default": profile}})
            project = scale_request_path.control(options, directory, env, "project", "add", "--config", config)
        else:
            project = saved_project(options, directory, env, registered)
        if before_attach is not None:
            before_attach()
        command = [args.broker, "mcp", "--root", root, "--runtime-dir", directory, "--indexed"]
        with scale.process(command, env, root, "restart-indexed", trace.tree) as proc:
            peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=False)

            def check_engine(admission):
                status = scale_request_path.control(options, directory, env, "status")
                tree = navigation.process_tree(daemon.pid)
                try:
                    observed = navigation.verify_engine_session(status, tree)
                    if observed["candidateSHA256"] != args.candidate_sha256:
                        raise ValueError("the running engine differs from the standalone archive")
                except ValueError as error:
                    raise navigation.CandidateFailure(str(error)) from error
                trace.engine_check = dict(observed, admission=admission)

            initialized = False
            try:
                trace.call("initialize", peer.initialize, root)
                initialized = True
                # Check before a deliberate kill. On a normal restart keep
                # process inspection outside the first-answer interval.
                if engine and crash:
                    check_engine("accepted")
                yield peer, daemon, project
            finally:
                # Preserve a scenario failure when teardown also fails after
                # the candidate exits. A successful body still needs its
                # final engine identity check.
                body_failed = sys.exc_info()[0] is not None
                try:
                    peer.close()
                except Exception:
                    if not body_failed:
                        raise
                if engine and not (crash and initialized):
                    try:
                        check_engine("accepted" if initialized else "refused")
                    except Exception:
                        if not body_failed:
                            raise


def saved_project(args, directory, env, registered):
    """Verify persisted registration through a management read before attaching."""
    try:
        project = scale_request_path.control(args, directory, env, "project", "get", "--id", registered["id"])
    except subprocess.CalledProcessError as error:
        raise navigation.CandidateFailure("the previous project is unavailable after restart") from error
    if project != registered or not project.get("available"):
        raise navigation.CandidateFailure("the stored project registration changed after restart")
    return project


def refused_start(args, directory, env, store):
    """Start a service that must refuse store; return its verdict and stderr tail."""
    command = scale_request_path.serve_command(args, directory)
    command.extend(("--experimental-artifact-store", store))
    if getattr(args, "engine", False):
        navigation.require_engine_command(command)
    with tempfile.TemporaryFile() as log:
        proc = subprocess.Popen(command, env=env, cwd=directory, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=log, start_new_session=True)
        socket, bound = directory / "broker.sock", False
        deadline = time.monotonic() + args.timeout
        while proc.poll() is None and time.monotonic() < deadline:
            if socket.exists():
                bound = True
                break
            time.sleep(.05)
        exited = proc.poll() is not None
        if not exited:
            scale.stop_process(proc)
            proc.wait(timeout=30)
        log.seek(0)
        stderr = log.read().decode("utf-8", "replace")[-4096:]
    status, reason = startup_refusal(proc.returncode if exited else None, bound, stderr)
    return {"status": status, "reason": reason, "exitCode": proc.returncode, "stderrTail": stderr}


class Scenarios:
    def __init__(self, args, spec, env, tree, expected, modules, work, layout):
        self.args, self.spec, self.env, self.tree = args, spec, env, tree
        self.expected, self.modules, self.work, self.layout = expected, modules, work, layout
        self.queries = expected["queries"]

    def answers(self, peer, trace, directory, env=None, *, spec=None, tree=None, expected=None, previous=None,
                measure_startup=False):
        """Answer every frozen query; with previous, only from a successor of that context identity."""
        root, environment, scope, files = tree or self.tree
        spec = spec or self.spec
        expected = expected or self.expected
        maximum = edits.batch_limit(peer, spec, trace)
        return edits.read_index(self.args, peer, trace, (root, env or environment, scope, files), directory, spec,
                                expected["queries"], expected, expected.get("mainModules", self.modules), maximum, previous,
                                measure_startup=measure_startup)

    def life(self, directory, store=None, env=None, saves=False, *, spec=None, tree=None, expected=None, registered=None,
             measure_startup=False):
        """Answer every frozen query in one lifetime; with saves, stop only after the store drains."""
        tree = tree or self.tree
        env = env or tree[1]
        with runtime.Trace() as trace, \
                service(self.args, spec or self.spec, env, tree[0], trace, directory, store,
                        registered=registered) as (peer, _, project):
            observed = self.answers(peer, trace, directory, env, spec=spec, tree=tree, expected=expected,
                                    measure_startup=measure_startup)
            memory = stores.steady_memory(trace.tree) if measure_startup else None
            saved = indexed_scale.wait_for_saves(self.args, directory, env) if saves else None
            state = scale_request_path.control(self.args, directory, env, "status")
        result = {"answers": observed, "saved": saved, "index": state.get("index") or {}, "project": project,
                  "runtime": trace.record()}
        if memory is not None:
            result["steadyMemorySamples"], result["steadyMemoryBytes"] = memory
        return result

    def paired_restart(self, mode):
        """Prime Go and daemon caches symmetrically, then restart in the same owned runtime."""
        enabled = mode == pairs.DEFAULT
        arm_args = SimpleNamespace(**(vars(self.args) | {"no_artifact_store": not enabled}))
        with owned_runtime() as directory:
            caches = directory / "caches"
            home = caches / "home"
            home.mkdir(parents=True, mode=0o700)
            env = dict(self.env, HOME=str(home), XDG_CACHE_HOME=str(caches / "xdg"),
                       GOCACHE=str(caches / "go-build"), GOPLSCACHE=str(caches / "gopls"))
            env.pop("GOPLSD_ARTIFACT_STORE", None)
            arm = Scenarios(arm_args, self.spec, env, self.tree, self.expected, self.modules, self.work, self.layout)
            path = directory / "artifacts"
            with indexed_scale.StoreFiles(path) as warm_files:
                filled = arm.life(directory, env=env, saves=enabled)
            saved = filled["saved"] or {}
            if enabled and (not saved.get("saved") or saved.get("failed") or saved.get("dropped")):
                raise navigation.CandidateFailure("the default store did not leave a drained and saved first lifetime")
            if not enabled and (path.exists() or filled["index"].get("artifactStore") is not None):
                raise navigation.CandidateFailure("the explicitly disabled arm opened the artifact store")
            load_before = runtime.reference_start(self.args.max_reference_load1, self.args.reference_wait_seconds, mode)
            with indexed_scale.StoreFiles(path) as measured_files:
                restarted = arm.life(directory, env=env, registered=filled["project"], measure_startup=True)
            index = restarted["answers"]["counters"]
            if enabled and (index.get("storeErrors") or not index.get("storeHits") or restarted["index"].get("artifactStoreUnavailable")):
                raise navigation.CandidateFailure("restart did not restore intact artifacts from the default store")
            if not enabled and (path.exists() or restarted["index"].get("artifactStore") is not None
                                or any(index.get(key) for key in COUNTERS)):
                raise navigation.CandidateFailure("restart used persistence in the explicitly disabled arm")
            return {"status": "PASS", "mode": mode, "startup": restarted["answers"]["startup"],
                    "firstCorrectAtMs": restarted["answers"]["firstCorrectAtMs"],
                    "steadyMemorySamples": restarted["steadyMemorySamples"],
                    "steadyMemoryBytes": restarted["steadyMemoryBytes"],
                    "hostLoadAverage": {"before": load_before, "after": os.getloadavg()},
                    "priming": life_evidence(filled), "restart": life_evidence(restarted, path),
                    "primingStoreFiles": warm_files.report(), "restartStoreFiles": measured_files.report()}

    def store_states(self, states=stores.STORE_STATES):
        """Fill an explicit store, then restart over each damaged copy of it."""
        results = {}
        store = self.work / "store"
        store.mkdir(mode=0o700)
        with owned_runtime() as directory:
            filled = self.life(directory, store, saves=True)
        saved = filled["saved"]
        if not saved.get("saved") or saved.get("failed") or saved.get("dropped"):
            raise Blocked("the first lifetime did not leave a drained artifact store")
        full = self.work / "store-full"
        shutil.copytree(store, full)
        for state in states:
            name = "store-" + state
            if state == STALE_GRAPH and (skipped := stale_graph_precondition(saved, self.spec)):
                results[name] = {"status": skipped[0], "reason": skipped[1], "filled": life_evidence(filled, full)}
                continue
            shutil.rmtree(store)
            shutil.copytree(full, store)
            try:
                report = stores.prepare_store(store, state)
                with owned_runtime() as directory:
                    life = self.life(directory, store)
                counters = life["answers"]["counters"]
                status, reason = store_state_verdict(state, report, counters)
                results[name] = {"status": status, "reason": reason, "storeState": report,
                                 "filled": life_evidence(filled, full), "restart": life_evidence(life, store)}
            except navigation.CandidateFailure as error:
                results[name] = {"status": "FAIL", "reason": str(error)}
            except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                results[name] = {"status": "BLOCKED", "reason": scale.error_text(error)}
        return results

    def default_store_unavailable(self):
        """A default store that cannot be opened safely leaves memory-only analysis, then recovers."""
        env = dict(self.env)
        env.pop("GOPLSD_ARTIFACT_STORE", None)
        with owned_runtime() as directory:
            default = directory / "artifacts"
            default.mkdir()
            default.chmod(0o755)
            degraded = self.life(directory, env=env, saves=True)
            reason = degraded["index"].get("artifactStoreUnavailable")
            if not reason:
                return {"status": "FAIL", "reason": "a non-private default store was not reported as unavailable"}
            default.chmod(0o700)
            recovered = self.life(directory, env=env, saves=True, registered=degraded["project"])
        if recovered["index"].get("artifactStoreUnavailable") or not (recovered["saved"] or {}).get("saved"):
            return {"status": "FAIL", "reason": "the next start did not retry and use the repaired default store"}
        if recovered["project"] != degraded["project"]:
            return {"status": "FAIL", "reason": "the project registration did not survive the restart"}
        return {"status": "PASS", "reason": None, "unavailable": reason,
                "lives": {"degraded": life_evidence(degraded), "recovered": life_evidence(recovered)}}

    def explicit_store_invalid(self):
        store = self.work / "explicit-shared"
        store.mkdir()
        store.chmod(0o755)
        with owned_runtime() as directory:
            return refused_start(self.args, directory, self.env, store)

    def explicit_store_owned(self):
        """A second service cannot take an explicit store the first one owns; the owner keeps serving."""
        store = self.work / "explicit-owned"
        store.mkdir(mode=0o700)
        with owned_runtime() as first, runtime.Trace() as trace, \
                service(self.args, self.spec, self.env, self.tree[0], trace, first, store) as (peer, _, _):
            self.answers(peer, trace, first)
            with owned_runtime() as second:
                result = refused_start(self.args, second, self.env, store)
            self.answers(peer, trace, first)
        return result

    def cache_tree(self, cache, env):
        """Return the scenario tree over a copy of the module cache.

        Answers then resolve into the copy, so the scope maps it as the
        module-cache root the oracle names. The copy must select the same
        sources as the prepared cache.
        """
        scope = oracle_test_scope.Scope(self.layout.roots, dict(self.layout.fixed, modcache=cache))
        packages = oracle_test_scope.graph(self.args.go, self.tree[0], dict(env, GOCACHE=str(self.work / "modcache-scope")),
                                           self.layout.patterns, self.spec["tags"], self.args.timeout,
                                           tests=self.spec["indexTests"])
        if scope.selected_sources(packages, self.spec["indexTests"]) != self.tree[3]:
            raise Blocked("the copied module cache selects different sources")
        return self.tree[0], env, scope, self.tree[3]

    def offline_missing_module(self):
        """A missing dependency fails offline without a download; external repair restores service."""
        module = module_root(self.expected["answers"], self.tree[3])
        if module is None:
            return {"status": "NOT APPLICABLE", "reason": "the profile resolves no module-cache dependency"}
        cache = self.work / "modcache"
        shutil.copytree(Path(self.spec["moduleCache"]), cache, symlinks=True)
        env = dict(self.env, GOMODCACHE=str(cache))
        tree = self.cache_tree(cache, env)
        renamed = hide_module(cache, module)
        before = cache_manifest(cache)
        try:
            with owned_runtime() as directory, runtime.Trace() as trace:
                try:
                    with service(self.args, self.spec, env, self.tree[0], trace, directory) as (peer, _, _):
                        self.answers(peer, trace, directory, tree=tree)
                    code = None
                except scale.RPCError as error:
                    code = error.failure
                except ValueError as error:
                    code = str(error).removeprefix("indexed query failed: ")
            if cache_manifest(cache) != before:
                return {"status": "FAIL", "reason": "the offline attach changed the module cache"}
            if code != LOAD_FAILURE:
                return {"status": "FAIL", "reason": f"a missing dependency returned {code!r}, not {LOAD_FAILURE}"}
        finally:
            restore_module(renamed)
        with owned_runtime() as directory:
            self.life(directory, tree=tree)
        return {"status": "PASS", "reason": None, "module": module.as_posix(), "refusal": code}

    def checked_snapshot(self, peer, trace, query, token=None):
        """Require one correct indexed reply and bind the returned capability to its epoch."""
        root, _, scope, files = self.tree
        client = indexed_scale.IndexedMCP(peer, root, indexed_scale.INDEXED_SNAPSHOT, self.spec["target"])
        client.snapshot = token
        arguments = snapshot_request(root, query, token)
        result = trace.call("snapshot-probe", peer.call, "tools/call", arguments, probe=query["id"])
        try:
            payload = client.decode_call(result)
            hits, = payload["results"]
            answer = [list(span) for span in navigation.normalized_locations(scope, files, hits["locations"])]
        except (KeyError, ValueError, TypeError) as error:
            raise navigation.CandidateFailure("the broker did not return a valid indexed snapshot answer") from error
        operation = query["operations"][0]
        if answer != self.expected["answers"][query["id"]][operation]:
            raise navigation.CandidateFailure("the indexed snapshot answer differs from the frozen oracle")
        return client.identity, client.snapshot

    def stale_snapshot_after_crash(self):
        """Replay a real snapshot capability after killing and restarting its publisher."""
        if os.name == "nt":
            return {"status": "NOT APPLICABLE", "reason": "the scenario uses POSIX process signals"}
        root = self.tree[0]
        query = self.queries[0]
        store = self.work / "snapshot-store"
        store.mkdir(mode=0o700)
        with owned_runtime() as directory:
            with runtime.Trace() as trace, \
                    service(self.args, self.spec, self.env, root, trace, directory, store, crash=True) as (peer, daemon, project):
                original = self.answers(peer, trace, directory)
                before, token = self.checked_snapshot(peer, trace, query)
                bound, _ = self.checked_snapshot(peer, trace, query, token)
                if original["identity"] != before or bound != before:
                    raise navigation.CandidateFailure("the captured snapshot does not replay in its own generation")
                saves = indexed_scale.wait_for_saves(self.args, directory, self.env)
                if not saves.get("saved") or saves.get("failed") or saves.get("dropped"):
                    raise Blocked("the first lifetime did not leave a drained artifact store")
                owned = owned_processes(daemon.pid)
                os.kill(daemon.pid, signal.SIGKILL)
                daemon.wait(timeout=30)
                orphans = survivors(owned, ORPHAN_SECONDS)
                kill_owned(orphans)
            with runtime.Trace() as trace, \
                    service(self.args, self.spec, self.env, root, trace, directory, store, registered=project) as (peer, _, saved):
                current = self.answers(peer, trace, directory)
                response = trace.call("old-snapshot", peer.call, "tools/call", snapshot_request(root, query, token))
                refusal = stale_snapshot_refusal(response)
                after, fresh_token = self.checked_snapshot(peer, trace, query)
                state = scale_request_path.control(self.args, directory, self.env, "status")
        if after != current["identity"] or fresh_token == token or not current["counters"].get("storeHits"):
            raise navigation.CandidateFailure("the restart did not serve a new snapshot from the reopened store")
        lifetime = {"answers": current, "index": state.get("index") or {}, "project": saved, "runtime": trace.record()}
        verdict, reason = crash_verdict("crash-stale-snapshot", {}, orphans, lifetime, {before["backendEpoch"]}, project)
        return {"status": verdict, "reason": reason, "oldSnapshotRefusal": refusal, "initialSnapshotReplay": "verified",
                "freshAfterRefusal": True, "ownedChildren": len(owned), "orphans": len(orphans),
                "identities": {"beforeCrash": before, "restarted": after}, "restart": life_evidence(lifetime, store)}

    def begin_shutdown(self, directory, daemon, seconds=SHUTDOWN_SECONDS):
        """Request shutdown; record whether the daemon withdrew its listener and still runs.

        Only a withdrawn listener of the live original daemon shows that
        shutdown began; the command's exit status is kept as evidence.
        """
        path = directory / "broker.sock"
        listener = socket_identity(path)
        command = [self.args.broker, "shutdown", "--runtime-dir", directory, "--json"]
        stopping = subprocess.Popen(command, env=self.env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                    stderr=subprocess.DEVNULL)
        try:
            began = await_withdrawal(path, listener, daemon, seconds)
        finally:
            if stopping.poll() is None:
                stopping.kill()
            stopping.wait(timeout=30)
        return {"began": began, "exitCode": stopping.returncode}

    def crash(self, name):
        """SIGKILL the daemon at an observed point, then restart over the same runtime and store."""
        if os.name == "nt":
            return {"status": "NOT APPLICABLE", "reason": "crash points use POSIX process signals"}
        store = self.work / name
        store.mkdir(mode=0o700)
        tree, expected = self.tree, self.expected
        successor = name == "crash-successor-publication"
        if successor:
            # The edit stays for the restart; it must not reach the prepared fixture.
            tree = self.disposable_tree(name + "-checkout")
            file = self.queries[0]["file"]
            original, changed, edit = plan_successor_edit(tree[0], file)
            expected = dict(expected, checkoutSHA256=original)
        background = {}
        with owned_runtime() as directory:
            with runtime.Trace() as trace, ExitStack() as lifetime, ExitStack() as faults:
                # The store is open before attachment and may drain faster than
                # the crash point. Hold its writer through the kill, and
                # release it before the restarted lifetime tries to open it.
                before_attach = None
                writer_held = name in ("crash-shutdown", "crash-queued-save")
                if writer_held:
                    before_attach = partial(faults.enter_context, hold_store_writer(store))
                service_env = tree[1]
                barrier = None
                if successor:
                    barrier = directory / "successor-publication"
                    barrier.mkdir(mode=0o700)
                    service_env = dict(service_env, GOPLSD_TEST_SUCCESSOR_PUBLICATION_BARRIER=str(barrier))
                peer, daemon, project = lifetime.enter_context(service(
                    self.args, self.spec, service_env, tree[0], trace, directory, store, before_attach, crash=True))
                predecessor = None
                if successor:
                    prior = self.answers(peer, trace, directory, tree=tree, expected=expected)
                    predecessor = prior["identity"]
                    expected = dict(expected, checkoutSHA256=changed)

                def read():
                    try:
                        background["answers"] = self.answers(peer, trace, directory, tree=tree, expected=expected,
                                                             previous=predecessor)["answers"]
                    except navigation.CandidateFailure as error:
                        background["error" if interrupted(error) else "wrong"] = str(error)
                    except Exception as error:  # The killed daemon may break the client in any way.
                        background["error"] = scale.failure_reason(error)
                    finally:
                        background["finishedAt"] = time.monotonic()
                worker = threading.Thread(target=read, daemon=True)
                if successor:
                    edits.write_files(tree[0], {file: edit}, atomic=True)
                worker.start()
                status = outstanding = shutdown = None
                deadline = time.monotonic() + self.args.timeout
                while time.monotonic() < deadline:
                    # Check once more after the client finishes: saves may still be queued.
                    finished = not worker.is_alive()
                    current = scale_request_path.control(self.args, directory, tree[1], "status")
                    # A read still running after the sample was outstanding throughout it.
                    outstanding = worker.is_alive()
                    reached = (successor_publication_point(current, predecessor, barrier / "reached") if successor
                               else crash_point(name, current, outstanding))
                    if reached:
                        status = current
                        break
                    if finished and (not successor or "wrong" in background):
                        break
                    time.sleep(.005 if successor else .05)
                if status is None:
                    worker.join(self.args.timeout)
                    verdict = "FAIL" if "wrong" in background else "BLOCKED"
                    reason = background.get("wrong", "the daemon never reached an observed crash point")
                    return {"status": verdict, "reason": reason, "interruptedClient": interrupted_client(background)}
                barrier_identity = (barrier / "reached").read_text(encoding="utf-8").strip() if successor else None
                owned = owned_processes(daemon.pid)
                if name == "crash-shutdown":
                    shutdown = self.begin_shutdown(directory, daemon)
                    shutdown["writerHeld"] = writer_held
                    if not shutdown["began"]:
                        worker.join(self.args.timeout)
                        return {"status": "BLOCKED", "shutdown": shutdown,
                                "reason": "shutdown did not withdraw the listener while the daemon still ran"}
                pending_at_kill = None
                if name == "crash-queued-save":
                    status = scale_request_path.control(self.args, directory, tree[1], "status")
                    pending_at_kill = ((status.get("index") or {}).get("artifactStore") or {}).get("pending", 0)
                    if pending_at_kill <= 0:
                        worker.join(self.args.timeout)
                        return {"status": "BLOCKED", "reason": "the held store had no queued save before SIGKILL"}
                if successor and not (barrier / "reached").is_file():
                    worker.join(self.args.timeout)
                    return {"status": "BLOCKED", "reason": "the publication barrier was released before SIGKILL"}
                read_outstanding_at_kill = worker.is_alive() if name == "crash-active-read" else None
                daemon_exit_code, killed, signal_at = kill_daemon(daemon)
                worker.join(self.args.timeout)
                orphans = survivors(owned, ORPHAN_SECONDS)
                kill_owned(orphans)
                if not killed:
                    return {"status": "BLOCKED", "reason": "SIGKILL did not terminate the live daemon",
                            "daemonExitCode": daemon_exit_code}
            try:
                restarted = self.life(directory, store, saves=True, tree=tree, expected=expected, registered=project)
            except (navigation.CandidateFailure, RuntimeError, TimeoutError, subprocess.SubprocessError) as error:
                # Stale locks, sockets or children left by the kill must not stop the next start.
                return {"status": "FAIL", "reason": f"the service did not restart after the crash: {error}",
                        "ownedChildren": len(owned), "orphans": len(orphans)}
        crash_evidence = {"readOutstandingAtKill": read_outstanding_at_kill, "signalAt": signal_at,
                          "writerHeld": writer_held, "pendingAtKill": pending_at_kill}
        verdict, reason = crash_verdict(name, background, orphans, restarted, epochs(status), project, crash_evidence)
        result = {"status": verdict, "reason": reason, "ownedChildren": len(owned), "orphans": len(orphans),
                  "interruptedClient": interrupted_client(background),
                  "daemonExitCode": daemon_exit_code,
                  "crashStatus": {"manager": {key: status["manager"].get(key) for key in ("pending", "active", "queued")},
                                  "artifactStore": (status.get("index") or {}).get("artifactStore"),
                                  "indexBusySlots": (status.get("index") or {}).get("busySlots"),
                                  "readOutstanding": outstanding,
                                  "readOutstandingAtKill": read_outstanding_at_kill,
                                  "writerHeld": writer_held,
                                  "pendingAtKill": pending_at_kill},
                  # The identities the epoch check compares, so a reused one can be read from the result.
                  "identities": {"beforeCrash": [entry.get("identity") for entry in status["manager"].get("contexts") or []],
                                 "restarted": restarted["answers"]["identity"]},
                  "restart": life_evidence(restarted, store)}
        if successor:
            result["crashStatus"]["successorPredecessor"] = predecessor
            result["crashStatus"]["publicationBarrier"] = {
                "phase": "validated-successor-before-manager-publication",
                "identity": barrier_identity,
            }
        if getattr(self.args, "engine", False):
            result["crashStatus"]["engineCheck"] = trace.engine_check
        if shutdown is not None:
            result["shutdown"] = shutdown
        return result

    @staticmethod
    def key_change(lives, store, *, every_key):
        counters = {life: observed["answers"]["counters"] for life, observed in lives.items()}
        status, reason = key_change_verdict(counters.get("baseline"), counters["changed"], counters["reverted"],
                                            every_key=every_key)
        # Lifetimes share one store, so its size is recorded only at the end.
        return {"status": status, "reason": reason, "storeBytes": store_bytes(store),
                "lives": {life: life_evidence(observed) for life, observed in lives.items()}}

    def key_change_tags(self):
        """An added build tag re-keys every package; reverting it restores the stored artifacts."""
        store = self.work / "key-tags"
        store.mkdir(mode=0o700)
        tagged = dict(self.spec, tags=sorted({*self.spec["tags"], PROBE_TAG}))
        lives = {}
        for life, spec, saves in (("filled", None, True), ("changed", tagged, True), ("reverted", None, False)):
            with owned_runtime() as directory:
                lives[life] = self.life(directory, store, saves=saves, spec=spec)
        return self.key_change(lives, store, every_key=True)

    def key_change_workspace(self):
        """Restart across the pinned etcd membership edit without re-registering the project."""
        fixture = json.loads(WORKSPACE_FIXTURE.read_text(encoding="utf-8"))
        source = self.layout.source
        if source["corpus"] != fixture["corpus"] or self.spec["profileID"] != fixture["workspaceProfile"]:
            return {"status": "NOT APPLICABLE", "reason": "the profile has no pinned workspace mutation"}
        if source["revision"] != fixture["revision"] or self.modules != fixture["workspace"]["mainModules"]:
            raise Blocked("the workspace mutation fixture differs from the prepared profile")
        _, modules, _ = profiles.load_recipe(source, self.spec["profileID"])
        tree = self.disposable_tree("workspace-membership")
        root, env, scope, _ = tree
        workspace = root / "go.work"
        if Path(env["GOWORK"]) != workspace:
            raise Blocked("the workspace mutation requires the checkout's committed go.work")
        original = workspace.read_bytes()
        change = fixture["workspaceChanges"]["removeUse"]
        changed, patterns, remaining = workspace_removal(original, self.layout.patterns, modules, change)
        store = self.work / "workspace-store"
        store.mkdir(mode=0o700)
        with owned_runtime() as directory:
            filled = self.life(directory, store, saves=True, tree=tree)
            registered = filled["project"]
            baseline = self.life(directory, store, tree=tree, registered=registered)
            try:
                edits.write_files(root, {"go.work": changed}, atomic=True)
                expected, updated_files, observed = self.removed_workspace_oracle(tree, patterns, remaining)
                updated_tree = root, env, scope, updated_files
                edited = self.life(directory, store, saves=True, tree=updated_tree, expected=expected, registered=registered)
            finally:
                edits.write_files(root, {"go.work": original}, atomic=True)
            reverted = self.life(directory, store, tree=tree, registered=registered)
        lives = {"filled": filled, "baseline": baseline, "changed": edited, "reverted": reverted}
        result = self.key_change(lives, store, every_key=False)
        result["workspaceChange"] = {
            "fixtureSHA256": scale.digest(WORKSPACE_FIXTURE), "removedModule": change["module"], "path": "go.work",
            "beforeSHA256": hashlib.sha256(original).hexdigest(), "afterSHA256": hashlib.sha256(changed).hexdigest(),
            "mainModules": {name: life["answers"]["mainModules"] for name, life in lives.items()},
            "oracleMainModules": observed, "oracleAnswers": expected["answers"],
            "checkoutSHA256": expected["checkoutSHA256"], "projectRegistrationRetained": True,
        }
        return result

    def removed_workspace_oracle(self, tree, patterns, modules):
        """Bind the edited checkout to independently selected packages and answers."""
        root, env, scope, _ = tree
        with owned_runtime() as directory, guard.read_only_checkout(root) as checkout, runtime.Trace() as trace:
            oracle_env = dict(env, GOCACHE=str(directory / "go-build"), GOPLSCACHE=str(directory / "gopls-cache"))
            observed = profiles.main_modules(self.args.go, root, root, oracle_env, modules, self.args.timeout)
            packages = oracle_test_scope.graph(self.args.go, root, oracle_env, patterns, self.spec["tags"],
                                               self.args.timeout, tests=self.spec["indexTests"])
            files = scope.selected_sources(packages, self.spec["indexTests"])
            answers = edits.oracle_answers(self.args, oracle_env, root, scope, files, trace, self.queries, self.spec, directory)
        if answers != self.expected["answers"]:
            raise Blocked("the remaining workspace probes no longer match their pinned answers")
        expected = dict(self.expected, answers=answers, checkoutSHA256=checkout["afterSHA256"], mainModules=len(observed))
        return expected, files, observed

    def key_change_sdk(self):
        """Restart with the same store and checkout under a different supported SDK."""
        alternate = getattr(self.args, "alternate_go", None)
        if alternate is None:
            status = "BLOCKED" if getattr(self.args, "scenario", None) else "NOT APPLICABLE"
            return {"status": status, "reason": "no alternate analysis SDK was supplied"}
        root, env, _, _ = self.tree
        _, primary = sdk_identity(self.args.go, env, self.args.timeout)
        alt_root, secondary, physical_alternate, alt_env = selected_alternate_sdk(alternate, env, self.args.timeout)
        if secondary["sha256"] == primary["sha256"] or secondary["version"] == primary["version"]:
            raise Blocked("the alternate analysis SDK must be a different Go release")
        if secondary["host"] != primary["host"]:
            raise Blocked("the alternate analysis SDK must run on the same host target")
        scope = oracle_test_scope.Scope(self.layout.roots, self.layout.fixed | {"sdk": alt_root})
        alt_args = SimpleNamespace(**(vars(self.args) | {"go": physical_alternate}))
        with owned_runtime() as directory, guard.read_only_checkout(root) as checkout, runtime.Trace() as trace:
            oracle_env = dict(alt_env, GOCACHE=str(directory / "go-build"), GOPLSCACHE=str(directory / "gopls-cache"))
            packages = oracle_test_scope.graph(physical_alternate, root, oracle_env, self.layout.patterns, self.spec["tags"],
                                               self.args.timeout, tests=self.spec["indexTests"])
            files = scope.selected_sources(packages, self.spec["indexTests"])
            answers = edits.oracle_answers(alt_args, oracle_env, root, scope, files, trace, self.queries, self.spec, directory)
        expected = dict(self.expected, answers=answers, checkoutSHA256=checkout["afterSHA256"])
        alt_tree = root, alt_env, scope, files
        alt = Scenarios(alt_args, self.spec, alt_env, alt_tree, expected, self.modules, self.work, self.layout)
        store = self.work / "sdk-store"
        store.mkdir(mode=0o700)
        with owned_runtime() as directory:
            filled = self.life(directory, store, saves=True)
            registered = filled["project"]
            baseline = self.life(directory, store, registered=registered)
            changed = alt.life(directory, store, saves=True, registered=registered)
            reverted = self.life(directory, store, registered=registered)
        if sdk_identity(physical_alternate, alt_env, self.args.timeout)[1] != secondary:
            raise Blocked("the alternate analysis SDK changed during the scenario")
        lives = {"filled": filled, "baseline": baseline, "changed": changed, "reverted": reverted}
        result = self.key_change(lives, store, every_key=True)
        if changed["answers"]["counters"].get("storedGraphs", 0):
            result.update(status="FAIL", reason="the alternate SDK restored a graph recorded under the primary SDK")
        result["sdkChange"] = {"primary": primary, "alternate": secondary, "oracleAnswers": answers,
                               "checkoutSHA256": checkout["afterSHA256"], "projectRegistrationRetained": True}
        return result

    def disposable_tree(self, name):
        """Clone the prepared checkout into the work tree, so a scenario may edit it."""
        layout = self.layout
        repository = self.work / name / "repository"
        repository.parent.mkdir()
        git = dict(self.env, GIT_TERMINAL_PROMPT="0")
        for command in (["git", "clone", "--quiet", "--shared", "--no-checkout", str(layout.repository), str(repository)],
                        ["git", "-C", str(repository), "checkout", "--quiet", "--detach", layout.revision]):
            subprocess.run(command, env=git, capture_output=True, timeout=self.args.timeout, check=True)
        if guard.snapshot_checkout(repository)["sha256"] != layout.checkoutSHA256:
            raise Blocked("a clone of the prepared checkout does not reproduce its bytes")
        roots = {identity: repository / path.relative_to(layout.repository) for identity, path in layout.roots.items()}
        env = dict(self.env)
        if env["GOWORK"] != "off":
            env["GOWORK"] = str(repository / Path(env["GOWORK"]).relative_to(layout.repository))
        scope = oracle_test_scope.Scope(roots, layout.fixed)
        packages = oracle_test_scope.graph(self.args.go, roots["checkout"], dict(env, GOCACHE=str(self.work / name / "scope")),
                                           layout.patterns, self.spec["tags"], self.args.timeout, tests=self.spec["indexTests"])
        if scope.selected_sources(packages, self.spec["indexTests"]) != self.tree[3]:
            raise Blocked("the cloned checkout selects different sources")
        return roots["checkout"], env, scope, self.tree[3]

    def store_full_filesystem(self):
        """An explicit store on a full file system follows the documented capacity policy."""
        with small_filesystem(self.work, self.args.small_filesystem) as mount:
            # The recovered lifetime may edit a file; the edit must not reach the prepared fixture.
            tree = self.disposable_tree("full-filesystem")
            store, filler = mount / "store", mount / "filler"
            store.mkdir(mode=0o700)
            try:
                filled = fill(filler)
                try:
                    with owned_runtime() as directory:
                        full = self.life(directory, store)
                except (RuntimeError, TimeoutError, subprocess.SubprocessError) as error:
                    # The documented policy keeps a full explicit store from stopping startup.
                    return {"status": "FAIL", "reason": f"the service did not start with its store on a full file system: {error}",
                            "fillerBytes": filled}
                filler.unlink()
                with owned_runtime() as directory:
                    filling = self.filling_life(directory, store, filler)
                filler.unlink()
                with owned_runtime() as directory:
                    recovered = self.recovered_life(directory, store, tree)
            finally:
                filler.unlink(missing_ok=True)
                shutil.rmtree(store, ignore_errors=True)
        status, reason = full_filesystem_verdict(full, filling, recovered)
        lives = {"full": life_evidence(full), "filling": life_evidence(filling), "recovered": life_evidence(recovered)}
        if recovered["edit"] is not None:
            lives["edited"] = life_evidence(recovered["edit"])
        return {"status": status, "reason": reason, "fillerBytes": filled,
                "fullStart": full["index"].get("artifactStoreUnavailable"),
                "fillingStore": filling["index"].get("artifactStore"), "fillingFillerBytes": filling["fillerBytes"],
                "recovery": recovery_evidence(recovered), "lives": lives}

    def recovered_life(self, directory, store, tree):
        """Answer and drain the store; if the first load failed some artifacts, edit one file and drain again.

        An appended comment changes no package API, and an importer's key
        covers its dependencies' APIs, not their source bytes
        (internal/semanticindex/inputs.go, importerKey). The edit therefore
        re-keys only the packages that compile the file, a test variant
        included. If their small batch fits, its commit makes the persister
        retry the artifacts the first load could not save.
        The file is restored after the lifetime, so the daemon never sees
        the revert.
        """
        root, env = tree[0], tree[1]
        name = self.queries[0]["file"]
        path = root / name
        original = path.read_bytes()
        expected = dict(self.expected, checkoutSHA256=guard.snapshot_checkout(root)["sha256"])
        edit = None
        try:
            with runtime.Trace() as trace, \
                    service(self.args, self.spec, env, root, trace, directory, store) as (peer, _, project):
                observed = self.answers(peer, trace, directory, tree=tree, expected=expected)
                saved = indexed_scale.wait_for_saves(self.args, directory, env)
                if saved.get("failed"):
                    # Replaced whole, so the running daemon never reads a partly written file.
                    edits.write_files(root, {name: original + SUCCESSOR_EDIT}, atomic=True)
                    changed = dict(expected, checkoutSHA256=guard.snapshot_checkout(root)["sha256"])
                    # A successor generation shows that the daemon saw the edit and analyzed the package again.
                    edited = self.answers(peer, trace, directory, tree=tree, expected=changed, previous=observed["identity"])
                    edit = {"file": name, "answers": edited, "saved": indexed_scale.wait_for_saves(self.args, directory, env)}
                state = scale_request_path.control(self.args, directory, env, "status")
        finally:
            path.write_bytes(original)
        return {"answers": observed, "saved": saved, "edit": edit, "index": state.get("index") or {}, "project": project,
                "runtime": trace.record()}

    def filling_life(self, directory, store, filler):
        """Open the store with space, fill the file system, then analyze and save.

        Attaching the client starts the first load, and the persister commits
        its artifacts in chunks while that load runs. A file system filled
        after the attach would already hold most of the store, and removing
        the filler would free nothing for the next lifetime.
        """
        filled = []
        with runtime.Trace() as trace, \
                service(self.args, self.spec, self.env, self.tree[0], trace, directory, store,
                        before_attach=lambda: filled.append(fill(filler))) as (peer, _, project):
            observed = self.answers(peer, trace, directory)
            saved = indexed_scale.wait_for_saves(self.args, directory, self.env)
            state = scale_request_path.control(self.args, directory, self.env, "status")
        return {"answers": observed, "saved": saved, "index": state.get("index") or {}, "project": project,
                "fillerBytes": filled[0], "runtime": trace.record()}

    def key_change_embedded(self):
        """Changing only an embedded file re-keys its packages; reverting it restores them."""
        asset = embedded_asset(self.layout.oracle)
        if asset is None:
            return {"status": "NOT APPLICABLE", "reason": "the profile selects no embedded input"}
        tree = self.disposable_tree("embedded")
        original = (tree[0] / asset).read_bytes()
        return dict(self.key_change_file(tree, asset.as_posix(), original, original + b"\n", "key-embedded"),
                    asset=asset.as_posix())

    def key_change_api(self):
        """Restart after a package gains an exported declaration, then revert it."""
        name = next((query["file"] for query in self.queries if query["file"].endswith(".go")
                     and not query["file"].endswith("_test.go") and not guard.protected(query["file"])), None)
        if name is None or any(query["id"] == API_QUERY for query in self.queries):
            raise Blocked("the profile needs a production Go probe and a free API probe identifier")
        tree = self.disposable_tree("api")
        original = (tree[0] / name).read_bytes()
        changed, query = api_probe(name, original)
        return self.key_change_file(tree, name, original, changed, "key-api", query=query)

    def key_change_file(self, tree, name, original, changed_bytes, store_name, *, query=None):
        """Fill, restart, edit one owned file, restart, and repeat after the revert."""
        root, env, scope, files = tree
        before = guard.snapshot_checkout(root)
        entry = before["entries"].get(name, {})
        original_digest = hashlib.sha256(original).hexdigest()
        if entry.get("type") != "file" or entry.get("sha256") != original_digest:
            raise Blocked("the mutation needs a stable regular file in the checkout")
        after = hashlib.sha256(changed_bytes).hexdigest()
        mutated_entries = before["entries"] | {name: dict(entry, sha256=after)}
        unchanged = dict(self.expected, checkoutSHA256=before["sha256"])
        changed = dict(self.expected, checkoutSHA256=guard.manifest_digest(mutated_entries))
        store = self.work / store_name
        store.mkdir(mode=0o700)
        lives = {}
        api = None
        for life in ("filled", "baseline"):
            with owned_runtime() as directory:
                lives[life] = self.life(directory, store, saves=True, tree=tree, expected=unchanged)
        try:
            edits.write_files(root, {name: changed_bytes}, atomic=True)
            if query is not None:
                queries = [*self.queries, query]
                with owned_runtime() as directory, runtime.Trace() as trace:
                    oracle_env = dict(env, GOCACHE=str(directory / "go-build"), GOPLSCACHE=str(directory / "gopls-cache"))
                    edits.native_diagnostics(self.args, oracle_env, root, {"files": [name]})
                    answers = edits.oracle_answers(self.args, oracle_env, root, scope, files, trace,
                                                   queries, self.spec, directory)
                api = check_api_oracle(self.expected["answers"], answers, name)
                changed.update(queries=queries, answers=answers)
            with owned_runtime() as directory:
                lives["changed"] = self.life(directory, store, saves=True, tree=tree, expected=changed)
        finally:
            edits.write_files(root, {name: original}, atomic=True)
        with owned_runtime() as directory:
            lives["reverted"] = self.life(directory, store, tree=tree, expected=unchanged)
        result = self.key_change(lives, store, every_key=False)
        result["mutation"] = {"path": name, "beforeSHA256": original_digest, "afterSHA256": after}
        if api is not None:
            result["apiOracle"] = {"query": query, "answer": api}
        return result


def verify_inputs(args, expected, prepared, spec_path):
    """Bind the scenario to the oracle exactly as campaign-replay does."""
    source, queries = oracle.read_campaign_queries(prepared, expected["queries"])
    tools = navigation.native_tools(args.go, args.backend, args.manifest)
    if (expected["status"] != "PASS" or expected["corpus"] != source["corpus"]
            or expected["sourceRevision"] != source["revision"]
            or expected["queryCatalogSHA256"] != source["queryCatalogSHA256"]
            or expected["scopeSHA256"] != scale.digest(spec_path) or expected["tools"] != tools
            or set(expected["answers"]) != {query["id"] for query in queries}):
        raise Blocked("the independent oracle does not match the scenario inputs")
    return source, queries


@contextmanager
def bound_profile(args, work):
    """Bind the prepared profile to its oracle and keep its checkout read-only while the caller runs."""
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    oracle_record = json.loads(args.oracle.read_text(encoding="utf-8"))
    spec = json.loads(args.scope.read_text(encoding="utf-8"))
    if spec.get("indexedAdmission"):
        raise Blocked("the profile is refused by indexed admission")
    source, queries = verify_inputs(args, oracle_record, prepared, args.scope)
    # The campaign environment creates its home inside this directory, not the directory itself.
    (work / "env").mkdir()
    env, fixed = oracle.campaign_environment(args.go, spec, work / "env", args.timeout)
    roots, env, patterns = oracle.campaign_scope(spec["original"], env, work / "build")
    root = roots["checkout"]
    oracle.verify_prepared_checkout(repository, source, env)
    with guard.read_only_checkout(repository) as observed:
        if observed["beforeSHA256"] != oracle_record["checkouts"]["source"]["afterSHA256"]:
            raise Blocked("source bytes do not match the independent oracle")
        scope = oracle_test_scope.Scope(roots, fixed)
        packages = oracle_test_scope.graph(args.go, root, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                           spec["tags"], args.timeout, tests=spec["indexTests"])
        files = scope.selected_sources(packages, spec["indexTests"])
        prefix = root.relative_to(repository)
        for query in queries:
            query["file"] = Path(query["file"]).relative_to(prefix).as_posix()
        expected = {"answers": oracle_record["answers"], "queries": queries,
                    "checkoutSHA256": guard.snapshot_checkout(root)["sha256"]}
        layout = SimpleNamespace(repository=repository, source=source, revision=source["revision"], roots=roots, fixed=fixed,
                                 patterns=patterns, checkoutSHA256=observed["beforeSHA256"], oracle=oracle_record)
        yield SimpleNamespace(spec=spec, env=env, tree=(root, env, scope, files), expected=expected, layout=layout,
                              source=source, observed=observed, repository=repository)


def run(args, work, result):
    with bound_profile(args, work) as bound:
        spec, env, source, observed, repository = bound.spec, bound.env, bound.source, bound.observed, bound.repository
        scenarios = Scenarios(args, spec, env, bound.tree, bound.expected, args.main_modules, work, bound.layout)
        result.update(checkout=observed, corpus=source["corpus"], sourceRevision=source["revision"],
                      scopeSHA256=scale.digest(args.scope), oracleSHA256=scale.digest(args.oracle),
                      system=runtime.observed_system(args.go, repository))
        if args.store_pairs:
            pairs.measure(args, scenarios, result)
            return
        selected = args.scenario or SCENARIOS
        wanted = [name for name in selected if name.startswith("store-") and name != "store-full-filesystem"]
        if wanted:
            result["stage"] = "store states"
            try:
                states = scenarios.store_states([name.removeprefix("store-") for name in wanted])
            except navigation.CandidateFailure as error:
                states = dict.fromkeys(wanted, {"status": "FAIL", "reason": str(error)})
            except (Blocked, OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                states = dict.fromkeys(wanted, {"status": "BLOCKED", "reason": scale.error_text(error)})
            result["scenarios"].update({name: states[name] for name in wanted})
        for name, method in (("default-store-unavailable", scenarios.default_store_unavailable),
                             ("explicit-store-invalid", scenarios.explicit_store_invalid),
                             ("explicit-store-owned", scenarios.explicit_store_owned),
                             ("offline-missing-module", scenarios.offline_missing_module),
                             ("crash-stale-snapshot", scenarios.stale_snapshot_after_crash)):
            if name not in selected:
                continue
            result["stage"] = name
            try:
                result["scenarios"][name] = method()
            except navigation.CandidateFailure as error:
                result["scenarios"][name] = {"status": "FAIL", "reason": str(error)}
            except (Blocked, OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                result["scenarios"][name] = {"status": "BLOCKED", "reason": scale.error_text(error)}
        methods = {name: (lambda name=name: scenarios.crash(name)) for name in CRASHES}
        methods.update({"key-change-tags": scenarios.key_change_tags, "key-change-api": scenarios.key_change_api,
                        "key-change-workspace": scenarios.key_change_workspace, "key-change-sdk": scenarios.key_change_sdk,
                        "key-change-embedded": scenarios.key_change_embedded,
                        "store-full-filesystem": scenarios.store_full_filesystem})
        for name, method in methods.items():
            if name not in selected:
                continue
            result["stage"] = name
            try:
                result["scenarios"][name] = method()
            except navigation.CandidateFailure as error:
                result["scenarios"][name] = {"status": "FAIL", "reason": str(error)}
            except (Blocked, OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                result["scenarios"][name] = {"status": "BLOCKED", "reason": scale.error_text(error)}


def add_candidate_options(parser):
    """Use one candidate contract for prepared-profile scenarios."""
    parser.add_argument("--broker", type=scale.absolute_program)
    parser.add_argument("--backend", type=scale.absolute_program)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path)
    acceptance_suite.add_engine_options(parser)
    parser.add_argument("--archive", type=Path, help="standalone broker archive for --engine")
    parser.add_argument("--sha256", help="expected SHA-256 of the standalone archive")


def check_candidate_flags(parser, args):
    acceptance_suite.validate_engine_options(parser, args)
    native = (args.broker, args.backend, args.manifest)
    if args.engine:
        if any(native) or not args.archive or not args.sha256:
            parser.error("--engine requires --archive and --sha256 and forbids --broker, --backend and --backend-manifest")
    elif not all(native) or args.archive is not None or args.sha256 is not None:
        parser.error("native runs require --broker, --backend and --backend-manifest and take no archive")


def check_workspace_options(parser, args):
    """Protect inputs before even a failed preflight can publish a result."""
    check_candidate_flags(parser, args)
    if not args.engine:
        return
    # The x/tools calibration writes --budget. The etcd calibration writes --budget-output.
    destinations = {"output", "budget_output", "log_dir"}
    if getattr(args, "calibrate", False) and not hasattr(args, "budget_output"):
        destinations.add("budget")
    inputs = {path.resolve() for key, path in vars(args).items() if isinstance(path, Path) and key not in destinations}
    if isinstance(args.scope, dict):
        inputs.update(path.resolve() for path in args.scope.values())
    inputs.add((args.prepared / "source.json").resolve())
    try:
        sdk = scale.absolute_program(args.go)
        inputs.update((sdk.resolve(), scale.resolve_go(sdk).resolve()))
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
        parser.error(f"cannot resolve the analysis SDK: {error}")
    for key in destinations:
        path = getattr(args, key, None)
        if path is None:
            continue
        if path.resolve() in inputs or (path.exists() and any(item.exists() and path.samefile(item) for item in inputs)):
            parser.error(f"--{key.replace('_', '-')} must not name an input file")


@contextmanager
def workspace_candidate(args, work, result):
    """Keep the isolated executable through the final integrity check, including for calibration."""
    if not args.engine:
        args.go = scale.resolve_go(scale.absolute_program(args.go))
        args.manifest = args.manifest.resolve(strict=True)
        args.backend_manifest = args.manifest
        yield
        return

    # Keep the original digests separate from the driver's mutable report.
    identity = {}
    bind_candidate(args, work, identity)
    result.update(identity)
    args.engine_checks = result["engineChecks"] = []
    yield
    verify_candidate(args, identity)
    if any(result.get(key) != value for key, value in identity.items()):
        raise Blocked("the measured candidate identity differs from the standalone archive")
    if getattr(args, "calibrate", False) and args.engine_checks:
        raise Blocked("the oracle calibration started a candidate")


def validate_candidate_options(parser, args):
    check_candidate_flags(parser, args)
    if not args.engine:
        args.go = scale.resolve_go(scale.absolute_program(args.go))
        args.manifest = args.manifest.resolve(strict=True)


def bind_candidate(args, work, result):
    if args.engine:
        result["arm"] = navigation.ENGINE_ARM
        revision, args.go, _, identity = acceptance_suite.unpack_candidate(args, work)
        args.manifest = args.backend_manifest  # Only for the independent oracle in verify_inputs.
        args.candidate_sha256 = identity["candidateSHA256"]
        result.update(identity, candidateRevision=revision)
    else:
        result["candidateSHA256"] = scale.digest(args.broker)
        result["backendSHA256"] = scale.digest(args.backend)
    result["backendManifestSHA256"] = scale.digest(args.manifest)


def verify_candidate(args, result):
    """Refuse a change to any bound executable before reporting or freezing results."""
    inputs = [("candidateSHA256", args.broker), ("backendSHA256", args.backend),
              ("backendManifestSHA256", args.manifest)]
    if args.engine:
        inputs.extend([("sdkSHA256", args.go), ("archiveSHA256", args.archive)])
    for key, path in inputs:
        if result[key] != scale.digest(path):
            raise Blocked(f"the scenario input changed during the run ({key})")


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("prepared", "scope", "oracle", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    add_candidate_options(parser)
    parser.add_argument("--main-modules", type=int, required=True, help="main modules the prepared profile selects")
    parser.add_argument("--scenario", choices=SCENARIOS, action="append")
    parser.add_argument("--store-pairs", action="store_true", help="compare five default-store and explicitly disabled restarts")
    parser.add_argument("--max-reference-load1", type=float, help="frozen starting host load limit for a reference comparison")
    parser.add_argument("--reference-wait-seconds", type=int,
                        help="maximum idle wait before each timed restart (defaults to --timeout)")
    parser.add_argument("--small-filesystem", type=Path,
                        help="an empty, dedicated mount of at most 256 MiB that store-full-filesystem may fill")
    parser.add_argument("--go", default="go")
    parser.add_argument("--alternate-go", type=scale.absolute_program,
                        help="physical executable of a second supported SDK for key-change-sdk")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or args.main_modules <= 0 or args.scenario and len(args.scenario) != len(set(args.scenario)):
        parser.error("--timeout and --main-modules must be positive and each scenario must be unique")
    validate_candidate_options(parser, args)
    if args.store_pairs and (not args.engine or args.scenario or args.small_filesystem or args.alternate_go or args.output.exists()):
        parser.error("--store-pairs requires --engine, a new output path and no other recovery lanes")
    if args.max_reference_load1 is not None and (not args.store_pairs or not pairs.nonnegative(args.max_reference_load1)):
        parser.error("--max-reference-load1 needs --store-pairs and a finite nonnegative limit")
    if args.reference_wait_seconds is not None and (args.max_reference_load1 is None or args.reference_wait_seconds <= 0):
        parser.error("--reference-wait-seconds needs --max-reference-load1 and a positive wait")
    args.reference_wait_seconds = args.reference_wait_seconds or args.timeout
    args.frontend, args.extended, args.mode = "indexed", False, "wall"
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(), "scenarios": {}}
    try:
        with tempfile.TemporaryDirectory(prefix="si-restart-") as directory:
            work = Path(directory).resolve()
            bind_candidate(args, work, result)
            run(args, work, result)
            verify_candidate(args, result)
        if not args.store_pairs:
            result.update(status=reduce(result["scenarios"]), stage="complete")
    except (Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, zipfile.BadZipFile,
            subprocess.SubprocessError) as error:
        result.update(status="BLOCKED", reason=scale.error_text(error))
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(__import__("sys").argv[1:]))
