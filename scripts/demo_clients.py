"""JSON-RPC clients of the worktree demo: stdio, a gopls daemon socket and its MCP event stream."""

import http.client
import json
import queue
import socket
import subprocess
import threading
import time
from urllib.parse import urlsplit

import demo_workload as workload

CONTEXT_META = "go-extras.github.io/goplsd/context"


class ToolRefused(RuntimeError):
    """The server answered with an error instead of a result."""


class Connection:
    """Send requests and let one reader thread match the replies.

    Subclasses provide write(bytes), read_message() and close_stream(). The
    reader also answers what gopls asks its editor for, so the server never
    waits for a client that has nothing to do.
    """

    def __init__(self):
        self.lock = threading.Lock()
        self.waiting = {}
        self.number = 0
        self.failure = None
        self.reader = threading.Thread(target=self.read, daemon=True)

    def read(self):
        try:
            while True:
                message = self.read_message()
                now = time.monotonic()
                if "method" in message:
                    if "id" in message:
                        self.reply(message)
                    continue
                with self.lock:
                    waiter = self.waiting.pop(message.get("id"), None)
                if waiter:
                    waiter.put((now, message))
        except (OSError, EOFError, ValueError, http.client.HTTPException) as error:
            with self.lock:
                self.failure = error if str(error) else EOFError("connection closed")
                waiting, self.waiting = self.waiting, {}
            for waiter in waiting.values():
                waiter.put((time.monotonic(), None))

    def reply(self, message):
        items = (message.get("params") or {}).get("items", [])
        result = [None] * len(items) if message["method"] == "workspace/configuration" else None
        self.write(dict(jsonrpc="2.0", id=message["id"], result=result))

    def call(self, method, params, timeout):
        """Return the result and the seconds from the send to the reply."""
        waiter = queue.Queue(1)
        with self.lock:
            if self.failure:
                raise ConnectionError(str(self.failure))
            self.number += 1
            number = self.number
            self.waiting[number] = waiter
        started = time.monotonic()
        try:
            # One deadline covers the send and the reply.
            self.write(dict(jsonrpc="2.0", id=number, method=method, params=params), timeout)
            finished, message = waiter.get(timeout=max(0, started + timeout - time.monotonic()))
        except (queue.Empty, TimeoutError):
            with self.lock:
                self.waiting.pop(number, None)
            raise TimeoutError(f"no reply to {method} within {timeout} s") from None
        if message is None:
            raise ConnectionError(str(self.failure))
        if "error" in message:
            raise ToolRefused(str(message["error"].get("message", "error"))[:300])
        return message.get("result"), finished - started

    def notify(self, method, params):
        self.write(dict(jsonrpc="2.0", method=method, params=params))

    def initialize_mcp(self, timeout):
        self.call("initialize", {"protocolVersion": "2025-06-18", "clientInfo": {"name": "worktree-demo", "version": "1"},
                                 "capabilities": {}}, timeout)
        self.notify("notifications/initialized", {})

    def tool(self, name, arguments, timeout):
        result, elapsed = self.call("tools/call", {"name": name, "arguments": arguments}, timeout)
        if result.get("isError"):
            text = " ".join(item.get("text", "") for item in result.get("content", []))
            raise ToolRefused(text[:300])
        return result, elapsed


class Lines(Connection):
    """MCP over the pipes of a child process."""

    def __init__(self, command, env, cwd, log):
        super().__init__()
        self.process = subprocess.Popen(command, env=env, cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                        stderr=log, start_new_session=True)
        self.sending = threading.Lock()
        self.reader.start()

    def write(self, message, _timeout=None):
        with self.sending:
            self.process.stdin.write(json.dumps(message).encode() + b"\n")
            self.process.stdin.flush()

    def read_message(self):
        line = self.process.stdout.readline()
        if not line:
            raise EOFError("the MCP process closed its output")
        return json.loads(line)

    def close(self):
        try:
            self.process.stdin.close()
        except OSError:
            pass
        try:
            self.process.wait(10)
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait(10)
        self.reader.join(10)
        self.process.stdout.close()


class Editor(Connection):
    """One LSP session in a shared gopls daemon. It keeps the view of a worktree alive."""

    def __init__(self, path, timeout):
        super().__init__()
        self.socket = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.socket.settimeout(timeout)
        self.socket.connect(str(path))
        self.socket.settimeout(None)
        self.stream = self.socket.makefile("rb")
        self.sending = threading.Lock()
        self.reader.start()

    def write(self, message, _timeout=None):
        data = json.dumps(message).encode()
        with self.sending:
            self.socket.sendall(b"Content-Length: %d\r\n\r\n" % len(data) + data)

    def read_message(self):
        length = None
        while line := self.stream.readline():
            if line == b"\r\n":
                break
            name, _, value = line.partition(b":")
            if name.lower() == b"content-length":
                length = int(value)
        if length is None:
            raise EOFError("the gopls daemon closed the session")
        return json.loads(self.stream.read(length))

    def open(self, root, timeout):
        """Open the worktree and return the identity of its session."""
        # A gopls forwarder asks the same before it relays an editor.
        session, _ = self.call("gopls/handshake", {}, timeout)
        uri = root.as_uri()
        self.call("initialize", {"processId": None, "rootUri": uri, "workspaceFolders": [{"uri": uri, "name": root.name}],
                                 "capabilities": {"workspace": {"configuration": True}}}, timeout)
        self.notify("initialized", {})
        # gopls creates the view when it handles the notification. A request after it waits for that.
        self.call("workspace/executeCommand", {"command": "gopls.views", "arguments": []}, timeout)
        return session["sessionID"]

    def close(self):
        try:
            self.call("shutdown", None, 10)
            self.notify("exit", None)
        except (OSError, TimeoutError, ToolRefused):
            pass
        try:
            self.socket.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        self.reader.join(10)
        self.stream.close()
        self.socket.close()


class Events(Connection):
    """MCP over HTTP with server-sent events, as the gopls daemon serves it."""

    def __init__(self, url, timeout):
        super().__init__()
        target = urlsplit(url)
        self.address = (target.hostname, target.port)
        self.incoming = http.client.HTTPConnection(*self.address, timeout=timeout)
        self.incoming.request("GET", target.path, headers={"Accept": "text/event-stream"})
        # The connection gives its socket away when the reply has no end.
        self.wire = self.incoming.sock
        self.stream = self.incoming.getresponse()
        if self.stream.status != 200:
            raise ConnectionError(f"the MCP endpoint answered {self.stream.status}")
        kind, data = self.event()
        if kind != "endpoint":
            raise ConnectionError("the MCP event stream has no endpoint")
        self.endpoint = data
        # The stream stays open without traffic. Calls have their own deadlines.
        self.wire.settimeout(None)
        self.outgoing, self.timeout = http.client.HTTPConnection(*self.address, timeout=timeout), timeout
        self.sending = threading.Lock()
        self.reader.start()

    def event(self):
        kind, data = "message", []
        while line := self.stream.readline():
            line = line.rstrip(b"\r\n").decode()
            if not line:
                if data:
                    return kind, "\n".join(data)
                kind = "message"
            elif line.startswith("event:"):
                kind = line[6:].strip()
            elif line.startswith("data:"):
                data.append(line[5:].removeprefix(" "))
        raise EOFError("the MCP event stream ended")

    def read_message(self):
        return json.loads(self.event()[1])

    def write(self, message, timeout=None):
        with self.sending:
            self.outgoing.timeout = timeout or self.timeout
            if self.outgoing.sock:
                self.outgoing.sock.settimeout(self.outgoing.timeout)
            try:
                self.outgoing.request("POST", self.endpoint, json.dumps(message), {"Content-Type": "application/json"})
                response = self.outgoing.getresponse()
                response.read()
            except BaseException:
                self.outgoing.close()  # The next message opens a new connection.
                raise
            if response.status not in (200, 202):
                raise ConnectionError(f"the MCP endpoint answered {response.status}")

    def close(self):
        self.outgoing.close()
        try:
            self.wire.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        self.reader.join(10)
        self.stream.close()
        self.incoming.close()


class SharedClient:
    """An agent of the shared gopls daemon."""

    def __init__(self, daemon, address, root, timeout):
        self.root = root
        self.editor = Editor(daemon, timeout)
        try:
            session = self.editor.open(root, timeout)
            self.mcp = Events(f"http://{address}/sessions/{session}", timeout)
            self.mcp.initialize_mcp(timeout)
        except BaseException:
            self.close()
            raise

    def references(self, probe, timeout):
        result, elapsed = self.mcp.tool("go_symbol_references", {"file": str(self.root / probe["file"]), "symbol": probe["symbol"]}, timeout)
        text = "".join(item.get("text", "") for item in result["content"])
        rows = [[workload.relative(self.root, path), line] for path, line in workload.native_references(text)]
        return rows, elapsed

    def saved(self, paths):
        # gopls relies on its editor to report changed files.
        self.editor.notify("workspace/didChangeWatchedFiles", {"changes": [{"uri": path.as_uri(), "type": 2} for path in paths]})

    def close(self):
        if hasattr(self, "mcp"):
            self.mcp.close()
        self.editor.close()


class IndexedClient:
    """An agent of the goplsd service."""

    def __init__(self, command, env, root, log, timeout):
        self.root = root
        self.mcp = Lines(command, env, root, log)
        try:
            self.mcp.initialize_mcp(timeout)
        except BaseException:
            self.close()
            raise

    def references(self, probe, timeout):
        offset, _, _ = workload.point(self.root, probe)
        result, elapsed = self.mcp.tool("goplsd_index_references", {
            "uri": (self.root / probe["file"]).as_uri(), "byteOffset": offset, "includeDeclaration": True}, timeout)
        payload = result.get("structuredContent") or {}
        context = (result.get("_meta") or {}).get(CONTEXT_META) or {}
        if context.get("fresh") is not True or payload.get("coverage") != "complete":
            raise ToolRefused("the indexed answer is not marked fresh and complete")
        prefix = self.root.as_uri() + "/"
        rows = []
        for item in payload["locations"]:
            start, end = item["range"]["start"], item["range"]["end"]
            uri = item["uri"]
            rows.append([uri[len(prefix):] if uri.startswith(prefix) else None,
                         start["line"], start["character"], end["line"], end["character"]])
        return rows, elapsed

    def saved(self, paths):
        """goplsd checks the files itself."""

    def close(self):
        self.mcp.close()
