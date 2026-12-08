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
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import re
import select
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


SCENARIOS = ("admission-default", "admission-raised", "pending-per-client", "cancel-read", "slow-client",
             "malformed-frame", "oversized-frame")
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
# Enough references that a few pipelined results exceed every transport buffer.
REFERENCES = 4000
CODES = re.compile(r"\b(overloaded|resource_exhausted|timeout|cancelled|not_ready|backend_failure|unavailable_root)\b")
PARSE_ERROR = -32700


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


def pending_verdict(outcomes):
    """Judge one client's pipelined cohort past the per-client pending limit."""
    if any(kind == "ok" and not correct for kind, _, correct in outcomes):
        return "FAIL", "a pipelined reply was wrong"
    refused = [code for kind, code, _ in outcomes if kind == "error"]
    if any(code != "overloaded" for code in refused):
        return "FAIL", f"a pipelined request failed with {sorted(set(refused) - {'overloaded'})}, not overloaded"
    if not refused:
        return "BLOCKED", "the daemon answered faster than the client could fill its pending budget"
    return "PASS", None


def cancel_verdict(attempts):
    """Judge cancelled reads: a response is suppressed or was a complete success delivered first."""
    for attempt in attempts:
        if attempt["outcome"] == "error":
            return "FAIL", f"a cancelled read returned {attempt['code']}; MCP suppresses a cancelled response"
        if attempt["outcome"] == "ok" and not attempt["correct"]:
            return "FAIL", "a read delivered before its cancellation was wrong"
    if not any(attempt["outcome"] == "suppressed" for attempt in attempts):
        return "BLOCKED", "every read was delivered before its cancellation arrived"
    return "PASS", None


def slow_verdict(probes, released, delivered, sent, closed):
    """Judge a client that stops reading while a responsive client keeps working."""
    if not probes or not all(probes):
        return "FAIL", "the responsive profile did not answer correctly while a client stopped reading"
    if not released:
        return "FAIL", "the stalled client's requests stayed pending"
    if delivered >= sent and not closed:
        return "BLOCKED", "every stalled result fit in transport buffers"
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
    return dict(env, GOWORK="off", GOFLAGS="-mod=mod", CGO_ENABLED="0")


def project_config(path, root, env, spec=None):
    spec = spec or {"indexTests": False, "tags": [], "directoryFilters": []}
    profile = {"goos": env["GOOS"], "goarch": env["GOARCH"], "cgo": env["CGO_ENABLED"], "gowork": env["GOWORK"],
               "indexTests": spec["indexTests"], "tags": spec["tags"], "buildFlags": [env["GOFLAGS"]],
               "env": spec.get("compilerEnvironment", {})}
    scale.dump(path, {"root": str(root), "discovery": "git", "directoryFilters": spec.get("directoryFilters", []),
                      "profiles": {"default": profile}})
    return path


@contextmanager
def daemon(args, directory, env, contexts, trace, inventory_bytes=None):
    """Run one owned service with an explicit context limit."""
    command = [args.broker, "serve", "--runtime-dir", directory, "--config-dir", directory / "config",
               "--backend", args.backend, "--backend-manifest", args.manifest, "--go", args.go,
               "--max-contexts", str(contexts)]
    if inventory_bytes is not None:
        command.extend(("--max-inventory-bytes", str(inventory_bytes)))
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
                proc.kill()
                proc.wait(timeout=5)


class Client:
    """One indexed MCP frontend. A refused attach exits before the MCP handshake."""

    def __init__(self, args, directory, env, root):
        self.root = root
        self.log = tempfile.TemporaryFile()
        self.proc = subprocess.Popen([args.broker, "mcp", "--root", root, "--runtime-dir", directory, "--indexed"],
                                     env=env, cwd=root, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.log,
                                     start_new_session=True)
        self.peer = scale.Peer(self.proc.stdout.fileno(), self.proc.stdin.fileno(), args.timeout, lsp=False)

    def open(self):
        """Return None when admitted, or the typed refusal."""
        try:
            self.peer.initialize(self.root)
            return None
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


def await_replies(peer, ids, seconds):
    """Collect replies to ids until all arrive, seconds pass, or the stream closes.

    Returns the replies and whether the stream closed.
    """
    replies, deadline = {}, time.monotonic() + seconds
    while set(ids) - set(replies):
        try:
            message = peer.receive(deadline)
        except TimeoutError:
            break
        except EOFError:
            return replies, True
        if message.get("id") in ids and "method" not in message:
            replies[message["id"]] = message
        else:
            peer.observe(message)
    return replies, False


def manager_pending(args, directory, env):
    return scale_request_path.control(args, directory, env, "status")["manager"].get("pending", 0)


def await_pending(args, directory, env, baseline, seconds):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if manager_pending(args, directory, env) <= baseline:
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

    def register(self, directory, root, responsive=False):
        self.configs += 1
        config = directory / f"project-{self.configs}.json"
        if responsive:
            project_config(config, root, self.env, self.bound.spec)
        else:
            project_config(config, root, self.fixture_env)
        return scale_request_path.control(self.args, directory, self.env, "project", "add", "--config", config)["id"]

    def client(self, stack, directory, root, responsive=False):
        client = Client(self.args, directory, self.env if responsive else self.fixture_env, root)
        stack.callback(client.close)
        return client

    def probe(self, client, trace, directory):
        """Answer the responsive profile's frozen probes; return the wall time in milliseconds."""
        started = time.monotonic_ns()
        if not hasattr(client, "maximum"):
            client.maximum = edits.batch_limit(client.peer, self.bound.spec, trace)
        maximum = client.maximum
        edits.read_index(self.args, client.peer, trace, self.bound.tree, directory, self.bound.spec,
                         self.bound.expected["queries"], self.bound.expected, self.args.main_modules, maximum)
        return (time.monotonic_ns() - started) / 1e6

    @contextmanager
    def service(self, contexts=DEFAULT_CONTEXTS):
        """Yield an owned daemon with the responsive profile attached and answering."""
        with restart.owned_runtime() as directory, runtime.Trace() as trace, \
                daemon(self.args, directory, self.env, contexts, trace, self.bound.spec.get("maxInventoryBytes")), \
                ExitStack() as stack:
            self.register(directory, self.root, responsive=True)
            responsive = self.client(stack, directory, self.root, responsive=True)
            if (code := responsive.open()) is not None:
                raise navigation.CandidateFailure(f"the responsive profile was refused at start: {code}")
            baseline = self.probe(responsive, trace, directory)
            yield SimpleNamespace(directory=directory, trace=trace, stack=stack, responsive=responsive,
                                  baselineMs=baseline)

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
            duringMs = self.probe(run.responsive, run.trace, run.directory)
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
            afterMs = self.probe(run.responsive, run.trace, run.directory)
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
            ids = [send_request(client.peer, "tools/call", references_request(root)) for _ in range(32)]
            replies, _ = await_replies(client.peer, ids, self.args.timeout)
            if len(replies) != len(ids):
                return {"status": "FAIL", "reason": f"{len(ids) - len(replies)} pipelined requests got no reply"}
            outcomes = []
            for mid in ids:
                kind, code, result = classify(replies[mid])
                outcomes.append((kind, code, kind == "ok" and references_outcome(result, root)))
            released = await_pending(self.args, run.directory, self.env, 0, 10)
            afterMs = self.probe(run.responsive, run.trace, run.directory)
            status, reason = pending_verdict(outcomes)
            if status == "PASS" and not released:
                status, reason = "FAIL", "the pipelined requests stayed pending"
            return {"status": status, "reason": reason, "sent": len(ids),
                    "overloaded": sum(1 for kind, _, _ in outcomes if kind == "error"),
                    "responsiveMs": {"baseline": run.baselineMs, "recovered": afterMs}, "runtime": run.trace.record()}

    def cancel_read(self):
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
                replies, _ = await_replies(client.peer, [sentinel], self.args.timeout)
                if sentinel not in replies or classify(replies[sentinel])[0] != "ok":
                    return {"status": "FAIL", "reason": "the request after a cancellation did not succeed"}
                # A late reply to the cancelled request would arrive within the slow-writer budget.
                late = replies if cancelled in replies else await_replies(client.peer, [cancelled], SLOW_WRITER_SECONDS)[0]
                if cancelled not in late:
                    attempts.append({"outcome": "suppressed"})
                    continue
                kind, code, result = classify(late[cancelled])
                attempts.append({"outcome": kind, "code": code, "correct": kind == "ok" and references_outcome(result, root)})
            released = await_pending(self.args, run.directory, self.env, 0, 10)
            afterMs = self.probe(run.responsive, run.trace, run.directory)
            status, reason = cancel_verdict(attempts)
            if status == "PASS" and not released:
                status, reason = "FAIL", "cancelled requests stayed pending"
            return {"status": status, "reason": reason, "attempts": attempts,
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
            probes, deadline = [], time.monotonic() + 3 * SLOW_WRITER_SECONDS
            while time.monotonic() < deadline:
                try:
                    probes.append(self.probe(run.responsive, run.trace, run.directory))
                except navigation.CandidateFailure:
                    probes.append(None)
            released = await_pending(self.args, run.directory, self.env, 0, 2 * SLOW_WRITER_SECONDS)
            replies, closed = await_replies(staller.peer, ids, 2 * SLOW_WRITER_SECONDS)
            delivered = sum(1 for message in replies.values() if classify(message)[0] == "ok")
            status, reason = slow_verdict(probes, released, delivered, sent, closed)
            return {"status": status, "reason": reason, "sent": sent, "delivered": delivered, "closed": closed,
                    "responsiveProbesMs": probes, "runtime": run.trace.record()}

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
            afterMs = self.probe(run.responsive, run.trace, run.directory)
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
            afterMs = self.probe(run.responsive, run.trace, run.directory)
            status, reason = oversized_verdict(reply, served)
            return {"status": status, "reason": reason, "frameBytes": len(frame),
                    "reply": classify(reply)[:2] if reply else None, "responsiveMs": {"recovered": afterMs}}


def run(args, work, result):
    with restart.bound_profile(args, work) as bound:
        scenarios = Scenarios(args, bound, work)
        methods = {"admission-default": lambda: scenarios.admission(DEFAULT_CONTEXTS),
                   "admission-raised": lambda: scenarios.admission(args.raised_contexts),
                   "pending-per-client": scenarios.pending_per_client, "cancel-read": scenarios.cancel_read,
                   "slow-client": scenarios.slow_client, "malformed-frame": scenarios.malformed_frame,
                   "oversized-frame": scenarios.oversized_frame}
        for name in args.scenario or SCENARIOS:
            result["stage"] = name
            try:
                result["scenarios"][name] = methods[name]()
            except navigation.CandidateFailure as error:
                result["scenarios"][name] = {"status": "FAIL", "reason": str(error)}
            except (restart.Blocked, EOFError, OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                result["scenarios"][name] = {"status": "BLOCKED", "reason": f"{type(error).__name__}: {error}"}
    result.update(checkout=bound.observed, corpus=bound.source["corpus"], sourceRevision=bound.source["revision"],
                  scopeSHA256=scale.digest(args.scope), oracleSHA256=scale.digest(args.oracle),
                  candidateSHA256=scale.digest(args.broker), system=runtime.observed_system(args.go, bound.repository),
                  limits={"defaultContexts": DEFAULT_CONTEXTS, "raisedContexts": args.raised_contexts})


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("prepared", "scope", "oracle", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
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
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.manifest = args.manifest.resolve(strict=True)
    args.frontend, args.extended, args.mode = "indexed", False, "wall"
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(), "scenarios": {}}
    try:
        with tempfile.TemporaryDirectory(prefix="si-capacity-") as directory:
            run(args, Path(directory).resolve(), result)
        result.update(status=restart.reduce(result["scenarios"]), stage="complete")
    except (restart.Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError,
            subprocess.SubprocessError) as error:
        result["reason"] = str(error)
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(__import__("sys").argv[1:]))
