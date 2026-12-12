#!/usr/bin/env python3
"""Measure the live heap that each identical worktree adds to one gopls process.

The probe starts one backend listening on a Unix socket and opens one LSP
session per worktree, as the broker's editor path does. After each session's
initial load it opens two files, waits for background work to settle and
records the process RSS and gopls.mem_stats, which collects garbage first.
The worktrees must be prepared by the caller, for example as copies of one
checkout. See docs/shared-engine-architecture.md.
"""

import argparse
import json
import os
import pathlib
import socket
import subprocess
import sys
import tempfile
import time


class Session:
    def __init__(self, path, root):
        self.socket = socket.socket(socket.AF_UNIX)
        self.socket.connect(path)
        self.stream = self.socket.makefile("rwb")
        self.next_id = 0
        self.root = root

    def send(self, message):
        body = json.dumps(message).encode()
        self.stream.write(b"Content-Length: %d\r\n\r\n" % len(body) + body)
        self.stream.flush()

    def receive(self):
        length = 0
        while True:
            line = self.stream.readline().strip()
            if not line:
                break
            if line.lower().startswith(b"content-length:"):
                length = int(line.split(b":")[1])
        return json.loads(self.stream.read(length))

    def call(self, method, params):
        self.next_id += 1
        wanted = self.next_id
        self.send({"jsonrpc": "2.0", "id": wanted, "method": method, "params": params})
        while True:
            message = self.receive()
            if message.get("id") == wanted and "method" not in message:
                if "error" in message:
                    raise RuntimeError(f"{method}: {message['error']}")
                return message.get("result")
            if "method" in message and "id" in message:
                result = None
                if message["method"] == "workspace/configuration":
                    result = [{}] * len(message["params"]["items"])
                self.send({"jsonrpc": "2.0", "id": message["id"], "result": result})

    def initialize(self, query):
        uri = pathlib.Path(self.root).as_uri()
        self.call("initialize", {"processId": None, "rootUri": uri, "workspaceFolders": [{"uri": uri, "name": "probe"}],
                                 "capabilities": {"workspace": {"configuration": True}}})
        self.send({"jsonrpc": "2.0", "method": "initialized", "params": {}})
        # A workspace-wide request waits for the initial load.
        self.call("workspace/symbol", {"query": query})

    def open(self, relative):
        path = os.path.join(self.root, relative)
        with open(path, encoding="utf-8") as source:
            text = source.read()
        self.send({"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": {"textDocument": {
            "uri": pathlib.Path(path).as_uri(), "languageId": "go", "version": 1, "text": text}}})
        self.call("textDocument/hover", {"textDocument": {"uri": pathlib.Path(path).as_uri()}, "position": {"line": 0, "character": 8}})


def rss_mib(pid):
    return int(subprocess.check_output(["ps", "-o", "rss=", "-p", str(pid)]).strip()) // 1024


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--backend", required=True, help="absolute path of the qualified gopls")
    parser.add_argument("--worktree", action="append", required=True, help="identical worktree; repeat in order")
    parser.add_argument("--open", action="append", default=[], help="file to open in each session, relative to its root")
    parser.add_argument("--query", default="main", help="workspace/symbol query that waits for the initial load")
    parser.add_argument("--settle", type=float, default=15, help="seconds to wait after each session")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="gp-") as runtime:
        path = os.path.join(runtime, "s")
        env = dict(os.environ, GOFLAGS="-mod=readonly", GOTOOLCHAIN="local", GOPROXY="off")
        backend = subprocess.Popen([args.backend, "-listen=unix;" + path, "-listen.timeout=1h"], env=env,
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            for _ in range(200):
                if os.path.exists(path):
                    break
                time.sleep(0.05)
            print(json.dumps({"sessions": 0, "rssMiB": rss_mib(backend.pid)}), flush=True)
            sessions = []
            for count, root in enumerate(args.worktree, start=1):
                session = Session(path, os.path.abspath(root))
                started = time.monotonic()
                session.initialize(args.query)
                loaded = time.monotonic() - started
                for relative in args.open:
                    session.open(relative)
                time.sleep(args.settle)
                stats = session.call("workspace/executeCommand", {"command": "gopls.mem_stats", "arguments": []}) or {}
                sessions.append(session)
                print(json.dumps({"sessions": count, "loadSeconds": round(loaded, 2), "rssMiB": rss_mib(backend.pid),
                                  "liveHeapMiB": stats.get("HeapAlloc", 0) >> 20, "heapInUseMiB": stats.get("HeapInUse", 0) >> 20}),
                      flush=True)
        finally:
            backend.kill()
            backend.wait()
    return 0


if __name__ == "__main__":
    sys.exit(main())
