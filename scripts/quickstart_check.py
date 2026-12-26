#!/usr/bin/env python3
"""Run the quick start of the README as written and ask the installed service a question."""

import argparse
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import tempfile
import threading
import time

ROOT = Path(__file__).resolve().parents[1]
DOWNLOADS = "https://github.com/go-extras/goplsd/releases/download/$v"
MACHINES = {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}


def quick_start(readme):
    """Return the install script and the command for MCP clients."""
    section, = re.findall(r"^## Quick start\n(.*?)^##+ ", readme, re.M | re.S)
    blocks = re.findall(r"^```(\w+)\n(.*?)^```$", section, re.M | re.S)
    script = next(body for lang, body in blocks if lang == "sh")
    client = json.loads(next(body for lang, body in blocks if lang == "json"))
    return script, client


def for_host(script, target, archives=None):
    """Select the target and, before a publication, local archives."""
    script, count = re.subn(r"^(v=v\S+ t=)\S+$", r"\g<1>" + target, script, flags=re.M)
    if count != 1 or script.count(DOWNLOADS) != 2:
        raise ValueError("the quick start does not select one version and two downloads")
    if archives is not None:
        script = script.replace(DOWNLOADS, archives.resolve(strict=True).as_uri())
    return script


def ask(command, root, name, arguments, timeout):
    """Call one tool through a new connection, as an agent does."""
    process = subprocess.Popen(command, cwd=root, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    timer = threading.Timer(timeout, process.kill)
    timer.start()
    try:
        def send(**message):
            process.stdin.write(json.dumps(dict(message, jsonrpc="2.0")) + "\n")
            process.stdin.flush()

        def result(number):
            for line in process.stdout:
                message = json.loads(line)
                if message.get("id") == number and "method" not in message:
                    return message["result"]
            raise RuntimeError("the connection ended without an answer")

        send(id=1, method="initialize", params={"protocolVersion": "2025-11-25", "capabilities": {},
                                                "clientInfo": {"name": "quick-start", "version": "1"}})
        result(1)
        send(method="notifications/initialized")
        send(id=2, method="tools/call", params={"name": name, "arguments": arguments})
        answer = result(2)
        text = "\n".join(item.get("text", "") for item in answer["content"])
        if answer.get("isError"):
            raise RuntimeError(f"{name} failed: {text}")
        return text
    finally:
        process.stdin.close()
        process.wait()
        timer.cancel()


def ask_until_complete(question, timeout, pause=1):
    """Repeat a question while the project loads, as a partial answer asks for."""
    end = time.monotonic() + timeout
    while True:
        left = end - time.monotonic()
        answer = question(max(left, 1))
        if "PARTIAL" not in answer or left <= pause:
            return answer
        time.sleep(pause)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archives", type=Path, help="directory with the archives of a candidate that is not published")
    parser.add_argument("--timeout", type=int, default=300)
    args = parser.parse_args()
    target = f"{platform.system().lower()}_{MACHINES[platform.machine().lower()]}"
    script, client = quick_start((ROOT / "README.md").read_text(encoding="utf-8"))
    broker = Path.home() / ".local" / "bin" / "goplsd"
    if broker.exists():
        raise ValueError("this check needs a machine without goplsd, so that a failed step cannot use an old file")
    with tempfile.TemporaryDirectory() as work:
        work = Path(work).resolve()
        subprocess.run(["bash", "-euxo", "pipefail", "-c", for_host(script, target, args.archives)], cwd=work, check=True)
        root = work / "example"
        root.mkdir()
        (root / "go.mod").write_text("module example.com/quickstart\n\ngo 1.27\n", encoding="utf-8")
        (root / "main.go").write_text("package main\n\nfunc main() { greet() }\n\nfunc greet() {}\n", encoding="utf-8")
        subprocess.run(["git", "init", "-q"], cwd=root, check=True)
        if client["command"] != "/Users/you/.local/bin/goplsd":
            raise ValueError("the README names another path for MCP clients")
        answer = ask_until_complete(lambda timeout: ask([broker, *client["args"]], root, "go_symbol_references",
                                                        {"symbol": "greet"}, timeout), args.timeout)
        print(answer)
        if "func main() { greet() }" not in answer or "PARTIAL" in answer:
            raise ValueError("the service did not find the call")
        subprocess.run([broker, "daemon", "doctor", "--json"], check=True)


if __name__ == "__main__":
    main()
