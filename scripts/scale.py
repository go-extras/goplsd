#!/usr/bin/env python3
"""Prepare public fixtures and run controlled gopls sessions."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import queue
import random
import select
import shutil
import signal
import socket
import statistics
import subprocess
import tempfile
import threading
import time
from urllib.parse import urlparse
from urllib.request import url2pathname

FIXTURES = {
    "multi": {
        "url": "https://go.googlesource.com/tools",
        "revision": "1f9922d1dcc5836d5c5bcb552c8fed230f885372",
        "modules": [".", "gopls"],
        "packages": ["./go/packages", "./gopls/internal/protocol"],
        "query": "ToProtocolDiagnostics",
        "expected": ["ToProtocolDiagnostics", "gopls/internal/cache/"],
    },
    "large": {
        "url": "https://github.com/kubernetes/kubernetes.git",
        "revision": "66452049f3d692768c39c797b21b793dce80314e",
        "packages": ["./cmd/kubelet/app"],
        "query": "NewKubeletCommand",
        "expected": ["NewKubeletCommand", "cmd/kubelet/app/"],
    },
}
SMALL_SOURCE = "package scale\n\nfunc ScaleMarker() int { return 1 }\n"
MODES = ("independent", "transient", "retained", "broker")
MAX_FRAME = 32 << 20


def dump(path, value):
    path.write_text(json.dumps(value, sort_keys=True, indent=2) + "\n", encoding="utf-8")


def digest(path):
    result = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1 << 20), b""):
            result.update(chunk)
    return result.hexdigest()


def read_manifest(path):
    """Parse a shared JSON manifest, refusing repeated fields and non-finite numbers."""
    path = Path(path)
    return parse_manifest(path.read_text(encoding="utf-8"), path.name)


def read_manifest_with_digest(path):
    """Bind the parsed JSON to its exact bytes even if the producer replaces the file."""
    path = Path(path)
    data = path.read_bytes()
    return parse_manifest(data.decode("utf-8"), path.name), hashlib.sha256(data).hexdigest()


def parse_manifest(data, name):
    """Apply the same JSON checks to data already read for hashing."""
    def pairs(items):
        result = {}
        for key, value in items:
            if key in result:
                raise ValueError(f"{name} repeats the JSON field {key!r}")
            result[key] = value
        return result

    def constant(value):
        raise ValueError(f"{name} contains the non-finite number {value}")

    return json.loads(data, object_pairs_hook=pairs, parse_constant=constant)


def manifest_entry_digests(path, collection="corpora"):
    """Return the SHA-256 of each entry's effective configuration in a shared manifest.

    A shared manifest configures several entries in one collection: an object
    keyed by entry id, or a list of objects that carry an "id". An entry's
    effective configuration is the manifest reduced to that one entry. It keeps
    every other top-level member, such as "format" or the profile "defaults",
    because those settings apply to every entry. The digest covers canonical
    JSON, so whitespace and key order do not count. Editing one entry changes
    only its own digest, and editing a shared setting changes all of them.
    """
    name = Path(path).name
    document = read_manifest(path)
    if not isinstance(document, dict) or collection not in document:
        raise ValueError(f"{name} has no {collection!r} collection")
    entries = document[collection]
    if isinstance(entries, dict):
        reduced = {key: {key: entry} for key, entry in entries.items()}
    elif isinstance(entries, list):
        reduced = {}
        for entry in entries:
            key = entry.get("id") if isinstance(entry, dict) else None
            if not isinstance(key, str) or not key or key in reduced:
                raise ValueError(f"{name} has a {collection} entry without a unique id")
            reduced[key] = [entry]
    else:
        raise ValueError(f"{name} has a malformed {collection!r} collection")
    shared = {key: value for key, value in document.items() if key != collection}
    result = {}
    for key, entry in reduced.items():
        encoded = json.dumps(dict(shared, **{collection: entry}), sort_keys=True, separators=(",", ":"),
                             ensure_ascii=False, allow_nan=False).encode("utf-8")
        result[key] = hashlib.sha256(encoded).hexdigest()
    return result


def manifest_entry_digest(path, key, collection="corpora"):
    """Return the SHA-256 of one entry's effective configuration; see manifest_entry_digests."""
    digests = manifest_entry_digests(path, collection)
    if key not in digests:
        raise ValueError(f"{Path(path).name} has no {collection} entry {key!r}")
    return digests[key]


def run(*args, cwd=None, env=None, timeout=120):
    return subprocess.check_output(args, cwd=cwd, env=env, timeout=timeout, text=True).strip()


def environment(workspace, go, offline):
    env = {key: os.environ[key] for key in ("PATH", "TMPDIR", "SYSTEMROOT", "TEMP", "TMP") if key in os.environ}
    env.update(
        PATH=str(go.parent) + os.pathsep + os.defpath + os.pathsep + env.get("PATH", ""),
        HOME=str(workspace / "home"), XDG_CACHE_HOME=str(workspace / "xdg"),
        GOENV="off", GOTELEMETRY="off", GOTOOLCHAIN="local", CGO_ENABLED="0",
        GOMODCACHE=str(workspace / "modcache"), GOCACHE=str(workspace / "gocache"),
        GOPACKAGESDRIVER="off", GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
    )
    # Keep archived broker comparisons in-memory unless a store arm supplies
    # an explicit directory. Older brokers ignore this setting.
    env["GOPLSD_ARTIFACT_STORE"] = "off"
    if offline:
        env.update(GOPROXY="off", GOSUMDB="off", GOVCS="*:off")
    return env


def windows_user(env):
    """Name the user's directories, for which Windows programs do not use HOME."""
    home = Path(env["HOME"])
    roaming = home / "roaming"
    # With this directory, Go starts to count its use and keeps the files open.
    mode = roaming / "go" / "telemetry" / "mode"
    mode.parent.mkdir(parents=True, exist_ok=True)
    mode.write_text("off", encoding="utf-8")
    return dict(env, USERPROFILE=str(home), LOCALAPPDATA=str(home / "local"), APPDATA=str(roaming))


def git(root, *args, env):
    return run("git", "-C", str(root), *args, env=env, timeout=600)


def prepare(args):
    root = args.directory.resolve()
    root.mkdir(parents=True, exist_ok=False)
    (root / "home").mkdir()
    env = environment(root, args.go, offline=False)
    small = root / "small"
    small.mkdir()
    (small / "go.mod").write_text("module example.com/goplsd-scale\n\ngo 1.26.11\n", encoding="utf-8")
    (small / "scale.go").write_text(SMALL_SOURCE, encoding="utf-8")
    git(small, "init", "-q", env=env)
    git(small, "add", "go.mod", "scale.go", env=env)
    commit_env = dict(env, GIT_AUTHOR_DATE="2026-11-29T00:00:00Z", GIT_COMMITTER_DATE="2026-11-29T00:00:00Z")
    git(small, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Scale fixture", env=commit_env)
    fixtures = {"small": {"revision": git(small, "rev-parse", "HEAD", env=env), "query": "ScaleMarker", "expected": ["ScaleMarker", "scale.go"]}}
    run(args.go, "list", "-deps", "./...", cwd=small, env=env)
    for name, fixture in FIXTURES.items():
        if args.corpus == "small":
            break
        path = root / name
        path.mkdir()
        git(path, "init", "-q", env=env)
        git(path, "fetch", "-q", "--depth=1", fixture["url"], fixture["revision"], env=env)
        git(path, "checkout", "-q", "--detach", "FETCH_HEAD", env=env)
        if git(path, "rev-parse", "HEAD", env=env) != fixture["revision"]:
            raise ValueError("Fixture checkout does not match the requested revision")
        if fixture.get("modules"):
            run(args.go, "work", "init", *fixture["modules"], cwd=path, env=env)
        run(args.go, "list", "-deps", *fixture["packages"], cwd=path, env=env, timeout=600)
        fixtures[name] = fixture
    dump(root / "fixtures.json", fixtures)


class RPCError(ValueError):
    def __init__(self, method, code, data=None):
        self.code = code
        value = data.get("code") if isinstance(data, dict) else None
        self.failure = value if isinstance(value, str) and value.isascii() and value.replace("_", "").isalnum() else None
        detail = f" ({self.failure})" if self.failure else ""
        super().__init__(f"{method}: {code}{detail}")


def windows_pipe_io(operation, descriptor, deadline, reason):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError(reason)
    # Windows select only accepts sockets. The child process owns the other
    # pipe end and its enclosing context shuts it down on a missed deadline.
    # Hold a distinct descriptor until the blocking operation has returned.
    replies = queue.Queue(maxsize=1)
    owned = os.dup(descriptor)

    def complete():
        try:
            replies.put((operation(owned), None))
        except OSError as error:
            replies.put((None, error))
        finally:
            os.close(owned)

    try:
        threading.Thread(target=complete, daemon=True).start()
    except RuntimeError:
        os.close(owned)
        raise
    try:
        result, error = replies.get(timeout=max(0, deadline - time.monotonic()))
    except queue.Empty as expired:
        raise TimeoutError(reason) from expired
    if error is not None:
        raise error
    return result


class Peer:
    """A small synchronous JSON-RPC client. One worker owns each connection."""

    def __init__(self, reader, writer, timeout, lsp=True):
        self.reader = reader
        self.writer = writer
        self.timeout = timeout
        self.lsp = lsp
        self.buffer = b""
        self.number = 0
        self.initial_token = None
        self.loaded = False
        self.messages = []

    def fill(self, deadline):
        if os.name == "nt":
            data = windows_pipe_io(lambda fd: os.read(fd, 16384), self.reader, deadline, "protocol response deadline")
        else:
            remaining = deadline - time.monotonic()
            if remaining <= 0 or not select.select([self.reader], [], [], remaining)[0]:
                raise TimeoutError("protocol response deadline")
            data = os.read(self.reader, 16384)
        if not data:
            raise EOFError("protocol stream closed")
        self.buffer += data

    def take(self, delimiter, deadline):
        while delimiter not in self.buffer:
            if len(self.buffer) >= MAX_FRAME:
                raise ValueError("protocol header exceeds frame limit")
            self.fill(deadline)
        part, self.buffer = self.buffer.split(delimiter, 1)
        return part

    def receive(self, deadline):
        if not self.lsp:
            raw = self.take(b"\n", deadline)
        else:
            header = self.take(b"\r\n\r\n", deadline)
            fields = dict(line.split(b":", 1) for line in header.lower().split(b"\r\n"))
            length = int(fields[b"content-length"])
            if not 0 <= length <= MAX_FRAME:
                raise ValueError("invalid protocol frame length")
            while len(self.buffer) < length:
                self.fill(deadline)
            raw, self.buffer = self.buffer[:length], self.buffer[length:]
        return json.loads(raw)

    def send(self, **message):
        data = json.dumps(dict(message, jsonrpc="2.0")).encode()
        if self.lsp:
            data = f"Content-Length: {len(data)}\r\n\r\n".encode() + data
        else:
            data += b"\n"
        view = memoryview(data)
        deadline = time.monotonic() + self.timeout
        while view:
            if os.name == "nt":
                chunk = view[:4096]
                written = windows_pipe_io(lambda fd: os.write(fd, chunk), self.writer, deadline, "protocol send deadline")
            else:
                remaining = deadline - time.monotonic()
                if remaining <= 0 or not select.select([], [self.writer], [], remaining)[1]:
                    raise TimeoutError("protocol send deadline")
                written = os.write(self.writer, view[:4096])
            view = view[written:]

    def observe(self, message):
        method, params = message.get("method"), message.get("params") or {}
        if "id" in message and method:
            replies = {"workspace/configuration": [None] * len(params.get("items", []))}
            self.send(id=message["id"], result=replies.get(method))
        if method == "$/progress":
            value = params.get("value", {})
            kind = value.get("kind")
            if kind == "begin" and value.get("title") == "diagnosing initial workspace load":
                self.initial_token = params.get("token")
            if kind == "end" and self.initial_token is not None and params.get("token") == self.initial_token:
                self.loaded = True
        if method == "window/showMessage" and len(self.messages) < 16:
            self.messages.append(params.get("message", ""))

    def call(self, method, params):
        self.number += 1
        mid = self.number
        self.send(id=mid, method=method, params=params)
        deadline = time.monotonic() + self.timeout
        while True:
            message = self.receive(deadline)
            if message.get("id") == mid and "method" not in message:
                if "error" in message:
                    error = message["error"]
                    raise RPCError(method, error.get("code"), error.get("data"))
                return message.get("result")
            self.observe(message)

    def call_many(self, requests):
        """Send one concurrent request cohort on this connection."""
        if not requests:
            return []
        pending = {}
        order = []
        for method, params in requests:
            self.number += 1
            mid = self.number
            started = time.monotonic_ns()
            self.send(id=mid, method=method, params=params)
            pending[mid] = (method, started)
            order.append(mid)
        deadline = time.monotonic() + self.timeout
        replies = {}
        while pending:
            message = self.receive(deadline)
            mid = message.get("id")
            if mid in pending and "method" not in message:
                method, started = pending.pop(mid)
                if "error" in message:
                    error = message["error"]
                    raise RPCError(method, error.get("code"), error.get("data"))
                replies[mid] = (message.get("result"), (time.monotonic_ns() - started) / 1e6)
                continue
            self.observe(message)
        return [replies[mid] for mid in order]

    def initialize(self, root, env=None, options=None):
        start = time.monotonic_ns()
        if not self.lsp:
            self.call("initialize", {"protocolVersion": "2025-11-25", "clientInfo": {"name": "goplsd-scale", "version": "1"}, "capabilities": {}})
            self.send(method="notifications/initialized", params={})
            return (time.monotonic_ns() - start) / 1e6, None
        uri = root.as_uri()
        options = {"verboseWorkDoneProgress": True, "diagnosticsDelay": "0s", **(options or {})}
        if env:
            options["env"] = env
        self.call("initialize", {"processId": os.getpid(), "rootUri": uri, "workspaceFolders": [{"uri": uri, "name": "scale"}], "capabilities": {"window": {"workDoneProgress": True}, "textDocument": {"documentSymbol": {"hierarchicalDocumentSymbolSupport": True}}}, "initializationOptions": options})
        initialized = (time.monotonic_ns() - start) / 1e6
        self.send(method="initialized", params={})
        deadline = time.monotonic() + self.timeout
        while not self.loaded:
            self.observe(self.receive(deadline))
        return initialized, (time.monotonic_ns() - start) / 1e6

    def close(self):
        if self.lsp:
            self.call("shutdown", None)
            self.send(method="exit")


@contextmanager
def process(argv, env, cwd, role, sampler, stderr_path=None, *, join_reader=None):
    log_file = stderr_path.open("w+b") if stderr_path else tempfile.TemporaryFile()
    with log_file as log, subprocess.Popen(argv, cwd=cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log, start_new_session=True) as proc:
        if sampler:
            sampler.add(proc.pid, role)
        try:
            yield proc
        except KeyboardInterrupt:
            # Editor readers keep stdin open. Signal the owned editor
            # launcher before waiting, or ten clients can each consume
            # the full EOF grace period. Its group may already be gone.
            if join_reader is not None:
                proc.terminate()
            raise
        except (EOFError, RuntimeError, OSError) as exc:
            log.seek(0)
            raw = log.read(16384).decode(errors="replace")
            if raw.strip():
                raise RuntimeError(f"{exc}; {role}: {raw.strip()}") from exc
            raise
        finally:
            # A background reader may still be replying on stdin. Leave both
            # pipes open until it has seen EOF and exited, even on failure.
            if join_reader is None:
                proc.stdin.close()
            try:
                proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                stop_process(proc)
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    stop_process(proc, force=True)
                    proc.wait(timeout=5)
            if sampler:
                sampler.exited(proc.pid, role)
            if join_reader is not None:
                join_reader()


def stop_process(proc, force=False):
    try:
        if os.name == "nt":
            (proc.kill if force else proc.terminate)()
        else:
            os.killpg(proc.pid, signal.SIGKILL if force else signal.SIGTERM)
    except ProcessLookupError:
        pass


def trace_records(log, origin):
    for line in log:
        fields = line.rstrip().split("\t")
        if len(fields) != 6 or fields[0] != "goplsd_perf":
            continue
        stage, start, elapsed, count, entries = fields[1:]
        yield {"stage": stage, "startMs": (int(start) - origin) / 1e6, "ms": int(elapsed) / 1e6,
               "bytes": int(count), "entries": int(entries)}


class StartupError(RuntimeError):
    """A service exited before it accepted connections."""


def wait_for_socket(path, proc, timeout):
    deadline = time.monotonic() + timeout
    ready = path.exists if os.name == "nt" else path.is_socket
    while not ready():
        if proc.poll() is not None:
            raise StartupError("daemon exited before binding its socket")
        if time.monotonic() >= deadline:
            raise TimeoutError("daemon socket deadline")
        time.sleep(.01)


def profile(root):
    work = root / "go.work"
    return {"GOWORK": str(work) if work.is_file() else "off", "CGO_ENABLED": "0", "GOPACKAGESDRIVER": "off"}


@contextmanager
def lsp(args, env, root, mode, runtime, sampler, stderr_path=None, profile_env=None, *, editor_peer=None):
    env = dict(env, **(profile(root) if profile_env is None else profile_env))
    if mode in ("transient", "retained"):
        if editor_peer is not None:
            raise ValueError("the background editor requires a dedicated process")
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as conn:
            conn.settimeout(args.timeout)
            conn.connect(str(runtime / "stock.sock"))
            peer = Peer(conn.fileno(), conn.fileno(), args.timeout)
            yield peer
            peer.close()
        return
    argv = [str(args.backend), "serve"]
    role = "backend"
    if mode == "broker":
        argv = [str(args.broker), "lsp", "--root", str(root), "--runtime-dir", str(runtime)]
        role = "client"
    peer = None

    def join_reader():
        if peer is not None:
            peer.reader_thread.join(timeout=10)
            if peer.reader_thread.is_alive():
                raise TimeoutError("editor reader did not stop after the process exited")

    with process(argv, env, root, role, sampler, stderr_path=stderr_path,
                 join_reader=join_reader if editor_peer else None) as proc:
        peer = (editor_peer or Peer)(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout)
        yield peer
        peer.close()


def normalize(root, items):
    output = []
    for item in items or []:
        location = item.get("location") or {}
        path = Path(url2pathname(urlparse(location.get("uri", "")).path))
        if path.is_relative_to(root):
            path = path.relative_to(root)
        output.append((item["name"], item["kind"], str(path), location.get("range")))
    return sorted(output, key=lambda item: json.dumps(item, sort_keys=True))


def search(peer, root, query):
    return normalize(root, peer.call("workspace/symbol", {"query": query}))


def semantic_digest(symbols):
    return hashlib.sha256(json.dumps(symbols, sort_keys=True).encode()).hexdigest()


def prove(symbols, expected):
    name, contains_path = expected
    if not any(symbol[0] == name and contains_path in symbol[2] for symbol in symbols):
        raise ValueError("isolated semantic assertion failed")


def cache_bytes(path):
    return sum(file.stat().st_size for file in path.rglob("*") if file.is_file())


class Samples:
    """Linux samples owned roots and descendants. Missing counters stay null."""

    def __init__(self):
        self.roots = {}
        self.role_pids = {}
        self.last_ticks = {}
        self.peaks = {}
        self.max_count = 0
        self.max_rss = None
        self.stop = threading.Event()
        self.lock = threading.Lock()
        self.worker = threading.Thread(target=self.sample, daemon=True)

    def __enter__(self):
        self.worker.start()
        return self

    def __exit__(self, *_):
        self.stop.set()
        self.worker.join()

    def add(self, pid, role):
        with self.lock:
            self.roots[pid] = role
            self.role_pids[pid] = role

    def exited(self, pid, role):
        with self.lock:
            self.roots.pop(pid, None)
            self.role_pids[pid] = role

    def sample(self):
        if not Path("/proc/self/task").exists():
            return
        while not self.stop.is_set():
            with self.lock:
                roots = list(self.roots.items())
            observed = {}
            for pid, role in roots:
                self.descend(pid, role, observed)
            if observed:
                self.max_count = max(self.max_count, len(observed))
                self.max_rss = max(self.max_rss or 0, sum(item[1] for item in observed.values()))
                for role in {value[0] for value in observed.values()}:
                    subset = {pid: value for pid, value in observed.items() if value[0] == role}
                    peak = self.peaks.setdefault(role, {"rssBytes": 0, "descriptors": 0})
                    peak["rssBytes"] = max(peak["rssBytes"], sum(value[1] for value in subset.values()))
                    peak["descriptors"] = max(peak["descriptors"], sum(value[3] for value in subset.values()))
                for pid, (role, _, ticks, _) in observed.items():
                    self.role_pids[pid] = role
                    self.last_ticks[pid] = ticks
            self.stop.wait(.1)

    def descend(self, pid, role, observed):
        if pid in observed:
            return
        base = Path(f"/proc/{pid}")
        try:
            name, _, rest = (base / "stat").read_text().rpartition(")")
            fields = rest.split()
            rss = int(fields[21]) * os.sysconf("SC_PAGE_SIZE")
            ticks = int(fields[11]) + int(fields[12])
            count = len(list((base / "fd").iterdir()))
            observed[pid] = (role, rss, ticks, count)
            pg_name = name.split("(", 1)[1]
            if pg_name in {"go", "compile", "link", "cgo", "asm", "gcc", "clang"}:
                role = "toolchain"
                observed[pid] = (role, rss, ticks, count)
            elif role == "manager" and pg_name == "gopls":
                role = "backend"
                observed[pid] = (role, rss, ticks, count)
            for task in (base / "task").iterdir():
                try:
                    for child in (task / "children").read_text().split():
                        self.descend(int(child), role, observed)
                except OSError:
                    continue
        except (OSError, ValueError, IndexError):
            return

    def result(self):
        roles = {}
        for role in sorted(set(self.role_pids.values())):
            pids = [pid for pid, kind in self.role_pids.items() if kind == role]
            roles[role] = {
                "distinctProcesses": len(pids), "peakSample": self.peaks.get(role),
                "sampledCPUSeconds": sum(self.last_ticks.get(pid, 0) for pid in pids) / os.sysconf("SC_CLK_TCK") if self.max_rss is not None else None,
            }
        return {"roles": roles, "peakAggregateRSSBytes": self.max_rss, "peakProcessCount": self.max_count if self.max_rss is not None else None}


def register(args, env, runtime, root, discovery="none"):
    run(args.broker, "project", "add", "--runtime-dir", runtime, "--discovery", discovery, "--root", root, "--json", env=env, timeout=args.timeout)


@contextmanager
def session_mode(args, env, mode, runtime, roots, sampler):
    with ExitStack() as stack:
        if mode in ("transient", "retained"):
            cmd = [str(args.backend), "serve", f"-listen=unix;{runtime / 'stock.sock'}", "-listen.timeout=5m"]
            proc = stack.enter_context(process(cmd, env, runtime, "backend", sampler))
            wait_for_socket(runtime / "stock.sock", proc, args.timeout)
        if mode == "broker":
            config = runtime / "config"
            cmd = [str(args.broker), "serve", "--runtime-dir", str(runtime), "--config-dir", str(config), "--backend", str(args.backend), "--backend-manifest", str(args.manifest.absolute()), "--go", str(args.go), "--max-contexts", "2", "--request-timeout", f"{args.timeout}s"]
            proc = stack.enter_context(process(cmd, env, runtime, "manager", sampler))
            wait_for_socket(runtime / "broker.sock", proc, args.timeout)
            for root in roots:
                register(args, env, runtime, root)
        yield


MEASUREMENT_ERRORS = (OSError, ValueError, RuntimeError, EOFError, subprocess.SubprocessError)


class ResourceGuardStop(RuntimeError):
    def __init__(self, record):
        super().__init__(record["stopReason"])
        self.record = record


def observation_failure(exc):
    return {"state": "timeout" if isinstance(exc, (TimeoutError, subprocess.TimeoutExpired)) else "failed",
            "reason": str(exc)}


STDERR_TAIL = 400


def error_text(error):
    """An error's message, ending with the tail of a failed command's captured stderr.

    CalledProcessError and TimeoutExpired leave stderr out of their message,
    and it often holds the only cause, such as Git's refusal. Other errors
    give str(error) unchanged.
    """
    text = str(error)
    stderr = getattr(error, "stderr", None) if isinstance(error, subprocess.SubprocessError) else None
    if isinstance(stderr, bytes):
        stderr = stderr.decode(errors="replace")
    stderr = (stderr or "").strip() if isinstance(stderr, str) else ""
    return f"{text}; stderr: {stderr[-STDERR_TAIL:]}" if stderr else text


def failure_reason(error):
    """Name an error's type and give its error_text."""
    return f"{type(error).__name__}: {error_text(error)}"


def one_operation(args, env, mode, root, runtime, sampler, query, expected):
    row = {"state": "failed"}
    start = time.monotonic_ns()
    try:
        with lsp(args, env, root, mode, runtime, sampler) as peer:
            row["initializeMs"], row["readinessMs"] = peer.initialize(root, profile(root) if mode != "broker" else None)
            call_start = time.monotonic_ns()
            symbols = search(peer, root, query)
            row["semanticMs"] = (time.monotonic_ns() - call_start) / 1e6
            prove(symbols, expected)
            row["semanticDigest"] = semantic_digest(symbols)
        row["state"] = "complete"
    except MEASUREMENT_ERRORS as exc:
        row.update(observation_failure(exc))
    row["cycleMs"] = (time.monotonic_ns() - start) / 1e6
    return row


def measure_trial(args, env, root, fixture, mode, cache, runtime):
    # The broker passes HOME to the backend and deliberately omits arbitrary
    # GOPLSCACHE/XDG overrides. Use the same home-derived cache in every mode.
    online = dict(env, HOME=str(runtime / "home"), GOPLSCACHE=str(cache))
    online.pop("XDG_CACHE_HOME", None)
    rows = []
    trial_failure = None
    phase = "trial_setup"
    with Samples() as sampler:
        try:
            with session_mode(args, online, mode, runtime, [root], sampler):
                if mode == "retained":
                    with lsp(args, online, root, mode, runtime, sampler) as peer:
                        initialized, ready = peer.initialize(root, profile(root))
                        for index in range(args.operations):
                            phase = "cold_cache" if index == 0 else "retained_warm_session"
                            start = time.monotonic_ns()
                            symbols = search(peer, root, fixture["query"])
                            prove(symbols, fixture["expected"])
                            rows.append({
                                "state": "complete", "cacheState": phase,
                                "initializeMs": initialized if index == 0 else None, "readinessMs": ready if index == 0 else None,
                                "semanticMs": (time.monotonic_ns() - start) / 1e6, "semanticDigest": semantic_digest(symbols),
                            })
                else:
                    fresh = len(list(cache.iterdir())) == 0
                    for index in range(args.operations):
                        warm = "warm_disk_cache" if mode == "independent" else "warm_disk_and_process"
                        ordinal_cache = "cold_cache" if fresh and index == 0 else warm
                        rows.append(dict(one_operation(args, online, mode, root, runtime, sampler, fixture["query"], fixture["expected"]), cacheState=ordinal_cache))
        except MEASUREMENT_ERRORS as exc:
            if len(rows) < args.operations:
                rows.append(dict(observation_failure(exc), cacheState=phase))
            else:
                trial_failure = dict(observation_failure(exc), phase="trial_cleanup")
    usage = sampler.result()
    if trial_failure:
        usage["failure"] = trial_failure
    return rows, usage


def cache_home(home):
    return home / ("Library/Caches" if platform.system() == "Darwin" else ".cache")


def linux_processor(cpuinfo, architecture, fallback):
    models = [value.strip() for line in cpuinfo.splitlines()
              for key, _, value in (line.partition(":"),)
              if key.strip() == "model name" and value.strip()]
    if models:
        return models[0]
    if architecture.lower() not in ("aarch64", "arm64"):
        return fallback
    names = ("CPU implementer", "CPU architecture", "CPU variant", "CPU part", "CPU revision")
    identities = set()
    for block in cpuinfo.split("\n\n"):
        fields = {key.strip(): value.strip() for line in block.splitlines()
                  for key, _, value in (line.partition(":"),) if key.strip() in names}
        if all(fields.get(name) for name in names):
            identities.add(", ".join(f"{name} {fields[name]}" for name in names))
    return " / ".join(sorted(identities)) if identities else fallback


def host_info():
    system = platform.system()
    architecture = platform.machine()
    cpu_model = platform.processor()
    mem = None
    if system == "Linux":
        mem = int(Path("/proc/meminfo").read_text().splitlines()[0].split()[1]) * 1024
        cpu_model = linux_processor(Path("/proc/cpuinfo").read_text(), architecture, cpu_model)
    elif system == "Darwin":
        mem = int(run("/usr/sbin/sysctl", "-n", "hw.memsize"))
        cpu_model = run("/usr/sbin/sysctl", "-n", "machdep.cpu.brand_string")
    return {"system": system, "release": platform.release(), "architecture": architecture, "processor": cpu_model,
            "logicalCPUs": os.cpu_count(), "memoryBytes": mem}


def stats(values):
    if not values:
        return {"samples": 0}
    return {
        "samples": len(values), "min": min(values), "p50": statistics.median(values), "max": max(values),
        "p95": sorted(values)[math.ceil(len(values) * .95) - 1] if len(values) >= 20 else None,
    }


def summarize(rows):
    groups = {}
    for row in rows:
        key = "/".join(str(row[name]) for name in ("fixture", "mode", "cacheState"))
        groups.setdefault(key, []).append(row)
    return {
        key: {
            "outcomes": {state: sum(row["state"] == state for row in group) for state in ("complete", "failed", "timeout", "mismatch", "unexecuted")},
            **{field: stats([row[field] for row in group if row["state"] == "complete" and row.get(field) is not None])
               for field in ("initializeMs", "readinessMs", "semanticMs", "cycleMs")},
        } for key, group in sorted(groups.items())
    }


def measure(args):
    prepared = args.directory.resolve()
    fixtures = json.loads((prepared / "fixtures.json").read_text())
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=False)
    env = environment(prepared, args.go, offline=True)
    manifest = {
        "format": 1, "host": host_info(), "timestampUTC": datetime.now(timezone.utc).isoformat(),
        "seed": args.seed, "fixtures": fixtures, "go": {"version": run(args.go, "version", env=env), "sha256": digest(args.go)},
        "backend": {"version": run(args.backend, "version", env=env), "sha256": digest(args.backend)},
        "broker": {"version": run(args.broker, "version", env=env), "sha256": digest(args.broker)} if args.broker else None,
        "profile": {"cgo": "0", "buildTags": [], "network": "off", "workspace": "fixture go.work or off"},
        "cachePolicy": {"goBuild": "prepared/gocache", "modules": "prepared/modcache", "gopls": "new directory per trial and mode", "warmup": "first operation populates the same binary namespace used by later operations"},
        "operations": args.operations, "trials": args.trials, "timeoutSeconds": args.timeout,
        "resourceSemantics": "Linux sums simultaneous sampled RSS and descriptors from owned process trees every 100 ms, including shared pages. CPU is a sampled lower bound and may omit work by short subprocesses. Other hosts report these counters as unavailable.",
    }
    dump(output / "manifest.json", manifest)
    generator = random.Random(args.seed)
    modes = list(MODES if args.broker else MODES[:-1])
    rows, resources, expected = [], [], {}
    for name in ("small", "multi", "large"):
        if name not in fixtures:
            continue
        fixture = fixtures[name]
        if args.fixture and name != args.fixture:
            continue
        root = prepared / name
        # Independent stdout-based oracle in a distinct cache. It is never a
        # measurement sample and cannot populate a measured namespace.
        with tempfile.TemporaryDirectory(prefix="gdscale-") as scratch:
            runtime = Path(scratch).resolve()
            oracle = one_operation(args, dict(env, GOPLSCACHE=str(runtime / "oracle")), "independent", root, runtime, None, fixture["query"], fixture["expected"])
        if oracle["state"] != "complete":
            dump(output / "oracle-failure.json", oracle)
            raise ValueError(f"oracle failed for {name}")
        expected[name] = oracle["semanticDigest"]
        for repeat in range(args.trials):
            generator.shuffle(modes)
            for mode in modes:
                with tempfile.TemporaryDirectory(prefix="gdscale-") as scratch:
                    runtime = Path(scratch).resolve()
                    cache = cache_home(runtime / "home")
                    cache.mkdir(parents=True)
                    samples, usage = measure_trial(args, env, root, fixture, mode, cache, runtime)
                    resources.append(dict(usage, fixture=name, mode=mode, trial=repeat, cacheBytes=cache_bytes(cache)))
                    for _ in range(len(samples), args.operations):
                        cache_state = "retained_warm_session" if mode == "retained" and samples[0]["cacheState"] != "trial_setup" else "trial_setup"
                        samples.append({"state": "unexecuted", "reason": "previous operation stopped the trial", "cacheState": cache_state})
                    for ordinal, row in enumerate(samples):
                        if row["state"] == "complete" and row.get("semanticDigest") != expected[name]:
                            row["state"] = "mismatch"
                        rows.append(dict(row, fixture=name, mode=mode, trial=repeat, ordinal=ordinal))
                    dump(output / "operations.json", rows)
                    dump(output / "resources.json", resources)
    dump(output / "summary.json", summarize(rows))
    if not rows or any(row["state"] != "complete" for row in rows) or any("failure" in row for row in resources):
        raise SystemExit("One or more operations failed. Inspect the retained evidence.")


def absolute_program(name):
    return Path(shutil.which(name) or name).absolute()


def resolve_go(go):
    sdk = Path(run(go, "env", "GOROOT"))
    executable = "go.exe" if platform.system() == "Windows" else "go"
    return (sdk / "bin" / executable).resolve(strict=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    actions = parser.add_subparsers(dest="action", required=True)
    prep = actions.add_parser("prepare")
    prep.add_argument("--directory", type=Path, required=True)
    prep.add_argument("--go", type=absolute_program, default=absolute_program("go"))
    prep.add_argument("--corpus", choices=("small", "all"), default="small")
    prep.set_defaults(run=prepare)
    bench = actions.add_parser("measure")
    bench.add_argument("--directory", type=Path, required=True)
    bench.add_argument("--output", type=Path, required=True)
    bench.add_argument("--go", type=absolute_program, default=absolute_program("go"))
    bench.add_argument("--backend", type=absolute_program, required=True)
    bench.add_argument("--broker", type=absolute_program)
    bench.add_argument("--manifest", type=Path)
    bench.add_argument("--fixture", choices=("small", "multi", "large"))
    bench.add_argument("--seed", type=int, default=8675309)
    bench.add_argument("--operations", type=int, default=4)
    bench.add_argument("--trials", type=int, default=2)
    bench.add_argument("--timeout", type=int, default=120)
    bench.set_defaults(run=measure)
    args = parser.parse_args()
    if args.action == "measure" and (bool(args.broker) != bool(args.manifest) or not 1 <= args.operations <= 30 or not 1 <= args.trials <= 20 or not 5 <= args.timeout <= 300):
        parser.error("provide broker and manifest together, 1–30 operations, 1–20 trials, and 5–300 seconds")
    args.go = resolve_go(args.go)
    args.run(args)


if __name__ == "__main__":
    main()
