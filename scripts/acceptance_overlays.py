"""Qualify editor overlays, guarded edit proposals and hybrid fallback (#252).

This first slice uses small owned Git modules, so every expected answer
follows from the files and the unsaved text the harness sends. Two scripted
LSP editors attach to one checkout through `goplsd lsp` with conflicting
unsaved versions of one file. Native MCP clients attach to each editor
handle, and saved-file indexed and hybrid agents attach to the checkout and
to a sibling worktree with a different saved patch. The driver checks who
sees which text before and after a save, a discard, overlay creation and
removal, editor reconnects and a backend restart. It requests rename and
extract-to-new-file proposals, applies them only in the harness, and checks
an out-of-scope and a stale proposal. Through hybrid it compares an indexed
query and a preregistered fallback with the same service's LSP session, then
interrupts fallback while its keeper loads. See docs/editors.md and
docs/unified-mcp-contract.md for the contracts.
"""

from contextlib import contextmanager
import hashlib
import os
from pathlib import Path
import queue
import subprocess
import tempfile
import threading
import time
from types import SimpleNamespace
from urllib.parse import urlparse
from urllib.request import url2pathname

import acceptance_capacity as capacity
import acceptance_freshness as freshness
import acceptance_navigation as navigation
import acceptance_restart as restart
import acceptance_runtime as runtime
import scale
import scale_indexed_mcp as indexed_scale
import scale_request_path


SCENARIOS = ("overlay-isolation", "edit-proposals", "edit-scope", "reconnect", "hybrid-fallback",
             "hybrid-interruptions", "strict-batch")
MODULE = "example.test/overlay"
# docs/runtime.md: the frozen budget for a correct answer after a valid mutation.
RECOVERY_SECONDS = 30
# A short service deadline for the deadline control while a native keeper loads.
DEADLINE_SECONDS = 8
STALE_ATTEMPTS = 5
# Delays between an attached rename request and the buffer change that should race it.
RACE_DELAYS = (0, .002, .005, .01, .02, .04, .08, .16, .001, .03)
# internal/editor/binding.go accept: a raced attached call either returns
# before the change or fails with not_ready.
RACE_OUTCOMES = ("ok", "not_ready")
# The extract proposal creates its file; no fixture expects a rename or delete.
EXPECTED_RESOURCE_OPERATIONS = ("create",)
CONSTRAINT = ("type readConstraint interface {\n\t~int\n\tRead() int\n}\n\n"
              "func ReadValue[T readConstraint](value T) int { return value.Read() }\n")
BASE = {
    "go.mod": f"module {MODULE}\n\ngo 1.21\n",
    "a.go": "package overlay\n\nfunc Aaa() int { return 1 }\n",
    "use.go": "package overlay\n\nvar useA = Aaa()\n",
    "api.go": "package overlay\n\n" + CONSTRAINT + "\ntype num int\n\nfunc (n num) Read() int { return int(n) }\n\n"
              "var readUse = ReadValue(num(1))\n",
    "extract.go": "package overlay\n\nfunc Moved() int { return 2 }\n\nvar useMoved = Moved()\n",
}
TESTS = {"api_test.go": "package overlay\n\nimport \"testing\"\n\ntype testNum int\n\n"
                        "func (n testNum) Read() int { return int(n) }\n\n"
                        "func TestRead(t *testing.T) { _ = ReadValue(testNum(2)) }\n"}
# edit-scope: a dependency outside the checkout that a local replace selects.
# gopls v0.24.0 go_rename_symbol applies the range of the resolved
# declaration to the file argument (internal/mcp/rename_symbol.go), so a
# qualified import such as dep.Thing renames at an unrelated position of
# usedep.go and fails in gopls before goplsd sees a proposal. The embedded
# field Wrap.Box is declared in usedep.go, and renaming it renames the
# dependency's type, so its proposal reaches outside the checkout.
DEPENDENCY = {"go.mod": "module example.test/dep\n\ngo 1.21\n",
              "thing.go": "package dep\n\nfunc Thing() int { return 1 }\n\ntype Box struct{}\n"}
USE_DEPENDENCY = ('package overlay\n\nimport "example.test/dep"\n\nvar useThing = dep.Thing()\n\n'
                  "type Wrap struct{ dep.Box }\n")
# Conflicting unsaved versions of a.go and a sibling worktree's saved patch.
TEXT_A = "package overlay\n\n// editor A\n\nfunc Aaa() int { return 1 }\n\nfunc OnlyA() int { return 3 }\n"
TEXT_B = "package overlay\n\n\n\n\n\n// editor B\n\nfunc Aaa() int { return 1 }\n\nfunc OnlyB() int { return 4 }\n"
TEXT_C = "package overlay\n\n// worktree C\n\n\n\nfunc Aaa() int { return 1 }\n\nfunc OnlyC() int { return 5 }\n"
MARKERS = ("OnlyA", "OnlyB", "OnlyC")
USE_AAA = ("use.go", "useA = Aaa()", "Aaa")
USE_READ = ("api.go", "value.Read()", "Read")
# The longest an editor connection may stay silent; the scenarios close every editor well before.
READER_IDLE_SECONDS = 3600

CAPABILITIES = {
    "window": {"workDoneProgress": True},
    "workspace": {"applyEdit": True, "workspaceEdit": {"documentChanges": True,
                                                         "resourceOperations": ["create", "rename", "delete"]},
                  "configuration": True, "workspaceFolders": True},
    "textDocument": {"synchronization": {"didSave": True},
                     "codeAction": {"codeActionLiteralSupport": {"codeActionKind": {"valueSet": [
                         "", "quickfix", "refactor", "refactor.extract", "refactor.rewrite", "source"]}}},
                     "rename": {"prepareSupport": False}, "publishDiagnostics": {"versionSupport": True}},
}


class Blocked(capacity.Blocked):
    """The host or fixture cannot reach the state a scenario needs."""


def position(text, needle, name):
    """Return the zero-based LSP position of the last name in needle; fixtures are ASCII.

    The last occurrence is the call in "useMoved = Moved()".
    """
    offset = text.index(needle) + needle.rindex(name)
    line = text.count("\n", 0, offset)
    return {"line": line, "character": offset - (text.rfind("\n", 0, offset) + 1)}


def relative_location(location, root):
    """Reduce an LSP Location or LocationLink to (relative path, line, character)."""
    uri = location.get("targetUri") or location.get("uri")
    span = location.get("targetSelectionRange") or location.get("range")
    path = uri_path(uri)
    try:
        name = path.relative_to(root.resolve()).as_posix()
    except ValueError:
        name = f"<outside>{path.name}"
    return name, span["start"]["line"], span["start"]["character"]


def locations(result, root):
    if result is None:
        return []
    if isinstance(result, dict):
        result = [result]
    return sorted(relative_location(item, root) for item in result)


def tree_digest(root):
    """Digest every file outside .git, so a proposal that writes anything is caught."""
    digest = hashlib.sha256()
    for path in sorted(root.rglob("*")):
        relative = path.relative_to(root)
        if ".git" in relative.parts or not path.is_file():
            continue
        digest.update(relative.as_posix().encode() + b"\0" + path.read_bytes() + b"\0")
    return digest.hexdigest()


def edit_entries(edit):
    """Flatten a WorkspaceEdit into ("text", uri, version, edits) and resource operations."""
    entries = []
    for change in edit.get("documentChanges") or []:
        if "kind" in change:
            entries.append((change["kind"], change.get("uri") or change.get("newUri"), None, change))
        else:
            document = change["textDocument"]
            entries.append(("text", document["uri"], document.get("version"), change["edits"]))
    for uri, edits in (edit.get("changes") or {}).items():
        entries.append(("text", uri, None, edits))
    return entries


def uri_path(uri):
    return Path(url2pathname(urlparse(uri).path)).resolve()


def apply_text(text, edits):
    """Apply LSP text edits to ASCII text from the end, as an editor would."""
    lines = text.split("\n")
    starts = [0]
    for line in lines[:-1]:
        starts.append(starts[-1] + len(line) + 1)

    def offset(point):
        return starts[point["line"]] + point["character"] if point["line"] < len(starts) else len(text)

    for edit in sorted(edits, key=lambda item: (offset(item["range"]["start"]), offset(item["range"]["end"])),
                       reverse=True):
        start, end = offset(edit["range"]["start"]), offset(edit["range"]["end"])
        text = text[:start] + edit["newText"] + text[end:]
    return text


def apply_edit(root, edit):
    """Write a validated proposal to the owned fixture and return the changed relative paths."""
    changed = []
    for kind, uri, _, payload in edit_entries(edit):
        path = uri_path(uri)
        if not path.is_relative_to(root.resolve()):
            raise ValueError("a proposal to apply leaves the fixture")
        if kind == "create":
            if not path.exists() or (payload.get("options") or {}).get("overwrite"):
                path.write_text("")
        elif kind == "text":
            path.write_text(apply_text(path.read_text() if path.exists() else "", payload))
        else:
            raise ValueError(f"the harness does not apply {kind} operations")
        changed.append(path.relative_to(root.resolve()).as_posix())
    return changed


def proposal_verdict(edit, root, documents, before, after):
    """Check a proposal's URIs, document versions and that requesting it wrote nothing.

    documents maps the relative paths open in the requesting editor to their
    current versions; closed files must carry a null or zero version. The
    fixtures only expect text edits and file creation. A rename or delete
    would move or remove source the harness cannot validate, and a rename
    has two endpoints, so every URI of an operation must stay in the checkout.
    """
    if before != after:
        return "requesting the proposal changed files on disk"
    entries = edit_entries(edit or {})
    if not entries:
        return "the proposal is empty"
    for kind, uri, version, payload in entries:
        uris = [uri] if kind == "text" else [payload.get(name) for name in ("uri", "oldUri", "newUri")
                                             if payload.get(name) is not None]
        if not uris or not all(uri_path(item).is_relative_to(root.resolve()) for item in uris):
            return "the proposal names a file outside the checkout"
        if kind not in ("text",) + EXPECTED_RESOURCE_OPERATIONS:
            return f"the proposal carries a {kind} operation the fixture does not expect"
        if kind != "text":
            continue
        relative = uri_path(uri).relative_to(root.resolve()).as_posix()
        if relative in documents and version != documents[relative]:
            return f"an open document edit carries version {version}, not {documents[relative]}"
        if relative not in documents and version not in (None, 0):
            return f"a closed file edit carries version {version}"
    return None


def stale_outcome(message, callbacks, path_uri, old, new):
    """Classify one stale-proposal attempt.

    The editor changed its buffer right after asking for the command, moving
    the declaration from line old.line to new.line. gopls computes the edit
    from the earlier version, so a callback must carry that earlier version,
    which lets the editor reject it (docs/editors.md). A callback labeled
    with the current version whose edit still targets the old position is
    mislabeled. A broker refusal shows as the command's failure.
    """
    target = uri_path(path_uri)
    for callback in callbacks:
        for kind, uri, version, edits in edit_entries(callback.get("edit") or {}):
            if kind != "text" or uri_path(uri) != target:
                continue
            lines = {edit["range"]["start"]["line"] for edit in edits}
            if version == old.version:
                return "labeled-old"
            if version == new.version:
                return "mislabeled" if old.line in lines and new.line not in lines else "fresh"
            return "unknown-version"
    if callbacks:
        return "no-source-edit"
    error = (message or {}).get("error") or {}
    if "workspace/version validation" in str(error.get("message", "")):
        return "refused"
    return "other"


def tool_failure(reply):
    """Reduce an MCP tool reply to (source, code, text) for a refusal check.

    goplsd reports its own tool failures as isError results with a typed code
    under the error metadata key (internal/bridge/bridge.go toolFailure). An
    isError result without that key is the native tool's own failure, which
    goplsd passes through unchanged; the edit guard never saw a proposal.
    """
    if reply is None:
        return "none", None, None
    if "error" in reply:
        _, code, _ = capacity.classify(reply)
        return "rpc", code, str(reply["error"].get("message"))[:300]
    result = reply.get("result") or {}
    text = "".join(item.get("text", "") for item in result.get("content") or [] if isinstance(item, dict))[:300]
    if not result.get("isError"):
        return "proposal", None, text
    failure = (result.get("_meta") or {}).get(indexed_scale.ERROR_META)
    if isinstance(failure, dict) and isinstance(failure.get("code"), str):
        return "goplsd", failure["code"], text
    return "native", None, text


def permission_refused(outcome):
    """True when goplsd itself refused a tool call with permission_denied."""
    return outcome["source"] == "goplsd" and outcome["code"] == "permission_denied"


def race_verdict(outcomes):
    """Judge attached renames raced by a buffer change; goplsd's own refusal is not_ready.

    A rename that finished before the change returns its proposal. Any other
    ending, even in an attempt that is not the refused one, fails.
    """
    if any(outcome in ("none", "closed") or outcome is None for outcome in outcomes):
        return "FAIL", "an attached rename raced by a buffer change ended without a typed reply"
    unexpected = [outcome for outcome in outcomes if outcome not in RACE_OUTCOMES]
    if unexpected:
        return "FAIL", f"an attached rename raced by a buffer change ended with {unexpected[0]}, not a proposal or not_ready"
    if "not_ready" in outcomes:
        return "PASS", None
    return "BLOCKED", "no attached rename observed the buffer change during the call"


def stale_verdict(outcomes):
    if any(outcome in ("mislabeled", "unknown-version") for outcome in outcomes):
        return "FAIL", "a stale proposal reached the editor without its earlier document version"
    if any(outcome in ("labeled-old", "refused") for outcome in outcomes):
        return "PASS", None
    return "BLOCKED", "no attempt produced a stale proposal"


class EditorPeer(scale.Peer):
    """An LSP peer that answers server requests as they arrive and keeps applyEdit callbacks as proposals.

    A real editor keeps reading its connection. gopls holds a document notification
    until the client answers a request such as window/workDoneProgress/create, and
    the daemon's native fence waits behind that notification; a scripted editor
    that reads only while it awaits its own reply would stall the session while the
    harness drives another client. A reader thread therefore answers every server
    request and queues the other messages for the caller.
    """

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.callbacks = []
        self.inbox = queue.Queue()
        self.sending = threading.Lock()
        self.reader_thread = threading.Thread(target=self.pump, name="editor-reader", daemon=True)
        self.reader_thread.start()

    def pump(self):
        try:
            while True:
                message = scale.Peer.receive(self, time.monotonic() + READER_IDLE_SECONDS)
                if "id" in message and message.get("method"):
                    self.answer(message)
                else:
                    self.inbox.put(message)
        except TimeoutError:
            self.inbox.put(TimeoutError("editor connection idle beyond the reader limit"))
        except (EOFError, OSError, ValueError) as error:
            self.inbox.put(error)

    def answer(self, message):
        if message["method"] == "workspace/applyEdit":
            # Record before replying: the server's response to the triggering request follows the reply.
            self.callbacks.append(message.get("params") or {})
            self.send(id=message["id"], result={"applied": False, "failureReason": "acceptance proposal only"})
            return
        scale.Peer.observe(self, message)

    def receive(self, deadline):
        remaining = deadline - time.monotonic()
        try:
            item = self.inbox.get(timeout=max(remaining, 0)) if remaining > 0 else self.inbox.get_nowait()
        except queue.Empty:
            raise TimeoutError("protocol response deadline") from None
        if isinstance(item, Exception):
            self.inbox.put(item)
            raise item
        return item

    def send(self, **message):
        with self.sending:
            super().send(**message)

    def observe(self, message):
        if "id" in message and message.get("method"):
            return
        super().observe(message)


class Editor:
    """One scripted editor connection through `goplsd lsp`."""

    def __init__(self, args, directory, env, root, name):
        self.args, self.root, self.name = args, root, name
        self.log = tempfile.TemporaryFile()
        self.proc = subprocess.Popen([args.broker, "lsp", "--root", root, "--runtime-dir", directory,
                                      "--client-name", name], env=env, cwd=root, stdin=subprocess.PIPE,
                                     stdout=subprocess.PIPE, stderr=self.log, start_new_session=True)
        self.peer = EditorPeer(self.proc.stdout.fileno(), self.proc.stdin.fileno(), args.timeout)
        self.versions, self.texts = {}, {}
        self.closed = False

    def initialize(self):
        uri = self.root.as_uri()
        options = {"verboseWorkDoneProgress": True, "diagnosticsDelay": "0s"}
        self.peer.call("initialize", {"processId": os.getpid(), "rootUri": uri, "capabilities": CAPABILITIES,
                                      "workspaceFolders": [{"uri": uri, "name": "fixture"}],
                                      "initializationOptions": options})
        self.peer.send(method="initialized", params={})
        deadline = time.monotonic() + self.args.timeout
        while not self.peer.loaded:
            self.peer.observe(self.peer.receive(deadline))

    def uri(self, relative):
        return (self.root / relative).as_uri()

    def text(self, relative):
        return self.texts[relative] if relative in self.texts else (self.root / relative).read_text()

    def open(self, relative, text):
        self.versions[relative], self.texts[relative] = 1, text
        self.peer.send(method="textDocument/didOpen", params={"textDocument": {
            "uri": self.uri(relative), "languageId": "go", "version": 1, "text": text}})

    def change(self, relative, text):
        self.versions[relative] += 1
        self.texts[relative] = text
        self.peer.send(method="textDocument/didChange", params={
            "textDocument": {"uri": self.uri(relative), "version": self.versions[relative]},
            "contentChanges": [{"text": text}]})

    def save(self, relative):
        self.peer.send(method="textDocument/didSave", params={"textDocument": {"uri": self.uri(relative)},
                                                              "text": self.texts[relative]})

    def watched(self, changes):
        """Report disk changes as a watching editor would: (relative path, 1 created, 2 changed, 3 deleted)."""
        self.peer.send(method="workspace/didChangeWatchedFiles", params={"changes": [
            {"uri": self.uri(relative), "type": kind} for relative, kind in changes]})

    def close_document(self, relative):
        self.versions.pop(relative)
        self.texts.pop(relative)
        self.peer.send(method="textDocument/didClose", params={"textDocument": {"uri": self.uri(relative)}})

    def at(self, relative, needle, name):
        return {"textDocument": {"uri": self.uri(relative)}, "position": position(self.text(relative), needle, name)}

    def definition(self, query):
        return locations(self.peer.call("textDocument/definition", self.at(*query)), self.root)

    def references(self, query, include):
        params = dict(self.at(*query), context={"includeDeclaration": include})
        return locations(self.peer.call("textDocument/references", params), self.root)

    def symbols(self, query):
        return sorted({item["name"] for item in self.peer.call("workspace/symbol", {"query": query}) or []})

    def close(self):
        if self.closed:
            return
        self.closed = True
        try:
            self.peer.call("shutdown", None)
            self.peer.send(method="exit")
        except (EOFError, OSError, TimeoutError, ValueError, scale.RPCError):
            pass
        try:
            self.proc.stdin.close()
        except OSError:
            pass
        try:
            self.proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            scale.stop_process(self.proc, force=True)
            self.proc.wait(timeout=5)
        # The reader sees end of stream once the process has exited; join it before the
        # descriptor is closed so that it can never read a reused descriptor number.
        self.peer.reader_thread.join(timeout=10)
        if not self.peer.reader_thread.is_alive():
            self.proc.stdout.close()
        self.log.close()


class Agent(capacity.Client):
    """One MCP frontend with an explicit selection: an editor handle, a saved root, or hybrid."""

    def __init__(self, args, directory, env, cwd, selection):
        self.root = cwd
        self.log = tempfile.TemporaryFile()
        self.proc = subprocess.Popen([args.broker, "mcp", *selection, "--runtime-dir", directory],
                                     env=env, cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.log,
                                     start_new_session=True)
        self.peer = scale.Peer(self.proc.stdout.fileno(), self.proc.stdin.fileno(), args.timeout, lsp=False)
        self.timeout = args.timeout

    def tool(self, name, arguments, seconds=None):
        """Return (kind, code, result) and whether the stream closed."""
        try:
            number = capacity.send_request(self.peer, "tools/call", {"name": name, "arguments": arguments})
        except (BrokenPipeError, ConnectionResetError):
            return ("closed", None, None), True
        replies, closed = capacity.await_replies(self.peer, [number], seconds or self.timeout)
        if number not in replies:
            return ("closed" if closed else "timeout", None, None), closed
        return capacity.classify(replies[number]), closed

    def call_tool(self, name, arguments):
        """Return the raw reply to one tool call, or None when none arrived."""
        try:
            number = capacity.send_request(self.peer, "tools/call", {"name": name, "arguments": arguments})
        except (BrokenPipeError, ConnectionResetError):
            return None
        replies, _ = capacity.await_replies(self.peer, [number], self.timeout)
        return replies.get(number)

    def search(self, query):
        (kind, code, result), _ = self.tool("go_search", {"query": query})
        if kind != "ok":
            return kind, code, None
        text = "".join(item.get("text", "") for item in result.get("content") or [])
        return kind, None, sorted(name for name in MARKERS + ("OnlyNew",) if name in text)


def navigation_request(root, query, references=False, include=None):
    relative, needle, name = query
    arguments = {"uri": (root / relative).as_uri(), "byteOffset": freshness.offset((root / relative).read_text(),
                                                                                     needle, name)}
    if include is not None:
        arguments["includeDeclaration"] = include
    return ("goplsd_references" if references else "goplsd_definition"), arguments


def hybrid_answer(outcome, root):
    """Reduce a hybrid navigation reply to engine, scope, generation and relative locations."""
    kind, code, result = outcome
    if kind != "ok":
        return {"kind": kind, "code": code}
    content = result.get("structuredContent") or {}
    identity = ((result.get("_meta") or {}).get(indexed_scale.CONTEXT_META) or {}).get("identity") or {}
    return {"kind": kind, "engine": content.get("engine"), "coverage": content.get("coverage"),
            "scope": content.get("scope") or {}, "generation": identity.get("generation"),
            "locations": sorted(freshness.normalize(location, root) for location in content.get("locations") or [])}


def recovered_fallback(answer, engine):
    """The BASE fixture has one Read declaration and a call through its constraint."""
    return bool(answer and answer.get("kind") == "ok" and answer.get("generation")
                and answer.get("engine") == navigation.fallback_engine(engine)
                and answer.get("coverage") == "native-workspace"
                and (answer.get("scope") or {}).get("testScope") == "included"
                and answer.get("locations") == [("api.go", 4, 1), ("api.go", 7, 61)])


class Checks:
    """Named expectations; a scenario fails on the first unmet one it reports."""

    def __init__(self):
        self.items = []

    def expect(self, name, ok, observed=None):
        row = {"check": name, "ok": bool(ok)}
        if not ok:
            row["observed"] = observed
        self.items.append(row)
        return bool(ok)

    def verdict(self):
        failed = [item["check"] for item in self.items if not item["ok"]]
        return ("FAIL", "unmet: " + "; ".join(failed[:6])) if failed else ("PASS", None)


def editor_rows(args, directory, env):
    rows = scale_request_path.control(args, directory, env, "editor", "list")
    return rows.get("editors", []) if isinstance(rows, dict) else rows or []


class Scenarios(freshness.Scenarios):
    """The freshness scenarios' settle, ask and tree helpers with editors and agents."""

    def tree(self, files=BASE, name=None):
        self.count += 1
        return freshness.Tree(self.work / "trees" / (name or f"t{self.count}"), self.env, files)

    def worktree(self, tree, text):
        """A sibling worktree with a different saved, uncommitted a.go."""
        self.count += 1
        path = self.work / "trees" / f"c{self.count}"
        tree.git("worktree", "add", "--detach", "-q", str(path))
        (path / "a.go").write_text(text)
        return path.resolve()

    @contextmanager
    def service(self, request_timeout=None):
        with (restart.owned_runtime() as directory, runtime.Trace() as trace,
              capacity.daemon(self.args, directory, self.env, capacity.DEFAULT_CONTEXTS, trace,
                              request_timeout=request_timeout) as proc,
              navigation.engine_lifetime(self.args, proc, directory, self.env, "overlays")):
            owned = []
            try:
                yield directory, owned, trace
            finally:
                failures = []
                for item in reversed(owned):
                    try:
                        item.close()
                    except (OSError, ValueError, subprocess.SubprocessError) as error:
                        failures.append(error)
                if failures:
                    raise RuntimeError(f"closing owned clients failed: {failures[0]}")

    def register(self, directory, root, tests=False, go=None):
        self.count += 1
        spec = {"indexTests": tests, "tags": [], "directoryFilters": []}
        config = capacity.project_config(directory / f"project-{self.count}.json", root, self.env, spec, go)
        return scale_request_path.control(self.args, directory, self.env, "project", "add", "--config", config)["id"]

    def editor(self, directory, owned, root, name, documents=()):
        editor = Editor(self.args, directory, self.env, root, name)
        owned.append(editor)
        try:
            editor.initialize()
        except (EOFError, OSError, TimeoutError, ValueError, scale.RPCError) as error:
            editor.log.seek(0)
            code = capacity.refusal_code(editor.log.read(8192).decode(errors="replace"))
            raise Blocked(f"editor {name} did not initialize: {code or type(error).__name__}") from None
        for relative, text in documents:
            editor.open(relative, text)
        return editor

    def handle(self, directory, name):
        rows = [row for row in editor_rows(self.args, directory, self.env) if row.get("client") == name]
        if len(rows) != 1:
            raise Blocked(f"expected one editor handle for {name}, found {len(rows)}")
        return rows[0]

    def agent(self, directory, owned, cwd, selection, refused_ok=False):
        agent = Agent(self.args, directory, self.env, cwd, selection)
        owned.append(agent)
        code = agent.open()
        if code is not None and not refused_ok:
            raise Blocked(f"an MCP client ({selection[0]}) was refused: {code}")
        return agent, code

    def converge(self, ask, want, phase, transient_ok=True):
        """Ask until the answer equals want; a successful different answer fails at once."""
        started, errors = time.monotonic(), []
        while True:
            try:
                kind, code, answer = ask()
            except scale.RPCError as error:
                kind, code, answer = "error", error.failure or f"rpc {error.code}", None
            if kind == "ok":
                if answer != want:
                    raise navigation.CandidateFailure(f"{phase}: answered {answer}, expected {want}")
                return {"phase": phase, "ms": round((time.monotonic() - started) * 1000), "errors": errors}
            errors.append(code)
            if not transient_ok or time.monotonic() - started > RECOVERY_SECONDS:
                raise navigation.CandidateFailure(f"{phase}: no correct answer within the recovery budget: {errors[-5:]}")
            time.sleep(.2)

    def saved_search(self, agent, query="Only"):
        return lambda: agent.search(query)

    def saved_definition(self, agent, root):
        def ask():
            name, arguments = navigation_request(root, USE_AAA)
            outcome, _ = agent.tool(name, arguments)
            answer = hybrid_answer(outcome, root)
            return answer["kind"], answer.get("code"), answer.get("locations")
        return ask

    def overlay_isolation(self):
        """Editors keep their own unsaved text; agents see their editor, disk, or their own worktree."""
        tree = self.tree()
        sibling = self.worktree(tree, TEXT_C)
        checks, steps, records = Checks(), [], []
        disk, line_a, line_b, line_c = (freshness.declaration({"a.go": text}, "Aaa")
                                         for text in (BASE["a.go"], TEXT_A, TEXT_B, TEXT_C))
        with self.service() as (directory, owned, trace):
            self.register(directory, tree.root)
            editor_a = self.editor(directory, owned, tree.root, "editor A", [("a.go", TEXT_A)])
            editor_b = self.editor(directory, owned, tree.root, "editor B", [("a.go", TEXT_B)])
            rows = {name: self.handle(directory, name) for name in ("editor A", "editor B")}
            agent_a, _ = self.agent(directory, owned, tree.root, ["--editor-session", rows["editor A"]["handle"]])
            agent_b, _ = self.agent(directory, owned, tree.root, ["--editor-session", rows["editor B"]["handle"]])
            hybrid, _ = self.agent(directory, owned, tree.root, ["--root", tree.root, "--hybrid", "--profile", "default"])
            indexed, _ = self.agent(directory, owned, tree.root, ["--root", tree.root, "--indexed"])
            other, _ = self.agent(directory, owned, sibling, ["--root", sibling, "--hybrid", "--profile", "default"])
            checks.expect("editor handles are distinct", rows["editor A"]["handle"] != rows["editor B"]["handle"])
            view = freshness.Tree.view(sibling, tree.env)

            def look(phase, want_a, want_b, marks_a, marks_b, want_disk, disk_marks):
                for label, editor, want in (("editor A", editor_a, want_a), ("editor B", editor_b, want_b)):
                    steps.append(self.converge(lambda editor=editor: ("ok", None, editor.definition(USE_AAA)), [want],
                                               f"{phase}: {label} definition"))
                for label, agent, marks in (("agent A", agent_a, marks_a), ("agent B", agent_b, marks_b),
                                            ("hybrid native search", hybrid, disk_marks), ("worktree C", other, ["OnlyC"])):
                    steps.append(self.converge(self.saved_search(agent), marks, f"{phase}: {label} search"))
                steps.append(self.converge(self.saved_definition(hybrid, tree.root), [want_disk], f"{phase}: hybrid"))
                steps.append(self.converge(self.saved_definition(other, sibling), [line_c], f"{phase}: worktree C"))
                self.settle(indexed, tree, f"{phase}: indexed", records)
                self.settle(other, view, f"{phase}: worktree C indexed", records)

            look("unsaved", line_a, line_b, ["OnlyA"], ["OnlyB"], disk, [])
            # Save A; B keeps its unsaved version.
            tree.write("a.go", TEXT_A)
            editor_a.save("a.go")
            for editor in (editor_a, editor_b):
                editor.watched([("a.go", 2)])
            look("after A saved", line_a, line_b, ["OnlyA"], ["OnlyB"], line_a, ["OnlyA"])
            # Discard B: it must converge to the disk version.
            editor_b.close_document("a.go")
            steps.append(self.converge(lambda: ("ok", None, editor_b.definition(USE_AAA)), [line_a],
                                       "editor B after discard"))
            steps.append(self.converge(self.saved_search(agent_b), ["OnlyA"], "agent B after discard"))
            editor_b.open("a.go", TEXT_A)
            checks.expect("editor B reopened from disk", editor_b.definition(USE_AAA) == [line_a])
            # Overlay create, rename and delete stay inside editor B.
            fresh = "package overlay\n\nfunc OnlyNew() int { return 6 }\n"
            editor_b.open("new_b.go", fresh)
            steps.append(self.converge(lambda: ("ok", None, editor_b.symbols("OnlyNew")), ["OnlyNew"],
                                       "overlay create: editor B"))
            checks.expect("overlay create: editor A does not see it", editor_a.symbols("OnlyNew") == [],
                          editor_a.symbols("OnlyNew"))
            steps.append(self.converge(self.saved_search(agent_b, "OnlyNew"), ["OnlyNew"], "overlay create: agent B"))
            steps.append(self.converge(self.saved_search(agent_a, "OnlyNew"), [], "overlay create: agent A"))
            steps.append(self.converge(self.saved_search(hybrid, "OnlyNew"), [], "overlay create: saved files"))
            editor_b.close_document("new_b.go")
            editor_b.open("renamed_b.go", fresh)

            def moved():
                found = editor_b.peer.call("workspace/symbol", {"query": "OnlyNew"}) or []
                return "ok", None, sorted(relative_location(item["location"], tree.root)[0] for item in found)
            steps.append(self.converge(moved, ["renamed_b.go"], "overlay rename"))
            editor_b.close_document("renamed_b.go")
            steps.append(self.converge(lambda: ("ok", None, editor_b.symbols("OnlyNew")), [], "overlay delete"))
            checks.expect("no overlay reached the disk", not (tree.root / "new_b.go").exists()
                          and not (tree.root / "renamed_b.go").exists())
            final = {row.get("client"): row.get("documentSequence") for row in editor_rows(self.args, directory, self.env)}
            status, reason = checks.verdict()
            return {"status": status, "reason": reason, "checks": checks.items, "steps": steps + records,
                    "documentSequences": final, "runtime": trace.record()}

    def edit_proposals(self):
        """Rename and create-then-edit proposals are version guarded and write nothing until the harness applies them."""
        tree = self.tree()
        checks = Checks()
        with self.service() as (directory, owned, trace):
            self.register(directory, tree.root)
            editor = self.editor(directory, owned, tree.root, "editor A",
                                 [("a.go", BASE["a.go"]), ("extract.go", BASE["extract.go"])])
            row = self.handle(directory, "editor A")
            agent, _ = self.agent(directory, owned, tree.root, ["--editor-session", row["handle"]])
            editor.change("a.go", BASE["a.go"])
            before = tree_digest(tree.root)
            rename = editor.peer.call("textDocument/rename", dict(editor.at("a.go", "func Aaa", "Aaa"), newName="Renamed"))
            problem = proposal_verdict(rename, tree.root, dict(editor.versions), before, tree_digest(tree.root))
            checks.expect("rename proposal is guarded and writes nothing", problem is None, problem)
            (kind, code, _), _ = agent.tool("go_rename_symbol", {"file": str(tree.root / "a.go"), "symbol": "Aaa",
                                                                 "new_name": "Renamed"})
            checks.expect("attached MCP rename returns a proposal", kind == "ok", code)
            checks.expect("attached MCP rename writes nothing", tree_digest(tree.root) == before)
            if problem is None:
                self.apply_and_revert(tree, editor, rename, checks, "rename", ("use.go", "useA = Renamed()", "Renamed"),
                                      ("a.go", 2, 5))
            action = self.extract_action(editor)
            if action is None:
                raise Blocked("no extract-to-new-file action was offered for a top-level declaration")
            before = tree_digest(tree.root)
            proposal, failure = self.realize(editor, action)
            problem = failure or proposal_verdict(proposal, tree.root, dict(editor.versions), before,
                                                  tree_digest(tree.root))
            kinds = [entry[0] for entry in edit_entries(proposal or {})]
            checks.expect("extract proposal creates a file then edits it", "create" in kinds, kinds)
            checks.expect("extract proposal is guarded and writes nothing", problem is None, problem)
            if problem is None:
                created = next(uri_path(entry[1]) for entry in edit_entries(proposal) if entry[0] == "create")
                checks.expect("extract creates the file in the source directory", created.parent == tree.root,
                              created.parent.name)
                self.apply_and_revert(tree, editor, proposal, checks, "extract", ("extract.go", "useMoved = Moved()", "Moved"),
                                      (created.relative_to(tree.root).as_posix(), None, None))
            stale = self.stale_control(editor)
            stale_status, stale_reason = stale_verdict(stale)
            checks.expect("a stale proposal keeps its earlier document version", stale_status != "FAIL", stale)
            before = tree_digest(tree.root)
            race = self.rename_race(editor, agent, tree)
            race_status, race_reason = race_verdict(race)
            checks.expect("an attached rename raced by a buffer change returns a proposal or not_ready",
                          race_status != "FAIL", race)
            checks.expect("raced renames write nothing", tree_digest(tree.root) == before)
            status, reason = checks.verdict()
            for other, why in ((stale_status, stale_reason), (race_status, race_reason)):
                if status == "PASS" and other == "BLOCKED":
                    status, reason = other, why
            return {"status": status, "reason": reason, "checks": checks.items, "staleAttempts": stale,
                    "renameRace": race, "runtime": trace.record()}

    def extract_action(self, editor):
        text = editor.text("extract.go")
        start = position(text, "func Moved", "func")
        end = {"line": start["line"], "character": len(text.splitlines()[start["line"]])}
        actions = editor.peer.call("textDocument/codeAction", {
            "textDocument": {"uri": editor.uri("extract.go")}, "range": {"start": start, "end": end},
            "context": {"diagnostics": [], "only": ["refactor.extract"]}}) or []
        return next((item for item in actions if "new file" in item.get("title", "").lower()), None)

    def realize(self, editor, action, change=None):
        """Turn an action into its WorkspaceEdit without applying it.

        Returns (edit, failure). change, when given, is sent right after the
        command request to make the proposal stale.
        """
        if action.get("edit"):
            return action["edit"], None
        command = action.get("command")
        if command is None and action.get("data") is not None:
            resolved = editor.peer.call("codeAction/resolve", action)
            return resolved.get("edit"), None if resolved.get("edit") else "the resolved action has no edit"
        if not isinstance(command, dict):
            return None, "the action has neither an edit nor a command"
        editor.peer.callbacks.clear()
        number = capacity.send_request(editor.peer, "workspace/executeCommand",
                                       {"command": command["command"], "arguments": command.get("arguments", [])})
        if change is not None:
            change()
        replies, _ = capacity.await_replies(editor.peer, [number], self.args.timeout)
        callbacks = list(editor.peer.callbacks)
        if change is not None:
            return replies.get(number), callbacks
        if not callbacks:
            return None, f"the command sent no proposal: {replies.get(number)}"
        return callbacks[-1].get("edit"), None

    def apply_and_revert(self, tree, editor, edit, checks, label, use, target):
        """Apply a proposal in the harness, check source and navigation, then restore the fixture."""
        open_before = {relative: editor.text(relative) for relative in editor.versions}
        existed = {relative for relative in tree.sources()}
        changed = apply_edit(tree.root, edit)
        try:
            for relative in changed:
                if relative in editor.versions:
                    editor.change(relative, (tree.root / relative).read_text())
                    editor.save(relative)
            editor.watched([(relative, 2 if relative in existed else 1) for relative in changed])
            built = subprocess.run(["go", "build", "./..."], cwd=tree.root, env=self.env, capture_output=True,
                                   text=True, timeout=self.args.timeout)
            checks.expect(f"{label}: applied source builds", built.returncode == 0, built.stderr[-400:])

            def follows():
                # Reloading after watched-file events is editor-side timing, so a wrong answer is retried.
                answer = editor.definition(use)
                ok = len(answer) == 1 and answer[0][0] == target[0] and (target[1] is None or answer[0][1:] == target[1:])
                return ("ok", None, True) if ok else ("error", f"answered {answer}", None)
            self.converge(follows, True, f"{label}: the editor follows the applied edit")
        finally:
            tree.git("checkout", "-q", "--", ".")
            tree.git("clean", "-q", "-f", "-d")
            for relative, text in open_before.items():
                editor.change(relative, text)
                editor.save(relative)
            editor.watched([(relative, 2 if relative in existed else 3) for relative in changed])
        porcelain = subprocess.run(["git", "-C", tree.root, "status", "--porcelain"], env=tree.env,
                                   capture_output=True, text=True, timeout=60).stdout.strip()
        checks.expect(f"{label}: the fixture was restored", not porcelain, porcelain)

    def stale_control(self, editor):
        """Insert a line right after asking for a command; the callback must keep the version it was computed on."""
        outcomes = []
        original = editor.text("extract.go")
        for attempt in range(STALE_ATTEMPTS):
            action = self.extract_action(editor)
            if action is None or not isinstance(action.get("command"), dict):
                outcomes.append("no-command")
                break
            edited = original.replace("package overlay\n", f"package overlay\n// attempt {attempt}\n", 1)
            old = SimpleNamespace(version=editor.versions["extract.go"], line=position(original, "func Moved", "func")["line"])
            new = SimpleNamespace(version=old.version + 1, line=position(edited, "func Moved", "func")["line"])
            message, callbacks = self.realize(editor, action, change=lambda: editor.change("extract.go", edited))
            outcomes.append(stale_outcome(message, callbacks, editor.uri("extract.go"), old, new))
            editor.change("extract.go", original)
            if outcomes[-1] in ("labeled-old", "refused", "mislabeled", "unknown-version"):
                break
        return outcomes

    def rename_race(self, editor, agent, tree):
        """Change the buffer while an attached rename runs; goplsd must refuse a result whose editor state moved."""
        outcomes = []
        original = editor.text("a.go")
        arguments = {"file": str(tree.root / "a.go"), "symbol": "Aaa", "new_name": "Renamed"}
        for attempt, delay in enumerate(RACE_DELAYS):
            edited = original.replace("package overlay\n", f"package overlay\n// race {attempt}\n", 1)
            number = capacity.send_request(agent.peer, "tools/call", {"name": "go_rename_symbol", "arguments": arguments})
            time.sleep(delay)
            editor.change("a.go", edited)
            replies, closed = capacity.await_replies(agent.peer, [number], self.args.timeout)
            if number not in replies:
                outcomes.append("closed" if closed else "none")
                break
            kind, code, _ = capacity.classify(replies[number])
            outcomes.append("ok" if kind == "ok" else code)
            editor.change("a.go", original)
            # Let the restore commit before the next attempt, so each refusal belongs to its own change.
            time.sleep(.3)
            if code == "not_ready":
                break
        return outcomes

    def edit_scope(self):
        """A rename that reaches a replaced dependency outside the checkout is refused as a whole."""
        dependency = self.work / "trees" / f"dep{self.count + 1}"
        dependency.mkdir(parents=True)
        for relative, text in DEPENDENCY.items():
            (dependency / relative).write_text(text)
        files = dict(BASE, **{
            "go.mod": f"module {MODULE}\n\ngo 1.21\n\nrequire example.test/dep v0.0.0\n\n"
                      f"replace example.test/dep => {os.path.relpath(dependency, self.work / 'trees' / f't{self.count + 1}')}\n",
            "usedep.go": USE_DEPENDENCY})
        tree = self.tree(files, name=f"t{self.count + 1}")
        checks = Checks()
        with self.service() as (directory, owned, trace):
            self.register(directory, tree.root)
            editor = self.editor(directory, owned, tree.root, "editor A", [("usedep.go", files["usedep.go"])])
            agent, _ = self.agent(directory, owned, tree.root, ["--editor-session", self.handle(directory, "editor A")["handle"]])
            before = (tree_digest(tree.root), tree_digest(dependency))
            number = capacity.send_request(editor.peer, "textDocument/rename",
                                           dict(editor.at("usedep.go", "dep.Thing", "Thing"), newName="Other"))
            replies, _ = capacity.await_replies(editor.peer, [number], self.args.timeout)
            reply = replies.get(number) or {}
            error = reply.get("error") or {}
            checks.expect("an out-of-scope LSP rename is refused as a whole by the edit guard",
                          error.get("code") == -32603 and "workspace/version validation" in str(error.get("message")),
                          error or (reply.get("result") and edit_entries(reply["result"])))
            refusals = {}
            for label, arguments in (
                    ("proposal", {"file": str(tree.root / "usedep.go"), "symbol": "Wrap.Box", "new_name": "Other"}),
                    ("target", {"file": str(dependency / "thing.go"), "symbol": "Thing", "new_name": "Other"})):
                source, code, text = tool_failure(agent.call_tool("go_rename_symbol", arguments))
                refusals[label] = {"source": source, "code": code, "text": text}
            proposal, target = refusals["proposal"], refusals["target"]
            if proposal["source"] != "native":
                checks.expect("an attached MCP rename whose proposal leaves the checkout is refused with "
                              "permission_denied", permission_refused(proposal), proposal)
            checks.expect("an attached MCP rename of a file outside the checkout is refused with permission_denied",
                          permission_refused(target), target)
            checks.expect("nothing was written", (tree_digest(tree.root), tree_digest(dependency)) == before)
            status, reason = checks.verdict()
            if status == "PASS" and proposal["source"] == "native":
                # gopls failed the rename itself, so the guard never saw an out-of-scope proposal.
                status, reason = "BLOCKED", f"gopls failed the in-checkout rename before the guard ran: {proposal['text']}"
            return {"status": status, "reason": reason, "checks": checks.items, "mcpRefusals": refusals,
                    "runtime": trace.record()}

    def reconnect(self):
        """Old editor handles fail after a disconnect and a backend restart; they never reach B or a new epoch."""
        tree = self.tree()
        checks = Checks()
        with self.service() as (directory, owned, trace):
            self.register(directory, tree.root)
            editor_a = self.editor(directory, owned, tree.root, "editor A", [("a.go", TEXT_A)])
            self.editor(directory, owned, tree.root, "editor B", [("a.go", TEXT_B)])
            first = self.handle(directory, "editor A")
            agent_a, _ = self.agent(directory, owned, tree.root, ["--editor-session", first["handle"]])
            agent_b, _ = self.agent(directory, owned, tree.root,
                                    ["--editor-session", self.handle(directory, "editor B")["handle"]])
            editor_a.close()
            self.await_editor_gone(directory, first["handle"])
            kind, code, seen = agent_a.search("Only")
            checks.expect("the disconnected editor's agent gets stale_generation", kind == "error" and code == "stale_generation",
                          seen if kind == "ok" else [kind, code])
            late, refusal = self.agent(directory, owned, tree.root, ["--editor-session", first["handle"]], refused_ok=True)
            if refusal is None:
                kind, _, seen = late.search("Only")
                checks.expect("an expired handle does not attach", False, seen)
            else:
                checks.expect("an expired handle is refused", True)
            kind, code, seen = agent_b.search("Only")
            checks.expect("editor B's agent is unaffected", kind == "ok" and seen == ["OnlyB"], seen or code)
            editor_a2 = self.editor(directory, owned, tree.root, "editor A", [("a.go", TEXT_A)])
            second = self.handle(directory, "editor A")
            checks.expect("a reconnected editor gets a new handle", second["handle"] != first["handle"])
            agent_a2, _ = self.agent(directory, owned, tree.root, ["--editor-session", second["handle"]])
            kind, code, seen = agent_a2.search("Only")
            checks.expect("the new handle sees the reconnected editor", kind == "ok" and seen == ["OnlyA"], seen or code)
            epoch = (second.get("identity") or {}).get("backendEpoch")
            scale_request_path.control(self.args, directory, self.env, "backend", "restart", "--id", second["shardKey"])
            kind, code, seen = agent_a2.search("Only")
            checks.expect("an agent of a retired backend gets stale_generation", kind == "error" and code == "stale_generation",
                          seen if kind == "ok" else [kind, code])
            late, refusal = self.agent(directory, owned, tree.root, ["--editor-session", second["handle"]], refused_ok=True)
            checks.expect("a handle of a retired backend is refused", refusal is not None,
                          late.search("Only") if refusal is None else None)
            checks.expect("the backend restart disconnected the editor", self.disconnected(editor_a2))
            editor_a2.close()
            self.editor(directory, owned, tree.root, "editor A3", [("a.go", TEXT_A)])
            third = self.handle(directory, "editor A3")
            checks.expect("a new connection gets a new backend epoch",
                          (third.get("identity") or {}).get("backendEpoch") not in (None, epoch),
                          (third.get("identity") or {}).get("backendEpoch"))
            status, reason = checks.verdict()
            return {"status": status, "reason": reason, "checks": checks.items, "runtime": trace.record()}

    def await_editor_gone(self, directory, handle):
        deadline = time.monotonic() + RECOVERY_SECONDS
        while any(row.get("handle") == handle for row in editor_rows(self.args, directory, self.env)):
            if time.monotonic() > deadline:
                raise navigation.CandidateFailure("a closed editor stayed listed beyond the recovery budget")
            time.sleep(.2)

    def disconnected(self, editor):
        try:
            editor.peer.call("workspace/symbol", {"query": "Only"})
        except (EOFError, OSError, scale.RPCError):
            return True
        except TimeoutError:
            return False
        return False

    def hybrid_fallback(self):
        """An indexed query stays indexed; a preregistered unsupported query falls back to native with the same scope."""
        excluded = self.tree(dict(BASE, **TESTS))
        included = self.tree(dict(BASE, **TESTS))
        checks, answers = Checks(), {}
        with self.service() as (directory, owned, trace):
            self.register(directory, excluded.root, tests=False)
            self.register(directory, included.root, tests=True)
            goos, goarch = self.env["GOOS"], self.env["GOARCH"]
            for label, tree, tests in (("tests excluded", excluded, False), ("tests included", included, True)):
                hybrid, _ = self.agent(directory, owned, tree.root,
                                       ["--root", tree.root, "--hybrid", "--profile", "default"])
                scope = "included" if tests else "excluded"
                name, arguments = navigation_request(tree.root, USE_AAA)
                answer = hybrid_answer(hybrid.tool(name, arguments)[0], tree.root)
                answers[f"{label}: indexed"] = answer
                checks.expect(f"{label}: a supported query stays indexed",
                              answer.get("engine") == "shared-index" and answer.get("locations") == [("a.go", 2, 5)]
                              and answer["scope"].get("testScope") == scope and answer["scope"].get("goos") == goos
                              and answer["scope"].get("goarch") == goarch and answer.get("generation"), answer)
                oracle = self.editor(directory, owned, tree.root, f"oracle {label}")
                native = {include: oracle.references(USE_READ, include) for include in (True, False)}
                checks.expect(f"{label}: the fixture distinguishes the declaration flag", native[True] != native[False],
                              native)
                for include in (True, False):
                    name, arguments = navigation_request(tree.root, USE_READ, references=True, include=include)
                    answer = hybrid_answer(hybrid.tool(name, arguments)[0], tree.root)
                    answers[f"{label}: fallback include={include}"] = answer
                    if not tests:
                        # docs/unified-mcp-contract.md: test files make the excluded native scope unprovable.
                        checks.expect(f"{label}: an unsupported query keeps its explicit refusal (include={include})",
                                      answer.get("code") == "unsupported_index_query", answer)
                        continue
                    checks.expect(f"{label}: fallback matches native references (include={include})",
                                  answer.get("engine") == navigation.fallback_engine(self.args.engine)
                                  and answer.get("coverage") == "native-workspace"
                                  and answer.get("locations") == native[include]
                                  and answer["scope"].get("testScope") == scope
                                  and answer["scope"].get("goos") == goos and answer.get("generation"),
                                  {"answer": answer, "native": native[include]})
            status, reason = checks.verdict()
            return {"status": status, "reason": reason, "checks": checks.items, "answers": answers,
                    "runtime": trace.record()}

    def hybrid_interruptions(self):
        """Interrupt a loading fallback, then verify the exact references on a live context."""
        if os.name == "nt":
            raise Blocked("the go barrier needs a POSIX shell")
        rows, checks = {}, Checks()
        interruption = "context-close" if self.args.engine else "backend-failure"
        for case in ("cancel", "deadline", interruption):
            barrier = capacity.Barrier(self.work / f"barrier-{case}", self.args.go, self.env, hold="-deps=true")
            tree = self.tree(BASE)
            drained = None
            held, closed, outcome, killed, late = False, True, ("none", None, None), None, None
            # A killed backend is restarted and its load held again, so that case also needs a short deadline.
            timeout = DEADLINE_SECONDS if case in ("deadline", "backend-failure") else None
            with self.service(request_timeout=timeout) as (directory, owned, trace):
                try:
                    self.register(directory, tree.root, tests=True, go=barrier.go)
                    selection = ["--root", tree.root, "--hybrid", "--profile", "default"]
                    hybrid, _ = self.agent(directory, owned, tree.root, selection)
                    name, arguments = navigation_request(tree.root, USE_READ, references=True)
                    number = capacity.send_request(hybrid.peer, "tools/call", {"name": name, "arguments": arguments})
                    deadline = time.monotonic() + RECOVERY_SECONDS
                    while not barrier.held() and time.monotonic() < deadline:
                        time.sleep(.1)
                    held = bool(barrier.held())
                    if case == "cancel":
                        hybrid.peer.send(method="notifications/cancelled", params={"requestId": number, "reason": "acceptance"})
                    elif case == "context-close":
                        drained = self.close_fallback(directory)
                    elif case == "backend-failure":
                        killed = self.kill_backends(directory)
                        if not killed:
                            raise Blocked("no backend process of the owned service was found to stop")
                    replies, closed = capacity.await_replies(hybrid.peer, [number], 3 * DEADLINE_SECONDS)
                    outcome = capacity.classify(replies[number]) if number in replies else ("none", None, None)
                    loads = len(barrier.lines())
                finally:
                    barrier.release()
                released = not closed and capacity.await_released(self.args, directory, self.env, RECOVERY_SECONDS)
                follow, retired = None, None
                if not closed:
                    # Keep watching the interrupted request: a late success must not go unseen.
                    again = capacity.send_request(hybrid.peer, "tools/call", {"name": name, "arguments": arguments})
                    replies, closed = capacity.await_replies(hybrid.peer, [again], self.args.timeout, watched=[number])
                    if number in replies:
                        late = capacity.classify(replies[number])
                    follow = hybrid_answer(capacity.classify(replies[again]) if again in replies else ("none", None, None),
                                           tree.root)
                    if case == "context-close":
                        # Closing the context also retires the indexed binding on this stream.
                        retired = follow
                        fresh, _ = self.agent(directory, owned, tree.root, selection)
                        follow = hybrid_answer(fresh.tool(name, arguments)[0], tree.root)
                rows[case] = {"heldLoads": held, "outcome": outcome[:2], "late": late and late[:2], "released": released,
                              "killedBackends": killed,
                              "followUp": follow,
                              "listCalls": loads, "runtime": trace.record()}
                if drained is not None:
                    rows[case]["closedContext"] = drained
                    rows[case]["retiredClient"] = retired
            checks.expect(f"{case}: the keeper load was held", held)
            checks.expect(f"{case}: no result was returned", outcome[0] != "ok" and (late or ("none",))[0] != "ok",
                          {"outcome": outcome[:2], "late": late and late[:2]})
            if case == "deadline":
                checks.expect("deadline: the request failed with a typed timeout", outcome[1] == "timeout", outcome[:2])
            if case == "context-close":
                checks.expect("context-close: the pending request belongs to a stale generation",
                              drained and outcome[:2] == ("error", "stale_generation"), outcome[:2])
                checks.expect("context-close: the retired client cannot query the new context",
                              (retired or {}).get("code") == "stale_generation", retired)
            if case == "backend-failure":
                checks.expect("backend-failure: a typed backend failure or timeout",
                              outcome[0] == "error" and outcome[1] in ("backend_failure", "timeout"), outcome[:2])
            checks.expect(f"{case}: the stream stayed open", not closed)
            checks.expect(f"{case}: the request was released", released)
            checks.expect(f"{case}: a later fallback recovers", recovered_fallback(follow, self.args.engine), follow)
        status, reason = checks.verdict()
        return {"status": status, "reason": reason, "checks": checks.items, "cases": rows,
                "limits": {"requestSeconds": DEADLINE_SECONDS}}

    def close_fallback(self, directory):
        """Close the one embedded fallback context while its initial load is held."""
        control = scale_request_path.control
        manager = control(self.args, directory, self.env, "status")["manager"]
        contexts = [row for row in manager.get("contexts") or [] if not row.get("indexed")]
        if len(contexts) != 1 or not contexts[0].get("contextId"):
            raise Blocked("expected one embedded context during fallback")
        action = control(self.args, directory, self.env, "context", "close", "--id", contexts[0]["contextId"])
        if action.get("action") != "drained":
            raise Blocked("the embedded context was not drained")
        return contexts[0]["contextId"]

    def kill_backends(self, directory):
        """Kill the owned service's direct backend children, found from its own process tree."""
        table = subprocess.run(["ps", "-A", "-o", "pid=,ppid=,command="], capture_output=True, text=True,
                               timeout=30).stdout
        rows = [line.split(None, 2) for line in table.splitlines() if len(line.split(None, 2)) == 3]
        services = {int(pid) for pid, _, command in rows
                    if command.startswith(str(self.args.broker) + " serve ") and f"--runtime-dir {directory} " in command + " "}
        if len(services) != 1:
            raise Blocked(f"expected one owned service process, found {len(services)}")
        killed = 0
        for pid, ppid, command in rows:
            if int(ppid) in services and os.path.realpath(command.split()[0]) == os.path.realpath(self.args.backend):
                os.kill(int(pid), 9)
                killed += 1
        return killed

    def strict_batch(self):
        """A mixed strict batch fails as a whole; an index-only hybrid client holds no native keeper."""
        tree = self.tree(BASE)
        checks = Checks()
        with self.service() as (directory, owned, trace):
            self.register(directory, tree.root, tests=True)
            hybrid, _ = self.agent(directory, owned, tree.root, ["--root", tree.root, "--hybrid", "--profile", "default"])
            indexed, _ = self.agent(directory, owned, tree.root, ["--root", tree.root, "--indexed"])
            sources = tree.sources()
            mixed = [("definition",) + USE_AAA, ("references",) + USE_READ]
            codes = {}
            for label, agent in (("hybrid", hybrid), ("indexed", indexed)):
                request = freshness.request(tree.root, sources, mixed)
                (kind, code, result), _ = agent.tool(request["name"], request["arguments"])
                codes[label] = code
                checks.expect(f"{label}: a mixed strict batch fails as a whole with a typed error",
                              kind == "error" and isinstance(code, str),
                              code if kind != "ok" else (result or {}).get("structuredContent"))
            name, arguments = navigation_request(tree.root, USE_AAA)
            answer = hybrid_answer(hybrid.tool(name, arguments)[0], tree.root)
            checks.expect("the hybrid client still answers indexed queries", answer.get("engine") == "shared-index", answer)
            contexts = scale_request_path.control(self.args, directory, self.env, "status")["manager"].get("contexts") or []
            native = [row for row in contexts if not row.get("indexed")]
            checks.expect("an index-only hybrid client holds no native keeper", not native,
                          [{key: row.get(key) for key in ("state", "clients")} for row in native])
            status, reason = checks.verdict()
            return {"status": status, "reason": reason, "checks": checks.items, "batchCodes": codes,
                    "runtime": trace.record()}


def run(args, work, result):
    env = scale.environment(work / "env", args.go, offline=True)
    Path(env["HOME"]).mkdir(parents=True)
    goos, goarch = scale.run(args.go, "env", "GOOS", "GOARCH", env=env, timeout=args.timeout).split()
    env = capacity.fixture_env(dict(env, GOOS=goos, GOARCH=goarch))
    scenarios = Scenarios(args, env, work)
    methods = {"overlay-isolation": scenarios.overlay_isolation, "edit-proposals": scenarios.edit_proposals,
               "edit-scope": scenarios.edit_scope, "reconnect": scenarios.reconnect,
               "hybrid-fallback": scenarios.hybrid_fallback, "hybrid-interruptions": scenarios.hybrid_interruptions,
               "strict-batch": scenarios.strict_batch}
    freshness.run_scenarios(args, result, methods, lifetimes={"hybrid-interruptions": 3})
    result.update(system=runtime.observed_system(args.go, work), artifactStore="off",
                  limits={"recoverySeconds": RECOVERY_SECONDS, "deadlineSeconds": DEADLINE_SECONDS,
                          "staleAttempts": STALE_ATTEMPTS})


def main(argv):
    return freshness.fixture_main(argv, __doc__, "si-overlay-", SCENARIOS, RECOVERY_SECONDS, run)


if __name__ == "__main__":
    raise SystemExit(main(__import__("sys").argv[1:]))
