"""Qualify daemon restarts and artifact-store faults against a frozen oracle.

Each scenario runs the packaged candidate in owned runtime directories over a
prepared campaign profile and its independent oracle, the same inputs that
campaign-replay checks. A scenario has its own verdict. A wrong successful
answer is always FAIL; a fixture that cannot exercise a scenario is BLOCKED
or NOT APPLICABLE with the reason, never PASS. See #254 and
docs/semantic-artifact-store.md for the startup policy under test.
"""

import argparse
from contextlib import contextmanager
from datetime import datetime, timezone
import errno
import json
import os
from pathlib import Path
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import threading
import time
from types import SimpleNamespace

import acceptance_edits as edits
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_runtime as runtime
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
KEY_CHANGES = ("key-change-tags", "key-change-embedded")
SCENARIOS = ("store-full", "store-evicted", "store-corrupt", "store-unrelated", "store-stale-graph",
             "default-store-unavailable", "explicit-store-invalid", "explicit-store-owned",
             "offline-missing-module", *CRASHES, *KEY_CHANGES, "store-full-filesystem")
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


def module_root(answers):
    """Return the module-cache directory of the first dependency an oracle answer resolves to."""
    for operations in answers.values():
        for spans in operations.values():
            for root, path, *_ in spans:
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
    if name == "crash-successor-publication":
        return any(not entry.get("fresh", True) for entry in status.get("manager", {}).get("contexts") or [])
    return ((status.get("index") or {}).get("artifactStore") or {}).get("pending", 0) > 0


def interrupted(error):
    """Whether a candidate failure only shows that the kill cut the client short.

    A different answer or a changed checkout stays a failure; giving up on
    readiness or the deadline is what a killed daemon causes.
    """
    message = str(error)
    return "did not become ready" in message or "exceeded the scenario deadline" in message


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


def crash_verdict(name, background, orphans, restarted, before, project):
    """Judge one crash from the interrupted client, owned children, and the next lifetime."""
    if background.get("wrong"):
        return "FAIL", "the interrupted client returned a wrong answer: " + background["wrong"]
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


def life_evidence(life, store=None):
    """Keep one lifetime's restore counters, timing, store size, and raw process samples."""
    answers = life["answers"]
    return {"counters": {key: answers["counters"].get(key, 0) for key in (*COUNTERS, "typeChecks")},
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
def service(args, spec, env, root, trace, directory, store=None, before_attach=None):
    """Run one daemon lifetime and one indexed MCP client in an owned runtime.

    before_attach runs after the daemon has opened its store and registered
    the project, and before a client makes it analyze and save packages.

    This follows navigation.product_session, but the caller keeps the runtime
    directory across lifetimes and may prepare it, as a restarted daemon would.
    """
    config = directory / "project.json"
    profile = {"goos": env["GOOS"], "goarch": env["GOARCH"], "cgo": env["CGO_ENABLED"], "gowork": env["GOWORK"],
               "indexTests": spec["indexTests"], "tags": spec["tags"], "buildFlags": [env["GOFLAGS"]],
               "env": spec.get("compilerEnvironment", {})}
    scale.dump(config, {"root": str(root), "discovery": "git", "directoryFilters": spec.get("directoryFilters", []),
                        "profiles": {"default": profile}})
    options = SimpleNamespace(**vars(args), artifact_store=store)
    # A killed daemon leaves its socket; serve() would take it for the new one.
    stale = socket_identity(directory / "broker.sock")
    with (tempfile.TemporaryFile() as log,
          scale_request_path.serve(options, directory, env, log, inventory_bytes=spec.get("maxInventoryBytes")) as daemon,
          trace.own(daemon.pid, "broker")):
        if stale is not None:
            await_rebind(directory / "broker.sock", stale, daemon, args.timeout)
        project = scale_request_path.control(options, directory, env, "project", "add", "--config", config)["id"]
        if before_attach is not None:
            before_attach()
        command = [args.broker, "mcp", "--root", root, "--runtime-dir", directory, "--indexed"]
        with scale.process(command, env, root, "restart-indexed", trace.tree) as proc:
            peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=False)
            trace.call("initialize", peer.initialize, root)
            try:
                yield peer, daemon, project
            finally:
                peer.close()


def refused_start(args, directory, env, store):
    """Start a service that must refuse store; return its verdict and stderr tail."""
    command = [args.broker, "serve", "--runtime-dir", directory, "--config-dir", directory / "config",
               "--backend", args.backend, "--backend-manifest", args.manifest, "--go", args.go,
               "--experimental-artifact-store", store]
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

    def answers(self, peer, trace, directory, env=None, *, spec=None, tree=None, expected=None, previous=None):
        """Answer every frozen query; with previous, only from a successor of that context identity."""
        root, environment, scope, files = tree or self.tree
        spec = spec or self.spec
        maximum = edits.batch_limit(peer, spec, trace)
        return edits.read_index(self.args, peer, trace, (root, env or environment, scope, files), directory, spec,
                                self.queries, expected or self.expected, self.modules, maximum, previous)

    def life(self, directory, store=None, env=None, saves=False, *, spec=None, tree=None, expected=None):
        """Answer every frozen query in one lifetime; with saves, stop only after the store drains."""
        tree = tree or self.tree
        env = env or tree[1]
        with runtime.Trace() as trace, \
                service(self.args, spec or self.spec, env, tree[0], trace, directory, store) as (peer, _, project):
            observed = self.answers(peer, trace, directory, env, spec=spec, tree=tree, expected=expected)
            saved = indexed_scale.wait_for_saves(self.args, directory, env) if saves else None
            state = scale_request_path.control(self.args, directory, env, "status")
        return {"answers": observed, "saved": saved, "index": state.get("index") or {}, "project": project,
                "runtime": trace.record()}

    def store_states(self):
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
        for state in stores.STORE_STATES:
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
                results[name] = {"status": "BLOCKED", "reason": str(error)}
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
            recovered = self.life(directory, env=env, saves=True)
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
        module = module_root(self.expected["answers"])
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
            expected = dict(expected, checkoutSHA256=guard.snapshot_checkout(tree[0])["sha256"])
        background = {}
        with owned_runtime() as directory:
            with runtime.Trace() as trace, \
                    service(self.args, self.spec, tree[1], tree[0], trace, directory, store) as (peer, daemon, project):
                if successor:
                    self.answers(peer, trace, directory, tree=tree, expected=expected)
                    edited = tree[0] / self.queries[0]["file"]
                    edited.write_bytes(edited.read_bytes() + SUCCESSOR_EDIT)
                    expected = dict(expected, checkoutSHA256=guard.snapshot_checkout(tree[0])["sha256"])

                def read():
                    try:
                        background["answers"] = self.answers(peer, trace, directory, tree=tree, expected=expected)["answers"]
                    except navigation.CandidateFailure as error:
                        background["error" if interrupted(error) else "wrong"] = str(error)
                    except Exception as error:  # The killed daemon may break the client in any way.
                        background["error"] = f"{type(error).__name__}: {error}"
                worker = threading.Thread(target=read, daemon=True)
                worker.start()
                status = outstanding = shutdown = None
                deadline = time.monotonic() + self.args.timeout
                while time.monotonic() < deadline:
                    # Check once more after the client finishes: saves may still be queued.
                    finished = not worker.is_alive()
                    current = scale_request_path.control(self.args, directory, tree[1], "status")
                    # A read still running after the sample was outstanding throughout it.
                    outstanding = worker.is_alive()
                    if crash_point(name, current, outstanding):
                        status = current
                        break
                    if finished:
                        break
                    time.sleep(.05)
                if status is None:
                    worker.join(self.args.timeout)
                    return {"status": "BLOCKED", "reason": "the daemon never reached the crash point"}
                owned = owned_processes(daemon.pid)
                if name == "crash-shutdown":
                    shutdown = self.begin_shutdown(directory, daemon)
                    if not shutdown["began"]:
                        worker.join(self.args.timeout)
                        return {"status": "BLOCKED", "shutdown": shutdown,
                                "reason": "shutdown did not withdraw the listener while the daemon still ran"}
                os.kill(daemon.pid, signal.SIGKILL)
                daemon.wait(timeout=30)
                worker.join(self.args.timeout)
                orphans = survivors(owned, ORPHAN_SECONDS)
                kill_owned(orphans)
            try:
                restarted = self.life(directory, store, saves=True, tree=tree, expected=expected)
            except (RuntimeError, TimeoutError, subprocess.SubprocessError) as error:
                # Stale locks, sockets or children left by the kill must not stop the next start.
                return {"status": "FAIL", "reason": f"the service did not restart after the crash: {error}",
                        "ownedChildren": len(owned), "orphans": len(orphans)}
        verdict, reason = crash_verdict(name, background, orphans, restarted, epochs(status), project)
        result = {"status": verdict, "reason": reason, "ownedChildren": len(owned), "orphans": len(orphans),
                  "interruptedClient": {key: background[key] for key in ("error", "wrong") if key in background}
                                       | {"completed": "answers" in background},
                  "crashStatus": {"manager": {key: status["manager"].get(key) for key in ("pending", "active", "queued")},
                                  "artifactStore": (status.get("index") or {}).get("artifactStore"),
                                  "readOutstanding": outstanding},
                  # The identities the epoch check compares, so a reused one can be read from the result.
                  "identities": {"beforeCrash": [entry.get("identity") for entry in status["manager"].get("contexts") or []],
                                 "restarted": restarted["answers"]["identity"]},
                  "restart": life_evidence(restarted, store)}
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
        path = tree[0] / asset
        original = path.read_bytes()
        unchanged = dict(self.expected, checkoutSHA256=guard.snapshot_checkout(tree[0])["sha256"])
        store = self.work / "key-embedded"
        store.mkdir(mode=0o700)
        lives = {}
        for life in ("filled", "baseline"):
            with owned_runtime() as directory:
                lives[life] = self.life(directory, store, saves=True, tree=tree, expected=unchanged)
        try:
            path.write_bytes(original + b"\n")
            changed = dict(self.expected, checkoutSHA256=guard.snapshot_checkout(tree[0])["sha256"])
            with owned_runtime() as directory:
                lives["changed"] = self.life(directory, store, saves=True, tree=tree, expected=changed)
        finally:
            path.write_bytes(original)
        with owned_runtime() as directory:
            lives["reverted"] = self.life(directory, store, tree=tree, expected=unchanged)
        return dict(self.key_change(lives, store, every_key=False), asset=asset.as_posix())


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
        layout = SimpleNamespace(repository=repository, revision=source["revision"], roots=roots, fixed=fixed,
                                 patterns=patterns, checkoutSHA256=observed["beforeSHA256"], oracle=oracle_record)
        yield SimpleNamespace(spec=spec, env=env, tree=(root, env, scope, files), expected=expected, layout=layout,
                              source=source, observed=observed, repository=repository)


def run(args, work, result):
    with bound_profile(args, work) as bound:
        spec, env, source, observed, repository = bound.spec, bound.env, bound.source, bound.observed, bound.repository
        scenarios = Scenarios(args, spec, env, bound.tree, bound.expected, args.main_modules, work, bound.layout)
        selected = args.scenario or SCENARIOS
        wanted = [name for name in selected if name.startswith("store-") and name != "store-full-filesystem"]
        if wanted:
            result["stage"] = "store states"
            try:
                states = scenarios.store_states()
            except navigation.CandidateFailure as error:
                states = dict.fromkeys(wanted, {"status": "FAIL", "reason": str(error)})
            except (Blocked, OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                states = dict.fromkeys(wanted, {"status": "BLOCKED", "reason": str(error)})
            result["scenarios"].update({name: states[name] for name in wanted})
        for name, method in (("default-store-unavailable", scenarios.default_store_unavailable),
                             ("explicit-store-invalid", scenarios.explicit_store_invalid),
                             ("explicit-store-owned", scenarios.explicit_store_owned),
                             ("offline-missing-module", scenarios.offline_missing_module)):
            if name not in selected:
                continue
            result["stage"] = name
            try:
                result["scenarios"][name] = method()
            except navigation.CandidateFailure as error:
                result["scenarios"][name] = {"status": "FAIL", "reason": str(error)}
            except (Blocked, OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                result["scenarios"][name] = {"status": "BLOCKED", "reason": str(error)}
        methods = {name: (lambda name=name: scenarios.crash(name)) for name in CRASHES}
        methods.update({"key-change-tags": scenarios.key_change_tags, "key-change-embedded": scenarios.key_change_embedded,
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
                result["scenarios"][name] = {"status": "BLOCKED", "reason": str(error)}
    result.update(checkout=observed, corpus=source["corpus"], sourceRevision=source["revision"],
                  scopeSHA256=scale.digest(args.scope), oracleSHA256=scale.digest(args.oracle),
                  candidateSHA256=scale.digest(args.broker), system=runtime.observed_system(args.go, repository))


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("prepared", "scope", "oracle", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
    parser.add_argument("--main-modules", type=int, required=True, help="main modules the prepared profile selects")
    parser.add_argument("--scenario", choices=SCENARIOS, action="append")
    parser.add_argument("--small-filesystem", type=Path,
                        help="an empty, dedicated mount of at most 256 MiB that store-full-filesystem may fill")
    parser.add_argument("--go", default="go")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or args.main_modules <= 0 or args.scenario and len(args.scenario) != len(set(args.scenario)):
        parser.error("--timeout and --main-modules must be positive and each scenario must be unique")
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.manifest = args.manifest.resolve(strict=True)
    args.frontend, args.extended, args.mode = "indexed", False, "wall"
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(), "scenarios": {}}
    try:
        with tempfile.TemporaryDirectory(prefix="si-restart-") as directory:
            run(args, Path(directory).resolve(), result)
        result.update(status=reduce(result["scenarios"]), stage="complete")
    except (Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result["reason"] = str(error)
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(__import__("sys").argv[1:]))
