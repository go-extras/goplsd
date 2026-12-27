"""Run an acceptance profile matrix against one native release archive."""

import argparse
from datetime import datetime, timezone
import os
from pathlib import Path, PurePosixPath
import shutil
import stat
import subprocess
import sys
import tempfile
from types import SimpleNamespace

import acceptance_cell
import acceptance_control
import acceptance_navigation
import acceptance_profiles
import acceptance_runtime
import acceptance_verdict
import oracle_test_scope
import release
import scale
import shared_index_oracle as oracle


FRONTENDS = {"indexed": "shared-index", "hybrid": "shared-index", "lsp": "native-gopls", "native": "native-gopls"}
ENGINE_ARM = acceptance_navigation.ENGINE_ARM
CAMPAIGN_HOSTS = ("linux/amd64", "darwin/arm64")
HOST_DIGESTS = ("archiveSHA256", "candidateSHA256", "backendSHA256", "sdkSHA256")
ERRORS = (OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError)


def matrix(catalog, selections):
    allowed = {f"{corpus}/{profile}" for corpus, profiles in catalog["corpora"].items() for profile in profiles}
    if not allowed or selections and (len(selections) != len(set(selections)) or not set(selections) <= allowed):
        raise ValueError("the selection must name distinct pinned corpus profiles")
    return sorted(selections or allowed)


def profiles_by_corpus(profiles):
    groups = {}
    for profile in profiles:
        groups.setdefault(profile.split("/", 1)[0], []).append(profile)
    return groups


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


def campaign_manifests():
    return {"sourceManifestSHA256ByCorpus": oracle.ACCEPTANCE_SOURCES,
            "queryCatalogSHA256ByCorpus": oracle.ACCEPTANCE_QUERIES,
            "profileManifestSHA256ByCorpus": acceptance_profiles.PROFILES}


def pinned_digests():
    """Return each pinned manifest's per-corpus digests, keyed by the field that records them."""
    return {field: scale.manifest_entry_digests(path) for field, path in campaign_manifests().items()}


def corpus_bindings(corpora, digests):
    """Bind a record that spans several corpora to the configuration of each corpus it covers.

    digests comes from pinned_digests. A change to the entry of a corpus outside
    the record leaves the record valid.
    """
    corpora = sorted(set(corpora))
    unknown = [corpus for corpus in corpora if any(corpus not in values for values in digests.values())]
    if unknown:
        raise ValueError(f"the pinned manifests do not configure every covered corpus: {', '.join(unknown)}")
    return {field: {corpus: values[corpus] for corpus in corpora} for field, values in digests.items()}


def covers(record, bindings):
    """Report whether a record binds at least these corpora to the same configuration."""
    return all(isinstance(record.get(field), dict) and all(record[field].get(corpus) == digest for corpus, digest in values.items())
               for field, values in bindings.items())


def blocked_profiles(profiles, excluded, reason, *, frontends=FRONTENDS, stage="aggregation"):
    blocked = {"status": "BLOCKED", "stage": stage, "reason": reason}
    keys = (f"{profile}/{frontend}" for profile in profiles for frontend in frontends)
    return dict(blocked, cells={key: excluded.get(key, blocked) for key in keys})


def prepare_oracle(args, go, prepared, profile, work, evidence, *, native_preflight):
    work.mkdir()
    preparation = acceptance_profiles.prepare(go, prepared, work, acceptance_profiles.load(prepared / "source.json"),
                                               profile, args.timeout, native=native_preflight, warm_repeats=args.warm_repeats)
    scale.dump(evidence / "preparation.json", preparation)
    scope = work / "scope.json"
    shutil.copyfile(scope, evidence / "scope.json")
    native = evidence / "oracle.json"
    command = ["campaign-oracle", "--prepared", str(prepared), "--scope", str(scope), "--go", str(go),
               "--backend", str(args.backend), "--backend-manifest", str(args.backend_manifest),
               "--timeout", str(args.timeout), "--output", str(native)]
    if args.calibrate:
        command.append("--calibrate")
        if (limit := getattr(args, "max_reference_load1", None)) is not None:
            command.extend(("--max-reference-load1", str(limit)))
    for query in preparation["queries"]:
        command.extend(("--query", query))
    if oracle.main(command):
        result = acceptance_profiles.load(native)
        raise ValueError(result.get("reason", "the independent oracle did not qualify the profile"))
    return scope, native, preparation


def expected_probes(queries, frontend, recipe, engine_arm=False):
    admission = recipe.get("indexedAdmission")
    if frontend == "indexed" and admission:
        return {"profile-admission": {"outcome": "REFUSE", "errorCode": admission}}
    native_only = admission and frontend in ("lsp", "hybrid")
    engine = "native-gopls" if native_only else FRONTENDS[frontend]
    if engine == "native-gopls":
        engine = acceptance_navigation.fallback_engine(engine_arm)
    outcome = "NATIVE_ONLY" if native_only else "ACCEPT"
    probes = {query: {"outcome": outcome, "engine": engine} for query in queries}
    if frontend in ("indexed", "hybrid"):
        probes.update({query: {"outcome": "REFUSE", "errorCode": code}
                       for query, code in recipe.get(frontend + "Refusals", {}).items()})
    return probes


def freeze_case(archive, prepared, scope, profile, frontend, key, seed, probes):
    source_path = prepared / "source.json"
    source = acceptance_profiles.load(source_path)
    spec = acceptance_profiles.load(scope)
    identity = dict(archive, corpus=source["corpus"], profile=profile, target=spec["target"],
                    fixtureRevision=source["revision"], sourceManifestSHA256=source["sourceManifestSHA256"],
                    fixtureSHA256=scale.digest(source_path), scopeSHA256=scale.digest(scope),
                    patches=source.get("patches", []), cacheStates=acceptance_runtime.CACHE_STATES)
    return {"id": key, "frontend": frontend, "seed": seed, "identity": identity, "probes": probes}


def controls_for(profiles):
    controls = acceptance_profiles.load(acceptance_control.CONTROLS)["controls"]
    return {name: control for name, control in controls.items() if f"{control['corpus']}/{control['profile']}" in profiles}


def requires_native_preflight(recipe, frontend):
    return frontend in ("lsp", "native") or frontend == "hybrid" and bool(recipe.get("indexedAdmission") or recipe.get("hybridRefusals"))


def control_invocation(args, go, name, path, warm_repeats):
    return ["--control", name, "--backend", str(args.backend), "--backend-manifest", str(args.backend_manifest),
            "--go", str(go), "--timeout", str(args.timeout), "--warm-repeats", str(warm_repeats), "--output", str(path)]


def run_controls(args, go, work, profiles):
    results = {}
    for name, control in controls_for(profiles).items():
        path = args.output / "controls" / (name + ".json")
        path.parent.mkdir(exist_ok=True)
        invocation = control_invocation(args, go, name, path, args.warm_repeats)
        invocation.extend(["--calibrate"] if args.calibrate else ["--broker", str(args.broker)])
        # Calibration always talks directly to the independent oracle.
        engine = getattr(args, "engine", False) and not args.calibrate
        if engine:
            invocation.append("--engine")
        if args.calibrate and (limit := getattr(args, "max_reference_load1", None)) is not None:
            invocation.extend(("--max-reference-load1", str(limit)))
        local = work / control["corpus"] / "source" / "repository"
        if local.is_dir():
            invocation.extend(("--source", str(local)))
        elif args.sources:
            invocation.extend(("--source", str(args.sources / control["corpus"])))
        acceptance_control.main(invocation)
        record = acceptance_profiles.load(path)
        if record.get("arm") != (ENGINE_ARM if engine else None):
            raise ValueError(f"the mutation control used a different campaign arm: {name}")
        results[name] = {"status": record["status"], "sha256": scale.digest(path)}
    return results


def isolate_broker(broker, directory):
    """Copy the broker into a directory of its own, so no backend sits beside it."""
    directory.mkdir(mode=0o700)
    isolated = directory / broker.name
    shutil.copy2(broker, isolated)
    if sorted(path.name for path in directory.iterdir()) != [broker.name] or scale.digest(isolated) != scale.digest(broker):
        raise ValueError("the shared-engine broker could not be isolated from the package")
    return isolated


def unpack_broker(args, work):
    """Verify the host and isolate the candidate before selecting any independent oracle."""
    engine = getattr(args, "engine", False)
    manifest = release.verify_archive(args.archive, args.sha256, engine=engine)
    if manifest["dirty"]:
        raise ValueError("a campaign needs an archive from an exact clean revision")
    go = scale.resolve_go(scale.absolute_program(args.go))
    unpack = work / "package"
    release.extract_archive(args.archive, args.sha256, unpack, engine=engine)
    host = manifest["goos"] + "/" + manifest["goarch"]
    system = acceptance_runtime.observed_system(go, work)
    if system["target"] != host:
        raise ValueError("the archive is not native to the campaign host")
    suffix = ".exe" if manifest["goos"] == "windows" else ""
    args.broker = unpack / "bin" / ("goplsd" + suffix)
    if engine:
        if manifest["files"].get("bin/goplsd" + suffix, {}).get("sha256") != scale.digest(args.broker):
            raise ValueError("the package broker differs from its manifest")
        args.broker = isolate_broker(args.broker, work / "engine")
    archive = {"host": host, "archiveSHA256": args.sha256, "candidateSHA256": scale.digest(args.broker),
               "sdkSHA256": scale.digest(go)}
    if engine:
        archive["arm"] = ENGINE_ARM
    return manifest["revision"], go, system, archive


def unpack_candidate(args, work):
    revision, go, system, archive = unpack_broker(args, work)
    if getattr(args, "engine", False):
        # backendSHA256 names the oracle's private gopls in the engine arm.
        args.backend, args.backend_manifest = args.oracle_backend, args.oracle_backend_manifest
    else:
        suffix = args.broker.suffix
        args.backend = args.broker.with_name("gopls" + suffix)
        args.backend_manifest = args.backend.with_name(args.backend.name + ".manifest.json")
    archive["backendSHA256"] = scale.digest(args.backend)
    return revision, go, system, archive


def profile_options(args, host, name):
    """Allow a cold Grafana workspace graph and private oracle to finish on Apple silicon."""
    if (getattr(args, "default_deadline", False)
            and acceptance_profiles.mac_grafana_workspace(*name.split("/"), host=host)):
        return SimpleNamespace(**(vars(args) | {"timeout": 360}))
    return args


def run(args, work, profiles, frontends, excluded):
    revision, go, system, archive = unpack_candidate(args, work)
    engine = getattr(args, "engine", False)
    host = archive["host"]
    plan_path = args.output / "plan.json"
    plan = {"format": 1, "candidateRevision": revision, "cells": []}
    expected_cells, commands, verdicts, calibrations = {}, {}, dict(excluded), {}
    source_failures = {}
    for seed, name in enumerate(profiles):
        corpus, profile = name.split("/")
        evidence = args.output / name
        evidence.mkdir(parents=True)
        prepared = work / corpus / "source"
        keys = {frontend: f"{name}/{frontend}" for frontend in frontends if f"{name}/{frontend}" not in excluded}
        if not keys:
            continue
        recipe, _, queries = acceptance_profiles.load_recipe({"corpus": corpus}, profile)
        native_frontends = {frontend for frontend in keys if requires_native_preflight(recipe, frontend)}
        for frontend, key in keys.items():
            probe_ids = ["tool-catalog"] if frontend == "native" else [query["id"] for query in queries]
            expected_cells[key] = {"identity": {"corpus": corpus, "profile": profile},
                                   "probes": expected_probes(probe_ids, frontend, recipe, engine)}
        try:
            if corpus in source_failures:
                raise ValueError(source_failures[corpus])
            if not prepared.exists():
                command = ["prepare-source", corpus, "--prepared", str(prepared), "--go", str(go)]
                if args.sources:
                    command.extend(("--source", str(args.sources / corpus)))
                try:
                    oracle.main(command)
                    shutil.copyfile(prepared / "source.json", evidence.parent / "source.json")
                except ERRORS as error:
                    source_failures[corpus] = scale.error_text(error)
                    raise
            options = profile_options(args, host, name)
            scope, native, preparation = prepare_oracle(options, go, prepared, profile, work / name, evidence,
                                                         native_preflight=not args.calibrate and bool(native_frontends))
        except ERRORS as error:
            if args.calibrate:
                calibrations[name] = {"status": "BLOCKED", "reason": scale.error_text(error)}
            else:
                verdicts.update({key: {"status": "BLOCKED", "stage": "preflight", "reason": scale.error_text(error)} for key in keys.values()})
            continue
        if args.calibrate:
            baseline = acceptance_profiles.load(native)
            row = {"status": "PASS", "baselineSHA256": scale.digest(native),
                   "target": baseline["analysisTarget"], "tools": baseline["tools"],
                   "sourceRevision": preparation["sourceRevision"], "metrics": baseline["metrics"]}
            if args.keep_prepared:
                row["replayInputs"] = {"prepared": prepared.relative_to(work).as_posix(),
                                       "scope": scope.relative_to(work).as_posix(),
                                       "oracle": native.relative_to(args.output).as_posix(),
                                       "scopeSHA256": scale.digest(scope), "fixtureSHA256": scale.digest(prepared / "source.json")}
                if not recipe.get("indexedAdmission"):
                    frontend = "indexed"
                    case = freeze_case(archive, prepared, scope, profile, frontend, f"{name}/{frontend}", seed,
                                       expected_cells[f"{name}/{frontend}"]["probes"])
                    case.update(performanceRequired=True, budget={"baselineSHA256": row["baselineSHA256"], "max": {},
                                                                  "maxReferenceLoad1Before": None})
                    plan["cells"].append(case)
            calibrations[name] = row
            continue
        for frontend, key in keys.items():
            native_check = preparation["nativePreflight"]
            if frontend in native_frontends and native_check["status"] != "PASS":
                verdicts[key] = {"status": "BLOCKED", "stage": "native preflight", "reason": native_check["reason"]}
                continue
            case = freeze_case(archive, prepared, scope, profile, frontend, key, seed, expected_cells[key]["probes"])
            plan["cells"].append(case)
            commands[key] = SimpleNamespace(archive=args.archive, broker=args.broker, backend=args.backend, go=go,
                                           backend_manifest=args.backend_manifest, timeout=options.timeout,
                                           prepared=prepared, scope=scope, oracle=native, frontend=frontend,
                                           raw=evidence / (frontend + "-replay.json"), plan=plan_path, engine=engine)
    if args.calibrate:
        recovery = run_controls(args, go, work, profiles)
        statuses = {row["status"] for row in (*calibrations.values(), *recovery.values())}
        if statuses == {"PASS"} and args.keep_prepared and (plan["cells"] or recovery):
            if engine:
                # A recovery-only replay has no navigation cell to pin these inputs.
                plan.update(archive)
            plan["recoveryControls"] = {name: {"baselineSHA256": row["sha256"], "maxFirstCorrectAfterRestoreMs": None,
                                               "maxReferenceLoad1Before": None}
                                        for name, row in recovery.items()}
            scale.dump(args.output / "performance-plan.template.json", plan)
        return {"status": "PASS" if statuses == {"PASS"} else "BLOCKED",
                "scope": "independent oracle calibration", "warmRepeats": args.warm_repeats,
                "candidateRevision": revision, **archive,
                "profiles": profiles, "system": system, "baselines": calibrations, "recoveryBaselines": recovery}
    plan["frozenAt"] = datetime.now(timezone.utc).isoformat()
    scale.dump(plan_path, plan)
    records = []
    for case in plan["cells"]:
        invocation = commands[case["id"]]
        result = acceptance_cell.record(invocation, plan, case)
        scale.dump(invocation.raw.with_name(invocation.frontend + "-cell.json"), result)
        records.append(result)
    if records:
        sources = acceptance_profiles.load(oracle.ACCEPTANCE_SOURCES)
        report = acceptance_verdict.reduce(plan, scale.digest(plan_path), records, sources,
                                           scale.manifest_entry_digests(oracle.ACCEPTANCE_SOURCES))
        verdicts.update(report["cells"])
    controls = run_controls(args, go, work, profiles) if "indexed" in frontends else {}
    statuses = ({row["status"] for row in verdicts.values()} - {"NOT APPLICABLE"}) | {row["status"] for row in controls.values()}
    status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses or not statuses else "PASS"
    result = {"status": status, "scope": "pinned semantic profiles", "candidateRevision": revision, "host": host,
              "archiveSHA256": args.sha256, "candidateSHA256": archive["candidateSHA256"], "backendSHA256": archive["backendSHA256"],
              "sdkSHA256": archive["sdkSHA256"], "profiles": profiles,
              "frontends": frontends, "cells": verdicts, "controls": controls,
              "byCorpusProfile": acceptance_verdict.profile_summaries(expected_cells, verdicts)}
    if engine:
        result["arm"] = ENGINE_ARM
    return result


def run_in_workspace(args, profiles, frontends, excluded):
    retained = args.keep_prepared
    if retained is None:
        with tempfile.TemporaryDirectory(prefix="si-campaign-", ignore_cleanup_errors=True) as directory:
            return run(args, Path(directory).resolve(), profiles, frontends, excluded)

    retained.mkdir(mode=0o700)
    keep = False
    try:
        result = run(args, retained, profiles, frontends, excluded)
        if result["status"] == "PASS":
            result["preparedWorkspace"] = str(retained)
            keep = True
        else:
            for baseline in result["baselines"].values():
                baseline.pop("replayInputs", None)
        return result
    finally:
        if not keep:
            # Go module directories can be read-only even in this owned tree.
            for directory, _, _ in os.walk(retained, followlinks=False):
                path = Path(directory)
                path.chmod(stat.S_IMODE(path.stat().st_mode) | stat.S_IWUSR)
            shutil.rmtree(retained)


def contained_path(root, relative):
    part = Path(relative)
    if part.is_absolute():
        raise ValueError("evidence inputs must be relative to their saved directory")
    path = (root / part).resolve(strict=True)
    if not path.is_relative_to(root):
        raise ValueError("an evidence input escapes its saved directory")
    return path


def performance_cell(args, plan, cell, go, root, retained, calibration):
    identity, frontend = cell["identity"], cell["frontend"]
    profile = f"{identity['corpus']}/{identity['profile']}"
    if frontend not in FRONTENDS or cell["id"] != f"{profile}/{frontend}":
        raise ValueError("the performance cell id must name its pinned profile and frontend")
    baseline = calibration["baselines"][profile]
    paths = baseline["replayInputs"]
    prepared = contained_path(retained, paths["prepared"])
    scope = contained_path(retained, paths["scope"])
    reference = contained_path(root, paths["oracle"])
    digest = scale.digest(reference)
    if (paths["scopeSHA256"] != identity["scopeSHA256"] or paths["fixtureSHA256"] != identity["fixtureSHA256"]
            or baseline["baselineSHA256"] != digest or scale.digest(scope) != identity["scopeSHA256"]):
        raise ValueError("the performance cell does not match the retained calibration inputs")
    frozen_scope = contained_path(root, f"{profile}/scope.json")
    scope_spec, native, main_modules = verify_frozen_scope(root, frozen_scope, reference, cell)
    evidence = args.output / profile
    evidence.mkdir(parents=True, exist_ok=True)
    saved_scope = evidence / "scope.json"
    saved_reference = evidence / "oracle.json"
    shutil.copyfile(frozen_scope, saved_scope)
    shutil.copyfile(reference, saved_reference)
    shutil.copyfile(contained_path(root, f"{profile}/preparation.json"), evidence / "preparation.json")
    raw = evidence / (frontend + "-replay.json")
    invocation = SimpleNamespace(archive=args.archive, broker=args.broker, backend=args.backend, go=go,
                                 backend_manifest=args.backend_manifest, timeout=args.timeout, prepared=prepared,
                                 scope=saved_scope, oracle=saved_reference, baseline=saved_reference,
                                 frontend=frontend, raw=raw, plan=args.output / "plan.json", engine=getattr(args, "engine", False))
    record = acceptance_cell.record(invocation, plan, cell)
    if record["status"] == "PASS":
        verify_passing_replay(acceptance_profiles.load(raw), native, cell, record, profile=scope_spec, main_modules=main_modules)
    scale.dump(evidence / (frontend + "-cell.json"), record)
    return record


def performance_recovery(args, name, control, plan, go, retained, calibration, archive):
    row = plan["recoveryControls"][name]
    limit = row.get("maxFirstCorrectAfterRestoreMs") if isinstance(row, dict) else None
    if not acceptance_verdict.metric(limit):
        raise ValueError("missing or invalid frozen recovery limit")
    load_limit = row.get("maxReferenceLoad1Before")
    if not acceptance_verdict.metric(load_limit):
        raise ValueError("missing or invalid frozen reference host load1 limit")
    root = args.calibration.parent
    expected = calibration["recoveryBaselines"][name]
    reference = contained_path(root, f"controls/{name}.json")
    digest = scale.digest(reference)
    if expected["status"] != "PASS" or expected["sha256"] != digest or row["baselineSHA256"] != digest:
        raise ValueError("the recovery control does not match the frozen calibration")
    reference_ms = acceptance_control.verify_recovery_duration(acceptance_profiles.load(reference), control)
    source = calibration["baselines"][f"{control['corpus']}/{control['profile']}"]["replayInputs"]["prepared"]
    repository = contained_path(retained, str(Path(source) / "repository"))
    evidence = args.output / "controls" / name
    evidence.mkdir(parents=True)
    baseline, frozen, raw = (evidence / (file + ".json") for file in ("baseline", "plan", "result"))
    shutil.copyfile(reference, baseline)
    budget = {"format": 1, "candidateSHA256": archive["candidateSHA256"], "baselineSHA256": digest,
              "frozenAt": plan["frozenAt"], "maxFirstCorrectAfterRestoreMs": limit, "maxReferenceLoad1Before": load_limit}
    invocation = control_invocation(args, go, name, raw, calibration["warmRepeats"])
    engine = getattr(args, "engine", False)
    if engine:
        budget["arm"] = ENGINE_ARM
        invocation.append("--engine")
    scale.dump(frozen, budget)
    invocation.extend(("--broker", str(args.broker), "--source", str(repository), "--baseline", str(baseline),
                       "--recovery-plan", str(frozen)))
    acceptance_control.main(invocation)
    proof = acceptance_profiles.load(raw)
    if (proof.get("arm") != archive.get("arm") or proof["control"] != name or proof["status"] not in ("PASS", "FAIL", "BLOCKED")
            or acceptance_verdict.parse_timestamp(proof["recordedAt"]) <= acceptance_verdict.parse_timestamp(proof["startedAt"])):
        raise ValueError("the recovery result does not match its control")
    status = {"status": proof["status"], "rawSHA256": scale.digest(raw)}
    if proof["status"] != "PASS":
        status["reason"] = proof["reason"]
    if proof["status"] == "PASS" or "recoveryVerdict" in proof:
        identity = proof["recoveryIdentity"]
        budget = acceptance_control.verify_recovery_plan(frozen, baseline, identity, archive["candidateSHA256"],
                                                         proof["startedAt"], proof.get("referenceLoadBefore"), engine=engine)
        if not acceptance_verdict.load_observation(proof.get("referenceLoadAfter")):
            raise ValueError("missing reference host load after candidate recovery")
        if (proof["candidateSHA256"] != archive["candidateSHA256"] or identity["system"]["target"] != archive["host"]
                or any(identity["backend"][key] != archive[key] for key in ("backendSHA256", "sdkSHA256"))
                or proof["mode"] != "indexed" or not acceptance_control.verify_passing_control(proof, control)):
            raise ValueError("the recovery result lacks the frozen candidate and restored answers")
        elapsed = acceptance_control.verify_recovery_duration(proof, control)
        if reference_ms != budget["baselineFirstCorrectAfterRestoreMs"]:
            raise ValueError("the recovery baseline duration differs from the frozen budget evidence")
        verdict = proof["recoveryVerdict"]
        want = "PASS" if elapsed <= budget["maxFirstCorrectAfterRestoreMs"] else "FAIL"
        if proof["status"] != want or verdict["status"] != want or any(verdict[key] != value for key, value in budget.items()):
            raise ValueError("the recovery verdict differs from its frozen budget or observed duration")
        status.update(budget, firstCorrectAfterRestoreMs=elapsed)
    return status


def run_performance(args, work, calibration, retained):
    plan_path = args.output / "plan.json"
    shutil.copyfile(args.performance_plan, plan_path)
    plan = acceptance_profiles.load(plan_path)
    digests = pinned_digests()
    source_digests = digests["sourceManifestSHA256ByCorpus"]
    sources = acceptance_profiles.load(oracle.ACCEPTANCE_SOURCES)
    plan_digest = scale.digest(plan_path)
    # Validate the entire plan before any cell can start a measurement.
    recovery = plan.get("recoveryControls", {})
    pinned_controls = controls_for(calibration["profiles"])
    if (plan["format"] != 1 or not isinstance(recovery, dict) or not recovery.keys() <= pinned_controls.keys()
            or not isinstance(plan["cells"], list) or not (plan["cells"] or recovery)):
        raise ValueError("a performance plan needs navigation cells or pinned recovery controls")
    if plan["cells"]:
        acceptance_verdict.reduce(plan, plan_digest, [], sources, source_digests)
    # Bind only the corpora this plan replays, so an edit to another corpus keeps the calibration usable.
    covered = {cell["identity"]["corpus"] for cell in plan["cells"] if "notApplicable" not in cell}
    covered.update(pinned_controls[name]["corpus"] for name in recovery)
    bindings = corpus_bindings(covered, digests)
    if acceptance_verdict.parse_timestamp(plan["frozenAt"]) >= datetime.now(timezone.utc):
        raise ValueError("a performance budget must be frozen before replay")
    revision, go, _, archive = unpack_candidate(args, work)
    if (plan.get("arm") != archive.get("arm") or calibration.get("arm") != archive.get("arm")
            or archive.get("arm") == ENGINE_ARM and any(plan.get(k) != v or calibration.get(k) != v for k, v in archive.items())):
        raise ValueError("the performance plan and calibration must name the same arm, package, oracle, and SDK")
    if (plan["candidateRevision"] != revision or calibration.get("candidateRevision") != revision
            or calibration.get("archiveSHA256") != args.sha256 or calibration.get("host") != archive["host"]
            or not covers(calibration, bindings)
            or calibration.get("status") != "PASS" or calibration.get("scope") != "independent oracle calibration"):
        raise ValueError("the calibration and plan must match the pinned candidate archive and native host")

    records, blocked = [], {}
    for cell in plan["cells"]:
        if "notApplicable" in cell:
            continue
        try:
            budget = cell.get("budget", {})
            if (cell.get("performanceRequired") is not True or not isinstance(budget, dict)
                    or not isinstance(budget.get("max"), dict) or not budget["max"]
                    or not acceptance_verdict.DIGEST.fullmatch(budget.get("baselineSHA256", ""))):
                raise ValueError("missing frozen performance baseline or budget")
            if not acceptance_verdict.metric(budget.get("maxReferenceLoad1Before")):
                raise ValueError("missing or invalid frozen reference host load1 limit")
            if (cell["identity"].get("arm") != archive.get("arm")
                    or any(cell["identity"][key] != value for key, value in archive.items())):
                raise ValueError("the performance cell names a different candidate archive or host")
            records.append(performance_cell(args, plan, cell, go, args.calibration.parent, retained, calibration))
        except ERRORS as error:
            blocked[cell["id"]] = scale.error_text(error)
    result = (acceptance_verdict.reduce(plan, plan_digest, records, sources, source_digests) if plan["cells"]
              else {"candidateRevision": revision, "planSHA256": plan_digest, "cells": {}, "byCorpusProfile": []})
    for key, reason in blocked.items():
        result["cells"][key]["reason"] = reason
    recovery_results = {}
    for name in recovery:
        try:
            recovery_results[name] = performance_recovery(args, name, pinned_controls[name], plan, go, retained, calibration, archive)
        except ERRORS as error:
            recovery_results[name] = {"status": "BLOCKED", "reason": scale.error_text(error)}
    statuses = {row["status"] for row in (*result["cells"].values(), *recovery_results.values())}
    status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
    return dict(result, **bindings, status=status, recoveryControls=recovery_results, scope="frozen performance plan",
                **archive)


def add_engine_options(parser):
    parser.add_argument("--engine", action="store_true",
                        help="run the candidate broker with its embedded shared engine and no backend (#341)")
    parser.add_argument("--oracle-backend", type=scale.absolute_program,
                        help="with --engine, the private gopls of the independent oracle")
    parser.add_argument("--oracle-backend-manifest", type=Path, help="with --engine, the oracle backend's manifest")


def validate_engine_options(parser, args):
    oracle_backend = args.oracle_backend is not None or args.oracle_backend_manifest is not None
    if args.engine != oracle_backend or args.engine and not (args.oracle_backend and args.oracle_backend_manifest):
        parser.error("--engine needs --oracle-backend and --oracle-backend-manifest, and only it takes them")
    if args.engine:
        try:
            args.oracle_backend_manifest = args.oracle_backend_manifest.resolve(strict=True)
        except OSError as error:
            parser.error(f"the oracle backend manifest is unavailable: {error}")


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archive", required=True, type=Path)
    parser.add_argument("--sha256", required=True)
    parser.add_argument("--output", required=True, type=Path, help="new directory for the host verdict and raw evidence")
    parser.add_argument("--sources", type=Path, help="optional directory of local repositories named after corpus IDs")
    parser.add_argument("--corpus", help="run every pinned semantic profile and frontend for one corpus")
    parser.add_argument("--profile", action="append", help="limit the semantic sweep to a pinned corpus/profile")
    parser.add_argument("--frontend", action="append", choices=FRONTENDS, help="limit the semantic sweep to one frontend")
    parser.add_argument("--calibrate", action="store_true", help="run only the independent private gopls oracle")
    parser.add_argument("--max-reference-load1", type=float, help="starting load limit after preparation for calibration")
    parser.add_argument("--keep-prepared", type=Path, help="new private workspace to retain after successful calibration")
    parser.add_argument("--performance-plan", type=Path, help="frozen plan for replaying retained calibration inputs")
    parser.add_argument("--calibration", type=Path, help="campaign-suite calibration report for the performance plan")
    parser.add_argument("--warm-repeats", type=int, help="additional identical navigation rounds, from zero to twenty")
    add_engine_options(parser)
    parser.add_argument("--go", default="go")
    parser.add_argument("--timeout", type=int, help="override the per-operation deadline for every selected profile")
    args = parser.parse_args(argv)
    validate_engine_options(parser, args)
    args.default_deadline = args.timeout is None and not (args.calibrate or args.performance_plan or args.warm_repeats)
    if args.timeout is None:
        args.timeout = 120
    if args.warm_repeats is None:
        args.warm_repeats = 5 if args.calibrate else 0
    if args.timeout <= 0 or args.frontend and len(args.frontend) != len(set(args.frontend)):
        parser.error("--timeout must be positive and each frontend must be distinct")
    if args.max_reference_load1 is not None and (not args.calibrate or not acceptance_verdict.metric(args.max_reference_load1)):
        parser.error("--max-reference-load1 requires calibration and a nonnegative, finite load limit")
    if args.corpus is not None and (args.profile or args.frontend or args.calibrate or args.performance_plan or args.warm_repeats):
        parser.error("--corpus runs every pinned semantic profile and frontend without calibration or timing rounds")
    if bool(args.performance_plan) != bool(args.calibration) or args.performance_plan and (
        args.calibrate or args.keep_prepared or args.sources or args.profile or args.frontend or args.warm_repeats
    ):
        parser.error("performance replay needs a plan and calibration and takes its source, profiles, and rounds from them")
    if not 0 <= args.warm_repeats <= 20 or args.calibrate and args.frontend:
        parser.error("--warm-repeats must be between zero and twenty and --calibrate takes no frontend")
    args.output = args.output.resolve()
    if args.performance_plan:
        try:
            args.calibration = args.calibration.resolve(strict=True)
            calibration = acceptance_profiles.load(args.calibration)
            retained = Path(calibration["preparedWorkspace"]).resolve(strict=True)
        except ERRORS as error:
            parser.error(f"the performance plan needs a retained calibration workspace: {error}")
        if args.output.is_relative_to(retained) or args.output.is_relative_to(args.calibration.parent):
            parser.error("performance output must be outside the retained workspace and calibration evidence")
        args.output.mkdir()
        try:
            with tempfile.TemporaryDirectory(prefix="si-campaign-", ignore_cleanup_errors=True) as directory:
                report = run_performance(args, Path(directory).resolve(), calibration, retained)
        except ERRORS as error:
            report = {"scope": "frozen performance plan", "status": "BLOCKED", "reason": scale.error_text(error)}
        if args.engine:
            report["arm"] = ENGINE_ARM
        scale.dump(args.output / "report.json", report)
        return 0 if report["status"] == "PASS" else 1
    if args.keep_prepared is not None:
        if not args.calibrate or args.keep_prepared.is_symlink():
            parser.error("--keep-prepared requires --calibrate and a new workspace directory")
        args.keep_prepared = args.keep_prepared.resolve()
        if args.keep_prepared.is_relative_to(args.output) or args.output.is_relative_to(args.keep_prepared):
            parser.error("the retained workspace and evidence directory must be disjoint")
    try:
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)
        profiles = matrix(catalog, args.profile)
        if args.corpus is not None:
            profiles = profiles_by_corpus(profiles).get(args.corpus)
            if not profiles:
                raise ValueError(f"unknown pinned corpus: {args.corpus}")
        bindings = corpus_bindings(profiles_by_corpus(profiles), pinned_digests())
    except ERRORS as error:
        parser.error(scale.error_text(error))
    args.output.mkdir()
    frontends = args.frontend or list(FRONTENDS)
    excluded = excluded_cells(catalog, profiles, frontends)
    try:
        result = run_in_workspace(args, profiles, frontends, excluded)
    except ERRORS as error:
        result = dict(blocked_profiles(profiles, excluded, scale.error_text(error), frontends=frontends, stage="suite"),
                      host=acceptance_runtime.host_target(), controls={})
    if args.engine:
        result["arm"] = ENGINE_ARM
    if args.corpus is not None:
        result.update(corpus=args.corpus, selection="corpus")
    else:
        result["selection"] = "partial" if args.profile or args.frontend else "pinned"
    scale.dump(args.output / "report.json", dict(result, **bindings))
    return 0 if result["status"] == "PASS" else 1


def host_identity(report):
    """Keep the package, oracle, and SDK together within a host, across all its corpora."""
    identity = {key: report.get(key) for key in HOST_DIGESTS}
    if all(isinstance(value, str) and acceptance_verdict.DIGEST.fullmatch(value) for value in identity.values()):
        return identity
    return {}


def summarize_host(report, profiles, revision, digests, excluded, selection):
    expected_cells = {f"{profile}/{frontend}" for profile in profiles for frontend in FRONTENDS}
    if error := report.get("verificationError"):
        stage = "suite" if report.get("stage") == "suite" else "aggregation"
        return blocked_profiles(profiles, excluded, error, stage=stage)
    cells = report.get("cells", {})
    bindings = corpus_bindings(profiles_by_corpus(profiles), digests)
    identity = host_identity(report)
    if (report.get("candidateRevision") != revision or report.get("selection") != selection
            or any(report.get(field) != values for field, values in bindings.items())
            or not identity or cells.keys() != expected_cells):
        return blocked_profiles(profiles, excluded, "host evidence does not cover the frozen candidate and profile matrix")
    statuses = {cell.get("status") for cell in cells.values()}
    actual_exclusions = {name: cell for name, cell in cells.items() if cell.get("status") == "NOT APPLICABLE"}
    if not statuses <= {"PASS", "FAIL", "BLOCKED", "NOT APPLICABLE"} or actual_exclusions != excluded:
        return blocked_profiles(profiles, excluded, "host evidence contains an unknown semantic verdict")
    statuses.update(row["status"] for row in report.get("controls", {}).values())
    status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
    return {"status": status, "cells": cells, **identity}


def summarize_corpora(rows, profiles, revision, digests, excluded):
    groups = profiles_by_corpus(profiles)
    if any(row.get("selection") != "corpus" or row.get("corpus") not in groups for row in rows):
        return blocked_profiles(profiles, excluded, "host evidence mixes corpus reports with unknown or whole-host evidence")
    corpora, cells, identities = {}, {}, set()
    for name, pinned in groups.items():
        matching = [row for row in rows if row["corpus"] == name]
        exclusions = {key: value for key, value in excluded.items() if key.startswith(name + "/")}
        if len(matching) != 1:
            summary = blocked_profiles(pinned, exclusions, "missing or repeated corpus evidence")
        else:
            report = matching[0]
            if identity := host_identity(report):
                identities.add(tuple(identity.items()))
            elif not report.get("verificationError"):
                report = dict(report, verificationError="corpus evidence lacks an archive, executable, or SDK digest")
            summary = summarize_host(report, pinned, revision, digests, exclusions, "corpus")
        cells.update(summary.pop("cells"))
        corpora[name] = summary
    statuses = {row["status"] for row in corpora.values()}
    result = {"status": "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS",
              "cells": cells, "corpora": corpora}
    if len(identities) == 1:
        result.update(next(iter(identities)))
    elif len(identities) > 1:
        result["reason"] = "corpus reports use different archive, executable, or SDK digests on the same host"
        if result["status"] == "PASS":
            result["status"] = "BLOCKED"
    return result


def combine(revision, profiles, observations, digests, excluded=None, *, matrix_result=None, engine=False):
    if not acceptance_verdict.REVISION.fullmatch(revision):
        raise ValueError("the host verdict requires an exact candidate revision")
    bindings = corpus_bindings(profiles_by_corpus(profiles), digests)
    excluded, hosts = excluded or {}, {}
    arm = ENGINE_ARM if engine else None
    for host in CAMPAIGN_HOSTS:
        rows = [report if report.get("arm") == arm else dict(report, verificationError="unexpected campaign arm")
                for report in observations if report.get("host") == host]
        if any(report.get("selection") == "corpus" for report in rows):
            hosts[host] = summarize_corpora(rows, profiles, revision, digests, excluded)
        elif len(rows) != 1:
            hosts[host] = blocked_profiles(profiles, excluded, "missing or repeated host evidence")
        else:
            hosts[host] = summarize_host(rows[0], profiles, revision, digests, excluded, "pinned")
    statuses = {report["status"] for report in hosts.values()}
    result = {"scope": "native host semantic matrix", "status": "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS",
              "candidateRevision": revision, "hosts": hosts, **bindings}
    if engine:
        result.update(arm=ENGINE_ARM, scope="shared-engine host semantic matrix")
    if matrix_result is not None:
        result["matrixJobResult"] = matrix_result
        if matrix_result != "success" and result["status"] == "PASS":
            result.update(status="BLOCKED", reason="the native semantic matrix did not finish successfully")
    return result


def verify_host_evidence(path, report, profiles, sources, source_digests):
    root = path.parent.resolve(strict=True)
    plan_path = root / "plan.json"
    plan = acceptance_profiles.load(plan_path)
    valid_ids = {f"{profile}/{frontend}" for profile in profiles for frontend in FRONTENDS}
    fixtures = {fixture["id"]: fixture for fixture in sources["corpora"]}
    fixture_digests, records = {}, []
    for cell in plan["cells"]:
        key = cell["id"]
        if key not in valid_ids:
            raise ValueError(f"unrecognized packed cell in host evidence: {key}")
        identity = cell["identity"]
        if key != f"{identity['corpus']}/{identity['profile']}/{cell['frontend']}":
            raise ValueError(f"the packed cell id differs from its profile and frontend: {key}")
        if identity.get("arm") not in (None, ENGINE_ARM) or identity.get("arm") != report.get("arm"):
            raise ValueError(f"the packed cell uses a different engine arm: {key}")
        if identity["host"] != report["host"] or any(identity[field] != report.get(field) for field in HOST_DIGESTS):
            raise ValueError(f"the packed cell uses a different native archive, executable, or SDK: {key}")
        directory, frontend = key.rsplit("/", 1)
        cell_path = (root / directory / (frontend + "-cell.json")).resolve(strict=True)
        if not cell_path.is_relative_to(root):
            raise ValueError("the packed cell record escapes its host evidence")
        record = acceptance_profiles.load(cell_path)
        if record["cell"] != key:
            raise ValueError(f"the packed cell record differs from its required identity: {key}")
        if record["status"] == "PASS" or "rawSHA256" in record:
            raw = (root / directory / (frontend + "-replay.json")).resolve(strict=True)
            if not raw.is_relative_to(root) or scale.digest(raw) != record.get("rawSHA256"):
                raise ValueError(f"missing or changed raw replay evidence for {key}")
            if record["status"] == "PASS":
                corpus = identity["corpus"]
                if corpus not in fixture_digests:
                    try:
                        source_path = contained_path(root, Path(corpus) / "source.json")
                    except FileNotFoundError as error:
                        raise ValueError(f"missing prepared source record: {corpus}") from error
                    source = acceptance_profiles.load(source_path)
                    oracle.verify_campaign_source(source, fixtures[corpus], source_digests.get(corpus),
                                                  acceptance_profiles.corpus_queries(corpus))
                    fixture_digests[corpus] = scale.digest(source_path)
                if fixture_digests[corpus] != identity["fixtureSHA256"]:
                    raise ValueError(f"the passing cell lacks its recorded fixture digest: {key}")
                replay = acceptance_profiles.load(raw)
                reference = (root / directory / "oracle.json").resolve(strict=True)
                if (replay["status"] != "PASS" or replay["frontend"] != frontend or
                        replay["candidateSHA256"] != identity["candidateSHA256"] or replay["scopeSHA256"] != identity["scopeSHA256"]
                        or not reference.is_relative_to(root) or replay["nativeOracleSHA256"] != scale.digest(reference)):
                    raise ValueError(f"the replay or oracle does not match the passing cell: {key}")
                scope = (root / directory / "scope.json").resolve(strict=True)
                frozen_scope, native, main_modules = verify_frozen_scope(root, scope, reference, cell)
                verify_passing_replay(replay, native, cell, record, profile=frozen_scope, main_modules=main_modules)
        records.append(record)
    actual = (acceptance_verdict.reduce(plan, scale.digest(plan_path), records, sources, source_digests)["cells"]
              if plan["cells"] else {})
    if plan["candidateRevision"] != report["candidateRevision"]:
        raise ValueError("the host plan and report name different candidate revisions")
    for key, summary in report["cells"].items():
        if key in actual and actual[key] != summary or key not in actual and summary["status"] == "PASS":
            raise ValueError(f"the host verdict is not supported by its cell evidence: {key}")
    expected_controls = controls_for(profiles)
    observed_controls = report["controls"]
    if observed_controls.keys() != expected_controls.keys():
        raise ValueError("the host evidence must include every pinned mutation control")
    revisions = {fixture["id"]: fixture["revision"] for fixture in sources["corpora"]}
    for name, control in expected_controls.items():
        path = (root / "controls" / (name + ".json")).resolve(strict=True)
        row = observed_controls[name]
        if not path.is_relative_to(root) or scale.digest(path) != row["sha256"]:
            raise ValueError(f"missing or changed mutation control evidence for {name}")
        proof = acceptance_profiles.load(path)
        if (row["status"] not in ("PASS", "FAIL", "BLOCKED") or proof["status"] != row["status"] or proof["control"] != name
                or proof.get("arm") != report.get("arm")):
            raise ValueError(f"the mutation control does not match the host report: {name}")
        if row["status"] == "PASS":
            if (proof["candidateSHA256"] != report["candidateSHA256"] or proof["sourceRevision"] != revisions[control["corpus"]]
                    or proof["backend"]["backendSHA256"] != report["backendSHA256"]
                    or proof["backend"]["sdkSHA256"] != report.get("sdkSHA256")
                    or not acceptance_control.verify_passing_control(proof, control)):
                raise ValueError(f"the passing mutation control does not prove the frozen error and restoration: {name}")


def verify_test_free_mirror(scope, preparation, native):
    original, mirror, checkouts = scope.get("original"), scope.get("mirror"), native.get("checkouts")
    if not all(isinstance(section, dict) for section in (original, mirror, checkouts)):
        raise ValueError("the oracle lacks declared scopes and checkout evidence for the test-free mirror")
    original, mirror = original.get("roots"), mirror.get("roots")
    proof = native.get("testExcludedProof")
    checkout = checkouts.get("mirror")
    if (not isinstance(original, dict) or not isinstance(mirror, dict) or "checkout" not in original
            or original.keys() != mirror.keys() or not isinstance(proof, dict)
            or proof != preparation.get("testExcludedProof")
            or not isinstance(checkout, dict) or checkout.get("beforeSHA256") != checkout.get("afterSHA256")
            or not acceptance_verdict.DIGEST.fullmatch(checkout.get("beforeSHA256", ""))
            or type(proof.get("packages")) is not int or proof["packages"] <= 0 or proof["packages"] != native.get("packages")
            or not acceptance_verdict.DIGEST.fullmatch(proof.get("productionGraphSHA256", ""))):
        raise ValueError("the oracle lacks matching production-graph and checkout evidence for the test-free mirror")
    original_paths, mirror_paths = ([PurePosixPath(path) for path in roots.values()] for roots in (original, mirror))
    if (not all(path.is_absolute() for path in (*original_paths, *mirror_paths))
            or any(left.is_relative_to(right) or right.is_relative_to(left) for left in original_paths for right in mirror_paths)):
        raise ValueError("the test-free mirror does not use a separate checkout")
    removed, test_only = proof.get("removedTests"), proof.get("removedTestOnlyPackages")
    if (not isinstance(removed, list) or not isinstance(test_only, list)
            or not all(isinstance(name, str) and name for name in test_only) or test_only != sorted(set(test_only))):
        raise ValueError("the test-free mirror lacks its removal manifest")
    entries = []
    for row in removed:
        if not isinstance(row, dict) or row.get("root") not in original or not isinstance(row.get("file"), str):
            raise ValueError("the test-free mirror removes an undeclared source")
        path = PurePosixPath(row["file"])
        if path.is_absolute() or ".." in path.parts or path.as_posix() != row["file"] or not path.name.endswith("_test.go"):
            raise ValueError("the test-free mirror removes an invalid test path")
        entries.append((row["root"], row["file"]))
    if entries != sorted(set(entries)):
        raise ValueError("the test-free mirror removal manifest contains repeated or unsorted paths")


def verify_prepared_workspace(preparation, scope, recipe, modules):
    observed = preparation["mainModules"]
    fields = ("directory", "path", "goVersion")
    if (not isinstance(observed, list) or not all(isinstance(row, dict) and all(isinstance(row.get(key), str) and row[key] for key in fields)
                                                  for row in observed)
            or sorted(row["directory"] for row in observed) != sorted(modules)
            or len({row["path"] for row in observed}) != len(observed)):
        raise ValueError("the preparation record does not contain the pinned main module directories")
    original = scope["original"]
    roots = original["roots"]
    relative = PurePosixPath(recipe["root"])
    checkout = PurePosixPath(roots["checkout"])
    repository = PurePosixPath(roots.get("repository", roots["checkout"]))
    root_keys = {"checkout"} if relative == PurePosixPath(".") else {"checkout", "repository"}
    workspace = str(repository / "go.work") if recipe["workspace"] == "committed" else "off"
    if (roots.keys() != root_keys or not repository.is_absolute() or ".." in repository.parts
            or checkout != repository / relative or original["workspace"] != workspace):
        raise ValueError("the prepared checkout or workspace differs from the pinned roots")
    filters = scope["directoryFilters"]
    if not isinstance(filters, list) or not all(isinstance(item, str) for item in filters):
        raise ValueError("the prepared directory filters are malformed")
    if recipe["selection"] == "main-modules":
        directories = {Path(module).relative_to(recipe["root"]) for module in modules}
        if filters != recipe.get("directoryFilters", []):
            raise ValueError("the prepared directory filters differ from the pinned main module scope")
    elif not filters:
        directories = {Path(".")}
    else:
        if filters[0] != "-" or not all(item.startswith("+") for item in filters[1:]):
            raise ValueError("the prepared package selection lacks its dependency filters")
        directories = {Path(item[1:]) for item in filters[1:]}
        if not directories or any(directory.is_absolute() or ".." in directory.parts or directory == Path(".") for directory in directories):
            raise ValueError("the prepared dependency filters name an invalid package directory")
    if original["patterns"] != acceptance_profiles.package_patterns(directories):
        raise ValueError("the prepared package patterns differ from the selected profile scope")


def verify_frozen_scope(root, scope_file, reference, cell):
    identity = cell["identity"]
    if not scope_file.is_relative_to(root) or scale.digest(scope_file) != identity["scopeSHA256"]:
        raise ValueError(f"the passing cell lacks its recorded scope: {cell['id']}")
    scope = acceptance_profiles.load(scope_file)
    recipe, modules, queries = acceptance_profiles.load_recipe({"corpus": identity["corpus"]}, identity["profile"])
    fields = ("moduleMode", "indexTests", "cgo", "tags", "indexedAdmission", "indexedRefusals", "hybridRefusals", "definitionFiles",
              "embedFiles", "packageMembership", "maxInventoryBytes", "cgoCompilePackages", "mcpTools")
    target = identity["host"] if recipe["target"] == "host" else recipe["target"]
    query_ids = [query["id"] for query in queries]
    corpus = identity["corpus"]
    engine = identity.get("arm") == ENGINE_ARM
    if (scope["profileID"] != identity["profile"]
            or scope["profileManifestSHA256"] != scale.manifest_entry_digest(acceptance_profiles.PROFILES, corpus)
            or scope["target"] != target or identity["target"] != target or any(scope.get(key) != recipe.get(key) for key in fields)
            or scope.get("hybridIndexAvailable", True) is not (not bool(recipe.get("indexedAdmission")))
            or cell["probes"] != expected_probes(["tool-catalog"] if cell["frontend"] == "native" else query_ids, cell["frontend"], recipe, engine)):
        raise ValueError(f"the passing scope differs from its pinned profile: {cell['id']}")
    preparation_path = contained_path(root, (scope_file.parent / "preparation.json").relative_to(root))
    preparation = acceptance_profiles.load(preparation_path)
    if (preparation.get("status") != "PASS" or preparation.get("scopeSHA256") != identity["scopeSHA256"]
            or preparation.get("sdkSHA256") != identity["sdkSHA256"] or preparation.get("corpus") != identity["corpus"]
            or preparation.get("profile") != identity["profile"] or preparation.get("sourceRevision") != identity["fixtureRevision"]
            or preparation.get("queries") != query_ids or preparation.get("directoryFilters") != scope["directoryFilters"]
            or preparation.get("offlineGoEnvironment") != oracle_test_scope.OFFLINE):
        raise ValueError(f"the preparation record does not match the passing profile: {cell['id']}")
    verify_prepared_workspace(preparation, scope, recipe, modules)
    if requires_native_preflight(recipe, cell["frontend"]):
        preflight = preparation.get("nativePreflight")
        counts = preflight.get("packagesByModule") if isinstance(preflight, dict) else None
        if (not isinstance(counts, dict) or preflight.get("status") != "PASS" or counts.keys() != set(modules)
                or not all(type(count) is int and count >= 0 for count in counts.values()) or not sum(counts.values())):
            raise ValueError(f"the passing cell lacks offline native preparation for its main modules: {cell['id']}")
    packages = recipe.get("cgoCompilePackages")
    if packages and (preparation.get("compiler") != scope.get("compiler") or not scope.get("compiler")
                     or preparation.get("cgoCompile") != {"status": "PASS", "packages": packages}):
        raise ValueError(f"the passing cell lacks its offline cgo compilation: {cell['id']}")
    native = acceptance_profiles.load(reference)
    if (native["status"] != "PASS" or native["scopeSHA256"] != identity["scopeSHA256"]
            or native["sourceRevision"] != identity["fixtureRevision"] or native["corpus"] != identity["corpus"]
            or native["queryCatalogSHA256"] != scale.manifest_entry_digest(oracle.ACCEPTANCE_QUERIES, corpus)
            or native["queries"] != query_ids
            or native["analysisTarget"] != target or native["indexTests"] != scope["indexTests"]
            or not isinstance(native.get("answers"), dict) or set(native["answers"]) != set(query_ids)
            or any(native["tools"][key] != identity[key] for key in ("backendSHA256", "sdkSHA256"))):
        raise ValueError(f"the independent oracle differs from the passing profile: {cell['id']}")
    if preparation["checkout"] != native["checkouts"]["source"]:
        raise ValueError(f"the prepared checkout differs from the independent oracle: {cell['id']}")
    if not scope["indexTests"]:
        verify_test_free_mirror(scope, preparation, native)
    if targets := recipe.get("definitionFiles"):
        acceptance_navigation.verify_definition_files(targets, native["answers"])
    for query in queries:
        answers = native["answers"][query["id"]]
        if (not isinstance(answers, dict) or answers.keys() != set(query["operations"])
                or not all(isinstance(spans, list) for spans in answers.values()) or not any(answers.values())):
            raise ValueError(f"the independent oracle lacks the pinned query operations or answers: {query['id']}")
    expected_embeds = recipe.get("embedFiles", {})
    embedded = native.get("embeddedInputs", {})
    if not isinstance(embedded, dict) or embedded.keys() != expected_embeds.keys() or any(
        not isinstance(embedded[package], dict) or embedded[package].keys() != set(names)
        or any(not acceptance_verdict.DIGEST.fullmatch(file["sha256"]) for file in embedded[package].values())
        for package, names in expected_embeds.items()
    ):
        raise ValueError(f"the independent oracle lacks the pinned embedded inputs: {cell['id']}")
    if native.get("packageMembership", {}) != recipe.get("packageMembership", {}):
        raise ValueError(f"the independent oracle lacks the pinned package membership: {cell['id']}")
    return scope, native, len(modules)


def verify_passing_replay(replay, native, cell, record, *, profile, main_modules=None):
    identity = cell["identity"]
    check = "navigation"
    if cell["frontend"] == "native":
        check = "tool-catalog"
    elif cell["probes"].keys() == {"profile-admission"}:
        check = "profile-admission"
    engine = identity.get("arm") == ENGINE_ARM
    if replay.get("arm") != identity.get("arm"):
        raise ValueError(f"the raw replay uses a different engine arm: {cell['id']}")
    admission = "refused" if check == "profile-admission" else "accepted"
    if engine and not acceptance_navigation.checked_engine(replay.get("runtime"), identity["candidateSHA256"], admission):
        raise ValueError(f"the raw replay lacks its embedded engine check: {cell['id']}")
    if (replay["check"] != check or replay["corpus"] != identity["corpus"]
            or replay["analysisTarget"] != identity["target"] or replay["differences"] != {}):
        raise ValueError(f"the raw replay differs from the passing cell: {cell['id']}")
    checkout = native["checkouts"]["source"]
    if (checkout != replay["checkout"] or checkout["beforeSHA256"] != checkout["afterSHA256"]
            or not acceptance_verdict.DIGEST.fullmatch(checkout["beforeSHA256"])):
        raise ValueError(f"the raw replay checkout differs from the oracle for the passing cell: {cell['id']}")
    if replay.get("embeddedInputs", {}) != native.get("embeddedInputs", {}):
        raise ValueError(f"the raw replay embedded inputs differ from the oracle for the passing cell: {cell['id']}")
    if replay.get("packageMembership", {}) != native.get("packageMembership", {}):
        raise ValueError(f"the raw replay package membership differs from the oracle for the passing cell: {cell['id']}")
    if check == "navigation" and cell["frontend"] in ("indexed", "hybrid"):
        context = replay.get("context")
        acceptance_navigation.verify_navigation_context(profile, cell["frontend"], context,
                                                          acceptance_navigation.fallback_engine(engine))
        reported = context["scope"].get("mainModules")
        if main_modules is not None and (type(reported) is not int or reported != main_modules):
            raise ValueError(f"the raw replay main-module count differs from the frozen cell: {cell['id']}")
    if (inventory_bytes := profile.get("maxInventoryBytes")) is not None and replay["runtime"]["inventoryLimitBytes"] != inventory_bytes:
        raise ValueError(f"the raw replay broker inventory limit differs from the frozen cell: {cell['id']}")
    if check == "tool-catalog" or check == "navigation" and cell["frontend"] in ("indexed", "hybrid"):
        acceptance_navigation.verify_mcp_catalog({"tools": replay.get("toolCatalog")}, profile, cell["frontend"],
                                                 native.get("nativeToolCatalog"))
    if check != "tool-catalog" and (not isinstance(replay.get("answers"), dict) or not isinstance(replay.get("refusals"), dict)):
        raise ValueError(f"the raw replay has invalid probe data for the passing cell: {cell['id']}")
    if check == "navigation":
        verify_refusal_operations(replay["refusals"], profile.get(cell["frontend"] + "Refusals", {}), identity["corpus"])
    if acceptance_cell.observed_probes(replay, native, engine) != record["probes"]:
        raise ValueError(f"the raw replay probes differ from the passing cell: {cell['id']}")
    if cell.get("performanceRequired"):
        measured = acceptance_runtime.navigation_metrics(replay["runtime"], native["answers"], profile.get("warmRepeats", 0))
        if (replay["nativeOracleSHA256"] != cell["budget"]["baselineSHA256"] or measured != record["metrics"]
                or any(replay[key] != record[key] for key in ("referenceLoadBefore", "referenceLoadAfter"))):
            raise ValueError(f"the raw replay timing differs from the frozen baseline or passing cell: {cell['id']}")


def verify_refusal_operations(refusals, expected_codes, corpus):
    if refusals.keys() != expected_codes.keys():
        raise ValueError("the raw replay lacks its pinned navigation refusals")
    if not expected_codes:
        return
    queries = {query["id"]: query["operations"] for query in acceptance_profiles.corpus_queries(corpus)}
    for name, code in expected_codes.items():
        outcome = {"outcome": "REFUSED", "errorCode": code, "fallback": False}
        operations = {operation: outcome for operation in queries[name]}
        if refusals[name] != dict(outcome, operations=operations):
            raise ValueError(f"the raw replay lacks matching refusal evidence for each pinned operation: {name}")


def host_run(argv):
    parser = argparse.ArgumentParser(description="Run the semantic campaign one corpus at a time")
    add_engine_options(parser)
    parser.add_argument("--archive", required=True, type=Path)
    parser.add_argument("--sha256", required=True)
    parser.add_argument("--revision", required=True, help="exact candidate source revision")
    parser.add_argument("--output", required=True, type=Path, help="new directory for one host's evidence")
    parser.add_argument("--sources", type=Path, help="optional directory of local repositories named after corpus IDs")
    parser.add_argument("--stop-file", type=Path, help="stop after the current corpus when this file exists")
    parser.add_argument("--go", default="go")
    parser.add_argument("--timeout", type=int, help="override the per-operation deadline for every corpus")
    args = parser.parse_args(argv)
    validate_engine_options(parser, args)
    if ((args.timeout is not None and args.timeout <= 0) or not acceptance_verdict.REVISION.fullmatch(args.revision)
            or not acceptance_verdict.DIGEST.fullmatch(args.sha256)):
        parser.error("a positive timeout, full candidate revision, and SHA-256 archive digest are required")
    corpora = sorted(acceptance_profiles.load(acceptance_profiles.PROFILES)["corpora"])
    args.output.mkdir(parents=True)
    host = acceptance_runtime.host_target()
    command = [sys.executable, str(Path(oracle.__file__).resolve()), "campaign-suite", "--archive", str(args.archive),
               "--sha256", args.sha256]
    if args.timeout is not None:
        command.extend(("--timeout", str(args.timeout)))
    if args.sources:
        command.extend(("--sources", str(args.sources)))
    reason = None
    expected = {"host": host, "selection": "corpus", "candidateRevision": args.revision, "archiveSHA256": args.sha256}
    try:
        manifest = release.verify_archive(args.archive, args.sha256, engine=args.engine)
        if manifest["dirty"] or manifest["revision"] != args.revision or host != f"{manifest['goos']}/{manifest['goarch']}":
            raise ValueError("campaign archive is not the selected clean native revision")
        # Pin the resolved SDK once, before independent suite processes start.
        go = scale.resolve_go(scale.absolute_program(args.go))
        command.extend(("--go", str(go)))
        suffix = ".exe" if manifest["goos"] == "windows" else ""
        expected.update(sdkSHA256=scale.digest(go), candidateSHA256=manifest["files"][f"bin/goplsd{suffix}"]["sha256"])
        if args.engine:
            command.extend(("--engine", "--oracle-backend", str(args.oracle_backend),
                            "--oracle-backend-manifest", str(args.oracle_backend_manifest)))
            expected["backendSHA256"] = scale.digest(args.oracle_backend)
        else:
            expected["backendSHA256"] = manifest["files"][f"bin/gopls{suffix}"]["sha256"]
    except ERRORS as error:
        reason = scale.error_text(error)
    results = {}
    for corpus in corpora:
        if reason is None and args.stop_file is not None and args.stop_file.exists():
            reason = "the stop file prevented this corpus from starting"
        if reason is not None:
            results[corpus] = {"status": "BLOCKED", "reason": reason}
            continue
        print(f"Replay {corpus} on {host}", flush=True)
        output = args.output / corpus
        try:
            attempt = subprocess.run([*command, "--corpus", corpus, "--output", str(output)])
            report = acceptance_profiles.load(output / "report.json")
            status = report["status"]
            expected_exit = 0 if status == "PASS" else 1
            if status not in {"PASS", "FAIL", "BLOCKED"} or attempt.returncode != expected_exit:
                raise ValueError(f"corpus report does not match process exit {attempt.returncode}")
            if report.get("arm") != (ENGINE_ARM if args.engine else None):
                raise ValueError("corpus report uses a different campaign arm")
            if status == "PASS" and (report.get("corpus") != corpus or any(report.get(k) != v for k, v in expected.items())):
                raise ValueError("passing corpus report does not match the recorded invocation")
            results[corpus] = {"status": status, "exitCode": attempt.returncode, "report": f"{corpus}/report.json"}
        except ERRORS as error:
            results[corpus] = {"status": "BLOCKED", "reason": scale.error_text(error)}
    statuses = {row["status"] for row in results.values()}
    status = "FAIL" if "FAIL" in statuses else "PASS" if statuses == {"PASS"} else "BLOCKED"
    summary = {"status": status, "host": host, "candidateRevision": args.revision, "archiveSHA256": args.sha256, "corpora": results}
    summary.update(host_identity(expected))
    if args.engine:
        summary["arm"] = ENGINE_ARM
    scale.dump(args.output / "host-run.json", summary)
    return 0 if status == "PASS" else 1


def host_report(argv):
    parser = argparse.ArgumentParser(description="Reduce the required host semantic reports")
    parser.add_argument("--engine", action="store_true", help="require shared-engine evidence on both hosts")
    parser.add_argument("--revision", required=True)
    parser.add_argument("--report", type=Path, action="append", default=[])
    parser.add_argument("--matrix-result", help="CI result of the required native semantic matrix job")
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args(argv)
    try:
        catalog = acceptance_profiles.load(acceptance_profiles.PROFILES)
        profiles = matrix(catalog, None)
        groups = profiles_by_corpus(profiles)
        sources = acceptance_profiles.load(oracle.ACCEPTANCE_SOURCES)
        digests = pinned_digests()
        reports = []
        for path in args.report:
            report = acceptance_profiles.load(path)
            if not isinstance(report, dict) or not isinstance(report.get("cells"), dict) or not isinstance(report.get("controls"), dict):
                raise ValueError("a native host report needs cell and mutation control verdicts keyed by id")
            reason = report.get("reason")
            if report.get("status") == "BLOCKED" and report.get("stage") == "suite" and isinstance(reason, str) and reason:
                report["verificationError"] = reason
            else:
                try:
                    scope = groups[report["corpus"]] if report.get("selection") == "corpus" else profiles
                    verify_host_evidence(path, report, scope, sources, digests["sourceManifestSHA256ByCorpus"])
                except ERRORS as error:
                    report["verificationError"] = scale.error_text(error)
            reports.append(report)
        verdict = combine(args.revision, profiles, reports, digests, excluded_cells(catalog, profiles, FRONTENDS),
                          matrix_result=args.matrix_result, engine=args.engine)
    except ERRORS as error:
        verdict = {"status": "BLOCKED", "stage": "aggregation", "reason": scale.error_text(error)}
    scale.dump(args.output, verdict)
    return 0 if verdict["status"] == "PASS" else 1
