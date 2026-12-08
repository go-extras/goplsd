"""Verify one declared type-error and repair control in an owned checkout."""

import argparse
import hashlib
from pathlib import Path
import subprocess
import tempfile
import time
from types import SimpleNamespace

import acceptance_guard
import acceptance_navigation
import acceptance_profiles
import acceptance_runtime
import oracle_test_scope
import scale
import shared_index_oracle as oracle


CONTROLS = oracle.ACCEPTANCE_SOURCES.with_name("acceptance-controls.json")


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
                  candidateSHA256=scale.digest(args.broker),
                  fixturePatchSHA256=hashlib.sha256(suffix).hexdigest(),
                  controlsManifestSHA256=scale.digest(CONTROLS), sourceFile=queries[0]["file"],
                  scopeSHA256=scale.digest(scope_path), originalFileSHA256=scale.digest(source))
    candidate = SimpleNamespace(go=go, backend=args.backend, manifest=args.backend_manifest, broker=args.broker,
                                frontend="indexed", timeout=args.timeout, extended=False, mode="wall")
    candidate_work = work / "candidate"
    candidate_work.mkdir()
    base, fixed = oracle.campaign_environment(go, spec, candidate_work, args.timeout)
    roots, environment, patterns = oracle.campaign_scope(spec["original"], base, candidate_work / "build")
    scope = oracle_test_scope.Scope(roots, fixed)
    go_files = scope.selected_sources(oracle_test_scope.graph(go, root, environment, patterns, spec["tags"], args.timeout,
                                                             tests=spec["indexTests"]), spec["indexTests"])
    try:
        source.write_bytes(modified)
        result["mutatedFileSHA256"] = scale.digest(source)
        result["nativeDiagnostic"] = collect_diagnostic(probe_args, environment, root, source, spec, work, control, expected_line)
        result["stage"] = "indexed refusal"
        invalid_env = dict(environment, GOCACHE=str(candidate_work / "invalid-build"))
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
        restored, _, _, _ = acceptance_navigation.product_answers(candidate, spec, environment, scope, go_files,
                                                                   root, queries, trace)
        if restored != expected["answers"]:
            result["differences"] = {"expected": expected["answers"], "actual": restored}
            raise acceptance_navigation.CandidateFailure("the restored index differs from the original oracle")
    recovery = acceptance_runtime.metrics(trace.record(), restored)
    if "firstCorrectAnswerMs" in recovery:
        recovery["firstCorrectAfterRestoreMs"] = (trace.started - repaired_at) / 1e6 + recovery["firstCorrectAnswerMs"]
    result.update(status="PASS", stage="complete", repairedAttach=recovery)


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--control", required=True, choices=acceptance_profiles.load(CONTROLS)["controls"])
    parser.add_argument("--source", type=Path)
    parser.add_argument("--go", default="go")
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=120)
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    result = {"status": "BLOCKED", "stage": "preflight", "control": args.control}
    try:
        with tempfile.TemporaryDirectory(prefix="si-control-") as directory:
            run(args, Path(directory).resolve(), result)
    except (OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        failure = result["stage"] != "preflight"
        result.update(status="FAIL" if failure else "BLOCKED", reason=str(error))
    scale.dump(args.output, result)
    return 0 if result["status"] == "PASS" else 1
