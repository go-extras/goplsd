#!/usr/bin/env python3
"""Measure the 10-to-11 worktree boundary against a shared gopls daemon."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, nullcontext
import json
import math
import os
from pathlib import Path
import platform
import statistics
import tempfile
import threading
import time

import acceptance_verdict
import attached_worktree
import scale
import scale_indexed_mcp as benchmark
import scale_shared_index as shared
import scale_worktrees
import shared_index_oracle as oracle


ARMS = (benchmark.INDEXED, benchmark.SHARED)
AVAILABLE_ARMS = (*ARMS, benchmark.ENGINE)
SCENARIOS = ("ten-only", "identical", "body", "api")


class Tree:
    """Present one CPU interface over the Linux and Darwin owned-tree samplers."""

    def __init__(self, backend):
        self.darwin = platform.system() == "Darwin"
        if self.darwin:
            import scale_agent_worktrees_darwin as darwin

            self.tree = darwin.ProductTree(backend)
        else:
            self.tree = shared.ProductTree(resources=True)

    def __enter__(self):
        if not self.darwin:
            self.tree.__enter__()
        return self

    def __exit__(self, *exc):
        if not self.darwin:
            return self.tree.__exit__(*exc)
        return None

    def add(self, pid, role):
        self.tree.add(pid, role)

    def exited(self, pid, role):
        self.tree.exited(pid, role)

    def cpu_seconds(self):
        if self.darwin:
            return self.tree.read(False)["cpuSeconds"]
        return self.tree.cpu_seconds()


def resource_guard(tree, backend):
    if not tree.darwin:
        return nullcontext((None, None))

    import scale_agent_worktrees_darwin as darwin

    return darwin.product_guard(tree.tree, backend)


def valid_cpu_seconds(value):
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def cpu_change(before, after):
    if not valid_cpu_seconds(before) or not valid_cpu_seconds(after) or after < before:
        return None
    return after - before


def begin_boundary(begin, tree):
    """Release queued work even when the initial product-tree sample fails."""
    try:
        return tree.cpu_seconds()
    finally:
        begin.set()


def tool_record(go, executable):
    build = scale.run(go, "version", "-m", executable).splitlines()
    return {
        "sha256": scale.digest(executable),
        # The first line is the caller's local executable path. The remaining
        # module and build records identify the binary without publishing it.
        "build": "\n".join(build[1:]),
    }


def initialize_client(stack, args, env, runtime, arm, probes, tree):
    started = time.monotonic_ns()
    client = stack.enter_context(benchmark.agent(args, env, runtime, arm, probes[0].root, tree))
    handshake, ready = client.initialize()
    answers = [benchmark.observe_query(client, probe) for probe in probes]
    return client, {
        "elapsedMs": scale_worktrees.ms(started),
        "initializeMs": handshake,
        "workspaceReadyMs": ready,
        "pairs": answers,
    }


def boundary(args, env, runtime, arm, tree, clients, initial, added, *, save=None):
    begin = threading.Event()
    added_stack = ExitStack()

    def background(client, probes):
        begin.wait()
        return benchmark.observe_query(client, probes[0])

    def addition():
        begin.wait()
        started = time.monotonic_ns()
        client = added_stack.enter_context(benchmark.agent(args, env, runtime, arm, added[0].root, tree))
        handshake, ready = client.initialize()
        answers = []
        first_correct = None
        for probe in added:
            answers.append(benchmark.observe_query(client, probe))
            if first_correct is None:
                first_correct = scale_worktrees.ms(started)
        return {
            "elapsedMs": scale_worktrees.ms(started),
            "firstCorrectMs": first_correct,
            "initializeMs": handshake,
            "workspaceReadyMs": ready,
            "pairs": answers,
        }

    protocol = getattr(args, "frozen_comparison", None)
    if save is not None and added is not None:
        raise ValueError("a save requires an already attached editor")
    workers = (protocol["queryWorkers"] if protocol else len(clients)) + int(added is not None)
    with added_stack, ThreadPoolExecutor(max_workers=workers) as pool:
        added_job = pool.submit(addition) if added is not None else None
        background_jobs = [
            pool.submit(background, client, probes)
            for client, probes in zip(clients, initial, strict=True)
        ]
        started = time.monotonic_ns()
        before = begin_boundary(begin, tree)
        # Keep the save on the controller. An extra pool worker could pick
        # up a queued background query as soon as the save finishes.
        saved = save() if save is not None else None
        background_answers = [job.result() for job in background_jobs]
        added_answer = added_job.result() if added_job else None
        after = tree.cpu_seconds()
    return {
        "elapsedMs": scale_worktrees.ms(started),
        "cpuBeforeSeconds": before,
        "cpuAfterSeconds": after,
        "cpuSeconds": cpu_change(before, after),
        "background": background_answers,
        "added": added_answer,
        **({"saved": saved} if save is not None else {}),
    }


def execute_cell(args, arm, scenario, initial, added):
    with tempfile.TemporaryDirectory(prefix="goplsd-boundary-", dir=args.runtime_parent) as scratch:
        runtime = Path(scratch).resolve()
        env = oracle.environment(runtime, args.go, runtime, analysis_target=getattr(args, "analysis_target", None))
        if getattr(args, "workspace", False):
            env.pop("GOWORK", None)
        protocol = getattr(args, "frozen_comparison", None)
        if protocol:
            shared.seed_caches(args.prepared, runtime)
        else:
            env.update(GOCACHE=str(args.prepared / "gocache"), GOMODCACHE=str(args.prepared / "modcache"))
        reference_load = None
        if getattr(args, "max_reference_load1", None) is not None:
            reference_load = benchmark.reference_start(args, env, arm)
        with Tree(args.backend) as tree, resource_guard(tree, args.backend) as (guard, start_guard):
            if start_guard is not None:
                start_guard()
            edit = getattr(args, "edit_plan", None)
            checkout = (attached_worktree.checkout(args.prepared, env, edit.plan["fixture"]["revision"])
                        if edit else nullcontext())
            with checkout as root, benchmark.product(
                args, env, runtime, arm, tree, args.prepared / "repository"
            ), ExitStack() as stack:
                clients = []
                readiness = []
                start = time.monotonic()
                for number, probes in enumerate(initial):
                    if protocol:
                        scheduled = number * protocol["scheduledInitialAdmissionSpacingSeconds"]
                        time.sleep(max(0, start + scheduled - time.monotonic()))
                        offset = time.monotonic() - start
                    client, row = initialize_client(stack, args, env, runtime, arm, probes, tree)
                    if protocol:
                        row.update(scheduledOffsetMs=scheduled * 1000, actualStartOffsetMs=offset * 1000)
                    clients.append(client)
                    readiness.append(row)
                if protocol:
                    def warm(client, probes):
                        return [benchmark.observe_query(client, probes[index % len(probes)])
                                for index in range(protocol["warmRoundsPerWorktree"])]

                    with ThreadPoolExecutor(max_workers=protocol["queryWorkers"]) as pool:
                        jobs = [pool.submit(warm, client, probes) for client, probes in zip(clients, initial, strict=True)]
                        warm_answers = [job.result() for job in jobs]
                save = None
                if edit:
                    attached, save = edit.attach(stack, args, env, runtime, arm, tree, root, scenario)
                time.sleep(args.settle_seconds)
                before_count = len(initial) + int(edit is not None)
                service_before = service_state(args, runtime, env, arm, before_count)
                measured = boundary(args, env, runtime, arm, tree, clients, initial, added, save=save)
                expected_contexts = before_count + int(added is not None)
                service_after = service_state(args, runtime, env, arm, expected_contexts)
                if arm in benchmark.INDEXED_ARMS and (
                    service_after["indexedContexts"] != expected_contexts
                    or service_after["nativeBackends"]
                    or service_after["nativeSessions"]
                    or service_after["editorSessions"]
                ):
                    raise ValueError("indexed boundary has an unexpected product topology")
                complete = valid_cpu_seconds(measured["cpuSeconds"])
                result = {
                    "arm": arm,
                    "scenario": scenario,
                    "initial": readiness,
                    "boundary": measured,
                    "serviceBefore": service_before,
                    "serviceAfter": service_after,
                    "complete": complete,
                }
                if edit:
                    result["attached"] = attached
                if protocol:
                    result["warm"] = warm_answers
                if reference_load is not None:
                    result["referenceLoadBefore"] = reference_load
                if not complete:
                    result["failure"] = "invalid process-tree CPU measurement"
                if guard is not None:
                    result["descriptorGuard"] = guard
                elif not tree.darwin:
                    result["sampledResources"] = tree.tree.resources
                if complete and guard is not None and arm in benchmark.INDEXED_ARMS and args.experimental_artifact_store:
                    try:
                        result["artifactStoreFinal"] = benchmark.wait_for_saves(args, runtime, env)
                    except scale.MEASUREMENT_ERRORS as exc:
                        result.update(complete=False, failurePhase="store-writer-settle",
                                      **scale_worktrees.failure(exc))
                return result


def service_state(args, runtime, env, arm, expected_sessions):
    if arm in benchmark.INDEXED_ARMS:
        return benchmark.service_state(args, runtime, env)
    if arm == benchmark.ENGINE:
        return benchmark.engine_state(args, runtime, env, expected_sessions, broker_sha256=args.broker_sha256)
    return None


def paired_engine_cpu(rows, scenario, repeats):
    """Reduce only same-round increments, retaining invalid denominators."""
    completed = {
        (row["repeat"], row["arm"], row["scenario"]): row["boundary"].get("cpuSeconds")
        for row in rows if row.get("complete")
    }
    pairs = []
    for repeat in repeats:
        def increment(arm):
            before, after = (completed.get((repeat, arm, case)) for case in ("ten-only", scenario))
            return after - before if valid_cpu_seconds(before) and valid_cpu_seconds(after) else None

        candidate, baseline = increment(benchmark.ENGINE), increment(benchmark.SHARED)
        ratio = candidate / baseline if candidate is not None and candidate >= 0 and baseline is not None and baseline > 0 else None
        pairs.append({"repeat": repeat, "engineCPUSeconds": candidate, "sharedGoplsCPUSeconds": baseline,
                      "ratio": ratio if valid_cpu_seconds(ratio) else None})
    ratios = [pair["ratio"] for pair in pairs if pair["ratio"] is not None]
    return {"pairs": pairs, "medianRatio": statistics.median(ratios) if ratios and len(ratios) == len(pairs) else None}


def summarize(rows, repeats=None):
    result = {}
    has_engine = any(row["arm"] == benchmark.ENGINE for row in rows)
    for arm in AVAILABLE_ARMS if has_engine else ARMS:
        by_scenario = {}
        baselines = {
            row["repeat"]: row["boundary"]["cpuSeconds"]
            for row in rows
            if row.get("complete") and valid_cpu_seconds(row["boundary"].get("cpuSeconds"))
            and row["arm"] == arm and row["scenario"] == "ten-only"
        }
        for scenario in SCENARIOS:
            observations = [
                row
                for row in rows
                if row.get("complete") and valid_cpu_seconds(row["boundary"].get("cpuSeconds"))
                and row["arm"] == arm and row["scenario"] == scenario
            ]
            selected = [row["boundary"]["cpuSeconds"] for row in observations]
            by_scenario[scenario] = {
                "n": len(selected),
                "medianCPUSeconds": statistics.median(selected) if selected else None,
                "rangeCPUSeconds": [min(selected), max(selected)] if selected else None,
            }
            if scenario != "ten-only":
                incremental = [
                    row["boundary"]["cpuSeconds"] - baselines[row["repeat"]]
                    for row in observations if row["repeat"] in baselines
                ]
                by_scenario[scenario]["incrementalCPUSeconds"] = {
                    "n": len(incremental),
                    "median": statistics.median(incremental) if incremental else None,
                    "range": [min(incremental), max(incremental)] if incremental else None,
                }
        result[arm] = by_scenario
    for scenario in ("identical", "body", "api"):
        indexed = result[benchmark.INDEXED][scenario]["medianCPUSeconds"]
        control = result[benchmark.SHARED][scenario]["medianCPUSeconds"]
        result.setdefault("ratios", {})[scenario] = indexed / control if indexed is not None and control else None
        indexed_delta = result[benchmark.INDEXED][scenario]["incrementalCPUSeconds"]["median"]
        control_delta = result[benchmark.SHARED][scenario]["incrementalCPUSeconds"]["median"]
        result.setdefault("incrementalRatios", {})[scenario] = (
            indexed_delta / control_delta
            if indexed_delta is not None and indexed_delta >= 0 and control_delta is not None and control_delta > 0
            else None
        )
    if has_engine:
        rounds = range(repeats) if repeats is not None else sorted({row["repeat"] for row in rows})
        result["engineIncrementalCPU"] = {
            scenario: paired_engine_cpu(rows, scenario, rounds) for scenario in SCENARIOS if scenario != "ten-only"
        }
    return result


def arm_order(arms, repeat):
    start = repeat % len(arms)
    return arms[start:] + arms[:start]


def evaluate(args):
    analysis_target = getattr(args, "analysis_target", None)
    prepared = oracle.verify_prepared(args.prepared, args.corpus, analysis_target, go=args.go)
    expected, oracle_digest = scale.read_manifest_with_digest(args.oracle)
    tools = oracle.validate_tools(args, exact=True, expected=expected["tools"])
    protocol = oracle.manifest()
    if (
        expected["tools"] != tools
        or expected["corpus"] != args.corpus
        or expected["manifestSHA256"] != prepared["manifestSHA256"]
        or expected.get("analysisTarget") != analysis_target
    ):
        raise ValueError("fixture, oracle, and measured tools must match")
    fixture = oracle.query_fixture(args.corpus)
    args.index_tests = expected.get("indexTests", False)
    args.workspace = fixture.get("workspace", False)
    if protocol.get("qualification", {}).get("backendManifest"):
        if expected.get("smoke") or expected.get("layoutProbeSHA256") or args.index_tests != protocol["profile"]["tests"]:
            raise ValueError("oracle must use the frozen test scope, probes, and backend")
        args.frozen_comparison = protocol["comparison"]
    else:
        args.frozen_comparison = None
    edit = getattr(args, "attached_edits", None)
    if edit or getattr(args, "freeze_edits", False):
        if not args.frozen_comparison or expected.get("indexTests") or analysis_target:
            raise ValueError("the attached editor requires the frozen production gopls profile")
        args.edit_plan = attached_worktree.prepare(args, fixture, expected, prepared, oracle_digest)
        if args.freeze_edits:
            return True
    reference_limit = getattr(args, "max_reference_load1", None)
    if reference_limit is not None and (not args.frozen_comparison or benchmark.ENGINE not in args.arms
                                        or not acceptance_verdict.metric(reference_limit)):
        raise ValueError("a reference load limit requires the frozen shared-engine schedule")
    initial = [
        shared.probes(args.prepared / f"w{number:02}", fixture, expected["variants"]["identical"])
        for number in range(1, 11)
    ]
    additions = {
        "ten-only": None,
        "identical": shared.probes(
            args.prepared / "identical", fixture, expected["variants"]["identical"]
        ),
        "body": shared.probes(args.prepared / "body", fixture, expected["variants"]["body"]),
        "api": shared.probes(args.prepared / "api", fixture, expected["variants"]["api"]),
    }
    header = {
        "format": 1,
        "fixture": prepared,
        "platform": {"os": platform.system(), "arch": platform.machine()},
        "tools": tools,
        "broker": tool_record(args.go, args.broker),
        "backendManifestSHA256": tools.get("backendManifestSHA256") or scale.digest(args.manifest),
        "harnessSHA256": scale.digest(Path(__file__)),
        "oracleSHA256": oracle_digest,
        "repeats": args.repeats,
        "initialContexts": 10,
        "backgroundPairs": 10,
        "settleSeconds": args.settle_seconds,
        "arms": args.arms,
        "scenarios": args.scenarios,
        "experimentalArtifactStore": args.experimental_artifact_store,
        "observations": [],
    }
    engine_run = benchmark.ENGINE in args.arms
    if engine_run:
        # Format 2 binds both service observations to the executable selected before timing.
        header["format"] = 2
        args.broker_sha256 = header["broker"]["sha256"]
        samplers = (("darwin_process_tree.py", "scale_agent_worktrees_darwin.py")
                    if platform.system() == "Darwin" else ("scale_shared_index.py",))
        header["resourceSamplerSHA256"] = {name: scale.digest(Path(__file__).with_name(name)) for name in samplers}
        profile = dict(protocol["profile"]["environment"])
        if analysis_target:
            profile["GOOS"], profile["GOARCH"] = analysis_target.split("/")
        if args.workspace:
            profile.pop("GOWORK", None)
        header.update(host=scale.host_info(), profile=profile, indexTests=args.index_tests,
                      workspace=args.workspace, oracleSmoke=expected.get("smoke", False),
                      cacheState="shared prepared Go build cache; fresh gopls analysis cache per cell",
                      routingHarnessSHA256=scale.digest(Path(benchmark.__file__)))
        if args.frozen_comparison:
            header.update(
                cacheState="per-cell copy of prepared Go caches; fresh gopls analysis cache",
                queryWorkers=args.frozen_comparison["queryWorkers"],
                warmRoundsPerWorktree=args.frozen_comparison["warmRoundsPerWorktree"],
                scheduledInitialAdmissionSpacingSeconds=args.frozen_comparison["scheduledInitialAdmissionSpacingSeconds"],
            )
        if reference_limit is not None:
            header["maxReferenceLoad1Before"] = reference_limit
    if edit:
        additions = dict.fromkeys(attached_worktree.CASES)
        header.update(format=3, saveOnController=True, editOracleSHA256=args.edit_plan.digest,
                      editHarnessSHA256=scale.digest(Path(attached_worktree.__file__)))
    result = header
    if args.resume:
        result = json.loads(args.output.read_text(encoding="utf-8"))
        if {key: result.get(key) for key in header if key != "observations"} != {
            key: value for key, value in header.items() if key != "observations"
        }:
            raise ValueError("resume requires the same tools and workload")
    completed = {
        (row["repeat"], row["arm"], row["scenario"])
        for row in result["observations"]
        if row.get("complete")
    }
    for repeat in range(args.repeats):
        for arm in arm_order(args.arms, repeat):
            for scenario in args.scenarios:
                key = repeat, arm, scenario
                if key in completed:
                    continue
                print(f"run {repeat + 1}/{args.repeats} {arm} {scenario}", flush=True)
                load_before = os.getloadavg() if engine_run else None
                try:
                    row = execute_cell(args, arm, scenario, initial, additions[scenario])
                except benchmark.ReferenceBlocked as exc:
                    row = {"arm": arm, "scenario": scenario, "complete": False, "failure": str(exc),
                           "failurePhase": "reference-preflight"}
                except scale.ResourceGuardStop as exc:
                    row = {"arm": arm, "scenario": scenario, "complete": False, "failure": str(exc),
                           "failurePhase": "resource-guard", "descriptorGuard": exc.record}
                except scale.MEASUREMENT_ERRORS as exc:
                    row = {"arm": arm, "scenario": scenario, "complete": False,
                           **scale_worktrees.failure(exc)}
                row["repeat"] = repeat
                if load_before is not None:
                    row.update(loadBefore=list(load_before), loadAfter=list(os.getloadavg()))
                if row.get("failurePhase") == "reference-preflight":
                    result.setdefault("referencePreflightFailures", []).append(row)
                else:
                    result["observations"].append(row)
                if not edit:
                    result["summary"] = summarize(result["observations"], args.repeats)
                pending = args.output.with_suffix(".pending")
                scale.dump(pending, result)
                pending.replace(args.output)
                print(f"complete={row['complete']}", flush=True)
                if row.get("failurePhase") in ("reference-preflight", "resource-guard"):
                    return False
    expected_cells = args.repeats * len(args.arms) * len(args.scenarios)
    return sum(row.get("complete", False) for row in result["observations"]) == expected_cells


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("corpus", choices=oracle.manifest()["corpora"])
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--go", type=scale.absolute_program, required=True)
    parser.add_argument("--arms", nargs="+", choices=AVAILABLE_ARMS, default=list(ARMS))
    parser.add_argument("--analysis-target", choices=oracle.ANALYSIS_TARGETS,
                        help="use a fixture and oracle qualified for this analysis target")
    parser.add_argument("--scenarios", nargs="+", choices=SCENARIOS, default=list(SCENARIOS))
    parser.add_argument("--repeats", type=int, default=5)
    parser.add_argument("--settle-seconds", type=float, default=1.0)
    parser.add_argument("--max-reference-load1", type=float,
                        help="frozen starting host load limit for each shared-engine observation")
    parser.add_argument("--runtime-parent", type=Path, default=Path(tempfile.gettempdir()))
    parser.add_argument("--resume", action="store_true")
    parser.add_argument("--experimental-artifact-store", action="store_true",
                        help="start every indexed service with an empty experimental artifact store")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--freeze-edits", action="store_true", help="capture the extra editor probes before timing")
    mode.add_argument("--attached-edits", type=Path, help="run a separate saved-edit comparison with these probes")
    args = parser.parse_args()
    if not args.freeze_edits and args.broker is None:
        parser.error("--broker is required to measure either workload")
    if args.attached_edits or args.freeze_edits:
        if args.scenarios != list(SCENARIOS) or args.resume or args.experimental_artifact_store:
            parser.error("editor saves require a new, complete run without scenario overrides")
        if args.attached_edits and (
            set(args.arms) != {benchmark.SHARED, benchmark.ENGINE} or args.max_reference_load1 is None
            or args.repeats != 5 or args.settle_seconds != 1
        ):
            parser.error("editor saves require shared-gopls and shared-engine, a load limit and five standard rounds")
        args.scenarios = list(attached_worktree.CASES)
    if args.output.exists() != args.resume:
        parser.error("select a new output file or use --resume")
    if args.repeats < 1 or args.settle_seconds < 0:
        parser.error("repeats must be positive and settle time must be non-negative")
    if any(len(values) != len(set(values)) for values in (args.arms, args.scenarios)):
        parser.error("select unique arms and scenarios")
    args.prepared = args.prepared.resolve()
    args.oracle = args.oracle.resolve()
    args.output = args.output.resolve()
    args.manifest = args.manifest.resolve()
    args.runtime_parent = args.runtime_parent.resolve()
    args.go = scale.resolve_go(args.go)
    args.trace_log = None
    args.mode = "ordinary"
    args.extended = True
    args.profiles = None
    args.timeout = 600
    args.cold_build_cache = False
    if not evaluate(args):
        raise SystemExit(1)


if __name__ == "__main__":
    main()
