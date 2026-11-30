#!/usr/bin/env python3
"""Compare product builds against the same indexed MCP oracle and workload."""

import argparse
import json
from pathlib import Path

import scale
from scale_indexed_report import plot, summarize


WORKLOAD_KEYS = ("format", "platform", "fixture", "variant", "cache", "cgroup", "limits", "samples", "repeats",
                 "harnessSHA256", "oracleSHA256", "backendManifestSHA256", "tools", "arms", "scenarios")
PALETTE = (("#526695", "o"), ("#b65f16", "s"), ("#0b796e", "D"), ("#8d4d8b", "^"), ("#424c58", "x"))


def compare(variants):
    workload = None
    rows, inputs, builds = [], [], {}
    seen = set()
    for name, *paths in variants:
        for path in map(Path, paths):
            data = json.loads(path.read_text(encoding="utf-8"))
            current = {key: data[key] for key in WORKLOAD_KEYS}
            if workload is None:
                workload = current
            if current != workload or data["arms"] != ["indexed-mcp"] or data["smoke"]:
                raise ValueError(f"{path.name} has a different workload")
            revision = data["brokerVCS"]["vcs.revision"]
            identity = {"revision": revision, "executableSHA256": data["brokerSHA256"]}
            if data["brokerVCS"]["vcs.modified"] != "false" or builds.setdefault(name, identity) != identity:
                raise ValueError(f"{path.name} does not use the clean build for {name}")
            inputs.append({"variant": name, "file": path.name, "sha256": scale.digest(path)})
            report = summarize(data)
            expected = {(scenario, count) for scenario in data["scenarios"] for count in data["requestedContexts"]}
            if {(row["scenario"], row["contexts"]) for row in report} != expected:
                raise ValueError(f"{path.name} does not contain exactly its requested scenarios")
            for row in report:
                cell = name, row["scenario"], row["contexts"]
                if cell in seen:
                    raise ValueError(f"duplicate cell {cell}")
                seen.add(cell)
                rows.append(row | {"arm": name})
    return {"workload": workload, "builds": builds, "inputs": inputs, "rows": rows}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--variant", nargs="+", action="append", required=True, metavar="LABEL_OR_JSON")
    parser.add_argument("--summary", type=Path, required=True)
    parser.add_argument("--figure", type=Path)
    args = parser.parse_args()
    if any(len(variant) < 2 for variant in args.variant) or len(args.variant) > len(PALETTE):
        parser.error("supply a label and at least one raw file per variant, up to five variants")
    names = [variant[0] for variant in args.variant]
    if len(names) != len(set(names)):
        parser.error("variant labels must be unique")
    result = compare(args.variant)
    scale.dump(args.summary, result)
    if args.figure:
        styles = {name: (name, *style) for name, style in zip(names, PALETTE)}
        plot(result["rows"], args.figure, styles=styles, title="Indexed MCP verification under concurrent load")


if __name__ == "__main__":
    main()
