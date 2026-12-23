"""Verify one declared failure and repair control in an owned checkout."""

import argparse
from contextlib import ExitStack
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time
from types import SimpleNamespace

import acceptance_guard
import acceptance_navigation
import acceptance_profiles
import acceptance_runtime
import acceptance_verdict
import oracle_test_scope
import scale
import scale_indexed_mcp
import shared_index_oracle as oracle


CONTROLS = oracle.ACCEPTANCE_SOURCES.with_name("acceptance-controls.json")
RECOVERY_METRIC = "firstCorrectAfterRestoreMs"


def control_digest(name):
    """Digest one control's entry and the shared settings, so editing another control keeps its evidence valid."""
    return scale.manifest_entry_digest(CONTROLS, name, collection="controls")


def verify_recovery_plan(path, baseline_path, identity, candidate_digest, started, load_before, *, engine=False):
    require = acceptance_verdict.require
    require(path is not None and baseline_path is not None, "recovery qualification needs a frozen plan and oracle baseline")
    plan_bytes, baseline_bytes = path.read_bytes(), baseline_path.read_bytes()
    plan, baseline = json.loads(plan_bytes), json.loads(baseline_bytes)
    plan_digest = hashlib.sha256(plan_bytes).hexdigest()
    baseline_digest = hashlib.sha256(baseline_bytes).hexdigest()
    require(plan["format"] == 1 and plan["candidateSHA256"] == candidate_digest and plan["baselineSHA256"] == baseline_digest,
            "the recovery plan names different candidate or baseline bytes")
    require(plan.get("arm") == (acceptance_navigation.ENGINE_ARM if engine else None) and "arm" not in baseline,
            "the recovery plan must name the selected arm and use an independent oracle baseline")
    maximum = plan["maxFirstCorrectAfterRestoreMs"]
    require(acceptance_verdict.metric(maximum), "the frozen recovery budget must be nonnegative and finite")
    require(baseline["status"] == "PASS" and baseline["mode"] == "calibration" and baseline["recoveryIdentity"] == identity,
            "the recovery baseline did not qualify the same control and host")
    load_limit = plan.get("maxReferenceLoad1Before")
    acceptance_verdict.require_reference_start(baseline.get("referenceLoadBefore"), load_limit, "recovery calibration")
    require(acceptance_verdict.load_observation(baseline.get("referenceLoadAfter")), "missing reference host load after recovery calibration")
    acceptance_verdict.require_reference_start(load_before, load_limit, "recovery candidate")
    checkout = baseline["restoredCheckout"]
    original_file = identity.get("originalFileSHA256")
    require(checkout["beforeSHA256"] == checkout["afterSHA256"] == identity["checkoutSHA256"]
            and (original_file is None or baseline["restoredFileSHA256"] == original_file),
            "the recovery baseline did not restore the frozen checkout")
    from_timestamp = acceptance_verdict.parse_timestamp
    require(from_timestamp(baseline["recordedAt"]) < from_timestamp(plan["frozenAt"]) < from_timestamp(started),
            "the recovery plan must be frozen after calibration and before the candidate attempt")
    measured = baseline["repairedAttach"][RECOVERY_METRIC]
    require(acceptance_verdict.metric(measured), "the recovery baseline lacks a first correct answer")
    return {"planSHA256": plan_digest, "baselineSHA256": baseline_digest,
            "baselineFirstCorrectAfterRestoreMs": measured, "maxFirstCorrectAfterRestoreMs": maximum,
            "maxReferenceLoad1Before": load_limit}


def verify_recovery_duration(proof, control):
    elapsed = proof["repairedAttach"][RECOVERY_METRIC]
    if "editPhases" in control:
        phases = proof["oracle"] if proof["mode"] == "calibration" else proof["phases"]
        durations = [phases[phase]["restored"]["elapsedAfterRestoreMs"] for phase in control["editPhases"]]
        measured = max(durations) if all(acceptance_verdict.metric(value) for value in durations) else None
    else:
        before_trace = proof["restoreToTraceMs"]
        navigation = acceptance_runtime.metrics(proof["runtime"], proof["restoredAnswers"])["firstCorrectAnswerMs"]
        measured = before_trace + navigation if acceptance_verdict.metric(before_trace) else None
    if not acceptance_verdict.metric(elapsed) or elapsed != measured:
        raise ValueError("the recovery duration differs from the recorded restore and navigation")
    return elapsed


def collect_diagnostic(args, env, root, source, spec, work, control, line):
    uri = source.as_uri()
    with acceptance_guard.read_only_checkout(root), scale.lsp(args, env, root, "independent", work, None, profile_env={}) as peer:
        peer.initialize(root, options={"buildFlags": ["-tags=" + ",".join(spec["tags"])],
                                       "directoryFilters": spec.get("directoryFilters", [])})
        peer.send(method="textDocument/didOpen", params={"textDocument": {"uri": uri, "languageId": "go", "version": 1,
                                                                         "text": source.read_text(encoding="utf-8")}})
        deadline = time.monotonic() + args.timeout
        while True:
            message = peer.receive(deadline)
            parameters = message.get("params") or {}
            if message.get("method") == "textDocument/publishDiagnostics" and parameters.get("uri") == uri:
                for item in parameters["diagnostics"]:
                    if (item.get("severity") == 1 and item["range"]["start"]["line"] == line
                            and control["diagnosticText"] in item["message"]):
                        return {key: item[key] for key in ("message", "range", "severity")}
            peer.observe(message)


def patch_digest(control):
    replacement = control.get("replace")
    data = json.dumps(replacement, sort_keys=True).encode("utf-8") if replacement else control["append"].encode("utf-8")
    return hashlib.sha256(data).hexdigest()


def vendor_replacement(root, spec, replacement):
    if spec["moduleMode"] != "vendor" or replacement["file"] != "vendor/modules.txt":
        raise ValueError("a vendor replacement requires the selected vendor manifest")
    path = root / replacement["file"]
    if path.resolve(strict=True) != path:
        raise ValueError("the selected vendor manifest must be a regular file in the owned checkout")
    original = path.read_bytes()
    before, after = (replacement[key].encode("utf-8") for key in ("before", "after"))
    if not before or before == after or original.count(before) != 1:
        raise ValueError("the frozen vendor stanza must occur exactly once and change")
    modified = original.replace(before, after)
    if (hashlib.sha256(original).hexdigest() != replacement["originalSHA256"]
            or hashlib.sha256(modified).hexdigest() != replacement["invalidSHA256"]):
        raise ValueError("the vendor manifest bytes do not match the frozen mutation")
    return path, original, modified


def vendor_diagnostic(args, env, root, source, spec, control):
    diagnostic = control["diagnosticText"]
    tags = ["-tags=" + ",".join(spec["tags"])] if spec["tags"] else []
    pattern = "./" + source.parent.relative_to(root).as_posix()
    sdk = subprocess.run([args.go, "list", *tags, pattern], cwd=root, env=env, capture_output=True,
                         text=True, timeout=args.timeout, check=False)
    # gopls check reports workspace load failures on stderr, even when its exit code is zero.
    checked = subprocess.run([args.backend, "check", str(source.relative_to(root))], cwd=root, env=env,
                             capture_output=True, text=True, timeout=args.timeout, check=True)
    if sdk.returncode == 0 or diagnostic not in sdk.stderr or diagnostic not in checked.stderr:
        raise ValueError("the Go SDK and private gopls must report the frozen vendor load failure")
    return {"message": diagnostic, "method": "private-gopls-check-stderr", "sdkExitCode": sdk.returncode}


def refuse_resident_definition(peer, root, query):
    offset, _ = oracle.query_point(root, query)
    arguments = {"uri": (root / query["file"]).as_uri(), "byteOffset": offset}
    try:
        raw = peer.call("tools/call", {"name": "goplsd_index_definition", "arguments": arguments})
    except scale.RPCError as error:
        return {"outcome": "REFUSED", "errorCode": error.failure}
    payload = raw.get("structuredContent") or {}
    if raw.get("isError") is not True or payload.get("locations"):
        return {"outcome": "ACCEPTED"}
    return {"outcome": "REFUSED", "errorCode": raw.get("_meta", {}).get(scale_indexed_mcp.ERROR_META, {}).get("code")}


def indexed_candidate(args, go, **options):
    candidate = SimpleNamespace(go=go, broker=args.broker, frontend="indexed", timeout=args.timeout,
                                extended=False, mode="wall", engine=args.engine, **options)
    if args.engine:
        candidate.candidate_sha256 = scale.digest(args.broker)
        candidate.engine_checks = []
    else:
        candidate.backend, candidate.manifest = args.backend, args.backend_manifest
    return candidate


def verify_passing_control(proof, control):
    if proof.get("arm") == acceptance_navigation.ENGINE_ARM:
        if "editPhases" in control:
            checks = {"residentRuntime": "accepted", "restartRuntime": "accepted"}
        else:
            checks = {"invalidRuntime": "refused", "runtime": "accepted"}
            if control.get("replace"):
                checks["residentRuntime"] = "accepted"
        if proof.get("mode") != "indexed" or not all(
            acceptance_navigation.checked_engine(proof.get(key), proof.get("candidateSHA256"), admission)
            for key, admission in checks.items()
        ):
            return False
    if "editPhases" in control:
        import acceptance_edits

        return acceptance_edits.verify_passing_edits(proof, control)
    diagnostic = proof["nativeDiagnostic"]
    if (proof["fixturePatchSHA256"] != patch_digest(control) or proof["controlsManifestSHA256"] != control_digest(proof["control"])
            or proof["invalidStateCode"] != control["indexedError"]
            or control["diagnosticText"] not in diagnostic["message"]
            or proof["restoredCheckout"]["beforeSHA256"] != proof["restoredCheckout"]["afterSHA256"]
            or proof["originalFileSHA256"] != proof["restoredFileSHA256"]):
        return False
    baseline = proof["oracleAnswers"]
    query = control["query"]
    operations = baseline.get(query, {})
    if set(baseline) != {query} or not any(operations.values()) or proof["restoredAnswers"] != baseline:
        return False
    if not (replacement := control.get("replace")):
        return diagnostic["severity"] == 1
    profile, _, _ = acceptance_profiles.load_recipe({"corpus": control["corpus"]}, control["profile"])
    expected_file = profile["definitionFiles"][query]
    return (proof["mutationFile"] == replacement["file"]
            and proof["originalFileSHA256"] == replacement["originalSHA256"]
            and proof["mutatedFileSHA256"] == replacement["invalidSHA256"]
            and diagnostic["method"] == "private-gopls-check-stderr"
            and type(diagnostic["sdkExitCode"]) is int and diagnostic["sdkExitCode"] > 0
            and proof["residentRefusal"] == {"outcome": "REFUSED", "errorCode": control["indexedError"]}
            and set(operations) == {"definition"}
            and {tuple(span[:2]) for span in operations["definition"]} == {tuple(expected_file)}
            and proof["residentAnswers"] == baseline)


def run(args, work, result):
    control = acceptance_profiles.load(CONTROLS)["controls"][args.control]
    if "editPhases" in control:
        import acceptance_edits

        acceptance_edits.run(args, work, result, control)
        return
    go = scale.resolve_go(scale.absolute_program(args.go))
    prepared = work / "source"
    setup = ["prepare-source", control["corpus"], "--prepared", str(prepared), "--go", str(go)]
    if args.source:
        setup.extend(("--source", str(args.source)))
    oracle.main(setup)
    profile = work / "profile"
    profile.mkdir()
    source_record = acceptance_profiles.load(prepared / "source.json")
    preparation = acceptance_profiles.prepare(go, prepared, profile, source_record, control["profile"], args.timeout,
                                              warm_repeats=args.warm_repeats)
    scope_path = profile / "scope.json"
    spec = acceptance_profiles.load(scope_path)
    if control["query"] not in preparation["queries"] or spec["original"]["roots"].keys() != {"checkout"}:
        raise ValueError("the control requires a selected query in one owned checkout")
    root = Path(spec["original"]["roots"]["checkout"])
    _, queries = oracle.read_campaign_queries(prepared, [control["query"]])
    query, = queries
    source = root / query["file"]
    replacement = control.get("replace")
    if replacement:
        if query["operations"] != ["definition"]:
            raise ValueError("the vendor failure control requires one known-positive definition")
        mutation, original, modified = vendor_replacement(root, spec, replacement)
    else:
        mutation = source
        original = source.read_bytes()
        modified = original + control["append"].encode("utf-8")
        expected_line = original.count(b"\n") + control["diagnosticLineInAppend"]
    probe_args = SimpleNamespace(go=go, backend=args.backend, backend_manifest=args.backend_manifest, timeout=args.timeout)
    reference_work = work / "reference"
    reference_work.mkdir()
    definitions = {name: location for name, location in spec.get("definitionFiles", {}).items() if name == query["id"]}
    oracle_spec = dict(spec, definitionFiles=definitions)
    expected = oracle.capture_campaign_oracle(probe_args, oracle_spec, prepared, queries, go, reference_work)
    result.update(sourceRevision=source_record["revision"], target=spec["target"], backend=expected["tools"],
                  fixturePatchSHA256=patch_digest(control),
                  controlsManifestSHA256=control_digest(args.control), sourceFile=query["file"],
                  scopeSHA256=scale.digest(scope_path), originalFileSHA256=scale.digest(mutation),
                  mutationFile=mutation.relative_to(root).as_posix())
    identity = {key: result[key] for key in ("control", "sourceRevision", "target", "backend", "fixturePatchSHA256",
                                             "controlsManifestSHA256", "originalFileSHA256")}
    identity.update(profileManifestSHA256=spec["profileManifestSHA256"], sourceManifestSHA256=source_record["sourceManifestSHA256"],
                    queryCatalogSHA256=source_record["queryCatalogSHA256"],
                    profile={key: spec[key] for key in ("profileID", "directoryFilters", "moduleMode", "indexTests", "cgo", "tags")},
                    mainModules=preparation["mainModules"], inventory=preparation["inventory"],
                    checkoutSHA256=expected["checkouts"]["source"]["afterSHA256"],
                    system=acceptance_runtime.observed_system(go, root), cacheStates=acceptance_runtime.CACHE_STATES)
    result["recoveryIdentity"] = identity
    budget = None
    if not args.calibrate:
        result["candidateSHA256"] = scale.digest(args.broker)
        if args.recovery_plan is not None or args.baseline is not None:
            budget = verify_recovery_plan(args.recovery_plan, args.baseline, identity,
                                          result["candidateSHA256"], result["startedAt"], result["referenceLoadBefore"],
                                          engine=args.engine)
        candidate = indexed_candidate(args, go)
    execution = work / "execution"
    execution.mkdir()
    base, fixed = oracle.campaign_environment(go, spec, execution, args.timeout)
    roots, environment, patterns = oracle.campaign_scope(spec["original"], base, execution / "restored-build")
    scope = oracle_test_scope.Scope(roots, fixed)
    preflight_env = dict(environment, GOCACHE=str(execution / "scope-build"))
    go_files = scope.selected_sources(oracle_test_scope.graph(go, root, preflight_env, patterns, spec["tags"], args.timeout,
                                                             tests=spec["indexTests"]), spec["indexTests"])
    with ExitStack() as resident:
        peer = None
        if replacement and not args.calibrate:
            result["stage"] = "resident baseline"
            resident_trace = resident.enter_context(acceptance_runtime.Trace())
            with acceptance_guard.read_only_checkout(root):
                peer = resident.enter_context(acceptance_navigation.product_peer(candidate, spec, environment, root, resident_trace))
                baseline, _ = acceptance_navigation.mcp_answers(peer, spec, "indexed", scope, go_files, root, queries, resident_trace)
            result["residentAnswers"] = baseline
            if baseline != expected["answers"]:
                raise acceptance_navigation.CandidateFailure("the resident baseline differs from the oracle")
        try:
            result["stage"] = "preflight"
            mutation.write_bytes(modified)
            result["mutatedFileSHA256"] = scale.digest(mutation)
            invalid_env = dict(environment, GOCACHE=str(execution / "diagnostic-build"))
            if replacement:
                with acceptance_guard.read_only_checkout(root):
                    result["nativeDiagnostic"] = vendor_diagnostic(probe_args, invalid_env, root, source, spec, control)
            else:
                result["nativeDiagnostic"] = collect_diagnostic(probe_args, invalid_env, root, source, spec, work, control, expected_line)
            if peer is not None:
                result["stage"] = "resident refusal"
                with acceptance_guard.read_only_checkout(root):
                    refusal = resident_trace.call("resident-latest", refuse_resident_definition, peer, root, query, probe=query["id"])
                result["residentRefusal"] = refusal
                if refusal != {"outcome": "REFUSED", "errorCode": control["indexedError"]}:
                    raise acceptance_navigation.CandidateFailure("the resident latest query returned an unexpected answer")
            if not args.calibrate:
                result["stage"] = "indexed refusal"
                invalid_env = dict(environment, GOCACHE=str(execution / "invalid-index-build"))
                with acceptance_guard.read_only_checkout(root), acceptance_runtime.Trace() as trace:
                    try:
                        with acceptance_navigation.product_peer(candidate, spec, invalid_env, root, trace):
                            result["invalidStateCode"] = None
                    except scale.RPCError as error:
                        result["invalidStateCode"] = error.failure
                if args.engine:
                    result["invalidRuntime"] = trace.record()
                if result["invalidStateCode"] != control["indexedError"]:
                    raise acceptance_navigation.CandidateFailure("the intentional failure returned an unexpected indexed admission result")
        finally:
            repaired_at = time.monotonic_ns()
            mutation.write_bytes(original)
    if replacement and not args.calibrate:
        result["residentRuntime"] = resident_trace.record()
    result["restoredFileSHA256"] = scale.digest(mutation)
    with acceptance_guard.read_only_checkout(root) as checkout, acceptance_runtime.Trace() as trace:
        result["stage"] = "repair"
        result["restoredCheckout"] = checkout
        if checkout["beforeSHA256"] != expected["checkouts"]["source"]["afterSHA256"]:
            raise acceptance_navigation.CandidateFailure("the repaired checkout differs from the original profile")
        if args.calibrate:
            settings = {"buildFlags": ["-tags=" + ",".join(spec["tags"])], "directoryFilters": spec["directoryFilters"]}
            with scale.lsp(probe_args, environment, root, "independent", work, trace.tree, profile_env={}) as peer:
                trace.call("initialize", peer.initialize, root, options=settings)
                restored = {query["id"]: acceptance_navigation.query(peer, root, query, scope, go_files, trace)
                            for query in queries}
        else:
            restored, _, _, _ = acceptance_navigation.product_answers(candidate, spec, environment, scope, go_files,
                                                                       root, queries, trace)
        if restored != expected["answers"]:
            result["differences"] = {"expected": expected["answers"], "actual": restored}
            raise ValueError("the restored query differs from the original oracle")
    runtime = trace.record()
    recovery = acceptance_runtime.metrics(runtime, restored)
    restore_to_trace = (trace.started - repaired_at) / 1e6
    recovery[RECOVERY_METRIC] = restore_to_trace + recovery["firstCorrectAnswerMs"]
    result.update(status="PASS", stage="complete", repairedAttach=recovery, runtime=runtime,
                  restoreToTraceMs=restore_to_trace, oracleAnswers=expected["answers"], restoredAnswers=restored)
    if not args.calibrate:
        if not verify_passing_control(result, control):
            raise acceptance_navigation.CandidateFailure("the mutation did not prove the frozen error and restoration")
        verdict = {"status": "BLOCKED", "reason": "missing frozen recovery budget"}
        if budget is not None:
            verdict = dict(budget, status="PASS")
            if recovery[RECOVERY_METRIC] > budget["maxFirstCorrectAfterRestoreMs"]:
                verdict.update(status="FAIL", reason="valid-state recovery exceeded the frozen budget")
                result.update(status="FAIL", stage="recovery budget", reason=verdict["reason"])
        result["recoveryVerdict"] = verdict


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--control", required=True, choices=acceptance_profiles.load(CONTROLS)["controls"])
    parser.add_argument("--source", type=Path)
    parser.add_argument("--go", default="go")
    parser.add_argument("--broker", type=scale.absolute_program)
    parser.add_argument("--engine", action="store_true", help="use private gopls only for the oracle and run the embedded broker")
    parser.add_argument("--calibrate", action="store_true", help="measure repaired navigation using independent private gopls")
    parser.add_argument("--max-reference-load1", type=float, help="starting load limit before calibration of the recovery scenario")
    parser.add_argument("--recovery-plan", type=Path, help="frozen candidate and recovery budget JSON")
    parser.add_argument("--baseline", type=Path, help="raw campaign-control calibration report")
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=120)
    parser.add_argument("--warm-repeats", type=int, default=0, help="additional unchanged navigation rounds, from zero to twenty")
    args = parser.parse_args(argv)
    if args.timeout <= 0 or not 0 <= args.warm_repeats <= 20:
        parser.error("--timeout must be positive and --warm-repeats must be between zero and twenty")
    if args.max_reference_load1 is not None and (not args.calibrate or not acceptance_verdict.metric(args.max_reference_load1)):
        parser.error("--max-reference-load1 requires calibration and a nonnegative, finite load limit")
    if args.calibrate and (args.broker or args.recovery_plan or args.baseline) or not args.calibrate and not args.broker:
        parser.error("calibration takes only oracle inputs and indexed replay requires --broker")
    if args.engine and args.calibrate:
        parser.error("calibration runs the independent oracle without a candidate")
    result = {"status": "BLOCKED", "stage": "preflight", "control": args.control,
              "mode": "calibration" if args.calibrate else "indexed", "startedAt": datetime.now(timezone.utc).isoformat()}
    if args.engine:
        result["arm"] = acceptance_navigation.ENGINE_ARM
    try:
        with tempfile.TemporaryDirectory(prefix="si-control-", ignore_cleanup_errors=True) as directory:
            record_load = args.calibrate or args.recovery_plan is not None or args.baseline is not None
            if record_load:
                arm = "recovery calibration" if args.calibrate else "recovery candidate"
                limit = args.max_reference_load1
                if not args.calibrate:
                    if args.recovery_plan is None or args.baseline is None:
                        raise ValueError("recovery qualification needs a frozen plan and oracle baseline")
                    limit = acceptance_profiles.load(args.recovery_plan).get("maxReferenceLoad1Before")
                    if not acceptance_verdict.metric(limit):
                        raise ValueError("missing or invalid frozen recovery reference host load1 limit")
                result["referenceLoadBefore"] = acceptance_runtime.reference_start(limit, args.timeout, arm)
            run(args, Path(directory).resolve(), result)
            if record_load:
                result["referenceLoadAfter"] = os.getloadavg()
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        failure = not args.calibrate and result["stage"] != "preflight"
        result.update(status="FAIL" if failure else "BLOCKED", reason=scale.error_text(error))
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1
