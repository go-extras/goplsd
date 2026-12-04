#!/usr/bin/env python3
"""Run an order-balanced indexed-operation A/B between two broker binaries."""

import argparse
import json
import os
from pathlib import Path
import re
import resource
import subprocess
import sys
import tempfile

import scale
import scale_indexed_mcp as benchmark
import shared_index_oracle as oracle


def filesystem_type(path):
    if os.uname().sysname == "Linux":
        return benchmark.linux_filesystem_type(path) or "unknown"
    selected = None
    output = subprocess.check_output(["/sbin/mount"], text=True, timeout=30)
    for line in output.splitlines():
        match = re.match(r".+ on (.+) \(([^,]+)", line)
        if not match:
            continue
        mount = Path(match.group(1))
        try:
            path.relative_to(mount)
        except ValueError:
            continue
        if selected is None or len(mount.parts) > len(selected[0].parts):
            selected = mount, match.group(2)
    return selected[1] if selected else "unknown"


def descriptor_headroom():
    if os.uname().sysname == "Linux":
        allocated, _unused, maximum = (
            int(value) for value in Path("/proc/sys/fs/file-nr").read_text(encoding="utf-8").split()
        )
        return maximum - allocated
    maximum, used = subprocess.check_output(
        ["/usr/sbin/sysctl", "-n", "kern.maxfiles", "kern.num_files"],
        text=True,
        timeout=30,
    ).split()
    return int(maximum) - int(used)


def run_cell(args, binary, label, repeat, position):
    free_before = descriptor_headroom()
    if free_before < args.start_fd_floor:
        raise RuntimeError("insufficient system descriptor headroom for A/B cell")
    load_before = os.getloadavg()
    with tempfile.TemporaryDirectory(prefix="indexed-ab-") as directory:
        output = Path(directory) / "raw.json"
        arm = benchmark.INDEXED_BATCH if args.operation == "batch" else benchmark.INDEXED
        command = [
            sys.executable,
            str(Path(benchmark.__file__).resolve()),
            args.corpus,
            "--prepared", str(args.prepared),
            "--oracle", str(args.oracle),
            "--output", str(output),
            "--broker", str(binary),
            "--backend", str(args.backend),
            "--manifest", str(args.manifest),
            "--go", str(args.go),
            "--arms", arm,
            "--scenarios", "saved",
            "--contexts", str(args.contexts),
            "--rounds", str(args.requests_per_agent),
            "--repeats", "1",
            "--timeout", str(args.timeout),
            "--service-request-timeout", str(args.service_request_timeout),
            "--extended",
            "--shared-prepared-go-caches",
            "--memory-settle-seconds", "3",
        ]
        if args.operation != "batch":
            command.extend(("--operation", args.operation))
        subprocess.run(command, check=True, timeout=args.timeout)
        raw = json.loads(output.read_text(encoding="utf-8"))
    load_after = os.getloadavg()
    free_after = descriptor_headroom()
    if free_after < args.stop_fd_floor:
        raise RuntimeError("A/B cell crossed the system descriptor stop floor")
    if len(raw["observations"]) != 1 or not raw["observations"][0].get("complete"):
        raise ValueError(f"{label} round {repeat + 1} did not complete")
    return {
        "repeat": repeat,
        "position": position,
        "build": label,
        "brokerSHA256": raw["brokerSHA256"],
        "brokerVCS": raw["brokerVCS"],
        "hostLoadBefore": load_before,
        "hostLoadAfter": load_after,
        "freeSystemDescriptorsBefore": free_before,
        "freeSystemDescriptorsAfter": free_after,
        "observation": raw["observations"][0],
    }, raw


def evaluate(args):
    prepared = oracle.verify_prepared(args.prepared, args.corpus)
    header = {
        "format": 1,
        "purpose": f"same-host indexed {args.operation} regression A/B",
        "platform": {
            "os": os.uname().sysname,
            "arch": os.uname().machine,
            "logicalCPU": os.cpu_count(),
        },
        "filesystem": {
            "prepared": filesystem_type(args.prepared),
            "class": "internal acceptance volume",
        },
        "fixture": prepared,
        "wrapperSHA256": scale.digest(Path(__file__)),
        "driverSHA256": scale.digest(Path(benchmark.__file__)),
        "brokers": {
            "baseline": scale.digest(args.baseline),
            "candidate": scale.digest(args.candidate),
        },
        "workload": {
            "corpus": args.corpus,
            "contexts": args.contexts,
            "operation": args.operation,
            "requestsPerAgent": args.requests_per_agent,
            "repeats": args.repeats,
            "serviceRequestTimeoutSeconds": args.service_request_timeout,
            "schedule": "simultaneous requests per agent; alternating build order",
        },
        "cache": {
            "goBuild": "shared prepared fixture cache",
            "goModule": "shared prepared offline cache",
            "goplsDisk": "empty per observation",
            "os": "uncontrolled",
        },
        "descriptorGuard": {
            "softProcessLimit": resource.getrlimit(resource.RLIMIT_NOFILE)[0],
            "startFloor": args.start_fd_floor,
            "stopFloor": args.stop_fd_floor,
        },
    }
    if args.resume:
        result = json.loads(args.output.read_text(encoding="utf-8"))
        if {key: result.get(key) for key in header} != header:
            raise ValueError("resume output does not match this A/B")
    else:
        result = dict(header, observations=[])
    stable = result.get("driverInputs")
    completed = {(row["repeat"], row["build"]) for row in result["observations"]}
    for repeat in range(args.repeats):
        order = (
            (("baseline", args.baseline), ("candidate", args.candidate))
            if repeat % 2 == 0
            else (("candidate", args.candidate), ("baseline", args.baseline))
        )
        for position, (label, binary) in enumerate(order):
            if (repeat, label) in completed:
                continue
            print(f"round {repeat + 1}/{args.repeats} {label}", flush=True)
            row, raw = run_cell(args, binary, label, repeat, position)
            if row["brokerSHA256"] != header["brokers"][label]:
                raise ValueError(f"{label} cell used a different broker binary")
            common = {
                key: raw[key]
                for key in (
                    "tools",
                    "backendManifestSHA256",
                    "backendVCS",
                    "oracleSHA256",
                    "platform",
                    "samples",
                    "requestedContexts",
                    "scenarios",
                    "variant",
                    "limits",
                    "serviceRequestTimeoutSeconds",
                )
            }
            if stable is None:
                stable = common
                result["driverInputs"] = common
            elif common != stable:
                raise ValueError("A/B cell changed a non-broker input")
            result["observations"].append(row)
            pending = args.output.with_suffix(".pending")
            scale.dump(pending, result)
            pending.replace(args.output)
    return True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("corpus", choices=oracle.manifest()["corpora"])
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--baseline", type=scale.absolute_program, required=True)
    parser.add_argument("--candidate", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--operation", choices=(*oracle.OPERATIONS, "batch"), default="definition")
    parser.add_argument("--contexts", type=int, default=10)
    parser.add_argument("--requests-per-agent", type=int, default=8)
    parser.add_argument("--repeats", type=int, default=5)
    parser.add_argument("--timeout", type=int, default=1800)
    parser.add_argument("--service-request-timeout", type=int, default=120)
    parser.add_argument("--start-fd-floor", type=int, default=30000)
    parser.add_argument("--stop-fd-floor", type=int, default=20000)
    parser.add_argument("--resume", action="store_true")
    args = parser.parse_args()
    if args.output.exists() != args.resume:
        parser.error("select a new output file or use --resume")
    if min(args.contexts, args.requests_per_agent, args.repeats, args.timeout, args.service_request_timeout,
           args.start_fd_floor, args.stop_fd_floor) < 1:
        parser.error("workload dimensions and timeout must be positive")
    if args.stop_fd_floor >= args.start_fd_floor:
        parser.error("descriptor stop floor must be below the start floor")
    if args.contexts > oracle.manifest()["comparison"]["initialWorktrees"]:
        parser.error("contexts exceed the prepared qualification fixture")
    args.prepared = args.prepared.resolve()
    args.oracle = args.oracle.resolve()
    args.manifest = args.manifest.resolve()
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    evaluate(args)


if __name__ == "__main__":
    main()
