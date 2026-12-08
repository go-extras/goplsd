"""Verify one declared type-error and repair control in an owned checkout."""

import argparse
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import subprocess
import tempfile
import time
from types import SimpleNamespace

import acceptance_cell
import acceptance_guard
import acceptance_navigation
import acceptance_profiles
import acceptance_runtime
import acceptance_verdict
import oracle_test_scope
import scale
import shared_index_oracle as oracle


CONTROLS = oracle.ACCEPTANCE_SOURCES.with_name("acceptance-controls.json")
RECOVERY_METRIC = "firstCorrectAfterRestoreMs"


def verify_recovery_plan(path, baseline_path, identity, candidate_digest, started):
    require = acceptance_verdict.require
    require(path is not None and baseline_path is not None, "recovery qualification needs a frozen plan and oracle baseline")
    plan_bytes, baseline_bytes = path.read_bytes(), baseline_path.read_bytes()
    plan, baseline = json.loads(plan_bytes), json.loads(baseline_bytes)
    plan_digest = hashlib.sha256(plan_bytes).hexdigest()
    baseline_digest = hashlib.sha256(baseline_bytes).hexdigest()
    require(plan["format"] == 1 and plan["candidateSHA256"] == candidate_digest and plan["baselineSHA256"] == baseline_digest,
            "the recovery plan names different candidate or baseline bytes")
    maximum = plan["maxFirstCorrectAfterRestoreMs"]
    require(acceptance_verdict.metric(maximum), "the frozen recovery budget must be nonnegative and finite")
    require(baseline["status"] == "PASS" and baseline["mode"] == "calibration" and baseline["recoveryIdentity"] == identity,
            "the recovery baseline did not qualify the same control and host")
    checkout = baseline["restoredCheckout"]
    require(checkout["beforeSHA256"] == checkout["afterSHA256"] == identity["checkoutSHA256"]
            and baseline["restoredFileSHA256"] == identity["originalFileSHA256"],
            "the recovery baseline did not restore the frozen checkout")
    from_timestamp = acceptance_verdict.parse_timestamp
    require(from_timestamp(baseline["recordedAt"]) < from_timestamp(plan["frozenAt"]) < from_timestamp(started),
            "the recovery plan must be frozen after calibration and before the candidate attempt")
    measured = baseline["repairedAttach"][RECOVERY_METRIC]
    require(acceptance_verdict.metric(measured), "the recovery baseline lacks a first correct answer")
    return {"planSHA256": plan_digest, "baselineSHA256": baseline_digest,
            "baselineFirstCorrectAfterRestoreMs": measured, "maxFirstCorrectAfterRestoreMs": maximum}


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


def run(args, work, result):
    go = scale.resolve_go(scale.absolute_program(args.go))
    control = acceptance_profiles.load(CONTROLS)["controls"][args.control]
    prepared = work / "source"
    setup = ["prepare-source", control["corpus"], "--prepared", str(prepared), "--go", str(go)]
    if args.source:
        setup.extend(("--source", str(args.source)))
    oracle.main(setup)
    profile = work / "profile"
    profile.mkdir()
    source_record = acceptance_profiles.load(prepared / "source.json")
    preparation = acceptance_profiles.prepare(go, prepared, profile, source_record, control["profile"], args.timeout)
    scope_path = profile / "scope.json"
    spec = acceptance_profiles.load(scope_path)
    if control["query"] not in preparation["queries"] or spec["original"]["roots"].keys() != {"checkout"}:
        raise ValueError("the control requires a selected query in one owned checkout")
    root = Path(spec["original"]["roots"]["checkout"])
    _, queries = oracle.read_campaign_queries(prepared, [control["query"]])
    source = root / queries[0]["file"]
    original = source.read_bytes()
    suffix = control["append"].encode("utf-8")
    modified = original + suffix
    expected_line = original.count(b"\n") + control["diagnosticLineInAppend"]
    probe_args = SimpleNamespace(backend=args.backend, backend_manifest=args.backend_manifest, timeout=args.timeout)
    reference_work = work / "reference"
    reference_work.mkdir()
    expected = oracle.capture_campaign_oracle(probe_args, spec, prepared, queries, go, reference_work)
    result.update(sourceRevision=source_record["revision"], target=spec["target"], backend=expected["tools"],
                  fixturePatchSHA256=hashlib.sha256(suffix).hexdigest(),
                  controlsManifestSHA256=scale.digest(CONTROLS), sourceFile=queries[0]["file"],
                  scopeSHA256=scale.digest(scope_path), originalFileSHA256=scale.digest(source))
    identity = {key: result[key] for key in ("control", "sourceRevision", "target", "backend", "fixturePatchSHA256",
                                             "controlsManifestSHA256", "originalFileSHA256")}
    identity.update(profileManifestSHA256=spec["profileManifestSHA256"], sourceManifestSHA256=source_record["sourceManifestSHA256"],
                    queryCatalogSHA256=source_record["queryCatalogSHA256"],
                    profile={key: spec[key] for key in ("profileID", "directoryFilters", "moduleMode", "indexTests", "cgo", "tags")},
                    mainModules=preparation["mainModules"], inventory=preparation["inventory"],
                    checkoutSHA256=expected["checkouts"]["source"]["afterSHA256"],
                    system=acceptance_cell.observed_system(go, root), cacheStates=acceptance_cell.CACHE_STATES)
    result["recoveryIdentity"] = identity
    budget = None
    if not args.calibrate:
        result["candidateSHA256"] = scale.digest(args.broker)
        if args.recovery_plan is not None or args.baseline is not None:
            budget = verify_recovery_plan(args.recovery_plan, args.baseline, identity,
                                          result["candidateSHA256"], result["startedAt"])
        candidate = SimpleNamespace(go=go, backend=args.backend, manifest=args.backend_manifest, broker=args.broker,
                                    frontend="indexed", timeout=args.timeout, extended=False, mode="wall")
    execution = work / "execution"
    execution.mkdir()
    base, fixed = oracle.campaign_environment(go, spec, execution, args.timeout)
    roots, environment, patterns = oracle.campaign_scope(spec["original"], base, execution / "restored-build")
    scope = oracle_test_scope.Scope(roots, fixed)
    preflight_env = dict(environment, GOCACHE=str(execution / "scope-build"))
    go_files = scope.selected_sources(oracle_test_scope.graph(go, root, preflight_env, patterns, spec["tags"], args.timeout,
                                                             tests=spec["indexTests"]), spec["indexTests"])
    try:
        source.write_bytes(modified)
        result["mutatedFileSHA256"] = scale.digest(source)
        invalid_env = dict(environment, GOCACHE=str(execution / "diagnostic-build"))
        result["nativeDiagnostic"] = collect_diagnostic(probe_args, invalid_env, root, source, spec, work, control, expected_line)
        if not args.calibrate:
            result["stage"] = "indexed refusal"
            invalid_env = dict(environment, GOCACHE=str(execution / "invalid-index-build"))
            with acceptance_guard.read_only_checkout(root), acceptance_runtime.Trace() as trace:
                try:
                    with acceptance_navigation.product_peer(candidate, spec, invalid_env, root, trace):
                        result["invalidStateCode"] = None
                except scale.RPCError as error:
                    result["invalidStateCode"] = error.failure
            if result["invalidStateCode"] != control["indexedError"]:
                raise acceptance_navigation.CandidateFailure("the intentional type error returned an unexpected indexed admission result")
    finally:
        repaired_at = time.monotonic_ns()
        source.write_bytes(original)
    result["restoredFileSHA256"] = scale.digest(source)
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
    recovery[RECOVERY_METRIC] = (trace.started - repaired_at) / 1e6 + recovery["firstCorrectAnswerMs"]
    result.update(status="PASS", stage="complete", repairedAttach=recovery, runtime=runtime,
                  oracleAnswers=expected["answers"], restoredAnswers=restored)
    if not args.calibrate:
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
    parser.add_argument("--calibrate", action="store_true", help="measure repaired navigation using independent private gopls")
    parser.add_argument("--recovery-plan", type=Path, help="frozen candidate and recovery budget JSON")
    parser.add_argument("--baseline", type=Path, help="raw campaign-control calibration report")
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=120)
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    if args.calibrate and (args.broker or args.recovery_plan or args.baseline) or not args.calibrate and not args.broker:
        parser.error("calibration takes only oracle inputs and indexed replay requires --broker")
    result = {"status": "BLOCKED", "stage": "preflight", "control": args.control,
              "mode": "calibration" if args.calibrate else "indexed", "startedAt": datetime.now(timezone.utc).isoformat()}
    try:
        with tempfile.TemporaryDirectory(prefix="si-control-") as directory:
            run(args, Path(directory).resolve(), result)
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        failure = not args.calibrate and result["stage"] != "preflight"
        result.update(status="FAIL" if failure else "BLOCKED", reason=str(error))
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1
