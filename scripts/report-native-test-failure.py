#!/usr/bin/env python3
"""Show failures from a Go JSON test log before the native CI step exits."""

import argparse
from collections import deque
import json
from pathlib import Path
import sys


def events(path):
    with path.open(encoding="utf-8", errors="replace") as source:
        for line in source:
            try:
                event = json.loads(line)
            except json.JSONDecodeError:
                event = None
            yield line.rstrip("\r\n"), event if isinstance(event, dict) else {}


def report(path, output):
    failed = set()
    builds = set()
    running = set()
    interrupted = set()
    recent = deque(maxlen=100)
    for line, event in events(path):
        recent.append(line if event else json.dumps(line))
        action = event.get("Action")
        package, name = event.get("Package"), event.get("Test")
        test = (package, name)
        if action == "run":
            running.add(test)
        elif action in {"pass", "fail", "skip"}:
            running.discard(test)
        if action == "fail":
            failed.add(test)
            if name is None:
                # A process-wide panic can stop every active test without
                # producing a test-level failure event for any of them.
                interrupted.update(test for test in running if test[0] == package)
        elif action == "build-fail":
            builds.add(event.get("ImportPath"))

    if not failed and not builds:
        print("Go test exited without a structured failure event. Last log events follow.", file=output)
        for line in recent:
            print(line, file=output)
        return

    remaining = {}
    for line, event in events(path):
        test = (event.get("Package"), event.get("Test"))
        action = event.get("Action")
        if (test in failed and action in {"output", "fail"}
                or event.get("ImportPath") in builds and action in {"build-output", "build-fail"}):
            print(line, file=output)
        elif test in interrupted and action == "output":
            message = event.get("Output", "")
            if message.startswith(("panic:", "fatal error:", "signal:", "WARNING: DATA RACE")):
                remaining.setdefault(test, 60)
            if remaining.get(test, 0) > 0:
                print(line, file=output)
                remaining[test] -= 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("log", type=Path)
    args = parser.parse_args()
    sys.stdout.reconfigure(encoding="utf-8")
    report(args.log, sys.stdout)


if __name__ == "__main__":
    main()
