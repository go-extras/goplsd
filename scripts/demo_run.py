#!/usr/bin/env python3
"""Run the worktree demo: one shared gopls daemon and goplsd execute the same plan, one after the other.

prepare  fetch the pinned sources and warm the caches that both arms share
expect   compute the answers with an independent gopls, or check the frozen ones
run      execute one arm and record its trace
series   run the pairs in alternating order on an idle host
controls measure what the eleventh worktree adds to ten busy ones
all      do all of the above, reduce the traces and render both videos

See docs/demo.md.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
import contextlib
import fcntl
import gzip
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import platform
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time

import demo_clients as clients
import demo_report as report
import demo_telemetry as telemetry
import demo_workload as workload

SHARED, GOPLSD = "shared-gopls", "goplsd"
ARMS = (SHARED, GOPLSD)
RENDERER = Path(__file__).resolve().parents[1] / "research/demo/render"
# The short video plays at the smallest whole speed that keeps the replay within this time.
SHORT_REPLAY_SECONDS = 150
TRANSPORT_ERRORS = (OSError, EOFError, http.client.HTTPException)


def digest(path):
    with Path(path).open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def dump(path, value):
    Path(path).write_text(json.dumps(value, indent=1, sort_keys=True) + "\n", encoding="utf-8")


def output(*argv, env, cwd=None, timeout=1800):
    result = subprocess.run([str(item) for item in argv], env=env, cwd=cwd, capture_output=True, text=True, timeout=timeout, check=False)
    if result.returncode:
        raise RuntimeError(f"{Path(str(argv[0])).name} {argv[1]} failed: {result.stderr.strip()[-600:]}")
    return result.stdout.strip()


def environment(args, home, *, offline=True):
    """Both arms share the module cache and the Go build cache. Each run has its own analysis caches."""
    env = {
        "PATH": os.pathsep.join((str(args.go.parent), "/usr/bin", "/bin", "/usr/sbin", "/sbin")), "HOME": str(home),
        "TMPDIR": str(home / "tmp"), "XDG_CACHE_HOME": str(home / "cache"), "GOPLSCACHE": str(home / "gopls-cache"),
        "GOMODCACHE": str(args.work / "modules"), "GOCACHE": str(args.work / "build"), "GOENV": "off", "GOTELEMETRY": "off",
        "GOTOOLCHAIN": "local", "CGO_ENABLED": args.plan.manifest["scope"]["cgo"], "GOWORK": args.plan.manifest["scope"]["gowork"],
        "GOPACKAGESDRIVER": "off", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull, "LC_ALL": "C",
    }
    if offline:
        env.update(GOPROXY="off", GOSUMDB="off", GOVCS="*:off")
    for name in ("tmp", "cache", "gopls-cache"):
        (home / name).mkdir(mode=0o700, parents=True, exist_ok=True)
    return env


def git(repository, *argv, env):
    return output("git", "-C", repository, *argv, env=env)


def prepare(args):
    manifest, repository = args.plan.manifest, args.work / "repository"
    args.work.mkdir(parents=True, exist_ok=True)
    env = environment(args, args.work / "home", offline=False)
    if not repository.exists():
        if "files" in manifest:
            for name, text in manifest["files"].items():
                path = repository / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(text, encoding="utf-8")
            git(repository, "init", "-q", env=env)
            git(repository, "add", "-A", env=env)
            identity = ("-c", "user.name=demo", "-c", "user.email=demo@example.com")
            git(repository, *identity, "commit", "-q", "-m", "demo fixture", env=env)
        else:
            repository.mkdir()
            git(repository, "init", "-q", env=env)
            git(repository, "fetch", "-q", "--depth=1", manifest["repository"], manifest["revision"], env=env)
            git(repository, "checkout", "-q", "--detach", manifest["revision"], env=env)
    revision = git(repository, "rev-parse", "HEAD", env=env)
    if revision != manifest.get("revision", revision) or git(repository, "status", "--porcelain", env=env):
        raise RuntimeError("the prepared repository differs from the pinned revision")
    output(args.go, "mod", "download", env=env, cwd=repository)
    output(args.go, "list", "-deps", "-test", "./...", env=dict(env, GOPROXY="off"), cwd=repository)
    print(f"prepared {revision}")


class Stop:
    """Turn a stop signal into an exit, but not while a run is being prepared or cleaned up."""

    def __init__(self):
        self.held, self.asked = False, None

    def __call__(self, number, _):
        self.asked = number
        self.check()

    def check(self):
        if self.asked and not self.held:
            sys.exit(128 + self.asked)

    @contextlib.contextmanager
    def hold(self, held):
        before, self.held = self.held, held
        try:
            self.check()
            yield
        finally:
            self.held = before
        self.check()


STOP = Stop()


def lock(args):
    """Allow one driver per work directory. The system releases the lock when the driver ends in any way."""
    args.work.mkdir(parents=True, exist_ok=True)
    held = (args.work / "lock").open("w")
    try:
        fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        held.close()
        raise RuntimeError(f"another demo run uses {args.work}") from None
    return held


def start_time(number, env):
    """Return when a process started. The answer is empty when the process is gone."""
    return subprocess.run(["ps", "-o", "lstart=", "-p", str(number)], env=env, capture_output=True, text=True, check=False).stdout.strip()


def remember(base, process, env):
    """Note a service, so that a later run can stop it if this driver is killed."""
    with (base / "services").open("a", encoding="utf-8") as target:
        target.write(json.dumps([process.pid, start_time(process.pid, env)]) + "\n")


def stop_remembered(base, env):
    """Stop the noted services. The start time guards against a number that the system gave to another process."""
    if not (base / "services").exists():
        return
    for line in (base / "services").read_text(encoding="utf-8").splitlines():
        number, begun = json.loads(line)
        for kind in (signal.SIGTERM, signal.SIGKILL):
            if not begun or start_time(number, env) != begun:
                break
            os.kill(number, kind)
            deadline = time.monotonic() + 10
            while start_time(number, env) == begun and time.monotonic() < deadline:
                time.sleep(.05)


def linked(args, env):
    """List the worktrees without the main checkout, which Git names first."""
    listed = git(args.work / "repository", "worktree", "list", "--porcelain", env=env).splitlines()
    return [Path(line.removeprefix("worktree ")) for line in listed if line.startswith("worktree ")][1:]


def discard(args, base, env):
    """Remove the runtime directory of a run with its checkouts."""
    for root in linked(args, env):
        if root.parent == base:
            git(args.work / "repository", "worktree", "remove", "--force", "--force", root, env=env)
    shutil.rmtree(base, ignore_errors=True)


def reclaim(args, env):
    """Remove the services and the checkouts of an interrupted run. The lock says that its driver is gone."""
    work = args.work.resolve()  # Its name can begin like that of a runtime directory.
    for base in sorted({root.parent for root in linked(args, env) if root.parent.name.startswith("gd-") and root.parent != work}):
        stop_remembered(base, env)
        discard(args, base, env)
        print(f"removed the remains of an interrupted run: {base.name}", flush=True)


def worktrees(args, base, env, variants):
    """Create one checkout per tree. The edits that a tree brings along are applied before the measurement."""
    reclaim(args, env)
    repository, roots = args.work / "repository", {}
    for tree, variant in variants.items():
        root = base / f"w{tree:02}"
        git(repository, "worktree", "add", "-q", "--detach", root, "HEAD", env=env)
        for name in workload.lineage(args.plan.manifest, variant)[1:]:
            workload.apply(root, args.plan.manifest, name, tree)
        roots[tree] = root
    return roots


def remove_worktrees(args, roots, env):
    for root in roots.values():
        git(args.work / "repository", "worktree", "remove", "--force", root, env=env)


def expected_answers(args):
    """Ask an independent gopls process by position. The measured gopls answers by symbol name."""
    manifest = args.plan.manifest
    base = Path(tempfile.mkdtemp(prefix="gd-", dir=os.path.realpath("/tmp")))
    env, answers = environment(args, base / "home"), {}
    try:
        names = [workload.IDENTICAL, *manifest["variants"]]
        roots = worktrees(args, base, env, dict(enumerate(names, 1)))
        for tree, variant in enumerate(names, 1):
            endpoint = base / f"o{tree}"
            with subprocess.Popen([args.gopls, "serve", f"-listen=unix;{endpoint}"], env=env, cwd=base,
                                  stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as process:
                try:
                    remember(base, process, env)
                    wait_until(endpoint.is_socket, process, 60)
                    editor = clients.Editor(endpoint, 60)
                    editor.open(roots[tree], 180)
                    answers[variant] = {}
                    for probe in manifest["probes"]:
                        _, line, column = workload.point(roots[tree], probe)
                        found, _ = editor.call("textDocument/references", {
                            "textDocument": {"uri": (roots[tree] / probe["file"]).as_uri()}, "position": {"line": line, "character": column},
                            "context": {"includeDeclaration": True}}, 180)
                        rows = []
                        for item in found:
                            start, end = item["range"]["start"], item["range"]["end"]
                            prefix = roots[tree].as_uri() + "/"
                            if not item["uri"].startswith(prefix):
                                raise RuntimeError(f"a reference to {probe['id']} lies outside the worktree")
                            rows.append([item["uri"][len(prefix):], start["line"], start["character"], end["line"], end["character"]])
                        answers[variant][probe["id"]] = sorted(rows)
                    editor.close()
                finally:
                    process.terminate()
    finally:
        discard(args, base, env)
    workload.compare_scope(manifest, answers)
    return answers


def expect(args):
    answers = expected_answers(args)
    record = {"format": 1, "manifestSHA256": digest(args.manifest), "gopls": executable(args, args.gopls),
              "goVersion": output(args.go, "env", "GOVERSION", env=environment(args, args.work / "home")), "answers": answers}
    if args.freeze:
        dump(args.expected, record)
        print(f"froze {args.expected}")
    elif json.loads(args.expected.read_text())["answers"] != answers:
        raise RuntimeError("the frozen answers differ from the independent gopls")
    print({name: {probe: len(rows) for probe, rows in probes.items()} for name, probes in answers.items()})


def executable(args, path):
    env = environment(args, args.work / "home")
    lines = [line.strip().split("\t") for line in output(args.go, "version", "-m", path, env=env).splitlines()[1:]]
    record = {"sha256": digest(path)}
    for fields in lines:
        if fields[0] == "mod":
            record.update(module=fields[1], version=fields[2], sum=fields[3] if len(fields) > 3 else "")
        elif fields[0] == "build" and fields[1].startswith("vcs."):
            key, value = fields[1].split("=", 1)
            record[key] = value
    return record


def wait_until(ready, process, seconds):
    deadline = time.monotonic() + seconds
    while not ready():
        if process.poll() is not None:
            raise RuntimeError("the service exited before it was ready")
        if time.monotonic() >= deadline:
            raise TimeoutError("the service was not ready in time")
        time.sleep(.01)


def accepts(family, address):
    """Report whether a server accepts connections. The file of a Unix socket exists before that."""
    with socket.socket(family) as probe:
        return probe.connect_ex(address) == 0


class Trace:
    """Append events with one monotonic clock. The clock starts with the product."""

    def __init__(self, path):
        self.file, self.lock, self.origin = path.open("x", encoding="utf-8"), threading.Lock(), time.monotonic()

    def write(self, kind, at=None, **fields):
        with self.lock:
            now = (time.monotonic() if at is None else at) - self.origin
            self.file.write(json.dumps(dict(t=round(now, 6), type=kind, **fields), separators=(",", ":")) + "\n")

    def close(self):
        self.file.close()


class Shared:
    """One gopls daemon with an editor session and an MCP endpoint for every worktree."""

    def __init__(self, run):
        self.run, self.socket = run, run.runtime / "gopls"
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            self.address = "127.0.0.1:%d" % probe.getsockname()[1]
        self.command = [str(run.args.gopls), "serve", f"-listen=unix;{self.socket}", "-listen.timeout=1h", f"-mcp.listen={self.address}"]

    def listening(self):
        host, port = self.address.split(":")
        return accepts(socket.AF_UNIX, str(self.socket)) and accepts(socket.AF_INET, (host, int(port)))

    def start(self, seconds):
        self.process = self.run.launch(self.command, "daemon")
        wait_until(self.listening, self.process, seconds)

    def client(self, root, seconds):
        return clients.SharedClient(self.socket, self.address, root, seconds)

    def stop(self):
        self.process.terminate()


class Goplsd:
    """The goplsd service with one MCP launcher for every worktree."""

    def __init__(self, run):
        self.run, self.path = run, str(run.args.goplsd)
        self.places = ["--runtime-dir", str(run.runtime / "run"), "--config-dir", str(run.runtime / "config")]
        self.command = [self.path, "serve", *self.places, "--go", str(run.args.go), "--max-contexts", str(run.plan.trees + 8)]

    def control(self, *words):
        return output(self.path, *words, *self.places[:2], "--json", env=self.run.env, timeout=60)

    def start(self, seconds):
        (self.run.runtime / "run").mkdir(mode=0o700)
        self.process = self.run.launch(self.command, "service")
        control = str(self.run.runtime / "run" / "broker.sock")
        wait_until(lambda: accepts(socket.AF_UNIX, control), self.process, seconds)
        scope, target = self.run.plan.manifest["scope"], self.run.target
        config = self.run.runtime / "project.json"
        dump(config, {"root": str(self.run.args.work / "repository"), "discovery": "git", "profiles": {"default": {
            "goos": target[0], "goarch": target[1], "cgo": scope["cgo"], "gowork": scope["gowork"], "indexTests": scope["tests"]}}})
        self.control("project", "add", "--config", str(config))

    def client(self, root, seconds):
        client = clients.IndexedClient([self.path, "mcp", "--indexed", "--root", str(root), *self.places[:2]],
                                       self.run.env, root, self.run.log, seconds)
        self.run.collector.add(client.mcp.process.pid, "clients")
        return client

    def stop(self):
        try:
            self.control("shutdown")
        except (RuntimeError, subprocess.TimeoutExpired):
            self.process.terminate()


class Run:
    def __init__(self, args, arm, output_dir):
        self.args, self.plan, self.arm_name = args, args.plan, arm
        self.expected = json.loads(args.expected.read_text())
        if self.expected["manifestSHA256"] != digest(args.manifest):
            raise RuntimeError("the frozen answers belong to another manifest")
        self.output = output_dir
        self.output.mkdir(parents=True)
        self.runtime = Path(tempfile.mkdtemp(prefix="gd-", dir=os.path.realpath("/tmp")))
        try:
            self.env = environment(args, self.runtime / "home")
            self.target = tuple(output(args.go, "env", "GOOS", "GOARCH", env=self.env).split())
            self.roots = worktrees(args, self.runtime, self.env, self.plan.attached)
        except BaseException:  # There is nothing to record yet. It is raised again.
            discard(args, self.runtime, getattr(self, "env", None))
            shutil.rmtree(self.output)
            raise
        self.log = (self.output / "service.log").open("wb")
        self.trace = Trace(self.output / "trace.jsonl")
        self.collector = telemetry.Collector(self.trace, self.plan.manifest["telemetry"]["intervalMs"] / 1000)
        self.arm = {SHARED: Shared, GOPLSD: Goplsd}[arm](self)
        self.limits = self.plan.manifest["limits"]
        self.clients, self.answers, self.done = {}, {}, set()
        self.joined = {}  # worktrees without a correct answer yet -> when they attached
        self.answers_lock = threading.Lock()
        self.outcomes = dict.fromkeys(workload.OUTCOMES, 0)
        self.stopped = None

    def launch(self, command, role):
        process = subprocess.Popen(command, env=self.env, cwd=self.runtime, stdin=subprocess.DEVNULL, stdout=self.log,
                                   stderr=self.log, start_new_session=True)
        remember(self.runtime, process, self.env)
        self.collector.add(process.pid, role)
        return process

    def finish(self, task, outcome, at=None, **fields):
        with self.answers_lock:
            if task["id"] in self.done:
                raise RuntimeError(f"demo task {task['id']} finished twice")
            self.done.add(task["id"])
            self.outcomes[outcome] += 1
        self.trace.write("result", at=at, id=task["id"], outcome=outcome, **fields)

    def keep(self, rows):
        """Store each distinct answer once and return its identity."""
        text = json.dumps(sorted(rows, key=lambda row: [item or "" for item in row[:1]] + row[1:]), separators=(",", ":"))
        name = hashlib.sha256(text.encode()).hexdigest()[:16]
        with self.answers_lock:
            self.answers.setdefault(name, text)
        return name

    def guarded(self, task, action, **fields):
        """Run an action that returns an outcome and the details for the trace."""
        begun = time.monotonic()
        if STOP.asked and not self.stopped:
            self.stopped = "the driver received a stop signal"  # Only the main thread gets the exception.
        if self.stopped or begun - self.trace.origin > self.limits["runSeconds"]:
            self.stopped = self.stopped or "the run reached its time limit"
            self.finish(task, "skipped", detail=self.stopped)
            return False
        self.trace.write("begin", at=begun, id=task["id"], **fields)
        try:
            outcome, details = action()
        except TimeoutError as error:
            outcome, details = "timeout", {"detail": str(error)}
        except clients.ToolRefused as error:
            outcome, details = "refused", {"detail": self.private(str(error))}
        except TRANSPORT_ERRORS as error:
            outcome, details = "transport", {"detail": self.private(str(error))}
        except (KeyError, ValueError, RuntimeError) as error:
            outcome, details = "wrong", {"detail": self.private(str(error))[:300]}
        finished = time.monotonic()
        details.setdefault("ms", round((finished - begun) * 1000, 3))
        self.finish(task, outcome, at=finished, **details)
        if self.arm.process.poll() is not None:
            self.stopped = "the service exited"
        return outcome == "ok"

    def private(self, text):
        """Remove the paths of this host. The recorded files can then be published as they are."""
        for path, name in ((self.runtime, "RUN"), (self.args.work, "WORK"), (self.args.go.parent.parent, "GOROOT"), (Path.home(), "HOME")):
            text = text.replace(str(path), name)
        return text

    def query(self, task):
        client = self.clients.get(task["tree"])
        if client is None:
            self.finish(task, "skipped", detail="the client is not connected")
            return False

        def ask():
            probe = next(item for item in self.plan.manifest["probes"] if item["id"] == task["probe"])
            rows, elapsed = client.references(probe, self.limits["requestSeconds"])
            outcome = workload.judge(rows, task["variant"], task["probe"], self.expected["answers"], self.plan.manifest)
            return outcome, {"ms": round(elapsed * 1000, 3), "count": len(rows), "answer": self.keep(rows)}
        correct = self.guarded(task, ask)
        # A worktree is ready when it has given its first correct answer, whichever request that was.
        if correct and (started := self.joined.pop(task["tree"], None)) is not None:
            self.trace.write("ready", tree=task["tree"], ms=round((time.monotonic() - started) * 1000, 3))
        return correct

    def lane(self, tasks):
        for task in tasks:
            self.query(task)

    def paced(self, tasks, begun, period, phase):
        for number, task in enumerate(tasks):
            due = begun + phase + number * period
            if (wait := due - time.monotonic()) > 0:
                time.sleep(wait)
            self.query(task)

    def attach(self, step):
        tree = step["tree"]

        def connect():
            self.clients[tree] = self.arm.client(self.roots[tree], self.limits["attachSeconds"])
            return "ok", {}
        self.joined[tree] = time.monotonic()
        self.guarded(step["task"], connect)
        self.query(step["first"])

    def edit(self, step):
        def save():
            paths = workload.apply(self.roots[step["tree"]], self.plan.manifest, step["variant"], step["tree"])
            if client := self.clients.get(step["tree"]):
                client.saved(paths)
            return "ok", {}
        self.guarded(step["task"], save)

    def step(self, step):
        begun = time.monotonic()
        if step["kind"] == "attach":
            self.attach(step)
        elif step["kind"] == "edit":
            self.edit(step)
        elif step["kind"] == "queries":
            with ThreadPoolExecutor(len(step["lanes"])) as pool:
                list(pool.map(self.lane, step["lanes"]))
        elif step["kind"] == "background":
            period, lanes = step["periodMs"] / 1000, step["lanes"]
            with ThreadPoolExecutor(len(lanes)) as pool:
                running = [pool.submit(self.paced, lane, begun, period, period * number / len(lanes)) for number, lane in enumerate(lanes)]
                for inner in step["during"]:
                    if (wait := begun + inner.get("delayMs", 0) / 1000 - time.monotonic()) > 0:
                        time.sleep(wait)
                    self.step(inner)
                for future in running:
                    future.result()

    def execute(self):
        self.trace.origin = time.monotonic()
        self.trace.write("run", at=self.trace.origin, arm=self.arm_name, tasks=len(self.plan.tasks), trees=self.plan.trees)
        self.collector.start()
        stage = None
        for step in self.plan.steps:
            if step["stage"] != stage:
                stage = step["stage"]
                self.trace.write("stage", stage=stage)
            if step["kind"] == "start":
                begun = time.monotonic()
                self.trace.write("begin", at=begun, id=step["task"]["id"])
                self.arm.start(self.limits["startSeconds"])
                self.finish(step["task"], "ok", ms=round((time.monotonic() - begun) * 1000, 3))
            else:
                self.step(step)
        failed = sum(count for name, count in self.outcomes.items() if name != "ok")
        self.trace.write("end", outcome="failed" if failed else "completed", failed=failed, reason=self.stopped)
        return failed

    def close(self):
        problems = []
        self.collector.stop()
        for client in self.clients.values():
            try:
                client.close()
            except (OSError, TimeoutError, subprocess.TimeoutExpired) as error:
                problems.append(str(error))
        if process := getattr(self.arm, "process", None):
            if process.poll() is None:
                self.arm.stop()
            try:
                process.wait(30)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(10)
                problems.append("the service had to be killed")
        self.trace.close()
        self.log.close()
        log = Path(self.log.name)
        log.write_text(self.private(log.read_text(encoding="utf-8", errors="replace")), encoding="utf-8")
        with gzip.GzipFile(self.output / "answers.json.gz", "wb", mtime=0) as target:
            target.write(json.dumps({name: json.loads(text) for name, text in sorted(self.answers.items())}, separators=(",", ":")).encode())
        remove_worktrees(self.args, self.roots, self.env)
        shutil.rmtree(self.runtime)
        return problems


def record(args, arm, readings):
    """Name everything that identifies a run, without private paths."""
    root = Path(__file__).resolve().parent
    return {
        "format": 1, "arm": arm, "manifest": args.plan.manifest["name"], "manifestSHA256": digest(args.manifest),
        "expectedSHA256": digest(args.expected), "host": telemetry.host_record(), "preflight": readings,
        "go": {"version": output(args.go, "env", "GOVERSION", env=environment(args, args.work / "home")), "sha256": digest(args.go)},
        "gopls": executable(args, args.gopls), "goplsd": executable(args, args.goplsd), "python": platform.python_version(),
        "driver": {name: digest(root / name) for name in ("demo_run.py", "demo_clients.py", "demo_telemetry.py", "demo_workload.py",
                                                            "darwin_process_tree.py")},
        "startedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    }


def foreign_cores(trace):
    """Mean CPU use of processes outside the product and the driver."""
    rows = [row for row in map(json.loads, trace.read_text().splitlines()) if row["type"] == "sample" and "hostBusySeconds" in row]
    if len(rows) < 2 or rows[-1]["t"] <= rows[0]["t"]:
        return None

    def other(row):
        return row["hostBusySeconds"] - row["cpuSeconds"] - row["driverSeconds"]
    return round((other(rows[-1]) - other(rows[0])) / (rows[-1]["t"] - rows[0]["t"]), 3)


def wait_for_idle(manifest):
    limits, deadline = manifest["preflight"], time.monotonic() + manifest["preflight"]["waitSeconds"]
    while True:
        readings, missed = telemetry.quiet(limits, limits["windowSeconds"])
        if not missed:
            return readings
        if time.monotonic() >= deadline:
            raise RuntimeError(f"the host is not idle: {', '.join(missed)} {readings}")
        print("waiting:", ", ".join(missed), readings, flush=True)


def execute(args, arm, directory, control=None):
    if control:
        args = argparse.Namespace(**dict(vars(args), plan=workload.Plan(workload.control(args.plan.manifest, control))))
    readings = wait_for_idle(args.plan.manifest)
    details = dict(record(args, arm, readings), control=control)
    with STOP.hold(True):
        return measure(args, arm, directory, details)


def measure(args, arm, directory, details):
    run, failed, aborted = Run(args, arm, directory), None, None
    try:
        with STOP.hold(False):
            failed = run.execute()
    except BaseException as error:  # Record the run first. It is raised again below.
        run.trace.write("end", outcome="aborted", reason=run.private(repr(error))[:300])
        aborted = error
    problems = run.close()
    limit = args.plan.manifest["contamination"]["maximumMeanForeignCores"]
    details.update(outcomes=run.outcomes, cleanup=problems, traceSHA256=digest(directory / "trace.jsonl"),
                   answersSHA256=digest(directory / "answers.json.gz"), command=[run.private(word) for word in run.arm.command],
                   foreignCores=(cores := foreign_cores(directory / "trace.jsonl")))
    details["command"][0] = Path(details["command"][0]).name
    details["invalidReason"] = ("the run was aborted" if aborted else "the load of the host during the run is unknown" if cores is None
                                else f"other processes used {cores} cores on average, the limit is {limit}" if cores > limit else None)
    details["valid"] = details["invalidReason"] is None
    dump(directory / "run.json", details)
    if aborted:
        raise aborted
    print(json.dumps({"arm": arm, "control": details["control"], "failed": failed, "valid": details["valid"], "foreignCores": cores}), flush=True)
    return details


def run_one(args):
    return 1 if execute(args, args.arm, args.output)["outcomes"]["ok"] != len(args.plan.tasks) else 0


def series(args):
    """Repeat a pair whose host was busy. Keep every attempt."""
    args.output.mkdir(parents=True)
    pairs, attempts, order = args.plan.manifest["pairs"], [], []
    number = 0
    while len(order) < pairs and number < 3 * pairs:
        number += 1
        arms = ARMS if len(order) % 2 == 0 else ARMS[::-1]
        rows = [execute(args, arm, args.output / f"pair{number:02}-{arm}") for arm in arms]
        valid = all(row["valid"] for row in rows)
        attempts.append({"pair": number, "order": list(arms), "valid": valid, "reasons": [row["invalidReason"] for row in rows]})
        if valid:
            order.append(number)
        dump(args.output / "series.json", {"format": 1, "manifest": args.plan.manifest["name"], "attempts": attempts, "pairs": order,
                                           "complete": len(order) == pairs})
    return 0 if len(order) == pairs else 1


def controls(args):
    """Repeat every control on both sides. Each run prepares the same worktrees in a new service."""
    args.output.mkdir(parents=True)
    plan, attempts, missing = args.plan.manifest["controls"], [], 0
    for repeat in range(1, plan["repeats"] + 1):
        for case in plan["cases"]:
            for arm in ARMS if repeat % 2 else ARMS[::-1]:
                for attempt in range(1, 4):
                    name = f"control{repeat:02}-{case}-{arm}-{attempt}"
                    row = execute(args, arm, args.output / name, case)
                    attempts.append({"directory": name, "repeat": repeat, "case": case, "arm": arm, "valid": row["valid"],
                                     "reason": row["invalidReason"]})
                    if row["valid"]:
                        break
                missing += not attempts[-1]["valid"]
                dump(args.output / "controls.json", {"format": 1, "manifest": args.plan.manifest["name"], "attempts": attempts})
    return 1 if missing else 0


def install_gopls(args):
    """Install the release named by the manifest from the module proxy."""
    pin = args.plan.manifest["gopls"]
    target = args.work / f"gopls-{pin['version']}"
    env = environment(args, args.work / "home", offline=False) | {"GOBIN": str(target)}
    output(args.go, "install", f"{pin['module']}@{pin['version']}", env=env)
    return target / "gopls"


def check_gopls(args):
    pin, found = args.plan.manifest["gopls"], executable(args, args.gopls)
    if (found.get("module"), found.get("version")) != (pin["module"], pin["version"]) or not found["sum"].startswith("h1:"):
        raise ValueError(f"--gopls is not the unmodified release {pin['version']}")


def short_speed(film):
    return max(1, math.ceil(max(arm["end"] for arm in film["arms"]) / SHORT_REPLAY_SECONDS))


def render(args, film_path, directory):
    """Draw the short video and the uncut replay in real time."""
    env = environment(args, args.work / "home", offline=False)
    renderer = args.work / "render"
    output(args.go, "build", "-trimpath", "-o", renderer, ".", env=env, cwd=RENDERER)
    speed = short_speed(json.loads(film_path.read_text()))
    videos = {"goplsd-demo.mp4": speed}
    if speed > 1:
        videos["goplsd-demo-full.mp4"] = 1
    rows = {}
    for name, value in videos.items():
        fields = output(renderer, "--film", film_path, "--ffmpeg", args.ffmpeg, "--speed", value, "--output", directory / name,
                        env=env, timeout=4 * 3600).split()
        rows[name] = {"speed": value, "frames": int(fields[1]), "seconds": float(fields[3]), "framesSHA256": fields[5]}
    return rows


def everything(args):
    directory = args.output
    directory.mkdir(parents=True)
    prepare(args)
    args.gopls = args.gopls or install_gopls(args)
    check_gopls(args)
    expect(args)
    args.output = directory / "series"
    if code := series(args):
        return code
    pairs, args.output = args.output, directory / "controls"
    if code := controls(args):
        return code
    summary, film = report.build(pairs, args.manifest, args.expected, args.output)
    dump(directory / "report.json", summary)
    dump(directory / "film.json", film)
    dump(directory / "videos.json", render(args, directory / "film.json", directory))
    files = sorted(path for path in directory.rglob("*") if path.is_file())
    (directory / "SHA256SUMS").write_text("".join(f"{digest(path)}  {path.relative_to(directory)}\n" for path in files))
    return 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=("prepare", "expect", "run", "series", "controls", "all"))
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--work", type=Path, required=True, help="directory for the repository and the shared Go caches")
    parser.add_argument("--go", type=Path, required=True, help="go executable of the pinned SDK, not a version manager's shim")
    parser.add_argument("--gopls", type=Path, help="unmodified gopls release named by the manifest")
    parser.add_argument("--goplsd", type=Path, help="goplsd build under test")
    parser.add_argument("--expected", type=Path, help="frozen answers; by default beside the manifest")
    parser.add_argument("--freeze", action="store_true", help="write the answers instead of comparing them")
    parser.add_argument("--arm", choices=ARMS)
    parser.add_argument("--output", type=Path)
    parser.add_argument("--ffmpeg", default=shutil.which("ffmpeg"), help="ffmpeg executable for the videos")
    args = parser.parse_args(argv)
    required = {"prepare": (), "expect": ("gopls",), "run": ("gopls", "goplsd", "arm", "output"), "series": ("gopls", "goplsd", "output"),
                "controls": ("gopls", "goplsd", "output"), "all": ("goplsd", "output", "ffmpeg")}
    if missing := [name for name in required[args.command] if getattr(args, name) is None]:
        parser.error("missing " + ", ".join("--" + name for name in missing))
    for name in ("manifest", "work", "go", "gopls", "goplsd", "output"):
        if getattr(args, name):
            setattr(args, name, getattr(args, name).resolve())
    args.expected = args.expected or args.manifest.with_name(args.manifest.stem + ".expected.json")
    args.plan = workload.Plan(json.loads(args.manifest.read_text()))
    for kind in (signal.SIGTERM, signal.SIGINT):
        signal.signal(kind, STOP)
    if args.gopls:
        check_gopls(args)
    commands = {"prepare": prepare, "expect": expect, "run": run_one, "series": series, "controls": controls, "all": everything}
    with lock(args):
        return commands[args.command](args) or 0


if __name__ == "__main__":
    sys.exit(main())
