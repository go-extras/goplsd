"""Run an acceptance profile matrix against one native release archive."""

import argparse
from datetime import datetime, timezone
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace

import acceptance_cell
import acceptance_profiles
import acceptance_verdict
import release
import scale
import shared_index_oracle as oracle


FRONTENDS = {"indexed": "shared-index", "hybrid": "shared-index", "lsp": "native-gopls", "native": "native-gopls"}
CAMPAIGN_HOSTS = ("linux/amd64", "darwin/arm64")
ERRORS = (OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError)


def matrix(catalog, selections):
    allowed = {f"{corpus}/{profile}" for corpus, profiles in catalog["corpora"].items() for profile in profiles}
    if not allowed or selections and (len(selections) != len(set(selections)) or not set(selections) <= allowed):
        raise ValueError("the selection must name distinct pinned corpus profiles")
    return sorted(selections or allowed)


def excluded_cells(catalog, profiles, frontends):
    if "lsp" not in frontends:
        return {}
    excluded = {}
    for name in profiles:
        corpus, profile = name.split("/")
        recipe = catalog["corpora"][corpus][profile]
        if not recipe.get("indexTests", catalog["defaults"]["indexTests"]):
            excluded[f"{name}/lsp"] = {"status": "NOT APPLICABLE",
                                        "reason": "native-workspace LSP uses its test-inclusive source graph"}
    return excluded


def prepare_oracle(args, go, prepared, profile, work, evidence):
    work.mkdir()
    preparation = acceptance_profiles.prepare(go, prepared, work, acceptance_profiles.load(prepared / "source.json"),
                                               profile, args.timeout)
    scale.dump(evidence / "preparation.json", preparation)
    scope = work / "scope.json"
    native = evidence / "oracle.json"
    command = ["campaign-oracle", "--prepared", str(prepared), "--scope", str(scope), "--go", str(go),
               "--backend", str(args.backend), "--backend-manifest", str(args.backend_manifest),
               "--timeout", str(args.timeout), "--output", str(native)]
    for query in preparation["queries"]:
        command.extend(("--query", query))
    if oracle.main(command):
        result = acceptance_profiles.load(native)
        raise ValueError(result.get("reason", "the independent oracle did not qualify the profile"))
    return scope, native, preparation


def freeze_case(archive, prepared, scope, profile, preparation, frontend, key, seed):
    source_path = prepared / "source.json"
    source = acceptance_profiles.load(source_path)
    spec = acceptance_profiles.load(scope)
    identity = dict(archive, corpus=source["corpus"], profile=profile, target=spec["target"],
                    fixtureRevision=source["revision"], sourceManifestSHA256=source["sourceManifestSHA256"],
                    fixtureSHA256=scale.digest(source_path), scopeSHA256=scale.digest(scope),
                    patches=[], cacheStates=acceptance_cell.CACHE_STATES)
    queries = ["tool-catalog"] if frontend == "native" else preparation["queries"]
    probes = {query: {"outcome": "ACCEPT", "engine": FRONTENDS[frontend]} for query in queries}
    if frontend == "indexed":
        probes.update({query: {"outcome": "REFUSE", "errorCode": code} for query, code in spec.get("indexedRefusals", {}).items()})
    return {"id": key, "frontend": frontend, "seed": seed, "identity": identity, "probes": probes}


def run(args, work, profiles, frontends, excluded):
    manifest = release.verify_archive(args.archive, args.sha256)
    go = scale.resolve_go(scale.absolute_program(args.go))
    unpack = work / "package"
    release.extract_archive(args.archive, args.sha256, unpack)
    host = manifest["goos"] + "/" + manifest["goarch"]
    suffix = ".exe" if manifest["goos"] == "windows" else ""
    args.broker = unpack / "bin" / ("goplsd" + suffix)
    args.backend = unpack / "bin" / ("gopls" + suffix)
    args.backend_manifest = args.backend.with_name(args.backend.name + ".manifest.json")
    archive = {"host": host, "archiveSHA256": args.sha256, "candidateSHA256": scale.digest(args.broker),
               "backendSHA256": scale.digest(args.backend), "sdkSHA256": scale.digest(go)}
    plan_path = args.output / "plan.json"
    plan = {"format": 1, "candidateRevision": manifest["revision"], "cells": []}
    commands, verdicts = {}, dict(excluded)
    source_failures = {}
    for seed, name in enumerate(profiles):
        corpus, profile = name.split("/")
        evidence = args.output / name
        evidence.mkdir(parents=True)
        prepared = work / corpus / "source"
        keys = {frontend: f"{name}/{frontend}" for frontend in frontends if f"{name}/{frontend}" not in excluded}
        if not keys:
            continue
        try:
            if corpus in source_failures:
                raise ValueError(source_failures[corpus])
            if not prepared.exists():
                command = ["prepare-source", corpus, "--prepared", str(prepared), "--go", str(go)]
                if args.sources:
                    command.extend(("--source", str(args.sources / corpus)))
                try:
                    oracle.main(command)
                except ERRORS as error:
                    source_failures[corpus] = str(error)
                    raise
            scope, native, preparation = prepare_oracle(args, go, prepared, profile, work / name, evidence)
        except ERRORS as error:
            verdicts.update({key: {"status": "BLOCKED", "stage": "preflight", "reason": str(error)} for key in keys.values()})
            continue
        for frontend, key in keys.items():
            case = freeze_case(archive, prepared, scope, profile, preparation, frontend, key, seed)
            plan["cells"].append(case)
            commands[key] = SimpleNamespace(archive=args.archive, broker=args.broker, backend=args.backend, go=go,
                                           backend_manifest=args.backend_manifest, timeout=args.timeout,
                                           prepared=prepared, scope=scope, oracle=native, frontend=frontend,
                                           raw=evidence / (frontend + "-replay.json"), plan=plan_path)
    plan["frozenAt"] = datetime.now(timezone.utc).isoformat()
    scale.dump(plan_path, plan)
    records = []
    for case in plan["cells"]:
        invocation = commands[case["id"]]
        result = acceptance_cell.record(invocation, plan, case)
        scale.dump(invocation.raw.with_name(invocation.frontend + "-cell.json"), result)
        records.append(result)
    details = {}
    if records:
        sources = acceptance_profiles.load(oracle.ACCEPTANCE_SOURCES)
        report = acceptance_verdict.reduce(plan, scale.digest(plan_path), records, sources, scale.digest(oracle.ACCEPTANCE_SOURCES))
        verdicts.update(report["cells"])
        details["byCorpusProfile"] = report["byCorpusProfile"]
    statuses = {row["status"] for row in verdicts.values()} - {"NOT APPLICABLE"}
    status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses or not statuses else "PASS"
    return dict(details, status=status, scope="pinned semantic profiles", candidateRevision=manifest["revision"],
                host=host, archiveSHA256=args.sha256, profiles=profiles, frontends=frontends, cells=verdicts)


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archive", required=True, type=Path)
    parser.add_argument("--sha256", required=True)
    parser.add_argument("--output", required=True, type=Path, help="new directory for the host verdict and raw evidence")
    parser.add_argument("--sources", type=Path, help="optional directory of local repositories named after corpus IDs")
    parser.add_argument("--profile", action="append", help="limit the semantic sweep to a pinned corpus/profile")
    parser.add_argument("--frontend", action="append", choices=FRONTENDS, help="limit the semantic sweep to one frontend")
    parser.add_argument("--go", default="go")
    parser.add_argument("--timeout", type=int, default=120)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or args.frontend and len(args.frontend) != len(set(args.frontend)):
        parser.error("--timeout must be positive and each frontend must be distinct")
    try:
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)
        profiles = matrix(catalog, args.profile)
    except ERRORS as error:
        parser.error(str(error))
    args.output = args.output.resolve()
    args.output.mkdir()
    try:
        frontends = args.frontend or list(FRONTENDS)
        with tempfile.TemporaryDirectory(prefix="si-campaign-") as directory:
            result = run(args, Path(directory).resolve(), profiles, frontends, excluded_cells(catalog, profiles, frontends))
    except ERRORS as error:
        result = {"status": "BLOCKED", "stage": "suite", "reason": str(error)}
    scale.dump(args.output / "report.json", dict(result, selection="partial" if args.profile or args.frontend else "pinned",
                                                profileManifestSHA256=scale.digest(acceptance_profiles.PROFILES),
                                                sourceManifestSHA256=scale.digest(oracle.ACCEPTANCE_SOURCES)))
    return 0 if result["status"] == "PASS" else 1


def combine(revision, profiles, observations, source_digest, profile_digest, excluded=None):
    if not acceptance_verdict.REVISION.fullmatch(revision):
        raise ValueError("the host verdict requires an exact candidate revision")
    expected_cells = {f"{profile}/{frontend}" for profile in profiles for frontend in FRONTENDS}
    excluded, hosts = excluded or {}, {}
    for host in CAMPAIGN_HOSTS:
        rows = [report for report in observations if report.get("host") == host]
        if len(rows) != 1:
            hosts[host] = {"status": "BLOCKED", "reason": "missing or repeated host evidence"}
            continue
        report = rows[0]
        cells = report.get("cells", {})
        if (report.get("candidateRevision") != revision or report.get("selection") != "pinned"
                or report.get("profileManifestSHA256") != profile_digest or report.get("sourceManifestSHA256") != source_digest
                or not acceptance_verdict.DIGEST.fullmatch(report.get("archiveSHA256", ""))
                or cells.keys() != expected_cells):
            hosts[host] = {"status": "BLOCKED", "reason": "host evidence does not cover the frozen candidate and profile matrix"}
            continue
        statuses = {cell.get("status") for cell in cells.values()}
        actual_exclusions = {name: cell for name, cell in cells.items() if cell.get("status") == "NOT APPLICABLE"}
        if not statuses <= {"PASS", "FAIL", "BLOCKED", "NOT APPLICABLE"} or actual_exclusions != excluded:
            hosts[host] = {"status": "BLOCKED", "reason": "host evidence contains an unknown semantic verdict"}
            continue
        status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
        hosts[host] = {"status": status, "cells": cells, "archiveSHA256": report["archiveSHA256"]}
    statuses = {report["status"] for report in hosts.values()}
    return {"scope": "native host semantic matrix", "status": "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS",
            "candidateRevision": revision, "hosts": hosts}


def host_report(argv):
    parser = argparse.ArgumentParser(description="Reduce the required native host semantic reports")
    parser.add_argument("--revision", required=True)
    parser.add_argument("--report", type=Path, action="append", default=[])
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args(argv)
    try:
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)
        profiles = matrix(catalog, None)
        verdict = combine(args.revision, profiles, [acceptance_profiles.load(path) for path in args.report],
                          scale.digest(oracle.ACCEPTANCE_SOURCES), scale.digest(acceptance_profiles.PROFILES),
                          excluded_cells(catalog, profiles, FRONTENDS))
    except ERRORS as error:
        verdict = {"status": "BLOCKED", "stage": "aggregation", "reason": str(error)}
    scale.dump(args.output, verdict)
    return 0 if verdict["status"] == "PASS" else 1
