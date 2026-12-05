#!/usr/bin/env python3
"""Run an order-balanced editor-attached-agent A/B on one fixed checkout."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

import scale


def run_cell(args, binary, label, repeat, position):
    with tempfile.TemporaryDirectory(prefix="editor-attached-ab-") as directory:
        raw_path = Path(directory) / "raw.json"
        command = [
            sys.executable,
            str(Path(__file__).with_name("scale_request_path.py")),
            "--mode", "large",
            "--prepared", str(args.prepared),
            "--checkout-repository", str(args.checkout_repository),
            "--checkout-revision", args.checkout_revision,
            "--probe-package-dir", str(args.probe_package_dir),
            "--probe-package-name", args.probe_package_name,
            "--broker", str(binary),
            "--backend", str(args.backend),
            "--manifest", str(args.manifest),
            "--go", str(args.go),
            "--rounds", str(args.rounds),
            "--attached-agents", str(args.attached_agents),
            "--timeout", str(args.timeout),
            "--output", str(raw_path),
        ]
        subprocess.run(command, check=True, timeout=args.timeout)
        raw = json.loads(raw_path.read_text(encoding="utf-8"))
    if not raw.get("complete"):
        raise ValueError(f"{label} round {repeat + 1} did not complete")
    phase = next((row for row in raw["phases"] if row["phase"] == "attached_editor_agents"), None)
    if phase is None or "failure" in phase:
        raise ValueError(f"{label} round {repeat + 1} has no complete attached-agent phase")
    return {
        "repeat": repeat,
        "position": position,
        "build": label,
        "brokerSHA256": raw["brokerSHA256"],
        "phase": phase,
    }


def evaluate(args):
    header = {
        "format": 1,
        "purpose": "editor-attached agents sharing one large checkout",
        "platform": {"os": os.uname().sysname, "arch": os.uname().machine, "logicalCPU": os.cpu_count()},
        "brokers": {"baseline": scale.digest(args.baseline), "candidate": scale.digest(args.candidate)},
        "backendSHA256": scale.digest(args.backend),
        "backendManifestSHA256": scale.digest(args.manifest),
        "goSDKExecutableSHA256": scale.digest(args.go),
        "workload": {
            "checkoutRevision": args.checkout_revision,
            "probePackageDirectory": str(args.probe_package_dir),
            "probePackageName": args.probe_package_name,
            "attachedAgents": args.attached_agents,
            "rounds": args.rounds,
            "repeats": args.repeats,
            "schedule": "alternating build order; simultaneous calls from all attached agents",
        },
    }
    result = dict(header, observations=[])
    for repeat in range(args.repeats):
        order = (
            (("baseline", args.baseline), ("candidate", args.candidate))
            if repeat % 2 == 0
            else (("candidate", args.candidate), ("baseline", args.baseline))
        )
        for position, (label, binary) in enumerate(order):
            print(f"round {repeat + 1}/{args.repeats} {label}", flush=True)
            result["observations"].append(run_cell(args, binary, label, repeat, position))
            pending = args.output.with_suffix(".pending")
            scale.dump(pending, result)
            pending.replace(args.output)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--checkout-repository", type=Path, required=True)
    parser.add_argument("--checkout-revision", required=True)
    parser.add_argument("--probe-package-dir", type=Path, required=True)
    parser.add_argument("--probe-package-name", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--baseline", type=scale.absolute_program, required=True)
    parser.add_argument("--candidate", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--go", type=scale.absolute_program, default=scale.absolute_program("go"))
    parser.add_argument("--attached-agents", type=int, default=8)
    parser.add_argument("--rounds", type=int, default=4)
    parser.add_argument("--repeats", type=int, default=5)
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args()
    if args.output.exists():
        parser.error("select a new output file")
    if not 1 <= args.attached_agents <= 16 or not 4 <= args.rounds <= 20 or not 1 <= args.repeats <= 10:
        parser.error("select bounded agents, rounds, and repetitions")
    if args.probe_package_dir.is_absolute() or ".." in args.probe_package_dir.parts:
        parser.error("probe package directory must stay below the checkout")
    args.prepared = args.prepared.resolve()
    args.checkout_repository = args.checkout_repository.resolve()
    args.manifest = args.manifest.resolve()
    args.go = scale.resolve_go(args.go)
    evaluate(args)


if __name__ == "__main__":
    main()
