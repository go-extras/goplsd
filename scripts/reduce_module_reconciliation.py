#!/usr/bin/env python3
"""Verify paired Go module annotation replays and extract their timed stage."""

import argparse
import json
from pathlib import Path

import scale


def reduce(before, after):
    samples, inputs, builds = [], [], {}
    common = None
    packages = None
    for variant, paths in (("before", before), ("after", after)):
        for block, path in enumerate(paths, 1):
            raw = json.loads(path.read_text(encoding="utf-8"))
            if raw["smoke"] or raw["allocatorProbe"] or len(raw["observations"]) != 1:
                raise ValueError(f"{path.name} is outside the timed exact replay")
            row = raw["observations"][0]
            baseline = {key: raw[key] for key in ("fixture", "tools", "harnessSHA256")}
            baseline["oracleDigests"] = row["finalOracleDigests"]
            if not baseline["oracleDigests"]:
                raise ValueError(f"{path.name} is missing independent oracle results")
            if common is None:
                common = baseline
            if common != baseline:
                raise ValueError(f"{path.name} has different inputs or oracle results")

            vcs = raw["candidateVCS"]
            build = {"revision": vcs["vcs.revision"], "sha256": raw["candidateSHA256"]}
            if vcs["vcs.modified"] != "false" or builds.setdefault(variant, build) != build:
                raise ValueError(f"{path.name} does not use the selected clean binary")
            stage = row["churn"]["configurationUpdate"]
            work = stage["work"]
            count = work["cacheHits"] + work["cacheMisses"]
            if packages is None:
                packages = count
            if packages != count or count <= 0 or stage["elapsedMs"] <= 0:
                raise ValueError(f"{path.name} has different or incomplete package coverage")
            samples.append({"block": block, "variant": variant, "operations": 1,
                            "nsPerOp": stage["elapsedMs"] * 1e6, "parsesPerOp": work["parseActions"],
                            "typeChecksPerOp": work["typeCheckActions"], "cacheHits": work["cacheHits"],
                            "cacheMisses": work["cacheMisses"]})
            inputs.append({"variant": variant, "block": block, "file": path.name, "sha256": scale.digest(path)})
    if builds["before"] == builds["after"]:
        raise ValueError("the before and after builds must be distinct")
    return {"inputs": inputs, "builds": builds, "workload": common, "packages": packages, "samples": samples, "timingUnit": "s",
            "title": f"Comment-only go.mod edits in a {packages:,}-package graph"}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--before", nargs="+", type=Path, required=True)
    parser.add_argument("--after", nargs="+", type=Path, required=True)
    parser.add_argument("--summary", type=Path, required=True)
    args = parser.parse_args()
    if len(args.before) != len(args.after):
        parser.error("provide one before and one after replay for every block")
    scale.dump(args.summary, reduce(args.before, args.after))


if __name__ == "__main__":
    main()
