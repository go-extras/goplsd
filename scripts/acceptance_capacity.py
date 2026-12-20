"""Qualify bounded overload, cancellation, slow clients and frame limits (#255).

One owned daemon serves a responsive prepared profile, bound to its
independent oracle as campaign-replay binds it, next to small owned
fixtures that fill the configured capacity. Every fixture uses the same
module path, so its answers must stay inside its own checkout. Each
scenario has its own verdict, and the responsive profile must keep
returning the oracle's answers during and after it. A fixture that cannot
reach the state a scenario needs is BLOCKED with the reason, never PASS.
See docs/contracts.md and docs/runtime.md for the limits under test.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import random
import re
import select
import shutil
import subprocess
import tempfile
import time
from types import SimpleNamespace

import acceptance_edits as edits
import acceptance_navigation as navigation
import acceptance_restart as restart
import acceptance_runtime as runtime
import scale
import scale_indexed_mcp as indexed_scale
import scale_request_path
import shared_index_oracle as oracle


SCENARIOS = ("admission-default", "admission-raised", "pending-per-client", "cancel-early", "cancel-held",
             "disconnect-initializing", "hybrid-keeper", "slow-client",
             "malformed-frame", "oversized-frame", "cold-start-retry", "multi-project-search")
DEFAULT_CONTEXTS = 8
# Documented in docs/runtime.md: a slow socket writer has five seconds to accept a result.
SLOW_WRITER_SECONDS = 5
MAX_FRAME = 1 << 20
FIXTURE_MODULE = "example.test/fixture"
FIXTURE_SOURCE = """package fixture

// F is the declaration every fixture query resolves to.
func F() int { return 1 }

var value = F()
"""
DEFINITION = (3, 5)
# In-flight levels below the per-client budget; every request must succeed.
LEVELS = (1, 8)
MIX_SEED = 255
# Enough references that a few pipelined results exceed every transport buffer.
REFERENCES = 4000
CODES = re.compile(r"\b(overloaded|resource_exhausted|timeout|cancelled|not_ready|backend_failure|unavailable_root)\b")
PARSE_ERROR = -32700
# docs/runtime.md: the initialization deadline is fixed at two minutes.
INITIALIZATION_SECONDS = 120
# A short request deadline that must not cut the initialization deadline.
SEPARATE_REQUEST_SECONDS = 10
# docs/runtime.md: the default request budget bounds every responsive probe.
RESPONSIVE_SECONDS = 30
# The time a retry has, after the barrier is released, to reach a correct answer.
RETRY_BUDGET_SECONDS = 120
# Only the package graph load asks go list for ForTest; export and embed probes do not.
GRAPH_LOAD = "-json=Name,ImportPath,ForTest,"
WRAPPER = """#!/bin/sh
GOROOT='{root}'; export GOROOT
if [ "$1" = list ]; then
  printf '%s\\n' "$*" >> '{log}'
  case " $* " in
  *" {hold} "*) while [ ! -e '{gate}' ]; do sleep 0.05; done ;;
  esac
fi
exec '{go}' "$@"
"""


class Blocked(restart.Blocked):
    """The fixture or host cannot reach the state a scenario needs."""


def refusal_code(text):
    """Return the typed failure a refused frontend printed, if any."""
    match = CODES.search(text)
    return match.group(1) if match else None


def classify(message):
    """Reduce one JSON-RPC reply to its kind, typed code and payload."""
    if "error" in message:
        error = message["error"]
        data = error.get("data")
        code = data.get("code") if isinstance(data, dict) else None
        return "error", code or error.get("code"), None
    result = message.get("result") or {}
    if result.get("isError"):
        return "error", (result.get("_meta") or {}).get(indexed_scale.ERROR_META, {}).get("code", "unknown"), None
    return "ok", None, result


def location_path(location):
    return Path(oracle.location_path(location))


def definition_outcome(result, root):
    """Check a fixture definition answer and return its context identity."""
    kind, code, _ = classify({"result": result})
    if kind != "ok":
        return {"correct": False, "reason": f"the fixture query failed: {code}", "contextId": None}
    locations = result["structuredContent"]["results"][0]["locations"]
    identity = (result.get("_meta") or {}).get(indexed_scale.CONTEXT_META, {}).get("identity") or {}
    if len(locations) != 1:
        return {"correct": False, "reason": f"{len(locations)} definitions", "contextId": identity.get("contextId")}
    location = locations[0]
    start = (location.get("targetSelectionRange") or location["range"])["start"]
    path = location_path(location).resolve()
    correct = path == (root / "a.go").resolve() and (start["line"], start["character"]) == DEFINITION
    return {"correct": correct, "contextId": identity.get("contextId"),
            "reason": None if correct else "the definition is outside this fixture or at another position"}


def references_outcome(result, root):
    """A references answer must list every reference, all inside this fixture."""
    locations = result["structuredContent"]["results"][0]["locations"]
    inside = all(location_path(location).resolve().is_relative_to(root.resolve()) for location in locations)
    # REFERENCES blank variables plus the use in a.go.
    return inside and len(locations) == REFERENCES + 1


def mix_failure(level, kinds, replies, root):
    """Return why a seeded in-flight cohort below the budget failed, or None."""
    for (number, kind) in kinds:
        if number not in replies:
            return f"a {kind} request at {level} in flight got no reply"
        reply_kind, code, result = classify(replies[number])
        if reply_kind != "ok":
            return f"a {kind} request at {level} in flight failed with {code}"
        correct = (definition_outcome(result, root)["correct"] if kind == "definition"
                   else references_outcome(result, root))
        if not correct:
            return f"a {kind} answer at {level} in flight was wrong"
    return None


def pending_verdict(outcomes):
    """Judge one client's pipelined cohort past the per-client pending limit."""
    if any(kind == "ok" and not correct for kind, _, correct in outcomes):
        return "FAIL", "a pipelined reply was wrong"
    refused = [code for kind, code, _ in outcomes if kind == "error"]
    if any(code != "overloaded" for code in refused):
        return "FAIL", f"a pipelined request failed with {sorted({str(code) for code in refused} - {'overloaded'})}, not overloaded"
    if not refused:
        return "BLOCKED", "the daemon answered faster than the client could fill its pending budget"
    return "PASS", None


def cancel_verdict(attempts):
    """Judge reads cancelled as soon as they are sent.

    The cancellation may arrive before admission, so this does not prove that
    queued or active work is released; cancel_held_verdict does.
    """
    for attempt in attempts:
        if attempt["outcome"] == "error":
            return "FAIL", f"a cancelled read returned {attempt['code']}; MCP suppresses a cancelled response"
        if attempt["outcome"] == "ok" and not attempt["correct"]:
            return "FAIL", "a read delivered before its cancellation was wrong"
    if not any(attempt["outcome"] == "suppressed" for attempt in attempts):
        return "BLOCKED", "every read was delivered before its cancellation arrived"
    return "PASS", None


def cancel_held_verdict(load, early, closed, released, late, follow_correct):
    """Judge reads cancelled while their rebuild was held.

    load is the manager load while held, early the replies that arrived before
    the build was released, late the replies to the cancelled reads after it.
    """
    if load["pending"] + load["active"] == 0:
        return "BLOCKED", "the held reads were never admitted to the manager"
    if closed:
        return "FAIL", "the session closed after the cancellations"
    if early:
        codes = sorted(str(classify(reply)[1] or "ok") for reply in early.values())
        return "FAIL", f"a cancelled held read got a reply ({codes}); MCP suppresses a cancelled response"
    if not released:
        return "FAIL", "cancelled reads stayed pending or held a delivery pin while their build was held"
    if late:
        return "FAIL", "a cancelled read was answered after its build resumed"
    if not follow_correct:
        return "FAIL", "the read after the cancellations did not return the correct definition"
    return "PASS", None


def disconnect_verdict(holding, left, load, code, correct, graph_loads):
    """Judge a client that disconnects while its first build is held.

    An attach that waits for its first build holds a pending admission, not
    a lease: the manager adds the client to the context once the build is
    ready. holding has the context's status row and the manager load while
    the build was held; left says whether, before the release, that
    admission was released and no client held the context.
    """
    if not holding or holding.get("context") is None:
        return "BLOCKED", "the held attach never created its context"
    if holding["load"]["pending"] < 1:
        return "BLOCKED", "the held attach was never admitted to the manager"
    if not left:
        return "FAIL", "the disconnected client's attach stayed pending or attached while its build was held"
    if load["pending"] or load["deliveries"]:
        return "FAIL", f"the disconnect left work behind: {load}"
    if code is not None:
        return "FAIL", f"the attach after the disconnect returned {code}"
    if not correct:
        return "FAIL", "the attach after the disconnect did not return the correct definition"
    if graph_loads > 1:
        return "FAIL", f"{graph_loads} package graph loads started after the release"
    return "PASS", None


def keeper_verdict(held, timed, waited, timed_released, load, early, cancel_released, late, follow):
    """Judge a hybrid native request while its keeper's package load is held.

    timed is the classified reply to an uncancelled held request, waited its
    seconds; early and late hold replies to the cancelled one before the
    release and up to the reply that follows it; follow is the classified
    reply after the release.
    """
    if not held:
        return "BLOCKED", "the native keeper's package load was never held"
    if timed is None:
        return "FAIL", "a held native request got no reply within three request budgets"
    if timed[0] == "ok":
        return "FAIL", "a native request was answered while its keeper's load was held"
    if timed[1] != "timeout":
        return "FAIL", f"a held native request returned {timed[1]}, not timeout"
    if waited > SEPARATE_REQUEST_SECONDS + 5:
        return "FAIL", (f"a held native request failed after {waited:.0f} s; one {SEPARATE_REQUEST_SECONDS} s "
                        "deadline must cover keeper acquisition")
    if not timed_released:
        return "FAIL", "the timed-out native request stayed pending or pinned"
    if load["pending"] + load["active"] == 0:
        return "BLOCKED", "the cancelled native request was never admitted to the manager"
    if early:
        return "FAIL", "a cancelled native request got a reply; MCP suppresses a cancelled response"
    if not cancel_released:
        return "FAIL", "the cancelled native request stayed pending or pinned while its keeper's load was held"
    if late:
        return "FAIL", "a cancelled native request was answered after its keeper's load was released"
    if follow is None or follow[0] != "ok":
        return "FAIL", f"the native tool failed after the load was released: {follow and follow[1]}"
    return "PASS", None


def slow_verdict(probes, released, delivered, sent, closed, undecodable=None):
    """Judge a client that stops reading while a responsive client keeps working.

    undecodable is the decode error that ended the stalled client's stream.
    Newline-delimited JSON cannot resynchronize after a cut frame, so a
    result that misses the slow-writer deadline must end the connection
    rather than run into the next frame.
    """
    if not probes or not all(probes):
        return "FAIL", "the responsive profile did not answer correctly while a client stopped reading"
    if undecodable is not None:
        return "FAIL", f"the stalled client's stream carried a frame that is not JSON: {undecodable}"
    if not released:
        return "FAIL", "the stalled client's requests stayed pending"
    if delivered >= sent and not closed:
        return "BLOCKED", "every stalled result fit in transport buffers"
    return "PASS", None


def cold_start_verdict(first, retries, alive, held, graph_loads):
    """Judge a held first build: a bounded retryable timeout, then a shared same-daemon retry."""
    if not held:
        return "BLOCKED", "the barrier never held a package load during the first attach"
    if first["code"] is None:
        return "FAIL", "the first attach became ready while its package load was still held"
    if first["code"] != "timeout":
        return "FAIL", f"the held first attach returned {first['code']}, not timeout"
    if first["waitedSeconds"] < INITIALIZATION_SECONDS - 5:
        return "FAIL", (f"initialization failed after {first['waitedSeconds']:.0f} s; the {SEPARATE_REQUEST_SECONDS} s "
                        f"request deadline cut the {INITIALIZATION_SECONDS} s initialization deadline")
    if first["waitedSeconds"] > INITIALIZATION_SECONDS + 60:
        return "FAIL", f"the held initialization was not bounded: it failed after {first['waitedSeconds']:.0f} s"
    if not alive:
        return "FAIL", "the daemon exited after the initialization timeout"
    for retry in retries:
        if retry["code"] is not None or not retry["correct"]:
            return "FAIL", f"the {retry['name']} retry did not reach a correct answer: {retry['code'] or retry.get('reason')}"
        if retry["elapsedSeconds"] > RETRY_BUDGET_SECONDS:
            return "FAIL", f"the {retry['name']} retry took {retry['elapsedSeconds']:.0f} s, past its {RETRY_BUDGET_SECONDS} s budget"
    if graph_loads > 1:
        return "FAIL", f"{graph_loads} package graph loads started after the release; retries multiplied backend work"
    return "PASS", None


def search_verdict(report, expected, strict):
    """Judge one explicit multi-project search against its selection.

    expected maps each selected context ID to the (projectId, root, state) it
    must report, in order. strict is the classified reply of a strict indexed
    batch that mixes a valid and an invalid query.
    """
    contexts = report.get("contexts") or []
    if [entry.get("contextId") for entry in contexts] != list(expected):
        return "FAIL", "the search did not report the selected contexts in the supplied order"
    for entry in contexts:
        project, root, state = expected[entry["contextId"]]
        if entry.get("projectId") != project or Path(entry.get("root", "")).resolve() != root.resolve():
            return "FAIL", "a search entry reported another project or checkout"
        if state == "completed":
            provenance = entry.get("provenance") or {}
            if entry.get("state") != "completed" or not entry.get("nativeResult"):
                return "FAIL", f"a fixture search entry was {entry.get('state')}: {(entry.get('failure') or {}).get('code')}"
            if not all(isinstance(provenance.get(key), str) and provenance[key]
                       for key in ("backendEpoch", "generation", "sequence", "revision")):
                return "FAIL", "a completed search entry lacks its observed provenance"
            if entry.get("failure"):
                return "FAIL", "a completed search entry also carries a failure"
        elif entry.get("state") == "completed" or not (entry.get("failure") or {}).get("code"):
            return "FAIL", "the removed checkout was not reported as an unsuccessful entry with a failure code"
    if report.get("complete") is not False:
        return "FAIL", "a search with an unsuccessful entry did not declare itself incomplete"
    if strict[0] != "error":
        return "FAIL", "a strict indexed batch with an invalid query returned results instead of failing as a whole"
    return "PASS", None


def malformed_verdict(reply, continued):
    if reply is None:
        return "FAIL", "malformed JSON closed the session or got no reply instead of a JSON-RPC parse error"
    if (reply.get("error") or {}).get("code") != PARSE_ERROR:
        return "FAIL", f"malformed JSON returned {reply.get('error') or 'a result'}, not a parse error"
    if not continued:
        return "FAIL", "the session did not continue after the parse error"
    return "PASS", None


def oversized_verdict(reply, served):
    if reply is not None and classify(reply)[0] == "ok":
        return "FAIL", "a frame above the 1 MiB limit was served"
    if not served:
        return "FAIL", "the daemon stopped serving other clients after an oversized frame"
    return "PASS", None


def make_fixture(root, env, references=0):
    """Create one owned Git module; every fixture shares FIXTURE_MODULE."""
    root.mkdir(parents=True)
    (root / "go.mod").write_text(f"module {FIXTURE_MODULE}\n\ngo 1.21\n")
    (root / "a.go").write_text(FIXTURE_SOURCE)
    if references:
        (root / "refs.go").write_text("package fixture\n\n" + "var _ = F()\n" * references)
    git = dict(env, GIT_AUTHOR_NAME="fixture", GIT_AUTHOR_EMAIL="fixture@example.test",
               GIT_COMMITTER_NAME="fixture", GIT_COMMITTER_EMAIL="fixture@example.test")
    for command in (["init", "-q"], ["add", "-A"], ["commit", "-q", "-m", "fixture"]):
        subprocess.run(["git", "-C", str(root), *command], env=git, capture_output=True, timeout=60, check=True)
    return root.resolve()


def fixture_env(env):
    # The project registry accepts only -mod=readonly or -mod=vendor.
    return dict(env, GOWORK="off", GOFLAGS="-mod=readonly", CGO_ENABLED="0")


def project_config(path, root, env, spec=None, go=None):
    spec = spec or {"indexTests": False, "tags": [], "directoryFilters": []}
    profile = {"goos": env["GOOS"], "goarch": env["GOARCH"], "cgo": env["CGO_ENABLED"], "gowork": env["GOWORK"],
               "indexTests": spec["indexTests"], "tags": spec["tags"], "buildFlags": [env["GOFLAGS"]],
               "env": spec.get("compilerEnvironment", {})}
    if go is not None:
        profile["go"] = str(go)
    scale.dump(path, {"root": str(root), "discovery": "git", "directoryFilters": spec.get("directoryFilters", []),
                      "profiles": {"default": profile}})
    return path


class Barrier:
    """An owned GOROOT whose go command holds every dependency load until released.

    The daemon re-resolves go from the GOROOT it reports, so the wrapper sets
    GOROOT to a tree of links to the real SDK. Every go list call is logged.
    """

    def __init__(self, directory, go, env, hold="-deps"):
        """hold is the go list argument that marks a held load: -deps for the shared
        index, -deps=true for the package loader a native gopls keeper uses."""
        self.hold = hold
        real = Path(subprocess.run([go, "env", "GOROOT"], env=dict(env, GOFLAGS=""), capture_output=True, text=True,
                                   timeout=60, check=True).stdout.strip()).resolve()
        root = directory.resolve() / "goroot"
        (root / "bin").mkdir(parents=True)
        for entry in real.iterdir():
            if entry.name != "bin":
                (root / entry.name).symlink_to(entry)
        for entry in (real / "bin").iterdir():
            if entry.name != "go":
                (root / "bin" / entry.name).symlink_to(entry)
        self.log, self.gate, self.mark = root.parent / "invocations.log", root.parent / "release", None
        names = {"root": root, "log": self.log, "gate": self.gate, "go": real / "bin" / "go", "hold": hold}
        if any("'" in str(value) for value in names.values()):
            raise Blocked("an owned barrier path contains a quote")
        self.go = root / "bin" / "go"
        self.go.write_text(WRAPPER.format(**names))
        self.go.chmod(0o755)

    def lines(self):
        return self.log.read_text().splitlines() if self.log.exists() else []

    def held(self, since=0):
        return sum(1 for line in self.lines()[since:] if f" {self.hold} " in f" {line} ")

    def release(self):
        self.mark = len(self.lines())
        self.gate.touch()

    def close(self):
        """Hold later dependency loads again; return the log position they start after."""
        self.gate.unlink(missing_ok=True)
        self.mark = len(self.lines())
        return self.mark

    def graph_loads_after_release(self):
        return sum(1 for line in self.lines()[self.mark:] if GRAPH_LOAD in line)


@contextmanager
def daemon(args, directory, env, contexts, trace, inventory_bytes=None, request_timeout=None):
    """Run one owned service with an explicit context limit."""
    command = scale_request_path.serve_command(args, directory, inventory_bytes=inventory_bytes)
    command.extend(("--max-contexts", str(contexts)))
    if request_timeout is not None:
        command.extend(("--request-timeout", f"{request_timeout}s"))
    with tempfile.TemporaryFile() as log:
        proc = subprocess.Popen(command, env=env, cwd=directory, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=log, start_new_session=True)
        try:
            scale.wait_for_socket(directory / "broker.sock", proc, args.timeout)
            with trace.own(proc.pid, "broker"):
                yield proc
        finally:
            if proc.poll() is None:
                try:
                    scale_request_path.control(args, directory, env, "shutdown")
                except scale.MEASUREMENT_ERRORS:
                    scale.stop_process(proc)
            try:
                proc.wait(timeout=30)
            except subprocess.TimeoutExpired:
                scale.stop_process(proc, force=True)
                proc.wait(timeout=5)


class Client:
    """One indexed MCP frontend. A refused attach exits before the MCP handshake."""

    def __init__(self, args, directory, env, root, multi=False, hybrid=False):
        self.root = root
        self.log = tempfile.TemporaryFile()
        if multi:
            selection = ["--multi"]
        elif hybrid:
            selection = ["--root", root, "--hybrid", "--profile", "default"]
        else:
            selection = ["--root", root, "--indexed"]
        self.proc = subprocess.Popen([args.broker, "mcp", *selection, "--runtime-dir", directory],
                                     env=env, cwd=root, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.log,
                                     start_new_session=True)
        self.peer = scale.Peer(self.proc.stdout.fileno(), self.proc.stdin.fileno(), args.timeout, lsp=False)

    def open(self):
        """Return None when admitted, or the typed refusal."""
        try:
            self.peer.initialize(self.root)
            return None
        except scale.RPCError as error:
            # The session stays open; an initialization timeout may be retried on it.
            return error.failure or f"rpc {error.code}"
        except (EOFError, OSError, TimeoutError, ValueError):
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                pass
            self.log.seek(0)
            return refusal_code(self.log.read(8192).decode(errors="replace")) or "refused"

    def close(self):
        try:
            self.proc.stdin.close()
        except OSError:
            pass
        try:
            self.proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            scale.stop_process(self.proc)
            try:
                self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                scale.stop_process(self.proc, force=True)
                self.proc.wait(timeout=5)
        self.proc.stdout.close()
        self.log.close()


def definition_request(root):
    source = (root / "a.go").read_bytes()
    offset = source.index(b"value = F()") + len(b"value = ")
    return {"name": "goplsd_index_batch", "arguments": {"queries": [
        {"operation": "definition", "uri": (root / "a.go").as_uri(), "byteOffset": offset}]}}


def references_request(root):
    source = (root / "a.go").read_bytes()
    offset = source.index(b"func F()") + len(b"func ")
    return {"name": "goplsd_index_batch", "arguments": {"queries": [
        {"operation": "references", "uri": (root / "a.go").as_uri(), "byteOffset": offset, "includeDeclaration": False}]}}


def oversized_frame(request):
    """Encode a valid request above the frame limit, padded with JSON whitespace.

    Without a limit it would be served, so an invalid-argument reply cannot
    pass for enforcement.
    """
    body = json.dumps({"jsonrpc": "2.0", "id": "oversized", "method": "tools/call", "params": request})
    return (body[:-1] + " " * (MAX_FRAME + 4096) + body[-1]).encode() + b"\n"


def raw_send(peer, data):
    view = memoryview(data)
    deadline = time.monotonic() + peer.timeout
    while view:
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([], [peer.writer], [], remaining)[1]:
            raise TimeoutError("protocol send deadline")
        view = view[os.write(peer.writer, view[:65536]):]


def send_request(peer, method, params):
    peer.number += 1
    peer.send(id=peer.number, method=method, params=params)
    return peer.number


def read_replies(peer, ids, seconds, watched=()):
    """Collect replies to ids until all arrive, seconds pass, or the stream ends.

    Replies to watched ids are kept too, but are not waited for. Returns the
    replies, whether the stream closed, and the decode error that ended it,
    if a frame was not JSON; nothing after such a frame can be framed.
    """
    replies, deadline = {}, time.monotonic() + seconds
    while set(ids) - set(replies):
        try:
            message = peer.receive(deadline)
        except TimeoutError:
            break
        except EOFError:
            return replies, True, None
        except json.JSONDecodeError as error:
            return replies, False, error
        if (message.get("id") in ids or message.get("id") in watched) and "method" not in message:
            replies[message["id"]] = message
        else:
            peer.observe(message)
    return replies, False, None


def await_replies(peer, ids, seconds, watched=()):
    """Return read_replies' replies and closed flag; a frame that is not JSON raises."""
    replies, closed, undecodable = read_replies(peer, ids, seconds, watched)
    if undecodable is not None:
        raise undecodable
    return replies, closed


def manager_load(args, directory, env):
    manager = scale_request_path.control(args, directory, env, "status")["manager"]
    return {key: manager[key] for key in ("pending", "active", "deliveries")}


def await_released(args, directory, env, seconds):
    """Wait until no request is pending and no result holds a delivery pin."""
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        load = manager_load(args, directory, env)
        if load["pending"] == 0 and load["deliveries"] == 0:
            return True
        time.sleep(.1)
    return False


class Scenarios:
    def __init__(self, args, bound, work):
        self.args, self.bound, self.work = args, bound, work
        self.env = bound.env
        self.fixture_env = fixture_env(bound.env)
        self.root = bound.tree[0]
        self.count = self.configs = 0

    def fixture(self, references=0):
        self.count += 1
        return make_fixture(self.work / "fixtures" / f"f{self.count}", self.fixture_env, references)

    def register(self, directory, root, responsive=False, go=None):
        self.configs += 1
        config = directory / f"project-{self.configs}.json"
        if responsive:
            project_config(config, root, self.env, self.bound.spec)
        else:
            project_config(config, root, self.fixture_env, go=go)
        return scale_request_path.control(self.args, directory, self.env, "project", "add", "--config", config)["id"]

    def client(self, stack, directory, root, responsive=False, multi=False, hybrid=False):
        client = Client(self.args, directory, self.env if responsive else self.fixture_env, root, multi, hybrid)
        stack.callback(client.close)
        return client

    def probe(self, client, trace, directory, phase):
        """Answer the responsive profile's frozen probes; return the wall time in milliseconds.

        Unrelated admitted work must finish within one request budget and
        without the transient retries read_index would otherwise hide.
        """
        started = time.monotonic_ns()
        try:
            if not hasattr(client, "maximum"):
                client.maximum = edits.batch_limit(client.peer, self.bound.spec, trace)
            record = edits.read_index(self.args, client.peer, trace, self.bound.tree, directory, self.bound.spec,
                                      self.bound.expected["queries"], self.bound.expected, self.args.main_modules,
                                      client.maximum)
        except navigation.CandidateFailure as error:
            raise navigation.CandidateFailure(f"the responsive profile failed {phase}: {error}") from error
        except (EOFError, OSError, TimeoutError, ValueError) as error:
            raise navigation.CandidateFailure(
                f"the responsive profile failed {phase}: {scale.failure_reason(error)}") from error
        elapsed = (time.monotonic_ns() - started) / 1e6
        if record["retries"]:
            raise navigation.CandidateFailure(f"the responsive profile needed retries {phase}: {record['retries']}")
        if elapsed > RESPONSIVE_SECONDS * 1000:
            raise navigation.CandidateFailure(f"the responsive profile took {elapsed / 1000:.1f} s {phase}, "
                                              f"past the {RESPONSIVE_SECONDS} s request budget")
        return elapsed

    @contextmanager
    def service(self, contexts=DEFAULT_CONTEXTS, request_timeout=None):
        """Yield an owned daemon with the responsive profile attached and answering."""
        with restart.owned_runtime() as directory, runtime.Trace() as trace, \
                daemon(self.args, directory, self.env, contexts, trace, self.bound.spec.get("maxInventoryBytes"),
                       request_timeout) as proc, \
                navigation.engine_lifetime(self.args, proc, directory, self.env, self.name), ExitStack() as stack:
            self.register(directory, self.root, responsive=True)
            responsive = self.client(stack, directory, self.root, responsive=True)
            if (code := responsive.open()) is not None:
                raise navigation.CandidateFailure(f"the responsive profile was refused at start: {code}")
            baseline = self.probe(responsive, trace, directory, "at start")
            yield SimpleNamespace(directory=directory, trace=trace, stack=stack, responsive=responsive,
                                  baselineMs=baseline, daemon=proc)

    def admission(self, contexts):
        """Lease every context, require overload for the next attach, then admit it after one release."""
        with self.service(contexts) as run:
            roots = [self.fixture() for _ in range(contexts)]
            for root in roots:
                self.register(run.directory, root)
            pinned, identities = [], {}
            for root in roots[:-1]:
                client = self.client(run.stack, run.directory, root)
                if (code := client.open()) is not None:
                    return {"status": "FAIL", "reason": f"an attach below the context limit was refused: {code}"}
                outcome = definition_outcome(client.peer.call("tools/call", definition_request(root)), root)
                if not outcome["correct"]:
                    return {"status": "FAIL", "reason": outcome["reason"]}
                pinned.append(client)
                identities[root] = outcome["contextId"]
            status = scale_request_path.control(self.args, run.directory, self.env, "status")["manager"]
            resident = len(status.get("contexts") or [])
            listed = scale_request_path.control(self.args, run.directory, self.env, "project", "list")
            registered = len(listed if isinstance(listed, list) else listed.get("projects") or [])
            extra = Client(self.args, run.directory, self.fixture_env, roots[-1])
            refused = extra.open()
            extra.close()
            duringMs = self.probe(run.responsive, run.trace, run.directory, "under overload")
            if resident > contexts:
                return {"status": "FAIL", "reason": f"{resident} contexts were resident under a limit of {contexts}"}
            if refused is None:
                return {"status": "FAIL", "reason": "an attach past the context limit was admitted while every context was leased"}
            if refused != "overloaded":
                return {"status": "FAIL", "reason": f"an attach past the context limit returned {refused}, not overloaded"}
            released = time.monotonic()
            pinned.pop(0).close()
            admitted = None
            deadline = released + self.args.timeout
            while admitted is None and time.monotonic() < deadline:
                # docs/contracts.md: overload returns 250 ms retry guidance.
                time.sleep(.25)
                candidate = self.client(run.stack, run.directory, roots[-1])
                if candidate.open() is None:
                    admitted = candidate
            if admitted is None:
                return {"status": "FAIL", "reason": "admission did not resume after one context was released"}
            resumedMs = (time.monotonic() - released) * 1000
            outcome = definition_outcome(admitted.peer.call("tools/call", definition_request(roots[-1])), roots[-1])
            identities[roots[-1]] = outcome["contextId"]
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            if not outcome["correct"]:
                return {"status": "FAIL", "reason": outcome["reason"]}
            if len(set(identities.values())) != len(identities) or None in identities.values():
                return {"status": "FAIL", "reason": "fixtures with the same module path shared a context identity"}
            return {"status": "PASS", "reason": None, "contexts": contexts, "registered": registered, "resident": resident,
                    "refusal": refused, "admissionResumedMs": resumedMs,
                    "responsiveMs": {"baseline": run.baselineMs, "overloaded": duringMs, "recovered": afterMs},
                    "runtime": run.trace.record()}

    def pending_per_client(self):
        """One client pipelines past its pending budget; the excess is refused as overload."""
        with self.service() as run:
            root = self.fixture(REFERENCES)
            self.register(run.directory, root)
            client = self.client(run.stack, run.directory, root)
            if (code := client.open()) is not None:
                raise Blocked(f"the fixture client was refused: {code}")
            rng, levels = random.Random(MIX_SEED), {}
            for level in LEVELS:
                started = time.monotonic()
                kinds = []
                for _ in range(level):
                    kind = rng.choice(("definition", "references"))
                    request = definition_request(root) if kind == "definition" else references_request(root)
                    kinds.append((send_request(client.peer, "tools/call", request), kind))
                replies, _ = await_replies(client.peer, [number for number, _ in kinds], self.args.timeout)
                levels[level] = {"ms": (time.monotonic() - started) * 1000, "kinds": [kind for _, kind in kinds]}
                if failure := mix_failure(level, kinds, replies, root):
                    return {"status": "FAIL", "reason": failure, "levels": levels}
            ids = [send_request(client.peer, "tools/call", references_request(root)) for _ in range(32)]
            replies, _ = await_replies(client.peer, ids, self.args.timeout)
            if len(replies) != len(ids):
                return {"status": "FAIL", "reason": f"{len(ids) - len(replies)} pipelined requests got no reply"}
            outcomes = []
            for mid in ids:
                kind, code, result = classify(replies[mid])
                outcomes.append((kind, code, kind == "ok" and references_outcome(result, root)))
            released = await_released(self.args, run.directory, self.env, 10)
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            status, reason = pending_verdict(outcomes)
            if status == "PASS" and not released:
                status, reason = "FAIL", "the pipelined requests stayed pending"
            return {"status": status, "reason": reason, "levels": levels, "sent": len(ids),
                    "overloaded": sum(1 for kind, _, _ in outcomes if kind == "error"),
                    "responsiveMs": {"baseline": run.baselineMs, "recovered": afterMs}, "runtime": run.trace.record()}

    def cancel_early(self):
        """Cancel heavy reads at once; MCP suppresses a cancelled response, and the queue drains."""
        with self.service() as run:
            root = self.fixture(REFERENCES)
            self.register(run.directory, root)
            client = self.client(run.stack, run.directory, root)
            if (code := client.open()) is not None:
                raise Blocked(f"the fixture client was refused: {code}")
            attempts = []
            for _ in range(10):
                cancelled = send_request(client.peer, "tools/call", references_request(root))
                client.peer.send(method="notifications/cancelled", params={"requestId": cancelled, "reason": "acceptance"})
                sentinel = send_request(client.peer, "tools/call", definition_request(root))
                # A reply to the cancelled read may arrive before the sentinel's.
                replies, _ = await_replies(client.peer, [sentinel], self.args.timeout, watched=(cancelled,))
                if sentinel not in replies or classify(replies[sentinel])[0] != "ok":
                    return {"status": "FAIL", "reason": "the request after a cancellation did not succeed"}
                # A late reply to the cancelled request would arrive within the slow-writer budget.
                late = replies if cancelled in replies else await_replies(client.peer, [cancelled], SLOW_WRITER_SECONDS)[0]
                if cancelled not in late:
                    attempts.append({"outcome": "suppressed"})
                    continue
                kind, code, result = classify(late[cancelled])
                attempts.append({"outcome": kind, "code": code, "correct": kind == "ok" and references_outcome(result, root)})
            released = await_released(self.args, run.directory, self.env, 10)
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            status, reason = cancel_verdict(attempts)
            if status == "PASS" and not released:
                status, reason = "FAIL", "cancelled requests stayed pending"
            return {"status": status, "reason": reason, "attempts": attempts,
                    "responsiveMs": {"baseline": run.baselineMs, "recovered": afterMs}, "runtime": run.trace.record()}

    def cancel_held(self):
        """Cancel an active read and a queued one while a saved edit's rebuild is held."""
        if os.name == "nt":
            raise Blocked("the go barrier needs a POSIX shell")
        barrier = Barrier(self.work / "barrier-cancel", self.args.go, self.fixture_env)
        barrier.release()
        with self.service() as run:
            root = self.fixture()
            self.register(run.directory, root, go=barrier.go)
            client = self.client(run.stack, run.directory, root)
            if (code := client.open()) is not None:
                raise Blocked(f"the fixture client was refused: {code}")
            if not definition_outcome(client.peer.call("tools/call", definition_request(root)), root)["correct"]:
                return {"status": "FAIL", "reason": "the fixture answered incorrectly before the cancellation"}
            try:
                mark = barrier.close()
                # A new file changes the package; the next latest read needs a new graph load.
                (root / "b.go").write_text("package fixture\n\nvar extra = F()\n")
                active = send_request(client.peer, "tools/call", definition_request(root))
                deadline = time.monotonic() + 30
                while not barrier.held(mark) and time.monotonic() < deadline:
                    time.sleep(.05)
                if not barrier.held(mark):
                    raise Blocked("a saved-file edit did not hold the next read in a package load")
                queued = send_request(client.peer, "tools/call", definition_request(root))
                time.sleep(.5)
                load = manager_load(self.args, run.directory, self.env)
                heldMs = self.probe(run.responsive, run.trace, run.directory, "while a fixture read was held")
                for number in (queued, active):
                    client.peer.send(method="notifications/cancelled", params={"requestId": number, "reason": "acceptance"})
                early, closed = await_replies(client.peer, [active, queued], SLOW_WRITER_SECONDS)
                released = not closed and await_released(self.args, run.directory, self.env, 2 * SLOW_WRITER_SECONDS)
            finally:
                barrier.release()
            late, follow_correct = {}, False
            if not closed:
                follow = send_request(client.peer, "tools/call", definition_request(root))
                replies, closed = await_replies(client.peer, [follow], self.args.timeout, watched=(active, queued))
                late = {number: reply for number, reply in replies.items() if number != follow}
                if follow in replies and classify(replies[follow])[0] == "ok":
                    follow_correct = definition_outcome(replies[follow]["result"], root)["correct"]
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            status, reason = cancel_held_verdict(load, early, closed, released, late, follow_correct)
            return {"status": status, "reason": reason, "loadWhileHeld": load, "heldLoads": barrier.held(mark),
                    "responsiveMs": {"baseline": run.baselineMs, "held": heldMs, "recovered": afterMs},
                    "runtime": run.trace.record()}

    def context_row(self, directory, project):
        contexts = scale_request_path.control(self.args, directory, self.env, "status")["manager"].get("contexts") or []
        return next((row for row in contexts if row.get("projectId") == project), None)

    def disconnect_initializing(self):
        """Kill a client while its first build is held; its lease must go and a new client must succeed."""
        if os.name == "nt":
            raise Blocked("the go barrier needs a POSIX shell")
        barrier = Barrier(self.work / "barrier-disconnect", self.args.go, self.fixture_env)
        with self.service() as run:
            root = self.fixture()
            project = self.register(run.directory, root, go=barrier.go)
            leaver = self.client(run.stack, run.directory, root)
            try:
                with ThreadPoolExecutor(1) as pool:
                    attach = pool.submit(leaver.open)
                    deadline = time.monotonic() + 60
                    while not barrier.held() and not attach.done() and time.monotonic() < deadline:
                        time.sleep(.05)
                    # The waiting attach shows as a pending admission; its lease comes with a ready build.
                    holding = ({"context": self.context_row(run.directory, project),
                                "load": manager_load(self.args, run.directory, self.env)}
                               if barrier.held() else None)
                    # An abrupt disconnect: the frontend's whole process group dies.
                    scale.stop_process(leaver.proc, force=True)
                    attach.result()
                leaver.close()
                left, deadline = False, time.monotonic() + 2 * SLOW_WRITER_SECONDS
                while holding and not left and time.monotonic() < deadline:
                    row, current = self.context_row(run.directory, project), manager_load(self.args, run.directory, self.env)
                    left = (current["pending"] == 0 and current["deliveries"] == 0
                            and (row is None or row.get("clients", 0) == 0))
                    if not left:
                        time.sleep(.1)
                load = manager_load(self.args, run.directory, self.env)
            finally:
                barrier.release()
            fresh = self.client(run.stack, run.directory, root)
            code, correct = fresh.open(), False
            if code is None:
                correct = definition_outcome(fresh.peer.call("tools/call", definition_request(root)), root)["correct"]
            graph_loads = barrier.graph_loads_after_release()
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            status, reason = disconnect_verdict(holding, left, load, code, correct, graph_loads)
            context = (holding or {}).get("context")
            return {"status": status, "reason": reason, "contextWhileHeld": context and
                    {key: context.get(key) for key in ("state", "clients", "active", "recoveryAttempts")},
                    "loadWhileHeld": holding and holding["load"],
                    "loadAfterDisconnect": load, "graphLoadsAfterRelease": graph_loads,
                    "responsiveMs": {"baseline": run.baselineMs, "recovered": afterMs}, "runtime": run.trace.record()}

    def hybrid_keeper(self):
        """Hold a native keeper's package load: one deadline must bound it, and cancellation must release it."""
        if os.name == "nt":
            raise Blocked("the go barrier needs a POSIX shell")
        barrier = Barrier(self.work / "barrier-keeper", self.args.go, self.fixture_env, hold="-deps=true")
        search = {"name": "go_search", "arguments": {"query": "F"}}
        with self.service(request_timeout=SEPARATE_REQUEST_SECONDS) as run:
            root = self.fixture()
            self.register(run.directory, root, go=barrier.go)
            client = self.client(run.stack, run.directory, root, hybrid=True)
            try:
                if (code := client.open()) is not None:
                    raise Blocked(f"the hybrid client was refused: {code}")
                started = time.monotonic()
                timed_id = send_request(client.peer, "tools/call", search)
                replies, closed = await_replies(client.peer, [timed_id], 3 * SEPARATE_REQUEST_SECONDS)
                waited = time.monotonic() - started
                timed = classify(replies[timed_id])[:2] if timed_id in replies else None
                held = barrier.held()
                timed_released = not closed and await_released(self.args, run.directory, self.env, 2 * SLOW_WRITER_SECONDS)
                cancelled = send_request(client.peer, "tools/call", search)
                time.sleep(1)
                load = manager_load(self.args, run.directory, self.env)
                client.peer.send(method="notifications/cancelled", params={"requestId": cancelled, "reason": "acceptance"})
                early, closed = await_replies(client.peer, [cancelled], SLOW_WRITER_SECONDS)
                cancel_released = not closed and await_released(self.args, run.directory, self.env,
                                                                2 * SLOW_WRITER_SECONDS)
            finally:
                barrier.release()
            follow, late = None, {}
            if not closed:
                number = send_request(client.peer, "tools/call", search)
                # A reply to the cancelled request may arrive once the load is released.
                replies, _ = await_replies(client.peer, [number], self.args.timeout, watched=(cancelled,))
                follow = classify(replies[number])[:2] if number in replies else None
                late = {key: reply for key, reply in replies.items() if key != number}
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            status, reason = keeper_verdict(held, timed, waited, timed_released, load, early, cancel_released, late,
                                            follow)
            return {"status": status, "reason": reason, "heldLoads": held, "timedOut": timed, "waitedSeconds": waited,
                    "loadWhileCancelled": load, "followUp": follow,
                    "lateCancelled": [classify(reply)[:2] for reply in late.values()],
                    "limits": {"requestSeconds": SEPARATE_REQUEST_SECONDS},
                    "responsiveMs": {"baseline": run.baselineMs, "recovered": afterMs}, "runtime": run.trace.record()}

    def slow_client(self):
        """A client stops reading large results; others keep working and its requests are released."""
        with self.service() as run:
            root = self.fixture(REFERENCES)
            self.register(run.directory, root)
            staller = self.client(run.stack, run.directory, root)
            if (code := staller.open()) is not None:
                raise Blocked(f"the fixture client was refused: {code}")
            sent = 8
            ids = [send_request(staller.peer, "tools/call", references_request(root)) for _ in range(sent)]
            probes, probe_failures, deadline = [], [], time.monotonic() + 3 * SLOW_WRITER_SECONDS
            while time.monotonic() < deadline:
                try:
                    probes.append(self.probe(run.responsive, run.trace, run.directory, "while a client stopped reading"))
                except navigation.CandidateFailure as error:
                    probes.append(None)
                    probe_failures.append(str(error))
            released = await_released(self.args, run.directory, self.env, 2 * SLOW_WRITER_SECONDS)
            replies, closed, undecodable = read_replies(staller.peer, ids, 2 * SLOW_WRITER_SECONDS)
            delivered = sum(1 for message in replies.values() if classify(message)[0] == "ok")
            status, reason = slow_verdict(probes, released, delivered, sent, closed, undecodable)
            return {"status": status, "reason": reason, "sent": sent, "delivered": delivered, "closed": closed,
                    "undecodableFrame": undecodable and {"error": undecodable.msg, "position": undecodable.pos,
                                                         "frameBytes": len(undecodable.doc)},
                    "responsiveProbesMs": probes, "probeFailures": probe_failures[:3], "runtime": run.trace.record()}

    def malformed_frame(self):
        with self.service() as run:
            root = self.fixture()
            self.register(run.directory, root)
            client = self.client(run.stack, run.directory, root)
            if (code := client.open()) is not None:
                raise Blocked(f"the fixture client was refused: {code}")
            raw_send(client.peer, b'{"jsonrpc":"2.0","id":"malformed","method":\n')
            reply = None
            try:
                deadline = time.monotonic() + SLOW_WRITER_SECONDS
                while reply is None:
                    message = client.peer.receive(deadline)
                    if "method" not in message:
                        reply = message
            except (EOFError, TimeoutError):
                reply = None
            continued = False
            if reply is not None:
                try:
                    continued = definition_outcome(client.peer.call("tools/call", definition_request(root)), root)["correct"]
                except (EOFError, OSError, TimeoutError, ValueError):
                    continued = False
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            status, reason = malformed_verdict(reply, continued)
            return {"status": status, "reason": reason, "reply": reply, "responsiveMs": {"recovered": afterMs}}

    def oversized_frame(self):
        with self.service() as run:
            root = self.fixture()
            self.register(run.directory, root)
            client = self.client(run.stack, run.directory, root)
            if (code := client.open()) is not None:
                raise Blocked(f"the fixture client was refused: {code}")
            frame = oversized_frame(definition_request(root))
            reply = None
            try:
                raw_send(client.peer, frame)
                reply = await_replies(client.peer, ["oversized"], SLOW_WRITER_SECONDS)[0].get("oversized")
            except (EOFError, OSError, TimeoutError):
                reply = None
            fresh = self.client(run.stack, run.directory, root)
            served = fresh.open() is None and definition_outcome(
                fresh.peer.call("tools/call", definition_request(root)), root)["correct"]
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            status, reason = oversized_verdict(reply, served)
            return {"status": status, "reason": reason, "frameBytes": len(frame),
                    "reply": classify(reply)[:2] if reply else None, "responsiveMs": {"recovered": afterMs}}


    def answered(self, client, root, code, started):
        """Query a retried client once and return its outcome row."""
        row = {"code": code, "correct": False}
        if code is None:
            outcome = definition_outcome(client.peer.call("tools/call", definition_request(root)), root)
            row.update(correct=outcome["correct"], reason=outcome["reason"], contextId=outcome["contextId"])
        row["elapsedSeconds"] = time.monotonic() - started
        return row

    def retry_fresh(self, run, root, started):
        """docs/runtime.md: retry an indexed initialization timeout through a new frontend."""
        client = self.client(run.stack, run.directory, root)
        return self.answered(client, root, client.open(), started)

    def multi_project_search(self):
        """Search two same-module fixtures and one removed checkout; partial results must be explicit."""
        with self.service() as run:
            roots = [self.fixture() for _ in range(3)]
            projects = [self.register(run.directory, root) for root in roots]
            searcher = self.client(run.stack, run.directory, roots[0], multi=True)
            if (code := searcher.open()) is not None:
                raise Blocked(f"the multi-project client was refused: {code}")
            listed = json.loads(searcher.peer.call("tools/call", {"name": "goplsd_contexts", "arguments": {}})
                                ["content"][0]["text"])
            choices = {}
            for choice in listed:
                for project, root in zip(projects, roots):
                    if choice.get("projectId") == project and Path(choice.get("root", "")).resolve() == root:
                        choices[root] = choice
            if len(choices) != len(roots) or len({choice["contextId"] for choice in choices.values()}) != len(roots):
                return {"status": "FAIL", "reason": "the context list did not keep one distinct entry per fixture",
                        "choices": listed}
            # The third checkout disappears after registration; its entry must fail explicitly.
            shutil.rmtree(roots[2])
            expected = {choices[root]["contextId"]: (project, root, "completed" if root != roots[2] else "failed")
                        for project, root in zip(projects, roots)}
            reply = searcher.peer.call("tools/call", {"name": "goplsd_search", "arguments": {
                "operation": "workspace_symbols", "contextIds": list(expected), "query": "F"}})
            report = reply.get("structuredContent") or {}
            indexed = self.client(run.stack, run.directory, roots[0])
            if (code := indexed.open()) is not None:
                raise Blocked(f"the indexed fixture client was refused: {code}")
            mixed = definition_request(roots[0])
            mixed["arguments"]["queries"].append(dict(mixed["arguments"]["queries"][0], byteOffset=1 << 30))
            number = send_request(indexed.peer, "tools/call", mixed)
            strict = await_replies(indexed.peer, [number], self.args.timeout)[0].get(number)
            strict_kind = classify(strict) if strict else ("missing", None, None)
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            status, reason = search_verdict(report, expected, strict_kind)
            return {"status": status, "reason": reason, "complete": report.get("complete"),
                    "states": [entry.get("state") for entry in report.get("contexts") or []],
                    "failures": [(entry.get("failure") or {}).get("code") for entry in report.get("contexts") or []],
                    "strictBatch": strict_kind[:2], "responsiveMs": {"baseline": run.baselineMs, "recovered": afterMs},
                    "runtime": run.trace.record()}

    def cold_start_retry(self):
        """Hold the first build past the initialization deadline, release it, then retry on the same daemon."""
        if os.name == "nt":
            raise Blocked("the go barrier needs a POSIX shell")
        barrier = Barrier(self.work / "barrier", self.args.go, self.fixture_env)
        with self.service(request_timeout=SEPARATE_REQUEST_SECONDS) as run:
            root = self.fixture()
            self.register(run.directory, root, go=barrier.go)
            first = self.client(run.stack, run.directory, root)
            started = time.monotonic()
            try:
                with ThreadPoolExecutor(1) as pool:
                    attach = pool.submit(first.open)
                    while not barrier.held() and not attach.done():
                        time.sleep(.1)
                    # The responsive profile must keep answering while another initialization is held.
                    heldMs = (self.probe(run.responsive, run.trace, run.directory, "during a held initialization")
                              if barrier.held() else None)
                    code = attach.result()
                waited = time.monotonic() - started
                held, alive = barrier.held(), run.daemon.poll() is None
            finally:
                # An unreleased wrapper would wait forever once its gate directory is removed.
                barrier.release()
            released = time.monotonic()
            retries = []
            if code == "timeout" and alive:
                with ThreadPoolExecutor(2) as pool:
                    jobs = {name: pool.submit(self.retry_fresh, run, root, released) for name in ("fresh-1", "fresh-2")}
                    retries = [dict(job.result(), name=name) for name, job in jobs.items()]
            graph_loads = barrier.graph_loads_after_release()
            afterMs = self.probe(run.responsive, run.trace, run.directory, "after the phase")
            first_row = {"code": code, "waitedSeconds": waited}
            status, reason = cold_start_verdict(first_row, retries, alive, held, graph_loads)
            if status == "PASS" and len({retry["contextId"] for retry in retries}) != 1:
                status, reason = "FAIL", "retries of one project reached different contexts"
            return {"status": status, "reason": reason, "timing": "injected", "first": first_row, "retries": retries,
                    "heldLoads": held, "graphLoadsAfterRelease": graph_loads, "goListCalls": len(barrier.lines()),
                    "limits": {"initializationSeconds": INITIALIZATION_SECONDS, "requestSeconds": SEPARATE_REQUEST_SECONDS,
                               "retryBudgetSeconds": RETRY_BUDGET_SECONDS},
                    "responsiveMs": {"baseline": run.baselineMs, "held": heldMs, "recovered": afterMs},
                    "runtime": run.trace.record()}


def run(args, work, result):
    with restart.bound_profile(args, work) as bound:
        scenarios = Scenarios(args, bound, work)
        methods = {"admission-default": lambda: scenarios.admission(DEFAULT_CONTEXTS),
                   "admission-raised": lambda: scenarios.admission(args.raised_contexts),
                   "pending-per-client": scenarios.pending_per_client, "cancel-early": scenarios.cancel_early,
                   "cancel-held": scenarios.cancel_held, "disconnect-initializing": scenarios.disconnect_initializing,
                   "hybrid-keeper": scenarios.hybrid_keeper,
                   "slow-client": scenarios.slow_client, "malformed-frame": scenarios.malformed_frame,
                   "oversized-frame": scenarios.oversized_frame, "cold-start-retry": scenarios.cold_start_retry,
                   "multi-project-search": scenarios.multi_project_search}
        for name in args.scenario or SCENARIOS:
            result["stage"] = scenarios.name = name
            if args.engine:
                start = len(args.engine_checks)
            try:
                result["scenarios"][name] = methods[name]()
            except navigation.CandidateFailure as error:
                result["scenarios"][name] = {"status": "FAIL", "reason": str(error)}
            except (restart.Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError,
                    subprocess.SubprocessError) as error:
                result["scenarios"][name] = {"status": "BLOCKED", "reason": scale.failure_reason(error)}
            row = result["scenarios"][name]
            if args.engine and row["status"] == "PASS":
                expected = [{"service": name, "phase": phase, "engine": "embedded", "backendProcesses": [],
                             "candidateSHA256": args.candidate_sha256} for phase in ("start", "finish")]
                if args.engine_checks[start:] != expected:
                    row.update(status="BLOCKED", reason="missing or inconsistent engine lifetime checks")
    result.update(checkout=bound.observed, corpus=bound.source["corpus"], sourceRevision=bound.source["revision"],
                  scopeSHA256=scale.digest(args.scope), oracleSHA256=scale.digest(args.oracle),
                  candidateSHA256=scale.digest(args.broker), system=runtime.observed_system(args.go, bound.repository),
                  limits={"defaultContexts": DEFAULT_CONTEXTS, "raisedContexts": args.raised_contexts})


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("prepared", "scope", "oracle", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    restart.add_candidate_options(parser)
    parser.add_argument("--main-modules", type=int, required=True, help="main modules the responsive profile selects")
    parser.add_argument("--raised-contexts", type=int, default=12, help="the recorded raised --max-contexts value")
    parser.add_argument("--scenario", choices=SCENARIOS, action="append")
    parser.add_argument("--go", default="go")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if (args.timeout <= 0 or args.main_modules <= 0 or args.raised_contexts <= DEFAULT_CONTEXTS
            or args.scenario and len(args.scenario) != len(set(args.scenario))):
        parser.error("--timeout and --main-modules must be positive, --raised-contexts above the default, "
                     "and each scenario unique")
    if "cold-start-retry" in (args.scenario or SCENARIOS) and args.timeout < INITIALIZATION_SECONDS + 60:
        parser.error(f"cold-start-retry needs --timeout of at least {INITIALIZATION_SECONDS + 60} seconds, "
                     "so the client outwaits the initialization deadline")
    restart.check_workspace_options(parser, args)
    args.frontend, args.extended, args.mode = "indexed", False, "wall"
    return args


def main(argv):
    args = parse_args(argv)
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(), "scenarios": {}}
    try:
        with tempfile.TemporaryDirectory(prefix="si-capacity-") as directory:
            work = Path(directory).resolve()
            with restart.workspace_candidate(args, work, result):
                run(args, work, result)
        result.update(status=restart.reduce(result["scenarios"]), stage="complete")
    except (restart.Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError,
            subprocess.SubprocessError) as error:
        result["reason"] = scale.error_text(error)
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(__import__("sys").argv[1:]))
