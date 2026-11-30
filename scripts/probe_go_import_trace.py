#!/usr/bin/env python3
"""Count Go loader operations without emitting their paths."""

import argparse
from collections import defaultdict
import json
from pathlib import Path
import re
import subprocess
import tempfile

import scale_shared_index as shared
import shared_index_oracle as oracle
from probe_go_metadata_coverage import FIELDS


def package_directories(data):
    decoder = json.JSONDecoder()
    whitespace = re.compile(r"\s*")
    text = data.decode("utf-8")
    index = whitespace.match(text).end()
    directories = set()
    while index < len(text):
        package, index = decoder.raw_decode(text, index)
        if package.get("Dir"):
            directories.add(Path(package["Dir"]))
        index = whitespace.match(text, index).end()
    return directories


def count_operations(trace, module_cache, selected):
    operations = defaultdict(set)
    events = 0
    for line in trace.decode("utf-8").splitlines():
        fields = line.split(" ", 3)
        if len(fields) == 4 and fields[1] == "gofsystrace" and fields[0].isdigit():
            events += 1
            operations[fields[2]].add(Path(fields[3]))
    if not operations["IsGoDir"]:
        raise ValueError("Go did not emit package directory probes")
    candidates = {path for path in operations["IsGoDir"] if path.is_relative_to(module_cache)}
    missing = set()
    for candidate in candidates:
        try:
            candidate.stat()
        except (FileNotFoundError, NotADirectoryError):
            missing.add(candidate)
    return {"events": events, "traceBytes": len(trace),
            "distinctPathsByOperation": {op: len(paths) for op, paths in sorted(operations.items())},
            "moduleCacheIsGoDirPaths": len(candidates), "moduleCacheIsGoDirPathsMissingAtEnd": len(missing),
            "moduleCacheIsGoDirPathsOutsideSelectedGraph": len(candidates - selected),
            "moduleCacheIsGoDirPathsOutsideSelectedGraphAndPresent": len(candidates - selected - missing)}


def observe(go, prepared, root):
    with tempfile.TemporaryDirectory(prefix="module-topology-trace-") as directory:
        run = Path(directory)
        env = oracle.environment(run, go, run)
        shared.seed_caches(prepared, run)
        profile = oracle.manifest()["profile"]
        command = [go, "list", "-mod=readonly", "-deps", "-json=" + FIELDS,
                   "-tags=" + ",".join(profile["tags"]), *profile["workspacePatterns"]]
        control = subprocess.run(command, env=env | {"GODEBUG": "goindex=0"},
                                 cwd=root, check=True, capture_output=True, timeout=90)
        traced = subprocess.run(command, env=env | {"GODEBUG": "goindex=0,gofsystrace=1,gofsystracelog=,gofsystracestack="},
                                cwd=root, check=True, capture_output=True, timeout=90)
        if control.stdout != traced.stdout:
            raise ValueError("instrumented Go metadata differs from the control")
        counts = count_operations(traced.stderr, run / "modcache", package_directories(traced.stdout))
        version = subprocess.check_output([go, "version"], env=env, text=True, timeout=30).split()[2:]
        return {"goVersion": version[0], "platform": version[1], "goMetadataEqual": True, **counts}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", type=Path, required=True)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--worktree", type=Path, required=True)
    args = parser.parse_args()
    print(json.dumps(observe(args.go.resolve(), args.prepared.resolve(), args.worktree.resolve()), indent=2))


if __name__ == "__main__":
    main()
