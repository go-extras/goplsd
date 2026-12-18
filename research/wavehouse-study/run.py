"""Measure stock gopls and goplsd on WaveHouse worktrees (#431).

The driver runs on Linux, inside a container that holds the prepared
checkout, its read-only module cache, gopls and goplsd. corpus.json pins the
revision, the tools, the environment, the probes and the divergence recipe.

oracle    Ask one independent gopls on the clean checkout for every probe,
          with the probe's build tags, and write the normalized answers.
cell      Run one arm on N worktrees of a fresh clone. Every cell starts
          with an empty gopls file cache and Go build cache and shares only
          the module cache. Worktrees are admitted one at a time. After each
          admission the driver waits for the first correct answer and then
          for the process tree to go quiet, and records CPU and memory. The
          navigation and diagnostics sequence then opens every probe file in
          every worktree, asks for definition and references three times and
          waits for the file's first diagnostics publication, recording the
          latest publication received by then. With every file still
          open it waits for the trees to go quiet, which includes analysis,
          records memory, and closes the files. A last admission adds the
          integration profile on the first worktree. With --open-all the
          first worktree then opens its Go files without a //go:build line
          in the first 4096 bytes.

The stock arm runs one `gopls serve` per worktree, as one Claude Code
session per worktree does. The goplsd arm runs `goplsd serve` with its
default embedded engine and package sharing, and one `goplsd lsp --root`
client per worktree. Memory is proportional set size from smaps_rollup for
every process in the owned trees, including short-lived go children.
Nothing here keeps a heap profile or file contents.
"""

import argparse
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import signal
import statistics
import subprocess
import threading
import time
from urllib.parse import urlsplit
from urllib.request import url2pathname

HERE = Path(__file__).resolve().parent
MANIFEST = HERE / "corpus.json"
CLOCK = os.sysconf("SC_CLK_TCK")
QUIET_SHARE = 0.10        # of one CPU
QUIET_SECONDS = 4.0
SETTLE_LIMIT = 900.0
REQUEST_TIMEOUT = 600.0
DIAGNOSTICS_TIMEOUT = 60.0
REPETITIONS = 3
LOADED_TITLE = "diagnosing initial workspace load"


def now():
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def digest(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def manifest():
    return json.loads(MANIFEST.read_text(encoding="utf-8"))


def query_point(root, query):
    source = (root / query["file"]).read_bytes()
    anchor, token = query["anchor"].encode(), query["token"].encode()
    if source.count(anchor) != 1 or anchor.count(token) != 1:
        raise ValueError(f"probe {query['name']} does not resolve uniquely")
    offset = source.index(anchor) + anchor.index(token)
    prior = source[:offset]
    line = prior.rsplit(b"\n", 1)[-1].decode("utf-8")
    return {"line": prior.count(b"\n"), "character": len(line.encode("utf-16-le")) // 2}


class RPCError(RuntimeError):
    pass


class Client:
    """An LSP client whose reader thread drains the server at all times.

    A blocked pipe would stall the server and look like a quiet process, so
    every message is read as it arrives and server requests are answered.
    """

    def __init__(self, proc, role):
        self.proc = proc
        self.role = role
        self.write_lock = threading.Lock()
        self.cond = threading.Condition()
        self.next_id = 0
        self.replies = {}
        self.diagnostics = {}
        self.loaded_token = None
        self.loaded_at = None
        self.errors = []
        self.closed = None
        self.thread = threading.Thread(target=self.read, daemon=True)
        self.thread.start()

    def send(self, **message):
        data = json.dumps(dict(message, jsonrpc="2.0")).encode()
        with self.write_lock:
            self.proc.stdin.write(b"Content-Length: %d\r\n\r\n" % len(data) + data)
            self.proc.stdin.flush()

    def read(self):
        stream = self.proc.stdout
        try:
            while True:
                headers = {}
                while True:
                    line = stream.readline()
                    if not line:
                        raise EOFError(f"{self.role} closed its output")
                    line = line.strip()
                    if not line:
                        break
                    key, _, value = line.partition(b":")
                    headers[key.strip().lower()] = value.strip()
                body = stream.read(int(headers[b"content-length"]))
                self.handle(json.loads(body))
        except Exception as exc:  # the reader ends with the process
            with self.cond:
                self.closed = exc
                self.cond.notify_all()

    def handle(self, message):
        method = message.get("method")
        if method and "id" in message:
            items = (message.get("params") or {}).get("items", [])
            result = [None] * len(items) if method == "workspace/configuration" else None
            self.send(id=message["id"], result=result)
            return
        params = message.get("params") or {}
        with self.cond:
            if method is None:
                self.replies[message.get("id")] = message
            elif method == "textDocument/publishDiagnostics":
                self.diagnostics.setdefault(params["uri"], []).append(
                    (time.monotonic(), len(params.get("diagnostics") or [])))
            elif method == "$/progress":
                value = params.get("value") or {}
                if value.get("kind") == "begin" and value.get("title") == LOADED_TITLE:
                    self.loaded_token = params.get("token")
                elif value.get("kind") == "end" and params.get("token") == self.loaded_token \
                        and self.loaded_token is not None and self.loaded_at is None:
                    self.loaded_at = time.monotonic()
            elif method == "window/showMessage" and (params.get("type") or 4) <= 2 and len(self.errors) < 8:
                self.errors.append(str(params.get("message", ""))[:300])
            self.cond.notify_all()

    def call(self, method, params, timeout=REQUEST_TIMEOUT):
        with self.cond:
            self.next_id += 1
            mid = self.next_id
        self.send(id=mid, method=method, params=params)
        deadline = time.monotonic() + timeout
        with self.cond:
            while mid not in self.replies:
                if self.closed is not None:
                    raise EOFError(f"{self.role}: {self.closed}")
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError(f"{self.role}: {method} deadline")
                self.cond.wait(remaining)
            reply = self.replies.pop(mid)
        if "error" in reply:
            raise RPCError(f"{method}: {reply['error']}")
        return reply.get("result")

    def wait(self, predicate, timeout):
        deadline = time.monotonic() + timeout
        with self.cond:
            while not predicate():
                if self.closed is not None:
                    return False
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return False
                self.cond.wait(remaining)
        return True

    def initialize(self, root, options):
        uri = root.as_uri()
        self.call("initialize", {
            "processId": os.getpid(), "rootUri": uri,
            "workspaceFolders": [{"uri": uri, "name": root.name}],
            "capabilities": {
                "window": {"workDoneProgress": True},
                "workspace": {"workspaceFolders": True},
                "textDocument": {"publishDiagnostics": {"versionSupport": True},
                                 "synchronization": {"didSave": True}},
            },
            "initializationOptions": {"verboseWorkDoneProgress": True, **options},
        })
        self.send(method="initialized", params={})

    def close(self):
        try:
            self.call("shutdown", None, timeout=30)
            self.send(method="exit")
        except (OSError, EOFError, TimeoutError, RPCError, ValueError):
            pass


# Process accounting --------------------------------------------------------

def children(pid):
    found = []
    try:
        for task in Path(f"/proc/{pid}/task").iterdir():
            try:
                found.extend(int(child) for child in (task / "children").read_text().split())
            except OSError:
                continue
    except OSError:
        pass
    return found


def tree(roots):
    seen, stack = [], list(roots)
    while stack:
        pid = stack.pop()
        if pid in seen:
            continue
        seen.append(pid)
        stack.extend(children(pid))
    return seen


def cpu_seconds(pids):
    total = 0
    for pid in pids:
        try:
            fields = Path(f"/proc/{pid}/stat").read_text().rpartition(")")[2].split()
            # utime, stime, and the reaped children's cutime and cstime.
            total += int(fields[11]) + int(fields[12]) + int(fields[13]) + int(fields[14])
        except (OSError, ValueError, IndexError):
            continue
    return total / CLOCK


def kib_fields(path, names):
    values = {}
    for line in Path(path).read_text().splitlines():
        key, _, rest = line.partition(":")
        if key in names:
            values[key] = int(rest.split()[0])
    return values


def memory(roots_by_role):
    rows = []
    for role, roots in roots_by_role.items():
        for pid in tree(roots):
            try:
                comm = Path(f"/proc/{pid}/comm").read_text().strip()
                rollup = kib_fields(f"/proc/{pid}/smaps_rollup", ("Rss", "Pss", "Pss_Anon", "Pss_File", "Swap"))
                status = kib_fields(f"/proc/{pid}/status", ("VmHWM", "VmRSS"))
            except OSError:
                continue
            rows.append({"role": role, "pid": pid, "comm": comm, "pssKiB": rollup.get("Pss"),
                         "pssAnonKiB": rollup.get("Pss_Anon"), "pssFileKiB": rollup.get("Pss_File"),
                         "rssKiB": rollup.get("Rss"), "swapKiB": rollup.get("Swap"), "hwmKiB": status.get("VmHWM")})
    total = sum(row["pssKiB"] or 0 for row in rows)
    return {"totalPssMiB": round(total / 1024, 1), "processes": rows}


def settle(roots_fn, limit=SETTLE_LIMIT):
    """Wait until the owned trees use less than QUIET_SHARE of a CPU for QUIET_SECONDS."""
    start = time.monotonic()
    history = [(start, cpu_seconds(tree(roots_fn())))]
    while True:
        time.sleep(.5)
        moment = time.monotonic()
        used = cpu_seconds(tree(roots_fn()))
        history.append((moment, used))
        older = [item for item in history if moment - item[0] >= QUIET_SECONDS]
        if older:
            then, before = older[-1]
            if used - before <= QUIET_SHARE * (moment - then):
                return round(moment - start, 1)
        if moment - start > limit:
            raise TimeoutError("process tree did not go quiet")


def idle_rate(roots_fn, seconds=10.0):
    pids = tree(roots_fn())
    before = cpu_seconds(pids)
    time.sleep(seconds)
    return round((cpu_seconds(tree(roots_fn())) - before) / seconds, 4)


# Answers -------------------------------------------------------------------

def normalize(root, bases, items):
    if isinstance(items, dict):
        items = [items]
    spans = set()
    for item in items or ():
        uri = urlsplit(item.get("targetUri") or item["uri"])
        span = item.get("targetSelectionRange") or item["range"]
        path = Path(url2pathname(uri.path))
        for base, label in ((root, "."), *bases):
            if path.is_relative_to(base):
                name = f"{label}/{path.relative_to(base).as_posix()}"
                break
        else:
            name = "foreign:" + path.as_posix()
        spans.add((name, span["start"]["line"], span["start"]["character"],
                   span["end"]["line"], span["end"]["character"]))
    return [list(span) for span in sorted(spans)]


def ask(client, root, bases, query):
    params = {"textDocument": {"uri": (root / query["file"]).as_uri()}, "position": query_point(root, query)}
    started = time.monotonic()
    definition = client.call("textDocument/definition", params)
    middle = time.monotonic()
    references = client.call("textDocument/references",
                             dict(params, context={"includeDeclaration": query["includeDeclaration"]}))
    ended = time.monotonic()
    return ({"definition": normalize(root, bases, definition), "references": normalize(root, bases, references)},
            {"definitionMs": round((middle - started) * 1e3, 1), "referencesMs": round((ended - middle) * 1e3, 1),
             "pairMs": round((ended - started) * 1e3, 1)})


def answer_digest(answer):
    return hashlib.sha256(json.dumps(answer, sort_keys=True).encode()).hexdigest()


# Environment ---------------------------------------------------------------

def environment(spec, args, cell):
    env = {"PATH": f"{Path(args.go).parent}:/usr/local/bin:/usr/bin:/bin", "HOME": str(cell / "home"),
           "XDG_CACHE_HOME": str(cell / "xdg"), "XDG_CONFIG_HOME": str(cell / "config"),
           "TMPDIR": str(cell / "tmp"), "GOCACHE": str(cell / "gocache"), "GOMODCACHE": str(args.modcache),
           "GOPATH": str(cell / "gopath"), "LANG": "C.UTF-8"}
    env.update(spec["environment"])
    env.update(dict(item.split("=", 1) for item in args.env or ()))
    for name in ("home", "xdg", "config", "tmp", "gocache", "gopath"):
        (cell / name).mkdir(mode=0o700, parents=True, exist_ok=True)
    return env


def bases(args):
    return ((Path(args.modcache), "$GOMODCACHE"), (Path(args.go).resolve().parents[1], "$GOROOT"))


def host():
    info = {"kernel": platform.release(), "machine": platform.machine(), "cpus": os.cpu_count(),
            "loadAverage": os.getloadavg()}
    for name, path in (("cgroupCPUMax", "/sys/fs/cgroup/cpu.max"), ("cgroupMemoryMax", "/sys/fs/cgroup/memory.max")):
        try:
            info[name] = Path(path).read_text().strip()
        except OSError:
            info[name] = None
    try:
        info["memTotalKiB"] = kib_fields("/proc/meminfo", ("MemTotal",))["MemTotal"]
    except (OSError, KeyError):
        info["memTotalKiB"] = None
    return info


def filesystem(path):
    selected = None
    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        left, right = line.split(" - ", 1)
        mount = Path(left.split()[4])
        if Path(path).is_relative_to(mount) and (selected is None or len(mount.parts) > len(selected[0].parts)):
            selected = mount, right.split()[0]
    return selected[1] if selected else None


# Oracle --------------------------------------------------------------------

def oracle(args):
    spec = manifest()
    root = Path(args.source).resolve()
    work = Path(args.work).resolve()
    work.mkdir(mode=0o700, parents=True)
    env = environment(spec, args, work)
    answers = {}
    for profile in sorted({query["profile"] for query in spec["queries"]}):
        tags = spec["profiles"][profile].get("tags", [])
        options = {"buildFlags": ["-tags=" + ",".join(tags)]} if tags else {}
        proc = subprocess.Popen([args.gopls, "serve"], cwd=root, env=env, stdin=subprocess.PIPE,
                                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, start_new_session=True)
        client = Client(proc, "oracle")
        try:
            client.initialize(root, options)
            for query in spec["queries"]:
                if query["profile"] == profile:
                    answer, _ = ask(client, root, bases(args), query)
                    if not answer["definition"] or not answer["references"]:
                        raise ValueError(f"oracle has no answer for {query['name']}")
                    answers[query["name"]] = answer
        finally:
            client.close()
            stop(proc)
    result = {"format": 1, "manifestSHA256": digest(MANIFEST), "revision": spec["corpus"]["revision"],
              "gopls": digest(args.gopls), "answers": answers,
              "summary": {name: {"definition": len(a["definition"]), "references": len(a["references"]),
                                 "sha256": answer_digest(a)} for name, a in answers.items()}}
    Path(args.output).write_text(json.dumps(result, indent=1, sort_keys=True) + "\n")


def stop(proc):
    if proc.poll() is None:
        try:
            os.killpg(proc.pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            os.killpg(proc.pid, signal.SIGKILL)
            proc.wait(timeout=10)


# Worktrees -----------------------------------------------------------------

def git(*argv, env, cwd=None):
    return subprocess.check_output(["git", *argv], cwd=cwd, env=env, text=True, timeout=600).strip()


def make_worktrees(spec, args, cell, env, count, state):
    repository = cell / "repo"
    revision = spec["corpus"]["revision"]
    git("clone", "-q", "--shared", "--no-checkout", str(args.source), str(repository), env=env)
    git("-C", str(repository), "checkout", "-q", "--detach", revision, env=env)
    roots = []
    for number in range(1, count + 1):
        root = cell / f"wt{number}"
        git("-C", str(repository), "worktree", "add", "-q", "--detach", str(root), revision, env=env)
        if state == "diverged":
            diverge(spec, root, number)
        if args.strip_tests:
            for test in root.rglob("*_test.go"):
                test.unlink()
        if args.overlay:
            # Installed frontend dependencies, copied with their relative links.
            subprocess.run(["cp", "-a", f"{args.overlay}/.", str(root)], check=True, timeout=1800)
        roots.append(root)
    # Age every edit past goplsd's young-file window before timing starts.
    time.sleep(2.1)
    return repository, roots


def diverge(spec, root, number):
    recipe = spec["divergence"]
    for relative, label in recipe["files"]:
        path = root / relative
        data = path.read_bytes()
        if not data.endswith(b"\n"):
            raise ValueError(f"{relative} lacks a final newline")
        path.write_bytes(data + f'\nconst goplsdDivergedAgent{number:02}{label} = "agent-{number:02}"\n'.encode())
    with (root / recipe["newFile"]).open("x") as output:
        output.write(f'package {recipe["newFilePackage"]}\n\n'
                     f'const goplsdDivergedAgent{number:02}Query = "agent-{number:02}-query"\n')


# Arms ----------------------------------------------------------------------

class Arm:
    def __init__(self, args, spec, cell, env, repository):
        self.args, self.spec, self.cell, self.env, self.repository = args, spec, cell, env, repository
        self.clients = []
        self.processes = []

    def roots(self):
        return [proc.pid for proc in self.processes if proc.poll() is None]

    def roles(self):
        return {"client": self.roots()}

    def options(self, profile):
        return {}

    def start(self):
        pass

    def stop(self):
        for client in reversed(self.clients):
            client.close()
        for proc in reversed(self.processes):
            stop(proc)

    def spawn(self, argv, root, role):
        proc = subprocess.Popen(argv, cwd=root, env=self.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                stderr=(self.cell / f"{role}-{len(self.processes)}.log").open("wb"),
                                start_new_session=True)
        self.processes.append(proc)
        client = Client(proc, role)
        self.clients.append(client)
        return client

    def status(self):
        return None

    def live_heap(self):
        return None


class Stock(Arm):
    """One gopls per worktree, as one Claude Code session per worktree runs it."""

    def connect(self, root, profile):
        tags = self.spec["profiles"][profile].get("tags", [])
        client = self.spawn([self.args.gopls, "serve"], root, "gopls")
        options = json.loads(self.args.settings) if self.args.settings else {}
        if tags:
            options["buildFlags"] = ["-tags=" + ",".join(tags)]
        client.initialize(root, options)
        return client

    def live_heap(self):
        rows = []
        for client in self.clients:
            try:
                rows.append(client.call("workspace/executeCommand", {"command": "gopls.mem_stats", "arguments": []},
                                        timeout=120))
            except (OSError, EOFError, TimeoutError, RPCError) as exc:
                rows.append({"error": str(exc)[:200]})
        return rows

    def roles(self):
        return {"gopls": self.roots()}


class Goplsd(Arm):
    """goplsd serve with its default embedded engine and package sharing."""

    def start(self):
        self.runtime = self.cell / "r"
        config = self.cell / "c"
        command = [self.args.goplsd, "serve", "--runtime-dir", self.runtime, "--config-dir", config, "--go", self.args.go]
        if self.args.max_inventory_bytes:
            command += ["--max-inventory-bytes", str(self.args.max_inventory_bytes)]
        self.service = subprocess.Popen(
            command,
            cwd=self.cell, env=self.env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
            stderr=(self.cell / "service.log").open("wb"), start_new_session=True)
        deadline = time.monotonic() + 60
        while not (self.runtime / "broker.sock").is_socket():
            if self.service.poll() is not None or time.monotonic() > deadline:
                raise RuntimeError("goplsd serve did not bind its socket")
            time.sleep(.05)
        project = self.cell / "project.json"
        registration = {"name": "wavehouse", "root": str(self.repository), "discovery": "git",
                        "defaultProfile": "default", "profiles": self.spec["profiles"]}
        if self.args.directory_filters:
            registration["directoryFilters"] = json.loads(self.args.directory_filters)
        project.write_text(json.dumps(registration))
        self.control("project", "add", "--config", str(project))

    def control(self, *words):
        output = subprocess.check_output([self.args.goplsd, *words, "--runtime-dir", self.runtime, "--json"],
                                         env=self.env, text=True, timeout=120)
        return json.loads(output)

    def roots(self):
        return [proc.pid for proc in (self.service, *self.processes) if proc.poll() is None]

    def roles(self):
        return {"service": [self.service.pid] if self.service.poll() is None else [],
                "client": [proc.pid for proc in self.processes if proc.poll() is None]}

    def connect(self, root, profile):
        client = self.spawn([self.args.goplsd, "lsp", "--root", str(root), "--profile", profile,
                             "--runtime-dir", self.runtime], root, "lsp")
        client.initialize(root, {})
        return client

    def status(self):
        try:
            result = self.control("status")["result"]
        except (subprocess.SubprocessError, ValueError, KeyError) as exc:
            return {"error": str(exc)[:300]}
        backend = result.get("backendProcesses")
        return {"backendProcesses": backend, "runtime": result.get("runtime")}

    def stop(self):
        super().stop()
        try:
            self.control("shutdown")
        except (subprocess.SubprocessError, ValueError):
            pass
        try:
            self.service.wait(timeout=60)
        except subprocess.TimeoutExpired:
            stop(self.service)


ARMS = {"stock": Stock, "goplsd": Goplsd}


# Cell ----------------------------------------------------------------------

def admit(arm, root, profile, probe, expected, record):
    """Start one client and return once its tree is quiet."""
    before_cpu = cpu_seconds(tree(arm.roots()))
    started = time.monotonic()
    client = arm.connect(root, profile)
    attempts, answer, first, timing = 0, None, None, None
    deadline = started + SETTLE_LIMIT
    while probe is not None:
        attempts += 1
        answer, timing = ask(client, root, bases(arm.args), probe)
        if expected is None or answer == expected:
            first = time.monotonic()
            break
        if time.monotonic() > deadline:
            break
        time.sleep(.5)
    loaded = client.wait(lambda: client.loaded_at is not None, 120 if probe is not None else SETTLE_LIMIT)
    settled = settle(arm.roots)
    after_cpu = cpu_seconds(tree(arm.roots()))
    # Without an expected answer, as with --strip-tests, the first answer is
    # accepted unchecked.
    checked = expected is not None
    first_ms = round((first - started) * 1e3) if first else None
    record.update({
        "worktree": root.name, "profile": profile, "probe": probe and probe["name"], "attempts": attempts,
        "correct": (first is not None) if checked else None, "firstCorrectMs": first_ms if checked else None,
        "firstAnswerMs": first_ms, "firstAnswer": timing, "loadedProgressMs": round((client.loaded_at - started) * 1e3) if loaded else None,
        "settledAfterSeconds": settled, "admissionCPUSeconds": round(after_cpu - before_cpu, 2),
        "wallSeconds": round(time.monotonic() - started, 1),
        "initialDiagnostics": {"files": len(client.diagnostics),
                               "items": sum(entries[-1][1] for entries in client.diagnostics.values())},
        "serverErrors": client.errors,
    })
    if checked and first is None and answer is not None:
        record["wrongAnswerSHA256"] = answer_digest(answer)
        record["wrongCounts"] = {op: len(answer[op]) for op in answer}
    return client


def checkpoint(arm, name, cell_record):
    cell_record["checkpoints"][name] = {"at": now(), "memory": memory(arm.roles()),
                                        "cpuSeconds": round(cpu_seconds(tree(arm.roots())), 2),
                                        "status": arm.status(), "loadAverage": os.getloadavg()}


def sequence(arm, clients, roots, queries, expected, record):
    """Open each probe file, ask three times, and wait for its diagnostics."""
    rows = []
    started_cpu = cpu_seconds(tree(arm.roots()))
    started = time.monotonic()
    opened = {}
    for repetition in range(1, REPETITIONS + 1):
        for client, root in zip(clients, roots):
            for query in queries:
                uri = (root / query["file"]).as_uri()
                if (uri, id(client)) not in opened:
                    opened[(uri, id(client))] = client
                    mark = time.monotonic()
                    client.send(method="textDocument/didOpen", params={"textDocument": {
                        "uri": uri, "languageId": "go", "version": 1,
                        "text": (root / query["file"]).read_text(encoding="utf-8")}})
                answer, timing = ask(client, root, bases(arm.args), query)
                row = {"worktree": root.name, "probe": query["name"], "repetition": repetition,
                       "correct": None if expected[query["name"]] is None else answer == expected[query["name"]],
                       **timing}
                if row["correct"] is False:
                    row["answerSHA256"] = answer_digest(answer)
                    row["counts"] = {op: len(answer[op]) for op in answer}
                if repetition == 1:
                    got = client.wait(lambda: any(t >= mark for t, _ in client.diagnostics.get(uri, [])),
                                      DIAGNOSTICS_TIMEOUT)
                    entries = client.diagnostics.get(uri, [])
                    row["diagnostics"] = entries[-1][1] if got and entries else None
                    row["diagnosticsMs"] = round((entries[-1][0] - mark) * 1e3) if got and entries else None
                rows.append(row)
    record["queries"] = rows
    queried = time.monotonic()
    # Keep the files open until the servers finish their diagnostics and
    # analysis, as an agent session does; the first publication arrives
    # before analysis is done.
    record["sequence"] = {"queryWallSeconds": round(queried - started, 1),
                          "settledOpenAfterSeconds": settle(arm.roots),
                          "cpuSeconds": round(cpu_seconds(tree(arm.roots())) - started_cpu, 2)}
    return opened


def close_files(arm, opened, record):
    for (uri, _), client in opened.items():
        client.send(method="textDocument/didClose", params={"textDocument": {"uri": uri}})
    record["sequence"]["settledClosedAfterSeconds"] = settle(arm.roots)


def open_all(arm, client, root, record):
    """Open every Go file of one worktree without `//go:build` in its first 4096 bytes, and wait for quiet.

    Directories named vendor, testdata or node_modules, or starting with . or _, are skipped.
    """
    skipped = {"vendor", "testdata", "node_modules"}
    files = []
    for path in sorted(root.rglob("*.go")):
        parts = path.relative_to(root).parts
        if any(part in skipped or part.startswith((".", "_")) for part in parts[:-1]):
            continue
        # A text match, not an evaluation: it skips the integration, dynamobench
        # and unix files, and would skip a file that only quotes the directive.
        if b"//go:build" in path.read_bytes()[:4096]:
            continue
        files.append(path)
    started_cpu = cpu_seconds(tree(arm.roots()))
    started = time.monotonic()
    size = arm.args.open_batch or len(files)
    for start in range(0, len(files), size):
        batch = files[start:start + size]
        for path in batch:
            client.send(method="textDocument/didOpen", params={"textDocument": {
                "uri": path.as_uri(), "languageId": "go", "version": 1, "text": path.read_text(encoding="utf-8")}})
        if arm.args.open_batch:
            # goplsd disconnects an editor that queues more than 128 frames
            # (#443), so pace the burst with a request that answers after
            # the batch.
            client.call("textDocument/documentSymbol", {"textDocument": {"uri": batch[-1].as_uri()}})
    record["openAll"] = {"files": len(files), "batch": arm.args.open_batch,
                         "directories": len({path.parent for path in files}),
                         "settledAfterSeconds": settle(arm.roots),
                         "wallSeconds": round(time.monotonic() - started, 1),
                         "cpuSeconds": round(cpu_seconds(tree(arm.roots())) - started_cpu, 2)}


def cell(args):
    spec = manifest()
    oracle_result = json.loads(Path(args.oracle).read_text())
    if oracle_result["manifestSHA256"] != digest(MANIFEST):
        raise ValueError("the oracle was captured for another manifest")
    expected = oracle_result["answers"]
    if args.strip_tests:
        # Without test files the oracle's reference sets do not apply.
        expected = {name: None for name in expected}
    cell_dir = Path(args.work).resolve()
    cell_dir.mkdir(mode=0o700, parents=True)
    env = environment(spec, args, cell_dir)
    repository, roots = make_worktrees(spec, args, cell_dir, env, args.count, args.state)
    record = {"format": 1, "startedAt": now(), "arm": args.arm, "count": args.count, "state": args.state,
              "repetition": args.repetition, "manifestSHA256": digest(MANIFEST),
              "oracleSHA256": digest(args.oracle), "tools": {"gopls": digest(args.gopls),
                                                           "goplsd": digest(args.goplsd), "go": args.go},
              "host": host(), "filesystem": filesystem(cell_dir), "environment": spec["environment"],
              "settle": {"quietShareOfOneCPU": QUIET_SHARE, "quietSeconds": QUIET_SECONDS},
              "admissions": [], "checkpoints": {}, "errors": []}
    default = [query for query in spec["queries"] if query["profile"] == "default"]
    tagged = [query for query in spec["queries"] if query["profile"] != "default" and not args.strip_tests]
    record["variant"] = {"env": args.env or [], "settings": args.settings, "stripTests": args.strip_tests,
                         "warm": args.warm, "modcache": str(args.modcache), "overlay": args.overlay,
                         "directoryFilters": args.directory_filters, "maxInventoryBytes": args.max_inventory_bytes,
                         "openAll": args.open_all, "openBatch": args.open_batch if args.open_all else None}
    if args.warm:
        # One unmeasured admission fills the file cache and, for gopls, the
        # module cache index. The measured service starts afterwards.
        warm = ARMS[args.arm](args, spec, cell_dir, env, repository)
        try:
            warm.start()
            started = time.monotonic()
            admit(warm, roots[0], "default", None, None, {})
            record["warmSeconds"] = round(time.monotonic() - started, 1)
        finally:
            warm.stop()
    arm = ARMS[args.arm](args, spec, cell_dir, env, repository)
    clients = []
    try:
        arm.start()
        checkpoint(arm, "start", record)
        for root in roots:
            admission = {}
            record["admissions"].append(admission)
            clients.append(admit(arm, root, "default", default[0], expected[default[0]["name"]], admission))
            admission["memory"] = memory(arm.roles())
        checkpoint(arm, "afterLoad", record)
        record["idleCPUShareAfterLoad"] = idle_rate(arm.roots)
        opened = sequence(arm, clients, roots, default, expected, record)
        checkpoint(arm, "afterSequence", record)
        close_files(arm, opened, record)
        checkpoint(arm, "afterClose", record)
        for query in tagged:
            admission = {}
            record["admissions"].append(admission)
            admit(arm, roots[0], query["profile"], query, expected[query["name"]], admission)
            admission["memory"] = memory(arm.roles())
        checkpoint(arm, "afterIntegration", record)
        if args.open_all:
            open_all(arm, clients[0], roots[0], record)
            checkpoint(arm, "afterOpenAll", record)
        # Forcing a collection changes later memory, so live heap comes last.
        record["finalLiveHeap"] = arm.live_heap()
    except Exception as exc:  # keep partial evidence
        record["errors"].append(f"{type(exc).__name__}: {str(exc)[:500]}")
    finally:
        arm.stop()
        if args.arm == "goplsd":
            log = cell_dir / "service.log"
            if log.exists():
                record["serviceLogLines"] = sum(1 for _ in log.open("rb"))
        record["endedAt"] = now()
        record["hostAtEnd"] = {"loadAverage": os.getloadavg()}
        Path(args.output).write_text(json.dumps(record, indent=1) + "\n")
        if not args.keep:
            shutil.rmtree(cell_dir, ignore_errors=True)
    # A failed cell keeps its record, but exits nonzero so that matrix.sh
    # does not take it for a finished one.
    return 1 if record["errors"] else 0


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=("oracle", "cell"))
    parser.add_argument("--source", required=True, help="prepared clean checkout")
    parser.add_argument("--modcache", required=True, help="prepared read-only module cache")
    parser.add_argument("--go", required=True)
    parser.add_argument("--gopls", required=True)
    parser.add_argument("--goplsd", required=True)
    parser.add_argument("--work", required=True, help="new directory for this run")
    parser.add_argument("--output", required=True)
    parser.add_argument("--oracle")
    parser.add_argument("--arm", choices=tuple(ARMS))
    parser.add_argument("--count", type=int, default=1)
    parser.add_argument("--state", choices=("identical", "diverged"), default="identical")
    parser.add_argument("--repetition", type=int, default=1)
    parser.add_argument("--keep", action="store_true", help="keep the cell directory")
    parser.add_argument("--env", action="append", help="KEY=VALUE override of the manifest environment")
    parser.add_argument("--settings", help="extra gopls initialization options for the stock arm, as JSON")
    parser.add_argument("--strip-tests", action="store_true", help="delete _test.go files from every worktree")
    parser.add_argument("--warm", action="store_true", help="fill the file cache with one unmeasured admission")
    parser.add_argument("--overlay", help="directory copied into every worktree, such as installed node_modules")
    parser.add_argument("--open-all", action="store_true",
                        help="finally open the first worktree's Go files without //go:build in their first 4096 bytes")
    parser.add_argument("--open-batch", type=int, default=32,
                        help="files per paced --open-all batch; 0 sends them all at once")
    parser.add_argument("--directory-filters", help="project directoryFilters for the goplsd arm, as JSON")
    parser.add_argument("--max-inventory-bytes", type=int, help="inventory budget for goplsd serve")
    args = parser.parse_args()
    if args.command == "oracle":
        oracle(args)
    else:
        if not (args.oracle and args.arm):
            parser.error("cell needs --oracle and --arm")
        return cell(args)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
