"""Compare saved source edits and a cache-preserving restart with a frozen oracle."""

from collections import defaultdict
import os
from pathlib import Path
import statistics
import subprocess
import tempfile
import time
from types import SimpleNamespace

import acceptance_control
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_profiles as profiles
import acceptance_runtime as runtime
import oracle_test_scope
import scale
import scale_indexed_mcp as indexed_scale
import scale_request_path
import shared_index_oracle as oracle


PHASES = ("leaf", "api", "generated")
TRANSIENT = {"not_ready", "stale_generation", "timeout"}


def command(root, args, timeout, *, data=None):
    return subprocess.run(["git", "-C", root, *args], input=data, capture_output=True, timeout=timeout, check=True).stdout


def changed_files(root, patch, fixture, timeout):
    names = fixture["files"]
    if (names != sorted(set(names)) or not names or any(Path(name).is_absolute() or ".." in Path(name).parts
            or Path(name).suffix != ".go" or guard.protected(name) for name in names)):
        raise ValueError("a saved edit must name distinct, unprotected Go files")
    if any((root / name).resolve(strict=True) != root / name for name in names):
        raise ValueError("a saved edit must name regular files in this checkout")
    original = {name: (root / name).read_bytes() for name in names}
    command(root, ["apply", "--check", "-"], timeout, data=patch)
    command(root, ["apply", "-"], timeout, data=patch)
    try:
        if command(root, ["diff", "--name-only", "-z"], timeout).decode().split("\0")[:-1] != names:
            raise ValueError("the patch changed files outside the declared mutation")
        changed = {name: (root / name).read_bytes() for name in names}
    finally:
        command(root, ["apply", "--reverse", "-"], timeout, data=patch)
    return original, changed


def write_files(root, contents, *, atomic):
    for name, data in contents.items():
        path = root / name
        if not atomic:
            path.write_bytes(data)
            continue
        with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as update:
            temp = Path(update.name)
        try:
            temp.chmod(path.stat().st_mode & 0o777)
            temp.write_bytes(data)
            os.replace(temp, path)
        finally:
            temp.unlink(missing_ok=True)


def prepare_worktree(work, repository, source, spec, go, timeout):
    work.mkdir()
    root = work / "checkout"
    command(repository, ["worktree", "add", "--quiet", "--detach", str(root), source["revision"]], timeout)
    base, fixed = oracle.campaign_environment(go, spec, work, timeout)
    environment = dict(base, GOWORK=str(root / "go.work"), GOCACHE=str(work / "build"))
    oracle.verify_prepared_checkout(root, source, environment)
    scope = oracle_test_scope.Scope({"checkout": root}, fixed)
    preflight = dict(environment, GOCACHE=str(work / "scope-build"))
    files = scope.selected_sources(oracle_test_scope.graph(go, root, preflight, spec["original"]["patterns"], spec["tags"],
                                                         timeout, tests=spec["indexTests"]), spec["indexTests"])
    return root, environment, scope, files


def queries_for(control, positives):
    api = control["apiQuery"]
    token = api["token"]
    if api["anchor"].count(token) != 1:
        raise ValueError("a saved API edit requires a unique token")
    renamed = control["renamedAPI"]
    edited = dict(api, token=renamed, anchor=api["anchor"].replace(token, renamed))
    names = {query["id"] for query in positives}
    if api["id"] in names or control["query"] not in names:
        raise ValueError("the saved edits do not match the pinned positive query catalog")
    return [api, *positives], [edited, *positives]


def oracle_answers(args, environment, root, scope, files, trace, queries, spec, work, *, warm_repeats=0):
    with guard.read_only_checkout(root), scale.lsp(args, environment, root, "independent", work, trace.tree, profile_env={}) as peer:
        settings = {"buildFlags": ["-tags=" + ",".join(spec["tags"])] if spec["tags"] else []}
        if spec.get("directoryFilters"):
            settings["directoryFilters"] = spec["directoryFilters"]
        trace.call("initialize", peer.initialize, root, options=settings)

        def query_all():
            return {query["id"]: navigation.query(peer, root, query, scope, files, trace) for query in queries}

        first = query_all()
        navigation.repeat_navigation(warm_repeats, trace, first, query_all)
        return first


def native_diagnostics(args, environment, root, fixture):
    checked = subprocess.run([args.backend, "check", "-severity=error", *fixture["files"]], cwd=root, env=environment,
                             capture_output=True, text=True, timeout=args.timeout, check=True)
    if checked.stdout.strip():
        raise ValueError("a saved edit produced an error diagnostic in private gopls")
    return {"checkedFiles": fixture["files"], "errorDiagnostics": 0}


def capture_oracle(args, tree, root_work, spec, control, baseline_queries, renamed_queries, patches, *, calibrate):
    root, environment, scope, files = tree
    original = guard.snapshot_checkout(root)
    with runtime.Trace() as trace:
        expected = oracle_answers(args, environment, root, scope, files, trace, baseline_queries, spec, root_work,
                                  warm_repeats=args.warm_repeats)
    if len(expected[control["apiQuery"]["id"]]["references"]) != control["expectedReferences"]:
        raise ValueError("the native oracle did not find the frozen public API references")
    measurement = trace.record()
    outputs = {"baseline": {"answers": expected, "runtime": measurement, "metrics": runtime.metrics(measurement, expected),
                            "checkoutSHA256": original["sha256"]}}
    for phase in PHASES:
        fixture = control["editPhases"][phase]
        old, new = changed_files(root, patches[phase], fixture, args.timeout)
        try:
            write_files(root, new, atomic=fixture["atomic"])
            changed = guard.snapshot_checkout(root)
            checked = guard.compare_checkouts(original, changed, fixture["files"])
            if checked["status"] != "PASS" or [item["path"] for item in checked["changes"]] != fixture["files"]:
                raise ValueError("the edited source does not match the declared changes")
            with guard.read_only_checkout(root):
                diagnostics = native_diagnostics(args, environment, root, fixture)
            queries = renamed_queries if phase == "api" else baseline_queries
            with runtime.Trace() as trace:
                answers = oracle_answers(args, environment, root, scope, files, trace, queries, spec, root_work)
            if (len(answers[control["apiQuery"]["id"]]["references"]) != control["expectedReferences"]
                    or (answers == expected) != (phase == "leaf")):
                raise ValueError("the edit oracle did not preserve the expected references and change the pinned ranges")
            outputs[phase] = {"answers": answers, "checkoutSHA256": changed["sha256"], "changes": checked["changes"],
                              "diagnostics": diagnostics, "runtime": trace.record()}
        finally:
            before_restore = time.monotonic_ns()
            write_files(root, old, atomic=fixture["atomic"])
        if calibrate:
            with runtime.Trace() as trace:
                restored = oracle_answers(args, environment, root, scope, files, trace, baseline_queries, spec, root_work)
            if restored != expected:
                raise ValueError("the calibrated oracle did not recover its original answers")
            measurement = trace.record()
            first = runtime.metrics(measurement, expected)["firstCorrectAnswerMs"]
            outputs[phase]["restored"] = {"answers": restored, "runtime": measurement,
                                          "elapsedAfterRestoreMs": (trace.started - before_restore) / 1e6 + first}
        if guard.snapshot_checkout(root)["sha256"] != original["sha256"]:
            raise ValueError("the native edit fixture did not restore the original checkout")
    return outputs


def await_successor(args, service, environment, previous, deadline):
    while time.monotonic() < deadline:
        observed = scale_request_path.control(args, service, environment, "status")["manager"]
        for entry in observed["contexts"]:
            if entry["contextId"] == previous["contextId"] and entry["fresh"] and entry["identity"]["generation"] > previous["generation"]:
                return True
        time.sleep(min(0.2, max(0, deadline - time.monotonic())))
    return False


def read_index(args, peer, trace, tree, service, spec, queries, expected, modules, maximum, previous=None, *, measure_startup=False):
    root, environment, scope, files = tree
    started = time.monotonic_ns()
    deadline = started / 1e9 + args.timeout
    retries = []
    for _ in range(3):
        first_op = len(trace.operations)
        try:
            answers, context = navigation.indexed_batches(peer, spec, scope, files, root, queries, trace, maximum)
        except ValueError as error:
            code = error.failure if isinstance(error, scale.RPCError) else str(error).removeprefix("indexed query failed: ")
            if code not in TRANSIENT:
                raise
            retries.append(code)
            if time.monotonic() >= deadline:
                break
            if previous is not None and not await_successor(args, service, environment, previous, deadline):
                break
            continue
        finished = time.monotonic_ns()
        elapsed = (finished - started) / 1e6
        identity = context["identity"]
        if elapsed > args.timeout * 1000:
            raise navigation.CandidateFailure("saved navigation exceeded the scenario deadline")
        if (answers != expected["answers"] or context["scope"]["mainModules"] != modules
                or previous and (identity["contextId"] != previous["contextId"] or identity["generation"] <= previous["generation"])):
            raise navigation.CandidateFailure("saved navigation differs from the frozen oracle or failed to publish a generation")
        startup = None
        if measure_startup:
            # At the verified answer boundary, before post-run checkout reads.
            startup = {"wallMs": trace.millis(finished), "cpuSeconds": trace.tree.cpu_seconds()}
        actual = guard.snapshot_checkout(root)["sha256"]
        if actual != expected["checkoutSHA256"]:
            raise navigation.CandidateFailure("indexed navigation changed the frozen checkout")
        counters = indexed_scale.service_state(args, service, environment)
        first = trace.operations[first_op]
        result = {"answers": answers, "checkoutSHA256": actual, "identity": identity, "mainModules": modules,
                  "elapsedMs": elapsed, "firstCorrectAtMs": first["startMs"] + first["elapsedMs"],
                  "retries": retries, "counters": counters}
        if startup is not None:
            result["startup"] = startup
        return result
    raise navigation.CandidateFailure(f"saved navigation did not become ready: {retries}")


def batch_limit(peer, spec, trace):
    listed = trace.call("tools/list", peer.call, "tools/list", {})
    catalog = navigation.verify_mcp_catalog(listed, spec, "indexed")
    tool = next(item for item in catalog if item["name"] == "goplsd_index_batch")
    maximum = tool["inputSchema"]["properties"]["queries"]["maxItems"]
    if type(maximum) is not int or maximum <= 0:
        raise ValueError("the indexed catalog lacks a positive batch limit")
    return maximum


def indexed_warm(peer, trace, tree, spec, queries, maximum, first, repeats):
    root, _, scope, files = tree

    def query_all():
        answers, context = navigation.indexed_batches(peer, spec, scope, files, root, queries, trace, maximum)
        return answers, context["identity"]

    navigation.repeat_navigation(repeats, trace, (first["answers"], first["identity"]), query_all)


def warm_batch_metrics(trace, repeats, batches):
    if not repeats:
        return None
    calls = [row for row in trace["operations"] if row["round"] > 0 and row["operation"] == "indexed-batch"]
    rounds = defaultdict(list)
    for row in calls:
        if row["status"] != "returned":
            raise ValueError("a warm round did not return every batch")
        rounds[row["round"]].append(row["elapsedMs"])
    if set(rounds) != set(range(1, repeats + 1)) or any(len(round_calls) != batches for round_calls in rounds.values()):
        raise ValueError("warm batch timing is incomplete")
    stats = scale.stats([sum(duration) for duration in rounds.values()])
    metric = trace["memoryKind"]
    start = min(row["startMs"] for row in calls)
    end = max(row["startMs"] + row["elapsedMs"] for row in calls)
    memory = [sample[metric] for sample in trace["ownedProcessSamples"]
              if start <= sample["startMs"] <= end and sample.get(metric) is not None]
    result = {"rounds": repeats, "batchesPerRound": batches, "wireP50Ms": stats["p50"], "wireP95Ms": stats["p95"],
              "memoryKind": metric, "steadyMemoryBytes": None, "steadySamples": len(memory)}
    if memory and not trace["resourceSampleLimitReached"]:
        result["steadyMemoryBytes"] = statistics.median(memory)
    result.update(runtime.metrics(trace, ()))
    return result


def replay(args, tree, spec, control, baseline_queries, renamed_queries, patches, result):
    root, original_env, scope, files = tree
    env = dict(original_env)
    env.pop("GOPLSD_ARTIFACT_STORE", None)
    tree = root, env, scope, files
    modules = control["mainModules"]
    expected = result["oracle"]
    initial = expected["baseline"]
    variants = {phase: changed_files(root, patches[phase], control["editPhases"][phase], args.timeout) for phase in PHASES}
    if guard.snapshot_checkout(root)["sha256"] != initial["checkoutSHA256"]:
        raise ValueError("the indexed checkout differs from the frozen baseline")
    with runtime.Trace() as trace, navigation.product_session(args, spec, env, root, trace) as (peer, service):
        maximum = batch_limit(peer, spec, trace)
        before = read_index(args, peer, trace, tree, service, spec, baseline_queries, initial, modules, maximum)
        result["baseline"] = dict(before, batchLimit=maximum)
        indexed_warm(peer, trace, tree, spec, baseline_queries, maximum, before, args.warm_repeats)
        for phase in PHASES:
            result["stage"] = phase
            fixture = control["editPhases"][phase]
            old, new = variants[phase]
            try:
                write_files(root, new, atomic=fixture["atomic"])
                probes = renamed_queries if phase == "api" else baseline_queries
                current = read_index(args, peer, trace, tree, service, spec, probes, expected[phase], modules, maximum, before["identity"])
            finally:
                before_restore = time.monotonic_ns()
                write_files(root, old, atomic=fixture["atomic"])
            restored = read_index(args, peer, trace, tree, service, spec, baseline_queries, initial, modules, maximum, current["identity"])
            restored["elapsedAfterRestoreMs"] = (trace.started - before_restore) / 1e6 + restored["firstCorrectAtMs"]
            result["phases"][phase] = {"patched": current, "restored": restored,
                                       "typeChecks": current["counters"]["typeChecks"] - before["counters"]["typeChecks"]}
            before = restored
        result["stage"] = "drain-store"
        saved = indexed_scale.wait_for_saves(args, service, env)
        if not saved.get("saved") or saved.get("failed") or saved.get("dropped"):
            raise navigation.CandidateFailure("edits did not leave a drained, usable artifact store")
        result["storeBeforeStop"] = saved
    result["residentRuntime"] = trace.record()
    result["stage"] = "restart"
    with runtime.Trace() as trace, navigation.product_session(args, spec, env, root, trace) as (peer, service):
        maximum = batch_limit(peer, spec, trace)
        restored = read_index(args, peer, trace, tree, service, spec, baseline_queries, initial, modules, maximum)
        result["restart"] = dict(restored, batchLimit=maximum)
        indexed_warm(peer, trace, tree, spec, baseline_queries, maximum, restored, args.warm_repeats)
    result["restartRuntime"] = trace.record()
    for name, lifetime in (("baseline", "residentRuntime"), ("restart", "restartRuntime")):
        limit = result[name]["batchLimit"]
        operations = sum(len(query["operations"]) for query in baseline_queries)
        result[name]["warmMetrics"] = warm_batch_metrics(result[lifetime], args.warm_repeats, (operations + limit - 1) // limit)


def edits_match_anchors(answers, control, positives, definitions):
    api = control["apiQuery"]["id"]
    operations = {query["id"]: set(query["operations"]) for query in [control["apiQuery"], *positives]}
    if ({key: set(result) for key, result in answers.items()} != operations
            or len(answers[api]["references"]) != control["expectedReferences"]):
        return False
    try:
        navigation.verify_definition_files(dict(definitions, **{api: control["apiDefinitionFile"]}), answers)
    except ValueError:
        return False
    for operations in answers.values():
        for locations in operations.values():
            if not locations or len({tuple(span) for span in locations}) != len(locations):
                return False
            for span in locations:
                if (len(span) != 6 or span[0] not in {"checkout", "sdk"} or Path(span[1]).is_absolute() or ".." in Path(span[1]).parts
                        or any(type(value) is not int or value < 0 for value in span[2:]) or span[2:4] >= span[4:]):
                    return False
    return True


def verify_passing_edits(proof, control):
    expected = proof["oracle"]
    if (set(expected) != {"baseline", *PHASES} or set(proof["phases"]) != set(PHASES)
            or proof["editPatches"] != {phase: control["editPhases"][phase]["sha256"] for phase in PHASES}
            or proof["controlsManifestSHA256"] != acceptance_control.control_digest(proof["control"])
            or proof["queryCatalogSHA256"] != scale.manifest_entry_digest(oracle.ACCEPTANCE_QUERIES, control["corpus"])):
        return False
    original = expected["baseline"]
    recipe, _, positives = profiles.load_recipe({"corpus": control["corpus"]}, control["profile"])
    definitions = recipe["definitionFiles"]
    if not edits_match_anchors(original["answers"], control, positives, definitions):
        return False

    def matches(row, wanted):
        return (row["answers"] == wanted["answers"] and row["checkoutSHA256"] == wanted["checkoutSHA256"]
                and row["mainModules"] == control["mainModules"])

    if not matches(proof["baseline"], original) or not matches(proof["restart"], original):
        return False
    preceding = proof["baseline"]["identity"]
    for phase in PHASES:
        native, replayed = expected[phase], proof["phases"][phase]
        patched, restored = replayed["patched"], replayed["restored"]
        files = control["editPhases"][phase]["files"]
        if (native["diagnostics"] != {"checkedFiles": files, "errorDiagnostics": 0}
                or [item["path"] for item in native["changes"]] != files
                or not all(item["change"] == "changed" and item["allowed"] for item in native["changes"])
                or not edits_match_anchors(native["answers"], control, positives, definitions)
                or (native["answers"] == original["answers"]) != (phase == "leaf")
                or not matches(patched, native) or not matches(restored, original)
                or patched["identity"]["contextId"] != preceding["contextId"]
                or restored["identity"]["contextId"] != preceding["contextId"]
                or not preceding["generation"] < patched["identity"]["generation"] < restored["identity"]["generation"]
                or replayed["typeChecks"] < 0):
            return False
        preceding = restored["identity"]
    repeats = proof["warmRepeats"]
    if type(repeats) is not int or not 0 <= repeats <= 20:
        return False
    if repeats:
        operations = sum(len(values) for values in original["answers"].values())
        for name, lifetime in (("baseline", "residentRuntime"), ("restart", "restartRuntime")):
            limit = proof[name]["batchLimit"]
            if type(limit) is not int or limit <= 0:
                return False
            measured = warm_batch_metrics(proof[lifetime], repeats, (operations + limit - 1) // limit)
            if proof[name]["warmMetrics"] != measured:
                return False
    before, after = proof["storeBeforeStop"], proof["restart"]["counters"]
    return (before["saved"] > 0 and before["pending"] == before["failed"] == before["dropped"] == 0
            and after["storeHits"] > 0 and after["storeErrors"] == 0)


def run(args, work, result, control):
    go = scale.resolve_go(scale.absolute_program(args.go))
    prepared = work / "source"
    setup = ["prepare-source", control["corpus"], "--prepared", str(prepared), "--go", str(go)]
    if args.source:
        setup.extend(("--source", str(args.source)))
    oracle.main(setup)
    source = profiles.load(prepared / "source.json")
    directory = work / "profile"
    directory.mkdir()
    prep = profiles.prepare(go, prepared, directory, source, control["profile"], args.timeout)
    spec = profiles.load(directory / "scope.json")
    if len(prep["mainModules"]) != control["mainModules"]:
        raise ValueError("saved edits must use the complete workspace profile")
    _, positives = oracle.read_campaign_queries(prepared, prep["queries"])
    baseline, renamed = queries_for(control, positives)
    patches = {phase: oracle.fixture_asset(control["editPhases"][phase], "saved edit") for phase in PHASES}
    result.update(sourceRevision=source["revision"], target=spec["target"], warmRepeats=args.warm_repeats,
                  backend=navigation.native_tools(go, args.backend, args.backend_manifest),
                  queryCatalogSHA256=source["queryCatalogSHA256"], controlsManifestSHA256=acceptance_control.control_digest(args.control),
                  editPatches={phase: control["editPhases"][phase]["sha256"] for phase in PHASES}, phases={})
    native = SimpleNamespace(backend=args.backend, timeout=args.timeout, warm_repeats=args.warm_repeats)
    root_work = work / "native"
    repository = prepared / "repository"
    original = prepare_worktree(root_work, repository, source, spec, go, args.timeout)
    result["oracle"] = capture_oracle(native, original, root_work, spec, control, baseline, renamed, patches,
                                      calibrate=args.calibrate)
    checkout = result["oracle"]["baseline"]["checkoutSHA256"]
    identity = {key: result[key] for key in ("control", "sourceRevision", "target", "backend", "editPatches", "controlsManifestSHA256")}
    identity.update(checkoutSHA256=checkout, profileManifestSHA256=spec["profileManifestSHA256"],
                    queryCatalogSHA256=source["queryCatalogSHA256"], sourceManifestSHA256=source["sourceManifestSHA256"],
                    mainModules=prep["mainModules"], inventory=prep["inventory"], warmRepeats=args.warm_repeats,
                    system=runtime.observed_system(go, repository, reference=True))
    result["recoveryIdentity"] = identity
    if args.calibrate:
        phases = result["oracle"]
    else:
        result["candidateSHA256"] = scale.digest(args.broker)
        budget = None
        if args.recovery_plan is not None or args.baseline is not None:
            budget = acceptance_control.verify_recovery_plan(args.recovery_plan, args.baseline, identity,
                                                              result["candidateSHA256"], result["startedAt"], result["referenceLoadBefore"])
        result["stage"] = "candidate baseline"
        store = work / "store"
        store.mkdir(mode=0o700)
        candidate = SimpleNamespace(go=go, backend=args.backend, manifest=args.backend_manifest, broker=args.broker,
                                    artifact_store=store, frontend="indexed", timeout=args.timeout, warm_repeats=args.warm_repeats,
                                    extended=False, mode="wall")
        indexed = prepare_worktree(work / "indexed", repository, source, spec, go, args.timeout)
        replay(candidate, indexed, spec, control, baseline, renamed, patches, result)
        if not verify_passing_edits(result, control):
            raise navigation.CandidateFailure("the saved edits and restart did not prove the frozen scenario")
        phases = result["phases"]
    worst = max(phases[phase]["restored"]["elapsedAfterRestoreMs"] for phase in PHASES)
    result.update(status="PASS", stage="complete", restoredCheckout={"beforeSHA256": checkout, "afterSHA256": checkout},
                  repairedAttach={acceptance_control.RECOVERY_METRIC: worst})
    if not args.calibrate:
        verdict = {"status": "BLOCKED", "reason": "missing frozen recovery budget"}
        if budget is not None:
            verdict = dict(budget, status="PASS")
            if worst > budget["maxFirstCorrectAfterRestoreMs"]:
                verdict.update(status="FAIL", reason="saved-edit recovery exceeded the frozen budget")
                result.update(status="FAIL", stage="recovery budget", reason=verdict["reason"])
        result["recoveryVerdict"] = verdict
