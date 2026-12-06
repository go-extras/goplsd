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
    recent = deque(maxlen=100)
    for line, event in events(path):
        recent.append(line if event else json.dumps(line))
        if event.get("Action") == "fail":
            failed.add((event.get("Package"), event.get("Test")))
        elif event.get("Action") == "build-fail":
            builds.add(event.get("ImportPath"))

    if not failed and not builds:
        print("Go test exited without a structured failure event. Last log events follow.", file=output)
        for line in recent:
            print(line, file=output)
        return

    for line, event in events(path):
        test = (event.get("Package"), event.get("Test"))
        action = event.get("Action")
        if (test in failed and action in {"output", "fail"}
                or event.get("ImportPath") in builds and action in {"build-output", "build-fail"}):
            print(line, file=output)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("log", type=Path)
    args = parser.parse_args()
    sys.stdout.reconfigure(encoding="utf-8")
    report(args.log, sys.stdout)


if __name__ == "__main__":
    main()
