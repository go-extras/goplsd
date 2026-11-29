#!/usr/bin/env python3
"""Compare exact backends with cold, same-root and sibling-root startup on Ptah."""

import argparse
from pathlib import Path
import tempfile
import time
from types import SimpleNamespace
from urllib.parse import urlparse
from urllib.request import url2pathname

import scale
from scale_worktrees import REVISION, counters, failure, ms

TARGET = "internal/cli/root/root.go"


def definition(peer, root):
    file = root / "cmd/ptah/main.go"
    lines = file.read_text(encoding="utf-8").splitlines()
    index, line = next((index, line) for index, line in enumerate(lines) if "root.Execute()" in line)
    result = peer.call("textDocument/definition", {"textDocument": {"uri": file.as_uri()},
                                                   "position": {"line": index, "character": line.index("Execute") + 1}})
    normalized = []
    for item in result:
        path = Path(url2pathname(urlparse(item["uri"]).path)).relative_to(root).as_posix()
        normalized.append([path, item["range"]])
    if len(normalized) != 1 or normalized[0][0] != TARGET:
        raise ValueError("definition failed its rooted semantic reference")
    return normalized


def observe(binary, env, root, cache, timeout):
    arguments = SimpleNamespace(backend=binary, timeout=timeout)
    launch = dict(env, GOPLSCACHE=str(cache))
    start = time.monotonic_ns()
    cpu = counters("cpu.stat")["usage_usec"]
    try:
        with scale.lsp(arguments, launch, root, "independent", root, None) as peer:
            handshake, ready = peer.initialize(root, scale.profile(root))
            entered = time.monotonic_ns()
            locations = definition(peer, root)
            row = {"state": "complete", "initializeMs": handshake, "workspaceReadyMs": ready,
                   "semanticMs": ms(entered), "validatedReadyMs": ms(start), "locations": locations,
                   "cpuSeconds": (counters("cpu.stat")["usage_usec"] - cpu) / 1e6}
            # Allow background writes to settle only after timing.
            time.sleep(0.5)
    except scale.MEASUREMENT_ERRORS as exc:
        row = {"state": "failed", **failure(exc)}
    row["typerefRecords"] = len(list(cache.rglob("*-typerefs")))
    return row


def run(args):
    roots = [args.worktrees / name for name in ("w001", "w002")]
    for root in roots:
        if scale.git(root, "rev-parse", "HEAD", env=None) != REVISION or scale.git(root, "status", "--porcelain", env=None):
            raise ValueError("a worktree differs from the pinned Ptah revision")
    env = scale.environment(args.prepared, args.go, offline=True)
    versions = (("baseline", args.baseline), ("candidate", args.candidate))
    report = {"format": 1, "kind": args.kind, "revision": REVISION, "go": scale.run(args.go, "version", env=env),
              "tools": {key: {"sha256": scale.digest(value), "version": scale.run(value, "version", env=env)} for key, value in versions},
              "orderPolicy": "Alternate the first binary across trials. Isolate each binary's persistent cache.",
              "observations": []}
    for trial in range(args.trials):
        for order, (name, binary) in enumerate(versions if trial % 2 == 0 else versions[::-1], start=1):
            with tempfile.TemporaryDirectory(prefix="gd-startup-", ignore_cleanup_errors=True) as scratch:
                cache = Path(scratch)
                for stage, root in (("cold_root", roots[0]), ("same_root", roots[0]), ("sibling_root", roots[1])):
                    row = observe(binary, env, root, cache, args.timeout)
                    report["observations"].append(dict(row, binary=name, stage=stage, trial=trial, executionOrder=order))
                    scale.dump(args.output, report)
                    print(f"{args.kind} {trial} {name} {stage} {row['state']}", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--worktrees", type=Path, required=True)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--go", type=scale.absolute_program, default=scale.absolute_program("go"))
    parser.add_argument("--baseline", type=scale.absolute_program, required=True)
    parser.add_argument("--candidate", type=scale.absolute_program, required=True)
    parser.add_argument("--kind", choices=("warm-load", "typerefs"), required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=120)
    parser.add_argument("--trials", type=int, default=3)
    args = parser.parse_args()
    if args.output.exists() or not 1 <= args.trials <= 5:
        parser.error("select a new output file and 1–5 trials")
    args.go = scale.resolve_go(args.go)
    run(args)


if __name__ == "__main__":
    main()
