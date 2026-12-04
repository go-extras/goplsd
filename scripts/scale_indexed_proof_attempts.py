#!/usr/bin/env python3
"""Prove that every warm indexed MCP request performs a checkout proof."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading

import scale
import scale_indexed_mcp as benchmark
import scale_request_path
import scale_shared_index as shared
import shared_index_oracle as oracle


def build_vcs(go, binary):
    info = scale.run(go, "version", "-m", binary)
    return dict(
        line.removeprefix("\tbuild\t").split("=", 1)
        for line in info.splitlines()
        if line.startswith("\tbuild\tvcs.") and "=" in line
    )


@contextmanager
def service(args, runtime, env, log):
    """Run an owned broker and bound teardown independently of product shutdown."""
    command = [
        args.broker,
        "serve",
        "--runtime-dir", runtime,
        "--config-dir", runtime / "config",
        "--backend", args.backend,
        "--backend-manifest", args.manifest,
        "--go", args.go,
        "--max-contexts", "24",
        "--max-initializing", "6",
    ]
    process = subprocess.Popen(
        command,
        cwd=runtime,
        env=env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=log,
        start_new_session=True,
    )
    try:
        scale.wait_for_socket(runtime / "broker.sock", process, args.timeout)
        yield
    finally:
        if process.poll() is None:
            try:
                subprocess.run(
                    [args.broker, "shutdown", "--runtime-dir", runtime],
                    cwd=runtime,
                    env=env,
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=log,
                    check=False,
                    timeout=30,
                )
            except subprocess.TimeoutExpired:
                pass
        try:
            process.wait(timeout=30)
        except subprocess.TimeoutExpired as error:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
            raise RuntimeError("owned qualification broker did not terminate") from error


def counter_state(args, runtime, env):
    state = benchmark.service_state(args, runtime, env)
    return {
        "indexedInventoryScans": state["indexedInventoryScans"],
        "indexedProofAttempts": state["indexedProofAttempts"],
        "indexedCohortWaits": state["indexedCohortWaits"],
        "indexedCohortJoins": state["indexedCohortJoins"],
        "indexedCohortTimeouts": state["indexedCohortTimeouts"],
        "contexts": state["indexedContextProofs"],
    }


def delta(before, after):
    counters = (
        "indexedInventoryScans",
        "indexedProofAttempts",
        "indexedCohortWaits",
        "indexedCohortJoins",
        "indexedCohortTimeouts",
    )
    result = {name: after[name] - before[name] for name in counters}
    result["contexts"] = {
        context_id: {
            name: values[name] - before["contexts"].get(context_id, {}).get(name, 0)
            for name in values
        }
        for context_id, values in after["contexts"].items()
    }
    return result


def run_repeat(args, fixture, expected, repeat):
    with tempfile.TemporaryDirectory(prefix="proof-attempts-") as scratch:
        runtime = Path(scratch).resolve()
        env = oracle.environment(runtime, args.go, args.prepared)
        env.update(GOCACHE=str(args.prepared / "gocache"), GOMODCACHE=str(args.prepared / "modcache"))
        with tempfile.TemporaryFile() as log, service(args, runtime, env, log):
            config = runtime / "project.json"
            scale.dump(config, {
                "root": str(args.prepared / "repository"),
                "discovery": "git",
                "profiles": {"default": {
                    "goos": "linux", "goarch": "amd64", "cgo": "0", "gowork": "off",
                }},
            })
            scale_request_path.control(args, runtime, env, "project", "add", "--config", config)
            probes_by_root = [
                shared.probes(args.prepared / f"w{number:02}", fixture, expected["identical"])
                for number in range(1, args.contexts + 1)
            ]
            with ExitStack() as stack:
                clients = []
                for probes in probes_by_root:
                    client = stack.enter_context(
                        benchmark.agent(args, env, runtime, benchmark.INDEXED, probes[0].root, None)
                    )
                    client.initialize()
                    benchmark.observe_query(client, probes[0])
                    clients.append(client)

                print(f"attached={len(clients)}", flush=True)

                before = counter_state(args, runtime, env)
                gate = threading.Barrier(len(clients))
                with ThreadPoolExecutor(max_workers=len(clients)) as pool:
                    jobs = [
                        pool.submit(benchmark.operation_burst, client, probes, args.operation, 1, gate)
                        for client, probes in zip(clients, probes_by_root, strict=True)
                    ]
                    answers = [job.result()[0] for job in jobs]
                after = counter_state(args, runtime, env)

                print(
                    f"requests={len(answers)} proof-attempts={after['indexedProofAttempts'] - before['indexedProofAttempts']}",
                    flush=True,
                )

        changes = delta(before, after)
        correct = len(answers) == args.contexts and all(answer.get("answerSHA256") for answer in answers)
        complete = correct and changes["indexedProofAttempts"] == args.contexts
        return {
            "repeat": repeat,
            "operation": args.operation,
            "requests": args.contexts,
            "answers": answers,
            "before": before,
            "after": after,
            "delta": changes,
            "complete": complete,
        }


def evaluate(args):
    prepared = oracle.verify_prepared(args.prepared, args.corpus)
    expected = json.loads(args.oracle.read_text(encoding="utf-8"))
    tools = oracle.validate_tools(args, exact=True, expected=expected["tools"])
    if (expected["tools"] != tools or expected.get("layoutProbeSHA256")
            or expected["corpus"] != args.corpus
            or expected["manifestSHA256"] != prepared["manifestSHA256"]):
        raise ValueError("fixture, oracle, and measured tools must match")
    fixture = oracle.query_fixture(args.corpus)
    result = {
        "format": 1,
        "purpose": "per-request indexed checkout-proof counter",
        "fixture": prepared,
        "tools": tools,
        "brokerSHA256": scale.digest(args.broker),
        "brokerVCS": build_vcs(args.go, args.broker),
        "backendVCS": build_vcs(args.go, args.backend),
        "backendManifestSHA256": scale.digest(args.manifest),
        "harnessSHA256": scale.digest(Path(__file__)),
        "oracleSHA256": scale.digest(args.oracle),
        "platform": {"os": os.uname().sysname, "arch": os.uname().machine, "logicalCPU": os.cpu_count()},
        "workload": {
            "contexts": args.contexts,
            "requestsPerAgent": 1,
            "operation": args.operation,
            "repeats": args.repeats,
            "schedule": "one simultaneous request per worktree agent",
        },
        "cache": {
            "goBuild": "shared prepared fixture cache",
            "goModule": "shared prepared offline cache",
            "semantic": "fresh daemon per repeat, warmed before counter snapshot",
            "os": "uncontrolled",
        },
        "observations": [],
    }
    cgroup = Path("/sys/fs/cgroup")
    if (cgroup / "cpu.max").exists():
        result["cgroup"] = {
            name: (cgroup / name).read_text(encoding="utf-8").strip()
            for name in ("cpu.max", "memory.max", "memory.swap.max")
        }
    for repeat in range(args.repeats):
        print(f"run {repeat + 1}/{args.repeats} {args.operation}", flush=True)
        row = run_repeat(args, fixture, expected["variants"], repeat)
        result["observations"].append(row)
        scale.dump(args.output.with_suffix(".pending"), result)
        args.output.with_suffix(".pending").replace(args.output)
        print(f"complete={row['complete']} proof-attempts={row['delta']['indexedProofAttempts']}", flush=True)
    return all(row["complete"] for row in result["observations"])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("corpus", choices=oracle.manifest()["corpora"])
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--operation", choices=oracle.OPERATIONS, default="definition")
    parser.add_argument("--contexts", type=int, default=10)
    parser.add_argument("--repeats", type=int, default=5)
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args()
    if args.output.exists():
        parser.error("select a new output file")
    if not 1 <= args.contexts <= oracle.manifest()["comparison"]["initialWorktrees"]:
        parser.error("contexts exceed the prepared qualification fixture")
    if args.repeats < 1 or args.timeout < 1:
        parser.error("repeats and timeout must be positive")
    args.prepared = args.prepared.resolve()
    args.manifest = args.manifest.resolve()
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.mode = "control"
    args.extended = True
    if not evaluate(args):
        raise SystemExit(1)


if __name__ == "__main__":
    main()
