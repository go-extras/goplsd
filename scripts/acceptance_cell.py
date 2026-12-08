"""Capture a packaged candidate cell against a frozen acceptance plan."""

import argparse
from datetime import datetime, timezone
import json
from pathlib import Path
import subprocess

import acceptance_navigation
import acceptance_runtime
import acceptance_verdict
import release
import scale
import shared_index_oracle as oracle


CACHE_STATES = {"module": "prepared", "goBuild": "empty", "memoryIndex": "empty", "sqlite": "off"}


def load(path):
    return json.loads(path.read_text(encoding="utf-8"))


def observed_system(go, repository):
    import scale_indexed_binary_ab

    host = scale.host_info()
    architecture = {"aarch64": "arm64", "x86_64": "amd64"}.get(host["architecture"], host["architecture"])
    actual = host["system"].lower() + "/" + architecture
    target = "/".join(scale.run(go, "env", "GOHOSTOS", "GOHOSTARCH").splitlines())
    filesystem = scale_indexed_binary_ab.filesystem_type(repository)
    if target != actual or filesystem == "unknown" or not host["memoryBytes"]:
        raise ValueError("missing native host identity, filesystem, or memory evidence")
    return {"target": target, "filesystem": filesystem, "logicalCPUs": host["logicalCPUs"],
            "memoryBytes": host["memoryBytes"], "processor": host["processor"]}


def package_identity(args, plan, identity, go):
    manifest = release.verify_archive(args.archive, identity["archiveSHA256"])
    suffix = ".exe" if manifest["goos"] == "windows" else ""
    broker = scale.digest(args.broker)
    tools = acceptance_navigation.native_tools(go, args.backend, args.backend_manifest)
    if (manifest["dirty"] or manifest["revision"] != plan["candidateRevision"]
            or manifest["files"]["bin/goplsd" + suffix]["sha256"] != broker
            or manifest["backend"]["binarySHA256"] != tools["backendSHA256"]
            or manifest["goos"] + "/" + manifest["goarch"] != identity["host"]):
        raise ValueError("candidate executables or revision differ from the pinned native package")
    return {"candidateSHA256": broker, "backendSHA256": tools["backendSHA256"], "sdkSHA256": tools["sdkSHA256"]}


def observed_probes(result, expected):
    if result["check"] == "tool-catalog":
        return {"tool-catalog": {"outcome": "ACCEPTED", "oracleMatch": True, "answerCount": len(result["toolCatalog"]),
                                 "engine": "native-gopls", "fallback": False}}
    if result["check"] == "profile-admission":
        return result["refusals"]
    engine = result["context"]["engine"]
    probes = {name: {"outcome": "ACCEPTED", "oracleMatch": ranges == expected["answers"][name],
                   "answerCount": sum(len(items) for items in ranges.values()), "engine": engine, "fallback": False}
            for name, ranges in result["answers"].items()}
    return probes | result.get("refusals", {})


def verify_baseline(path, plan, cell):
    budget = cell.get("budget", {})
    if path is None or not budget.get("max") or scale.digest(path) != budget.get("baselineSHA256"):
        raise ValueError("the performance cell needs its frozen calibration evidence and limits")
    if not all(acceptance_verdict.metric(value) for value in budget["max"].values()):
        raise ValueError("the frozen performance limits must be nonnegative and finite")
    expected = cell["identity"]
    baseline = load(path)
    if (baseline["status"] != "PASS" or baseline["corpus"] != expected["corpus"]
            or baseline["sourceRevision"] != expected["fixtureRevision"] or baseline["scopeSHA256"] != expected["scopeSHA256"]
            or baseline["analysisTarget"] != expected["target"] or baseline["tools"]["sdkSHA256"] != expected["sdkSHA256"]
            or baseline["tools"]["backendSHA256"] != expected["backendSHA256"]
            or acceptance_verdict.parse_timestamp(baseline["recordedAt"]) > acceptance_verdict.parse_timestamp(plan["frozenAt"])):
        raise ValueError("the calibration did not qualify the frozen performance profile")
    if any(not acceptance_verdict.metric(baseline["metrics"].get(key)) for key in budget["max"]):
        raise ValueError("the calibration does not contain every frozen performance metric")


def record(args, plan, cell):
    source_path = args.prepared / "source.json"
    sources = load(oracle.ACCEPTANCE_SOURCES)
    revisions = {fixture["id"]: fixture["revision"] for fixture in sources["corpora"]}
    acceptance_verdict.validate_case(cell, revisions, scale.digest(oracle.ACCEPTANCE_SOURCES))
    identity = cell["identity"]
    started = datetime.now(timezone.utc)
    record = {"cell": cell["id"], "planSHA256": scale.digest(args.plan), "candidateRevision": plan["candidateRevision"],
              "identity": identity, "startedAt": started.isoformat(), "frontend": args.frontend}
    try:
        if acceptance_verdict.parse_timestamp(plan["frozenAt"]) > started:
            raise ValueError("the frozen plan starts after this attempt")
        go = scale.resolve_go(scale.absolute_program(args.go))
        source = load(source_path)
        spec = load(args.scope)
        expected = load(args.oracle)
        expected_probes = {"tool-catalog"} if args.frontend == "native" else set(expected["queries"])
        if args.frontend == "indexed":
            if spec.get("indexedAdmission"):
                expected_probes = {"profile-admission"}
            else:
                expected_probes.update(spec.get("indexedRefusals", {}))
        if args.frontend == "hybrid":
            expected_probes.update(spec.get("hybridRefusals", {}))
        if expected_probes != cell["probes"].keys():
            raise ValueError("the independent oracle does not cover the frozen cell's probes")
        system = observed_system(go, (args.prepared / "repository").resolve(strict=True))
        actual = dict(identity, host=system["target"], target=spec["target"], corpus=source["corpus"],
                      fixtureRevision=source["revision"], sourceManifestSHA256=source["sourceManifestSHA256"],
                      fixtureSHA256=scale.digest(source_path), scopeSHA256=scale.digest(args.scope),
                      cacheStates=CACHE_STATES, patches=[], **package_identity(args, plan, identity, go))
        if actual != identity:
            mismatched = sorted(key for key in actual if actual[key] != identity[key])
            raise ValueError(f"observed cell differs from the frozen plan: {mismatched}")
        if cell.get("performanceRequired"):
            verify_baseline(getattr(args, "baseline", None), plan, cell)
        invocation = ["campaign-replay", "--frontend", args.frontend, "--prepared", str(args.prepared), "--scope", str(args.scope),
                      "--oracle", str(args.oracle), "--broker", str(args.broker), "--backend", str(args.backend),
                      "--backend-manifest", str(args.backend_manifest), "--go", str(go), "--timeout", str(args.timeout),
                      "--output", str(args.raw)]
        oracle.main(invocation)
        result = load(args.raw)
        record.update(system=system, seed=cell["seed"], command=["python3", "scripts/shared_index_oracle.py", *invocation],
                      rawSHA256=scale.digest(args.raw), status=result["status"])
        if result.get("check"):
            record["probes"] = observed_probes(result, expected)
        if result["status"] == "PASS":
            counts = acceptance_verdict.probe_counts(cell["probes"], record["probes"])
            if counts["failed"]:
                record.update(status="FAIL", reason="probe results do not satisfy the frozen expectation")
            elif result.get("runtime"):
                positive = {name for name, row in cell["probes"].items() if row["outcome"] != "REFUSE"}
                record["metrics"] = acceptance_runtime.metrics(result["runtime"], positive)
        else:
            record["reason"] = result.get("reason", "a candidate probe differs from its frozen expectation")
    except (OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        record.update(status="BLOCKED", reason=str(error))
    record["finishedAt"] = datetime.now(timezone.utc).isoformat()
    if record["status"] == "PASS":
        try:
            result = acceptance_verdict.cell_verdict(cell, record, plan["candidateRevision"], record["planSHA256"],
                                                     acceptance_verdict.parse_timestamp(plan["frozenAt"]))
            if result["status"] != "PASS":
                record.update(status=result["status"], reason=result["reason"])
        except (KeyError, TypeError, ValueError) as error:
            record.update(status="BLOCKED", reason=str(error))
    return record


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("plan", "prepared", "scope", "oracle", "archive", "backend-manifest", "raw", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--cell", required=True)
    parser.add_argument("--baseline", type=Path, help="frozen independent calibration JSON for a performance cell")
    parser.add_argument("--frontend", choices=("native", "indexed", "hybrid", "lsp"), required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or args.raw.resolve() == args.output.resolve():
        parser.error("a positive timeout and separate raw and cell outputs are required")
    plan = load(args.plan)
    cells = [cell for cell in plan["cells"] if cell["id"] == args.cell]
    if plan["format"] != 1 or len(cells) != 1 or "notApplicable" in cells[0]:
        parser.error("the frozen plan must declare one applicable cell with this id")
    cell = cells[0]
    if cell.get("frontend") != args.frontend or type(cell.get("seed")) is not int:
        parser.error("the frontend and experiment seed must be named in the frozen cell")
    result = record(args, plan, cell)
    scale.dump(args.output, result)
    return 0 if result["status"] == "PASS" else 1
