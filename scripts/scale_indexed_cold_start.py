#!/usr/bin/env python3
"""Measure one cold indexed attach and an optional same-daemon retry."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import tempfile
import time

import scale
import scale_indexed_mcp as benchmark
import scale_shared_index as shared
import scale_request_path
import shared_index_oracle as oracle


def milliseconds(start):
    return (time.monotonic_ns() - start) / 1e6


def cgroup_value(name):
    path = Path("/sys/fs/cgroup") / name
    return path.read_text(encoding="utf-8").strip() if path.exists() else None


def filesystem_type(path):
    selected = None
    for line in Path("/proc/self/mountinfo").read_text(encoding="utf-8").splitlines():
        left, right = line.split(" - ", 1)
        fields = left.split()
        mount = Path(fields[4].replace("\\040", " ").replace("\\134", "\\"))
        try:
            path.relative_to(mount)
        except ValueError:
            continue
        if selected is None or len(mount.parts) > len(selected[0].parts):
            selected = mount, right.split()[0]
    return selected[1] if selected else "unknown"


def initialize(peer):
    peer.number += 1
    request_id = peer.number
    started = time.monotonic_ns()
    peer.send(
        id=request_id,
        method="initialize",
        params={
            "protocolVersion": "2025-11-25",
            "clientInfo": {"name": "goplsd-cold-start", "version": "1"},
            "capabilities": {},
        },
    )
    deadline = time.monotonic() + peer.timeout
    while True:
        message = peer.receive(deadline)
        if message.get("id") == request_id and "method" not in message:
            elapsed = milliseconds(started)
            if "error" in message:
                error = message["error"]
                data = error.get("data")
                if isinstance(data, str):
                    try:
                        data = json.loads(data)
                    except json.JSONDecodeError:
                        data = None
                return {
                    "state": "error",
                    "initializeMs": elapsed,
                    "error": {
                        "code": error.get("code"),
                        "message": error.get("message"),
                        "data": data,
                    },
                }
            peer.send(method="notifications/initialized", params={})
            return {"state": "ready", "initializeMs": elapsed}
        peer.observe(message)


def answer_digest(root, results):
    normalized = []
    for locations in results:
        if not isinstance(locations, list) or not locations:
            raise ValueError("cold query returned no locations")
        spans = []
        for item in locations:
            path = oracle.location_path(item)
            try:
                relative = path.relative_to(root).as_posix()
            except ValueError:
                raise ValueError("cold query returned a foreign location") from None
            interval = item.get("targetSelectionRange") or item.get("range")
            if not isinstance(interval, dict):
                raise ValueError("cold query returned an invalid range")
            spans.append([relative, interval.get("start"), interval.get("end")])
        normalized.append(sorted(spans, key=lambda span: json.dumps(span, sort_keys=True)))
    encoded = json.dumps(normalized, sort_keys=True, separators=(",", ":")).encode()
    return hashlib.sha256(encoded).hexdigest(), [len(spans) for spans in normalized]


def query(peer, root, corpus, expected):
    fixture = oracle.query_fixture(corpus)
    probe = shared.probes(root, fixture, expected)[0]
    client = benchmark.IndexedMCP(peer, root, benchmark.INDEXED_BATCH)
    started = time.monotonic_ns()
    answer = client.query(probe)
    probe.verify(answer)
    results = [answer[operation] for operation in oracle.OPERATIONS]
    digest, counts = answer_digest(root, results)
    return {"milliseconds": milliseconds(started), "answerSHA256": digest, "locationCounts": counts}


def service_state(args, runtime, env):
    status = scale_request_path.control(args, runtime, env, "status")
    contexts = []
    for item in status["manager"].get("contexts") or []:
        context = {"state": item.get("state"), "fresh": item.get("fresh")}
        if item.get("failure"):
            failure = item["failure"]
            context["failure"] = {
                key: failure.get(key)
                for key in ("code", "message", "retryable", "stage")
                if failure.get(key) is not None
            }
        contexts.append(context)
    index = status.get("index") or {}
    return {
        "contexts": contexts,
        "initializations": (status.get("metrics") or {}).get("initializations"),
        "initializationFailures": (status.get("metrics") or {}).get("initializationFailures"),
        "metadataJobs": index.get("metadataJobs"),
        "typeChecks": index.get("typeChecks"),
        "stageNanos": index.get("stageNanos"),
    }


def attempt(args, env, runtime, root, expected, ordinal):
    command = [
        args.broker,
        "mcp",
        "--indexed",
        "--root",
        root,
        "--runtime-dir",
        runtime,
    ]
    started = time.monotonic_ns()
    row = {"ordinal": ordinal}
    try:
        with scale.process(command, env, root, "mcp-launcher", None) as process:
            peer = scale.Peer(process.stdout.fileno(), process.stdin.fileno(), args.timeout, lsp=False)
            row.update(initialize(peer))
            print(json.dumps({
                "attempt": ordinal,
                "state": row["state"],
                "initializeMs": row.get("initializeMs"),
                "error": row.get("error"),
            }, sort_keys=True), flush=True)
            if row["state"] == "ready":
                row["firstCorrect"] = query(peer, root, args.corpus, expected)
                print(json.dumps({
                    "attempt": ordinal,
                    "firstCorrect": row["firstCorrect"],
                }, sort_keys=True), flush=True)
    except scale.MEASUREMENT_ERRORS as error:
        row.update(state="harness_failure", failure=type(error).__name__)
        print(json.dumps({
            "attempt": ordinal,
            "state": row["state"],
            "failure": row["failure"],
        }, sort_keys=True), flush=True)
    row["elapsedMs"] = milliseconds(started)
    row["service"] = service_state(args, runtime, env)
    return row


def measure(args):
    fixture = oracle.verify_prepared(args.prepared, args.corpus)
    expected = json.loads(args.oracle.read_text(encoding="utf-8"))
    tools = oracle.validate_tools(args, exact=True, expected=expected["tools"])
    if (expected["tools"] != tools or expected["corpus"] != args.corpus
            or expected["manifestSHA256"] != fixture["manifestSHA256"]):
        raise ValueError("fixture, oracle, and measured tools must match")
    root = args.prepared / "w01"
    with tempfile.TemporaryDirectory(prefix="cold-index-") as scratch:
        runtime = Path(scratch).resolve()
        build_cache = runtime / "gocache"
        if args.go_build_cache == "prepared-copy":
            shutil.copytree(args.prepared / "gocache", build_cache)
        else:
            build_cache.mkdir()
        env = oracle.environment(runtime, args.go, args.prepared)
        env.update(GOCACHE=str(build_cache), GOMODCACHE=str(args.prepared / "modcache"))
        with tempfile.TemporaryFile() as log, scale_request_path.serve(args, runtime, env, log):
            config = runtime / "project.json"
            scale.dump(config, {"root": str(args.prepared / "repository"), "discovery": "git", "profiles": {
                "default": {"goos": "linux", "goarch": "amd64", "cgo": "0", "gowork": "off"},
            }})
            scale_request_path.control(args, runtime, env, "project", "add", "--config", config)
            answers = expected["variants"]["identical"]
            attempts = [attempt(args, env, runtime, root, answers, 1)]
            if args.retry:
                attempts.append(attempt(args, env, runtime, root, answers, 2))
    return {
        "format": 1,
        "corpus": args.corpus,
        "fixture": fixture,
        "brokerSHA256": scale.digest(args.broker),
        "backendSHA256": scale.digest(args.backend),
        "manifestSHA256": scale.digest(args.manifest),
        "oracleSHA256": scale.digest(args.oracle),
        "harnessSHA256": scale.digest(Path(__file__)),
        "goVersion": scale.run(args.go, "version").split()[2],
        "platform": {"os": os.uname().sysname, "arch": os.uname().machine, "logicalCPU": os.cpu_count()},
        "limits": {
            "initializationSeconds": 120,
            "requestSeconds": args.service_request_timeout or 30,
            "requestSource": "default" if args.service_request_timeout is None else "explicit",
            "clientWaitSeconds": args.timeout,
        },
        "cgroup": {
            "cpu.max": cgroup_value("cpu.max"),
            "memory.max": cgroup_value("memory.max"),
            "memory.swap.max": cgroup_value("memory.swap.max"),
        },
        "filesystem": {"prepared": filesystem_type(args.prepared)},
        "cache": {
            "semantic": "empty broker runtime",
            "goBuild": (
                "empty isolated cache"
                if args.go_build_cache == "empty"
                else "isolated copy of prepared Linux cache"
            ),
            "goModule": "prepared offline cache",
            "os": "uncontrolled",
        },
        "attempts": attempts,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("corpus", choices=oracle.manifest()["corpora"])
    parser.add_argument("--prepared", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--broker", required=True, type=scale.absolute_program)
    parser.add_argument("--backend", required=True, type=scale.absolute_program)
    parser.add_argument("--manifest", required=True, type=Path)
    parser.add_argument("--oracle", required=True, type=Path)
    parser.add_argument("--go", default="go")
    parser.add_argument("--timeout", type=int, default=240)
    parser.add_argument("--retry", action="store_true")
    parser.add_argument("--default-service-request-timeout", action="store_true",
                        help="use the service's default request budget instead of the qualified 120-second override")
    parser.add_argument("--go-build-cache", choices=("empty", "prepared-copy"), default="empty")
    args = parser.parse_args()
    if args.timeout <= 120:
        parser.error("client timeout must exceed the product's 120-second initialization limit")
    if args.output.exists():
        parser.error("select a new output file")
    args.prepared = args.prepared.resolve()
    args.manifest = args.manifest.resolve()
    args.oracle = args.oracle.resolve()
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.mode = "control"
    args.extended = False
    args.service_request_timeout = None if args.default_service_request_timeout else 120
    result = measure(args)
    scale.dump(args.output, result)
    print(json.dumps({
        "corpus": args.corpus,
        "attempts": [
            {"state": attempt["state"], "initializeMs": attempt.get("initializeMs"),
             "queryMs": (attempt.get("firstCorrect") or {}).get("milliseconds")}
            for attempt in result["attempts"]
        ],
    }, sort_keys=True))


if __name__ == "__main__":
    main()
