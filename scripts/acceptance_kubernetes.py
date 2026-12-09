"""Qualify the Kubernetes staging workspace, its vendor tree and live edits (#242).

The driver binds the prepared Kubernetes source to up to three prepared
profiles and their independent private-gopls oracles: the complete 36-module
vendored workspace with tests (staging-vendor), the same workspace without
tests, and the narrowed staging/src/k8s.io/api module. The prepared checkout
stays byte-identical. Two disposable worktrees at the pinned revision carry
every mutation: one for the edit oracle, one for the product.

One daemon serves the full workspace lanes on the product worktree: a clean
indexed attach with the documented initialization retry, warm rounds, the
test-excluded indexed and hybrid lanes, and then the vendor manifest
corruption from the kubernetes-vendor-manifest-error control while the first
client stays attached. The kubernetes-staging-live-edits control then runs
its leaf, public API and generated-file edits and the cache-preserving
restart on the same worktree. The narrowed lane has its own daemon over the
prepared checkout. Each acceptance criterion of #242 is judged from recorded
evidence. A wrong successful answer is FAIL; a missing input, oracle failure
or environment problem is BLOCKED, never PASS.
"""

import argparse
from contextlib import ExitStack, contextmanager
from copy import deepcopy
from datetime import datetime, timezone
import os
from pathlib import Path
import statistics
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

import acceptance_capacity as capacity
import acceptance_cell as cell
import acceptance_control as controls
import acceptance_edits as edits
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_profiles as profiles
import acceptance_restart as restart
import acceptance_runtime as runtime
import acceptance_verdict as verdicts
import oracle_test_scope
import scale
import scale_request_path
import shared_index_oracle as oracle


CORPUS = "kubernetes"
LANES = {"full": "staging-vendor", "testExcluded": "staging-vendor-without-tests", "narrowed": "staging-api"}
VENDOR_CONTROL = "kubernetes-vendor-manifest-error"
EDIT_CONTROL = "kubernetes-staging-live-edits"
TRANSIENT = ("not_ready", "stale_generation", "timeout")
# mcp_answers requires one generation per pass; an edit seen between two
# queries of the same pass is retried like a transient refusal.
GENERATION_RACES = ("changed index generation", "generation changed during")
ENVELOPE = capacity.INITIALIZATION_SECONDS
# A vendored lane must never answer from the module cache.
ALLOWED_ROOTS = {"full": {"checkout", "sdk"}, "testExcluded": {"checkout", "sdk"},
                 "hybridTestExcluded": {"checkout", "sdk"}, "narrowed": {"checkout", "repository", "modcache", "sdk"}}
NATIVE_REMEDY = "prepare the profile with prepare-profile --native-preflight"
RUNNING = "RUNNING"
SECTIONS = ("full", "testExcluded", "hybridTestExcluded", "narrowed", "vendor", "edits")
CRITERIA = {
    "mainModuleScope": ("full", "narrowed"),
    "crossModuleProbes": ("full", "edits"),
    "initialization": ("full",),
    "vendorRefusals": ("full", "vendor"),
    "oracleAgreement": SECTIONS,
    "pathContainment": ("full", "testExcluded", "hybridTestExcluded", "narrowed"),
    "lifecycleMetrics": ("full", "testExcluded", "hybridTestExcluded", "narrowed", "edits"),
}


class Blocked(restart.Blocked):
    """The prepared inputs or the host cannot exercise this part of the story."""


def check_plan(lanes, manifest):
    """Check the pinned profiles and controls this driver relies on; return the derived plan.

    lanes maps each lane key to load_recipe's (recipe, modules, selected).
    """
    full, without, narrowed = (lanes[key] for key in LANES)
    if (full[0]["root"] != "." or full[0]["workspace"] != "committed" or full[0]["moduleMode"] != "vendor"
            or full[0]["selection"] != "main-modules" or not full[0]["indexTests"]
            or full[0].get("indexedRefusals") != {"vendor-klog-origin": "unsupported_index_query"}):
        raise ValueError("staging-vendor must be the complete vendored workspace with tests and the vendor-origin refusal")
    if ({key: value for key, value in without[0].items() if key not in ("indexTests", "indexedRefusals", "hybridRefusals")}
            != {key: value for key, value in full[0].items() if key not in ("indexTests", "indexedRefusals")}
            or without[0]["indexTests"] or without[1] != full[1] or not without[0].get("hybridRefusals")
            or not full[0]["indexedRefusals"].items() <= without[0].get("indexedRefusals", {}).items()):
        raise ValueError("staging-vendor-without-tests must differ from staging-vendor only in its test scope")
    if narrowed[0]["workspace"] != "off" or narrowed[0]["root"] == "." or narrowed[1] != [narrowed[0]["root"]]:
        raise ValueError("staging-api must select one staging module with the workspace off")
    if narrowed[0]["root"] not in full[1]:
        raise ValueError("the narrowed module must be one of the workspace modules")
    vendor, edit = manifest["controls"].get(VENDOR_CONTROL), manifest["controls"].get(EDIT_CONTROL)
    positives = [query["id"] for query in full[2]]
    for name, control in ((VENDOR_CONTROL, vendor), (EDIT_CONTROL, edit)):
        if not control or control.get("corpus") != CORPUS or control.get("profile") != LANES["full"]:
            raise ValueError(f"{name} must control the full workspace profile")
        if control["query"] not in positives:
            raise ValueError(f"{name} must probe a positive full-workspace query")
    if edit["mainModules"] != len(full[1]) or set(edit["editPhases"]) != set(edits.PHASES):
        raise ValueError("the live edits control must cover the complete workspace and every edit phase")
    if vendor["replace"]["file"] != "vendor/modules.txt" or vendor["indexedError"] != restart.LOAD_FAILURE:
        raise ValueError("the vendor control must corrupt only vendor/modules.txt and expect a load failure")
    generated = sorted(name for name, (_, path) in full[0].get("definitionFiles", {}).items()
                       if Path(path).name.startswith("zz_generated."))
    if not generated:
        raise ValueError("the full workspace profile pins no generated-code definition")
    return {"profiles": dict(LANES), "modules": list(full[1]), "narrowedRoot": narrowed[0]["root"],
            "mainModules": {"full": len(full[1]), "testExcluded": len(full[1]), "hybridTestExcluded": len(full[1]),
                            "narrowed": 1},
            "positives": {key: [query["id"] for query in lanes[key][2]] for key in LANES},
            "generated": generated, "controls": {"vendor": vendor, "edit": edit}}


def load_plan():
    source = {"corpus": CORPUS}
    lanes = {key: profiles.load_recipe(source, name) for key, name in LANES.items()}
    return check_plan(lanes, profiles.load(controls.CONTROLS))


def rebase(section, repository, target):
    """Map a prepared profile's roots and workspace file from the prepared checkout to target."""
    def move(path):
        return str(Path(target) / Path(path).relative_to(repository))

    workspace = section["workspace"]
    return dict(section, roots={name: move(path) for name, path in section["roots"].items()},
                workspace=workspace if workspace == "off" else move(workspace))


def module_of(path, modules):
    """Return the workspace module directory that owns a checkout-relative path, or None for vendored code."""
    if path == "vendor" or path.startswith("vendor/"):
        return None
    owners = [module for module in modules if module == "." or path.startswith(module + "/")]
    return max(owners, key=lambda module: 0 if module == "." else len(module.split("/")), default=None)


def cross_module_evidence(queries, answers, modules):
    """Name definitions that leave their origin module and references that span several modules."""
    definitions, references = [], {}
    for query in queries:
        operations = answers.get(query["id"]) or {}
        origin = module_of(query["file"], modules)
        targets = {module_of(span[1], modules) for span in operations.get("definition", ()) if span[0] == "checkout"}
        if targets - {None, origin}:
            definitions.append(query["id"])
        spanned = sorted({module_of(span[1], modules) for span in operations.get("references", ())
                          if span[0] == "checkout"} - {None})
        if len(spanned) > 1:
            references[query["id"]] = spanned
    return {"definitions": sorted(definitions), "references": references}


def generated_definitions(answers):
    return sorted(name for name, operations in answers.items()
                  if any(Path(span[1]).name.startswith("zz_generated.") for span in operations.get("definition", ())))


def span_roots(answers):
    return sorted({span[0] for operations in answers.values() for spans in operations.values() for span in spans})


def initialization_verdict(attempts, envelope=ENVELOPE):
    """Judge first attaches against the fixed initialization budget in docs/runtime.md.

    attempts lists each initialize in order with its failure code (None for a
    success) and its duration. Only a retryable timeout at the budget may
    precede the successful attach; slow preparation cannot pass as a load.
    """
    if not attempts:
        return "BLOCKED", "no attach was attempted"
    for attempt in attempts:
        code, waited = attempt.get("code"), attempt.get("elapsedSeconds")
        if not verdicts.metric(waited):
            return "BLOCKED", "an attach has no recorded duration"
        if code is None:
            if attempt is not attempts[-1]:
                return "BLOCKED", "the attempts continue after a successful attach"
            if waited > envelope + 15:
                return "FAIL", f"initialize succeeded after {waited:.0f} s, past the {envelope} s budget"
            continue
        if code != "timeout":
            return "FAIL", f"initialize returned {code}, not the documented retryable timeout"
        if waited < envelope - 5:
            return "FAIL", f"initialize timed out after {waited:.0f} s, before the {envelope} s budget"
        if waited > envelope + 60:
            return "FAIL", f"initialize timed out after {waited:.0f} s; the {envelope} s budget was not bounded"
    if attempts[-1].get("code") is not None:
        return "FAIL", "no attach completed before the scenario deadline"
    return "PASS", None


def failure_code(error):
    """Return the typed refusal code of an RPC or indexed-tool failure, or None."""
    if isinstance(error, scale.RPCError):
        return error.failure
    text = str(error)
    if text.startswith("indexed query failed: "):
        return text.removeprefix("indexed query failed: ")
    if any(marker in text for marker in GENERATION_RACES):
        return "not_ready"
    return None


def steady_memory(recorded):
    """Median owned memory over the warm rounds, or None when the series is clipped or empty."""
    kind = recorded.get("memoryKind")
    warm = [row for row in recorded["operations"] if row["round"] > 0 and row["status"] == "returned"]
    if not kind or not warm or recorded.get("resourceSampleLimitReached"):
        return None
    start = min(row["startMs"] for row in warm)
    end = max(row["startMs"] + row["elapsedMs"] for row in warm)
    samples = [sample[kind] for sample in recorded["ownedProcessSamples"]
               if start <= sample["startMs"] <= end and sample.get(kind) is not None]
    return statistics.median(samples) if samples else None


def coverage(expected, answers, refusal_codes, refusals, context):
    """Count accepted, refused, failed and fallback probes as the campaign reducer does."""
    wanted = {name: {"outcome": "ACCEPT"} for name in expected}
    wanted.update({name: {"outcome": "REFUSE", "errorCode": code} for name, code in refusal_codes.items()})
    try:
        observed = cell.observed_probes({"check": "navigation", "context": context, "answers": answers,
                                         "refusals": {name: refusals[name] for name in refusal_codes if name in refusals}},
                                        {"answers": expected})
        return verdicts.probe_counts(wanted, observed)
    except (KeyError, TypeError, ValueError):
        return None


def lane_verdict(row, expected, refusal_codes, key, main_modules, definition_files):
    """Judge one lane's answers, refusals and scope against its independent oracle."""
    answers = row.get("answers")
    if not isinstance(answers, dict):
        return "FAIL", "the lane recorded no answers"
    if answers != expected:
        different = sorted(name for name in set(expected) | set(answers) if answers.get(name) != expected.get(name))
        return "FAIL", f"answers differ from the independent oracle: {', '.join(different)}"
    empty = sorted(name for name, operations in answers.items() if not operations or not all(operations.values()))
    if empty:
        return "FAIL", f"known-positive probes returned no locations: {', '.join(empty)}"
    outside = set(span_roots(answers)) - ALLOWED_ROOTS[key]
    if outside:
        return "FAIL", f"answers name roots outside the permitted set: {', '.join(sorted(outside))}"
    try:
        navigation.verify_definition_files(definition_files, answers)
    except ValueError as error:
        return "FAIL", str(error)
    reported = ((row.get("context") or {}).get("scope") or {}).get("mainModules")
    if type(reported) is not int or reported != main_modules:
        return "FAIL", f"the lane reports {reported} main modules, not {main_modules}"
    for name, code in refusal_codes.items():
        observed = (row.get("refusals") or {}).get(name) or {}
        if (observed.get("outcome"), observed.get("errorCode"), observed.get("fallback")) != ("REFUSED", code, False):
            return "FAIL", f"{name} was not refused with the preregistered {code}: {observed}"
    return "PASS", None


def vendor_verdict(row, control, expected):
    """Judge the vendor manifest corruption, its explicit refusals and the repaired state."""
    code = control["indexedError"]
    if row.get("resident") is None or row.get("newClient") is None or row.get("reconnected") is None:
        return "BLOCKED", "the vendor scenario did not record every phase"
    for name in ("resident", "newClient"):
        observed = row[name]
        if observed.get("outcome") == "ACCEPTED":
            return "FAIL", f"the {name} query answered from the previous graph while the vendor manifest was invalid"
        if observed.get("outcome") != "REFUSED" or observed.get("errorCode") != code:
            return "FAIL", f"the {name} query was not refused with {code}: {observed}"
    if control["diagnosticText"] not in (row.get("diagnostic") or {}).get("message", ""):
        return "BLOCKED", "the Go SDK and private gopls did not confirm the frozen vendor failure"
    if not row.get("restored"):
        return "FAIL", "the disposable checkout differs from its baseline after the repair"
    if not row.get("moduleCacheUnchanged"):
        return "FAIL", "the module cache changed during the vendor scenario"
    after = row.get("residentAfterRepair") or {}
    if after.get("kind") == "ok" and not after.get("matches"):
        return "FAIL", "the attached client answered with a different graph after the repair"
    if row["reconnected"].get("answers") != expected:
        return "FAIL", "a reconnected client differs from the oracle after the repair"
    return "PASS", None


def section_status(sections, needs):
    """Return the worst status of the needed sections with every reason, or None when all passed."""
    rows = {name: sections.get(name) or {} for name in needs}
    failed = [f"{name}: {row.get('reason')}" for name, row in rows.items() if row.get("status") == "FAIL"]
    if failed:
        return "FAIL", "; ".join(failed)
    blocked = [f"{name}: {row.get('reason') or 'no evidence recorded'}" for name, row in rows.items()
               if row.get("status") != "PASS"]
    return ("BLOCKED", "; ".join(blocked)) if blocked else None


def judge_scope(sections, plan):
    full, narrowed = sections["full"]["mainModules"], sections["narrowed"]
    if full.get("reported") != plan["mainModules"]["full"] or len(full.get("sdk") or ()) != plan["mainModules"]["full"]:
        return "FAIL", f"the full lane reports {full.get('reported')} main modules"
    if narrowed.get("label") != "narrowed" or narrowed["mainModules"].get("reported") != 1:
        return "FAIL", "the narrowed lane is not labeled as one selected module"
    return "PASS", None


def judge_cross_module(sections, plan):
    evidence, generated = sections["full"].get("crossModule") or {}, sections["full"].get("generated") or []
    if not evidence.get("definitions") or not evidence.get("references") or not set(plan["generated"]) <= set(generated):
        return "BLOCKED", "the oracle answers do not exercise cross-module and generated-code navigation"
    if sections["edits"].get("verified") is not True:
        return "FAIL", "the edits did not keep the probes equal to their oracles"
    return "PASS", None


def judge_vendor(sections, plan):
    refusal = (sections["full"].get("refusals") or {}).get("vendor-klog-origin") or {}
    if (refusal.get("outcome"), refusal.get("errorCode"), refusal.get("fallback")) != ("REFUSED", "unsupported_index_query", False):
        return "FAIL", "the vendor-origin query was not refused explicitly"
    if "modcache" in span_roots(sections["full"]["answers"]):
        return "FAIL", "the vendored lane answered from the module cache"
    return "PASS", None


def judge_paths(sections, plan):
    for key in ("full", "testExcluded", "hybridTestExcluded", "narrowed"):
        outside = set(span_roots(sections[key]["answers"])) - ALLOWED_ROOTS[key]
        if outside:
            return "FAIL", f"{key} answers name roots outside the permitted set: {sorted(outside)}"
    contexts = [(sections[key].get("context") or {}).get("identity", {}).get("contextId") for key in ("full", "testExcluded")]
    if None in contexts or contexts[0] == contexts[1]:
        return "FAIL", "the test-inclusive and test-excluded lanes shared one context"
    return "PASS", None


def judge_metrics(sections, plan):
    metrics = sections["full"].get("metrics") or {}
    names = ("firstCorrectAnswerMs", "warmDefinitionP50Ms", "warmDefinitionP95Ms", "warmReferencesP50Ms",
             "warmReferencesP95Ms", "sampledCPUSeconds", "peakSampledMemoryBytes", "steadyMemoryBytes")
    missing = [name for name in names if not verdicts.metric(metrics.get(name))]
    for key in ("full", "testExcluded", "hybridTestExcluded", "narrowed"):
        if not isinstance(sections[key].get("coverage"), dict):
            missing.append(key + ".coverage")
    proof = sections["edits"]
    for lifetime in ("baseline", "restart"):
        warm = (proof.get(lifetime) or {}).get("warmMetrics") or {}
        missing += [f"edits.{lifetime}.{name}" for name in ("wireP50Ms", "wireP95Ms", "steadyMemoryBytes")
                    if not verdicts.metric(warm.get(name))]
    if missing:
        return "BLOCKED", "metrics not recorded: " + ", ".join(missing)
    budget = proof.get("recoveryVerdict") or {"status": "BLOCKED", "reason": "missing frozen recovery budget"}
    if budget.get("status") != "PASS":
        return budget.get("status", "BLOCKED"), budget.get("reason") or "the recovery budget has no verdict"
    return "PASS", None


def judge_agreement(sections, plan):
    """Every lane verdict compared its answers and refusals with its oracle; the vendor and edit sections
    compared the failure state and every edited state. Only the edit proof needs a recheck here."""
    if sections["edits"].get("verified") is not True:
        return "FAIL", "the edits did not keep the probes equal to their oracles"
    return "PASS", None


def judge_initialization(sections, plan):
    attempts = {key: (sections.get(key) or {}).get("initialization", {}).get("attempts")
                for key in ("full", "testExcluded", "narrowed")}
    if not attempts["full"]:
        return "BLOCKED", "the full lane recorded no attach"
    for key, rows in attempts.items():
        if rows is not None:
            status, reason = initialization_verdict(rows)
            if status != "PASS":
                return status, f"{key}: {reason}"
    return "PASS", None


JUDGES = {"mainModuleScope": judge_scope, "crossModuleProbes": judge_cross_module, "initialization": judge_initialization,
          "vendorRefusals": judge_vendor, "oracleAgreement": judge_agreement, "pathContainment": judge_paths,
          "lifecycleMetrics": judge_metrics}


def reduce_result(result, plan):
    """Judge every acceptance criterion from recorded evidence; nothing recorded is never PASS."""
    sections = result.get("sections") or {}
    checks = {}
    for name, needs in CRITERIA.items():
        # Attach evidence stands on its own even when a later probe of the lane failed.
        status = None if name == "initialization" else section_status(sections, needs)
        checks[name] = status or JUDGES[name](sections, plan)
    checkout = (result.get("checkouts") or {}).get("repository") or {}
    if not checkout.get("beforeSHA256") or checkout.get("beforeSHA256") != checkout.get("afterSHA256"):
        checks["preparedCheckout"] = ("FAIL" if checkout.get("afterSHA256") else "BLOCKED",
                                      "the prepared checkout was not proven unchanged")
    statuses = {status for status, _ in checks.values()}
    status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
    reasons = {name: reason for name, (state, reason) in checks.items() if state != "PASS"}
    return {"status": status, "reason": "; ".join(f"{name}: {reason}" for name, reason in reasons.items()) or None,
            "criteria": {name: {"status": state, "reason": reason} for name, (state, reason) in checks.items()}}


def native_inputs_problem(go, root, env, tags, timeout):
    """Return why native or hybrid clients cannot attach offline, or None.

    goplsd's native attach lists every package of each main module, so a
    profile prepared only for the indexed selection may lack those inputs
    (docs/development.md, --native-preflight).
    """
    root = Path(root).resolve(strict=True)
    listing = ["list", "-e", "-json=ImportPath,Error,DepsErrors,Incomplete", "-tags=" + ",".join(tags), "./..."]
    try:
        modules = [Path(row["Dir"]).resolve(strict=True)
                   for row in oracle_test_scope.go_json(go, ["list", "-m", "-json"], root, env, timeout, "main modules")
                   if row.get("Main")]
        for module in modules:
            for row in oracle_test_scope.go_json(go, listing, module, env, timeout, "native package inputs"):
                if row.get("Error") or row.get("DepsErrors") or row.get("Incomplete"):
                    where = module.relative_to(root).as_posix() if module.is_relative_to(root) else module.name
                    return f"native and hybrid clients need whole-module offline inputs, missing in {where}; {NATIVE_REMEDY}"
    except oracle_test_scope.TestScopeBlocked as error:
        return f"{error}; {NATIVE_REMEDY}"
    return None


def git_environment():
    return dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


@contextmanager
def worktrees(repository, revision, work, names, env):
    """Add detached worktrees outside the prepared checkout and always remove them again."""
    work.mkdir()
    added = []
    try:
        for name in names:
            root = work / name
            scale.git(repository, "worktree", "add", "--quiet", "--detach", str(root), revision, env=env)
            added.append(root.resolve(strict=True))
        yield added
    finally:
        for root in reversed(added):
            try:
                scale.git(repository, "worktree", "remove", "--force", str(root), env=env)
            except (OSError, subprocess.SubprocessError):
                pass
        try:
            scale.git(repository, "worktree", "prune", env=env)
        except (OSError, subprocess.SubprocessError):
            pass


@contextmanager
def product_phase():
    """Treat an error while the candidate is serving as a candidate failure, as campaign-replay does."""
    try:
        yield
    except (restart.Blocked, navigation.CandidateFailure):
        raise
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        raise navigation.CandidateFailure(str(error)) from error


def bind_lane(args, key, scope_path, oracle_path, prepared, plan):
    """Bind one prepared profile to its oracle as campaign-replay does."""
    spec, record = profiles.load(scope_path), profiles.load(oracle_path)
    _, queries = restart.verify_inputs(args, record, prepared, scope_path)
    if spec.get("profileID") != plan["profiles"][key]:
        raise Blocked(f"the {key} scope is not the prepared {plan['profiles'][key]} profile")
    if record.get("analysisTarget") != spec["target"] or record.get("indexTests") is not spec["indexTests"]:
        raise Blocked(f"the {key} oracle reports a different source profile")
    if sorted(query["id"] for query in queries) != sorted(plan["positives"][key]):
        raise Blocked(f"the {key} oracle does not cover exactly the profile's positive queries")
    try:
        navigation.verify_definition_files(spec.get("definitionFiles", {}), record["answers"])
    except ValueError as error:
        raise Blocked(f"the {key} oracle: {error}") from error
    names = sorted(set(spec.get("indexedRefusals", {})) | set(spec.get("hybridRefusals", {})))
    refusals = oracle.read_campaign_queries(prepared, names)[1] if names else []
    return SimpleNamespace(key=key, spec=spec, record=record, queries=queries, refusals=refusals,
                           scopeSHA256=scale.digest(scope_path), oracleSHA256=scale.digest(oracle_path))


def lane_tree(args, lane, section, work):
    """Select the lane's profile over section's roots with the offline environment of its oracle."""
    work.mkdir(parents=True)
    (work / "environment").mkdir()
    env, fixed = oracle.campaign_environment(args.go, lane.spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(section, env, work / "build")
    root = roots["checkout"]
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(args.go, root, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                       lane.spec["tags"], args.timeout, tests=lane.spec["indexTests"])
    files = scope.selected_sources(packages, lane.spec["indexTests"])
    inventory = {"packages": len(packages), "selectedGoFiles": len(files)}
    if inventory != {"packages": lane.record.get("packages"), "selectedGoFiles": lane.record.get("selectedGoFiles")}:
        raise Blocked(f"the {lane.key} selection over {root.name} differs from its oracle's inventory: {inventory}")
    prefix = root.relative_to(roots.get("repository", root))
    queries, refusals = deepcopy(lane.queries), deepcopy(lane.refusals)
    for query in [*queries, *refusals]:
        query["file"] = Path(query["file"]).relative_to(prefix).as_posix()
    return SimpleNamespace(root=root, repository=roots.get("repository", root), env=env, scope=scope, files=files,
                           queries=queries, refusals=refusals, inventory=inventory, patterns=patterns)


def settings(spec, env):
    goos, goarch = spec["target"].split("/")
    return {"goos": goos, "goarch": goarch, "cgo": str(int(spec["cgo"])), "gowork": env["GOWORK"],
            "indexTests": spec["indexTests"], "tags": spec["tags"], "buildFlags": ["-mod=" + spec["moduleMode"]],
            "env": dict(spec.get("compilerEnvironment", {}), GOMODCACHE=spec["moduleCache"])}


@contextmanager
def daemon(args, directory, env, trace, name):
    """Run one owned daemon lifetime with its log under --log-dir when given."""
    log = (args.log_dir / f"{name}.log").open("w+b") if args.log_dir else tempfile.TemporaryFile()
    with log, scale_request_path.serve(SimpleNamespace(**vars(args), artifact_store=None), directory, env, log) as service, \
            trace.own(service.pid, "broker"):
        yield service


def register(args, directory, env, root, filters, profile_map):
    config = directory / "project.json"
    scale.dump(config, {"root": str(root), "discovery": "git", "directoryFilters": filters, "profiles": profile_map})
    return scale_request_path.control(args, directory, env, "project", "add", "--config", config)


@contextmanager
def client(args, directory, root, env, frontend, profile, sampler=None):
    command = [args.broker, "mcp", "--root", root, "--runtime-dir", directory, "--" + frontend, "--profile", profile]
    with scale.process(command, env, root, f"kubernetes-{frontend}-{profile}", sampler) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=False)
        peer.initialize(root)
        yield peer


def first_attach(args, stack, directory, tree, env, profile, trace, attempts):
    """Attach indexed clients until one initializes, retrying only the documented timeout.

    Every attempt is appended to attempts. Returns the open peer, kept in
    stack, or None when no attach completed before the deadline.
    """
    deadline = time.monotonic() + args.timeout
    while True:
        attempt = ExitStack()
        started = time.monotonic()
        try:
            peer = attempt.enter_context(client(args, directory, tree.root, env, "indexed", profile, trace.tree))
        except scale.RPCError as error:
            attempt.close()
            attempts.append({"code": error.failure, "elapsedSeconds": time.monotonic() - started})
            if error.failure != "timeout" or time.monotonic() >= deadline:
                return None
            continue
        except BaseException as error:
            attempt.close()
            attempts.append({"code": f"client error: {error}", "elapsedSeconds": time.monotonic() - started})
            raise
        attempts.append({"code": None, "elapsedSeconds": time.monotonic() - started})
        stack.enter_context(attempt)
        return peer


def lane_answers(peer, lane, tree, frontend, trace, repeats=0):
    """Check the catalog, answer the positives with optional warm rounds, and ask the preregistered refusals."""
    listed = trace.call("tools/list", peer.call, "tools/list", {})
    navigation.verify_mcp_catalog(listed, lane.spec, frontend)
    codes = lane.spec.get(frontend + "Refusals", {})
    positives = [query for query in tree.queries if query["id"] not in codes]

    def answer():
        return navigation.mcp_answers(peer, lane.spec, frontend, tree.scope, tree.files, tree.root, positives, trace)

    answers, context = answer()
    navigation.repeat_navigation(repeats, trace, (answers, context), answer)
    asked = [query for query in tree.refusals if query["id"] in codes]
    refusals = navigation.navigation_refusals(peer, tree.scope, tree.files, tree.root, asked, lane.spec, frontend,
                                              trace) if asked else {}
    return answers, context, refusals, codes


def lane_row(key, lane, tree, frontend, plan):
    return {"status": RUNNING, "profile": lane.spec["profileID"], "frontend": frontend, "inventory": tree.inventory,
            "scopeSHA256": lane.scopeSHA256, "oracleSHA256": lane.oracleSHA256, "root": tree.root.name,
            "mainModules": {"expected": plan["mainModules"][key]}}


def finish_lane(row, key, lane, recorded, answers, context, refusals, codes, plan, repeats=0):
    expected = {name: value for name, value in lane.record["answers"].items() if name not in codes}
    row.update(answers=answers, context=context, refusals=refusals, runtime=recorded,
               coverage=coverage(expected, answers, codes, refusals, context))
    row["mainModules"]["reported"] = (context.get("scope") or {}).get("mainModules")
    metrics = (runtime.navigation_metrics(recorded, answers, repeats) if repeats else runtime.metrics(recorded, answers))
    row["metrics"] = dict(metrics, steadyMemoryBytes=steady_memory(recorded) if repeats else None)
    status, reason = lane_verdict(row, expected, codes, key, plan["mainModules"][key], lane.spec.get("definitionFiles", {}))
    row.update(status=status, reason=reason)
    return row


def settle(probe, deadline):
    """Repeat a refusal probe while it reports a transient state."""
    attempts = []
    while True:
        row = probe()
        attempts.append(row.get("errorCode"))
        if row.get("errorCode") not in TRANSIENT or time.monotonic() >= deadline:
            return dict(row, attempts=attempts)
        time.sleep(.2)


def attach_refusal(args, directory, tree, env, query):
    try:
        with client(args, directory, tree.root, env, "indexed", "default") as peer:
            return dict(controls.refuse_resident_definition(peer, tree.root, query), stage="query")
    except scale.RPCError as error:
        return {"outcome": "REFUSED", "errorCode": error.failure, "stage": "attach"}


def resident_answers(peer, lane, tree, trace, deadline):
    """Ask an attached client after a repair; wait only while it reports a transient state."""
    while True:
        try:
            answers, _ = navigation.mcp_answers(peer, lane.spec, "indexed", tree.scope, tree.files, tree.root,
                                                tree.queries, trace)
            return {"kind": "ok", "matches": answers == lane.record["answers"]}
        except (scale.RPCError, ValueError) as error:
            code = failure_code(error)
            if code not in TRANSIENT or time.monotonic() >= deadline:
                return {"kind": "error", "code": code}
        time.sleep(.2)


def reconnect(args, directory, tree, env, lane, since, deadline):
    """Attach new clients until one answers; return the answers and the time from since."""
    retries = []
    with runtime.Trace() as trace:
        while True:
            try:
                with client(args, directory, tree.root, env, "indexed", "default", trace.tree) as peer:
                    answers, context = navigation.mcp_answers(peer, lane.spec, "indexed", tree.scope, tree.files,
                                                              tree.root, tree.queries, trace)
                break
            except (scale.RPCError, ValueError) as error:
                code = failure_code(error)
                if code not in (*TRANSIENT, restart.LOAD_FAILURE) or time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(f"a new client did not recover after the repair: {code or error}")
                retries.append(code)
            time.sleep(.2)
        elapsed = (time.monotonic() - since) * 1000
    return {"answers": answers, "context": context, "elapsedMs": elapsed, "retries": retries, "runtime": trace.record()}


def vendor_scenario(args, work, directory, env, resident, lane, tree, control):
    """Corrupt the frozen vendor stanza in the product worktree, require explicit refusals, then repair."""
    query = next(query for query in tree.queries if query["id"] == control["query"])
    cache = Path(lane.spec["moduleCache"])
    cached = restart.cache_manifest(cache)
    baseline = guard.snapshot_checkout(tree.root)
    path, original, modified = controls.vendor_replacement(tree.root, lane.spec, control["replace"])
    row = {"status": RUNNING, "query": query["id"], "file": control["replace"]["file"],
           "originalSHA256": control["replace"]["originalSHA256"], "invalidSHA256": control["replace"]["invalidSHA256"],
           "resident": None, "newClient": None, "reconnected": None}
    try:
        path.write_bytes(modified)
        changed = guard.compare_checkouts(baseline, guard.snapshot_checkout(tree.root), [row["file"]])
        if [item["path"] for item in changed["changes"]] != [row["file"]]:
            raise Blocked("the vendor mutation changed files outside the manifest")
        probe = SimpleNamespace(go=args.go, backend=args.backend, timeout=args.timeout)
        try:
            with guard.read_only_checkout(tree.root):
                row["diagnostic"] = controls.vendor_diagnostic(probe, dict(tree.env, GOCACHE=str(work / "diagnostic")),
                                                               tree.root, tree.root / query["file"], lane.spec, control)
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            raise Blocked(f"the oracle could not confirm the frozen vendor failure: {error}") from error
        with product_phase():
            deadline = time.monotonic() + args.timeout
            row["resident"] = settle(lambda: controls.refuse_resident_definition(resident, tree.root, query), deadline)
            row["newClient"] = settle(lambda: attach_refusal(args, directory, tree, env, query), deadline)
    finally:
        path.write_bytes(original)
        repaired = time.monotonic()
    row["restored"] = guard.snapshot_checkout(tree.root)["sha256"] == baseline["sha256"]
    with product_phase():
        reconnected = reconnect(args, directory, tree, env, lane, repaired, repaired + args.timeout)
        with runtime.Trace() as trace:
            row["residentAfterRepair"] = resident_answers(resident, lane, tree, trace, time.monotonic() + args.timeout)
    row["reconnected"] = {key: reconnected[key] for key in ("answers", "elapsedMs", "retries", "runtime")}
    row["moduleCacheUnchanged"] = restart.cache_manifest(cache) == cached
    status, reason = vendor_verdict(row, control, lane.record["answers"])
    row.update(status=status, reason=reason)
    return row


def isolated(sections, name, function):
    """Run one section of a lifetime; record its failure and let the lifetime continue."""
    try:
        function()
        return
    except navigation.CandidateFailure as error:
        status, reason = "FAIL", str(error)
    except (restart.Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError,
            subprocess.SubprocessError) as error:
        status, reason = "BLOCKED", str(error)
    row = sections.setdefault(name, {"status": RUNNING})
    if row.get("status") == RUNNING:
        row.update(status=status, reason=reason)


def attached_lane(args, directory, service, key, lane, tree, env, profile, plan, sections, repeats=0, keep=None):
    """Attach one indexed lane with the initialization retry and judge it; keep holds the client open when given."""
    row = sections[key] = lane_row(key, lane, tree, "indexed", plan)
    stack = keep if keep is not None else ExitStack()
    with ExitStack() as owned:
        if keep is None:
            owned.enter_context(stack)
        row["initialization"] = {"attempts": [], "envelopeSeconds": ENVELOPE}
        attempts = row["initialization"]["attempts"]
        with runtime.Trace() as trace, trace.own(service.pid, "broker"), product_phase():
            peer = first_attach(args, stack, directory, tree, env, profile, trace, attempts)
            if peer is None:
                raise navigation.CandidateFailure(f"no {key} attach completed: {[item['code'] for item in attempts]}")
            found = lane_answers(peer, lane, tree, "indexed", trace, repeats)
    finish_lane(row, key, lane, trace.record(), *found, plan, repeats)
    return peer


def root_lifetime(args, work, plan, lanes, trees, result):
    """Serve the full workspace lanes on the product worktree, then corrupt and repair its vendor tree."""
    sections = result["sections"]
    full, tree = lanes["full"], trees["full"]
    excluded = lanes["testExcluded"] if "testExcluded" in trees else None
    env = dict(tree.env, GOCACHE=str(work / "service-build"))
    profile_map = {"default": settings(full.spec, tree.env)}
    if excluded:
        if excluded.spec.get("directoryFilters", []) != full.spec.get("directoryFilters", []):
            raise Blocked("the full lanes need the same directory filters to share one registration")
        profile_map["without-tests"] = settings(excluded.spec, trees["testExcluded"].env)
    baseline = guard.snapshot_checkout(tree.root)["sha256"]
    state = SimpleNamespace(peer=None)
    with ExitStack() as stack:
        directory = stack.enter_context(restart.owned_runtime())
        owner = stack.enter_context(runtime.Trace())
        with product_phase():
            service = stack.enter_context(daemon(args, directory, env, owner, "root-daemon"))
            register(args, directory, env, tree.root, full.spec.get("directoryFilters", []), profile_map)

        def full_lane():
            sdk = profiles.main_modules(args.go, tree.root, tree.root, tree.env, plan["modules"], args.timeout)
            state.peer = attached_lane(args, directory, service, "full", full, tree, env, "default", plan, sections,
                                       args.warm_repeats, keep=stack)
            row = sections["full"]
            row["mainModules"]["sdk"] = sdk
            row["crossModule"] = cross_module_evidence(tree.queries, row["answers"], plan["modules"])
            row["generated"] = generated_definitions(row["answers"])

        result["stage"] = "full lane"
        isolated(sections, "full", full_lane)
        if excluded:
            other = trees["testExcluded"]
            result["stage"] = "test-excluded lane"
            isolated(sections, "testExcluded", lambda: attached_lane(
                args, directory, service, "testExcluded", excluded, other, env, "without-tests", plan, sections))

            def hybrid_lane():
                row = sections["hybridTestExcluded"] = lane_row("hybridTestExcluded", excluded, other, "hybrid", plan)
                problem = native_inputs_problem(args.go, other.root, dict(other.env, GOCACHE=str(work / "native-check")),
                                                excluded.spec["tags"], args.timeout)
                if problem:
                    raise Blocked(problem)
                with runtime.Trace() as trace, trace.own(service.pid, "broker"), product_phase():
                    with client(args, directory, other.root, env, "hybrid", "without-tests", trace.tree) as hybrid:
                        found = lane_answers(hybrid, excluded, other, "hybrid", trace)
                finish_lane(row, "hybridTestExcluded", excluded, trace.record(), *found, plan)

            result["stage"] = "hybrid test-excluded lane"
            isolated(sections, "hybridTestExcluded", hybrid_lane)

        if guard.snapshot_checkout(tree.root)["sha256"] != baseline:
            raise navigation.CandidateFailure("navigation changed the product worktree")
        result["stage"] = "vendor manifest"
        if state.peer is None:
            sections["vendor"] = {"status": "BLOCKED", "reason": "the full lane left no attached client"}
        else:
            sections["vendor"] = {"status": RUNNING}
            isolated(sections, "vendor", lambda: sections.update(vendor=vendor_scenario(
                args, work, directory, env, state.peer, full, tree, plan["controls"]["vendor"])))
    result["lifetimes"]["root"] = {"runtime": owner.record()}


def narrowed_lifetime(args, work, plan, lane, tree, result):
    """Attach the explicitly selected staging module as its own context over the prepared checkout."""
    sections = result["sections"]
    sdk = profiles.main_modules(args.go, tree.root, tree.repository, tree.env, [plan["narrowedRoot"]], args.timeout)
    env = dict(tree.env, GOCACHE=str(work / "service-build"))
    with ExitStack() as stack:
        directory = stack.enter_context(restart.owned_runtime())
        owner = stack.enter_context(runtime.Trace())
        with product_phase():
            service = stack.enter_context(daemon(args, directory, env, owner, "narrowed-daemon"))
            register(args, directory, env, tree.root, lane.spec.get("directoryFilters", []),
                     {"default": settings(lane.spec, tree.env)})
        attached_lane(args, directory, service, "narrowed", lane, tree, env, "default", plan, sections)
    sections["narrowed"].update(label="narrowed", selectedModule=plan["narrowedRoot"])
    sections["narrowed"]["mainModules"]["sdk"] = sdk
    result["lifetimes"]["narrowed"] = {"runtime": owner.record()}


def edit_identity(args, lane, source, proof, repository, preparation):
    """The recovery identity campaign-control records for the live edits control."""
    identity = {"control": EDIT_CONTROL, "sourceRevision": source["revision"], "target": lane.spec["target"],
                "backend": navigation.native_tools(args.go, args.backend, args.manifest), "editPatches": proof["editPatches"],
                "controlsManifestSHA256": proof["controlsManifestSHA256"]}
    identity.update(checkoutSHA256=proof["oracle"]["baseline"]["checkoutSHA256"],
                    profileManifestSHA256=lane.spec["profileManifestSHA256"],
                    queryCatalogSHA256=source["queryCatalogSHA256"], sourceManifestSHA256=source["sourceManifestSHA256"],
                    mainModules=preparation["mainModules"], inventory=preparation["inventory"],
                    warmRepeats=args.warm_repeats, system=runtime.observed_system(args.go, repository, reference=True))
    return identity


def recovery_budget(args, lane, source, proof, repository, started):
    """Check the frozen live-edits recovery plan, or return why it does not apply."""
    if args.recovery_plan is None:
        return None, {"status": "BLOCKED", "reason": "missing frozen recovery budget"}
    try:
        preparation = profiles.load(args.scope.parent / "preparation.json")
        identity = edit_identity(args, lane, source, proof, repository, preparation)
        limit = profiles.load(args.recovery_plan).get("maxReferenceLoad1Before")
        proof["referenceLoadBefore"] = runtime.reference_start(limit, args.timeout, "recovery candidate")
        return controls.verify_recovery_plan(args.recovery_plan, args.baseline, identity, scale.digest(args.broker),
                                             started, proof["referenceLoadBefore"]), None
    except (OSError, KeyError, TypeError, ValueError) as error:
        return None, {"status": "BLOCKED", "reason": f"the recovery plan does not apply: {error}"}


def edits_stage(args, work, plan, lane, oracle_tree, product_tree, prepared, source, result):
    """Run the live edits control's oracle and replay on the two disposable worktrees."""
    control = plan["controls"]["edit"]
    proof = result["sections"]["edits"] = {
        "status": RUNNING, "control": EDIT_CONTROL, "warmRepeats": args.warm_repeats,
        "queryCatalogSHA256": source["queryCatalogSHA256"], "controlsManifestSHA256": scale.digest(controls.CONTROLS),
        "editPatches": {phase: control["editPhases"][phase]["sha256"] for phase in edits.PHASES}, "phases": {}}
    patches = {phase: oracle.fixture_asset(control["editPhases"][phase], "saved edit") for phase in edits.PHASES}
    _, positives = oracle.read_campaign_queries(prepared, plan["positives"]["full"])
    baseline, renamed = edits.queries_for(control, positives)
    native = SimpleNamespace(backend=args.backend, timeout=args.timeout, warm_repeats=args.warm_repeats)
    result["stage"] = "edit oracle"
    proof["oracle"] = edits.capture_oracle(native, (oracle_tree.root, oracle_tree.env, oracle_tree.scope, oracle_tree.files),
                                           work / "edit-oracle", lane.spec, control, baseline, renamed, patches,
                                           calibrate=False)
    original = proof["oracle"]["baseline"]
    if ({name: original["answers"].get(name) for name in lane.record["answers"]} != lane.record["answers"]
            or original["checkoutSHA256"] != lane.record["checkouts"]["source"]["afterSHA256"]):
        raise Blocked("the edit worktree's oracle differs from the supplied full-workspace oracle")
    budget, verdict = recovery_budget(args, lane, source, proof, prepared / "repository", result["startedAt"])
    store = work / "edit-store"
    store.mkdir(mode=0o700)
    candidate = SimpleNamespace(go=args.go, backend=args.backend, manifest=args.manifest, broker=args.broker,
                                artifact_store=store, frontend="indexed", timeout=args.timeout,
                                warm_repeats=args.warm_repeats, extended=False, mode="wall")
    result["stage"] = "edit replay"
    with product_phase():
        edits.replay(candidate, (product_tree.root, product_tree.env, product_tree.scope, product_tree.files),
                     lane.spec, control, baseline, renamed, patches, proof)
    proof["verified"] = edits.verify_passing_edits(proof, control)
    worst = max(proof["phases"][phase]["restored"]["elapsedAfterRestoreMs"] for phase in edits.PHASES)
    proof["firstCorrectAfterRestoreMs"] = worst
    if budget is not None:
        verdict = dict(budget, status="PASS")
        if worst > budget["maxFirstCorrectAfterRestoreMs"]:
            verdict.update(status="FAIL", reason="saved-edit recovery exceeded the frozen budget")
    proof.update(recoveryVerdict=verdict, status="PASS" if proof["verified"] else "FAIL",
                 reason=None if proof["verified"] else "the saved edits and restart did not prove the frozen scenario")


def stage(result, names, function, *arguments):
    """Run one stage; its first unfinished section takes the failure and the later ones are BLOCKED."""
    sections = result["sections"]
    try:
        function(*arguments)
        return
    except (navigation.CandidateFailure, guard.EvidenceError) as error:
        status, reason = "FAIL", str(error)
    except (restart.Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError,
            subprocess.SubprocessError) as error:
        status, reason = "BLOCKED", str(error)
    reached = False
    for name in names:
        row = sections.get(name)
        if row is not None and row.get("status") != RUNNING:
            continue
        if not reached:
            sections[name] = dict(row or {}, status=status, reason=f"{result['stage']}: {reason}")
            reached = True
        else:
            sections[name] = {"status": "BLOCKED", "reason": f"not run: {result['stage']} ended with {status}: {reason}"}


def run(args, work, plan, result):
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    source = profiles.load(prepared / "source.json")
    if source.get("corpus") != CORPUS:
        raise Blocked("the prepared source is not the pinned Kubernetes corpus")
    sections = result["sections"]
    supplied = {"full": (args.scope, args.oracle), "testExcluded": (args.test_excluded_scope, args.test_excluded_oracle),
                "narrowed": (args.narrowed_scope, args.narrowed_oracle)}
    lanes = {}
    for key, (scope, record) in supplied.items():
        if scope is None:
            sections[key] = {"status": "BLOCKED", "reason": f"no {LANES[key]} profile was supplied; "
                                                            "prepare it with prepare-profile and campaign-oracle"}
            continue
        try:
            lanes[key] = bind_lane(args, key, scope, record, prepared, plan)
        except (restart.Blocked, OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as error:
            sections[key] = {"status": "BLOCKED", "reason": str(error)}
    git_env = git_environment()
    oracle.verify_prepared_checkout(repository, source, git_env)
    result.update(sourceRevision=source["revision"],
                  inputs={key: {"profile": lane.spec["profileID"], "scopeSHA256": lane.scopeSHA256,
                                "oracleSHA256": lane.oracleSHA256} for key, lane in lanes.items()})
    with guard.read_only_checkout(repository) as observed:
        result["checkouts"] = {"repository": observed}
        for key in list(lanes):
            if lanes[key].record["checkouts"]["source"]["afterSHA256"] != observed["beforeSHA256"]:
                sections[key] = {"status": "BLOCKED", "reason": "source bytes do not match the independent oracle"}
                del lanes[key]
        if "testExcluded" not in lanes:
            sections["hybridTestExcluded"] = {"status": "BLOCKED", "reason": "the test-excluded profile is not bound"}
        if "narrowed" in lanes:
            lane = lanes["narrowed"]
            result["stage"] = "narrowed lane"
            stage(result, ["narrowed"], lambda: narrowed_lifetime(
                args, work / "narrowed", plan, lane, lane_tree(args, lane, lane.spec["original"], work / "narrowed"), result))
        if "full" not in lanes:
            for name in ("vendor", "edits"):
                sections[name] = {"status": "BLOCKED", "reason": "the full workspace profile is not bound"}
            return
        result["stage"] = "worktrees"
        with worktrees(repository, source["revision"], work / "trees", ["oracle", "product"], git_env) as roots:
            if any(guard.snapshot_checkout(root)["sha256"] != observed["beforeSHA256"] for root in roots):
                raise Blocked("a disposable worktree differs from the prepared checkout")
            oracle_root, product_root = roots
            full, trees = lanes["full"], {}

            def select(lane, root, name):
                trees[name] = lane_tree(args, lane, rebase(lane.spec["original"], repository, root), work / name)

            result["stage"] = "selection"
            stage(result, ["full", "vendor", "edits"],
                  lambda: (select(full, product_root, "full"), select(full, oracle_root, "oracle")))
            if "testExcluded" in lanes:
                stage(result, ["testExcluded", "hybridTestExcluded"],
                      lambda: select(lanes["testExcluded"], product_root, "testExcluded"))
            if "full" not in trees or "oracle" not in trees:
                return
            stage(result, ["full", "testExcluded", "hybridTestExcluded", "vendor"],
                  root_lifetime, args, work, plan, lanes, trees, result)
            result["stage"] = "edits"
            stage(result, ["edits"], edits_stage, args, work, plan, full, trees["oracle"], trees["full"], prepared,
                  source, result)
            after = guard.snapshot_checkout(product_root)["sha256"]
            result["checkouts"]["product"] = {"beforeSHA256": observed["beforeSHA256"], "afterSHA256": after}
            if after != observed["beforeSHA256"]:
                raise navigation.CandidateFailure("the product worktree differs from its baseline after the scenarios")


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--prepared", type=Path, required=True, help="prepare-source output with repository/ and source.json")
    parser.add_argument("--scope", type=Path, required=True, help="prepared staging-vendor scope.json")
    parser.add_argument("--oracle", type=Path, required=True, help="campaign-oracle result for --scope")
    for name in ("test-excluded", "narrowed"):
        parser.add_argument(f"--{name}-scope", type=Path)
        parser.add_argument(f"--{name}-oracle", type=Path)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--log-dir", type=Path, help="existing directory for the daemon logs")
    parser.add_argument("--warm-repeats", type=int, default=20, help="warm rounds for the full lane and the edits, 0 to 20")
    parser.add_argument("--recovery-plan", type=Path, help="frozen live-edits recovery plan from campaign-control")
    parser.add_argument("--baseline", type=Path, help="campaign-control --calibrate result named by the plan")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout < ENVELOPE + 60:
        parser.error(f"--timeout must be at least {ENVELOPE + 60} seconds to observe the initialization budget")
    if not 0 <= args.warm_repeats <= 20:
        parser.error("--warm-repeats must be between zero and twenty")
    for name in ("test_excluded", "narrowed"):
        if (getattr(args, name + "_scope") is None) != (getattr(args, name + "_oracle") is None):
            parser.error(f"--{name.replace('_', '-')}-scope and -oracle go together")
    if (args.recovery_plan is None) != (args.baseline is None):
        parser.error("--recovery-plan and --baseline go together")
    if args.log_dir is not None and not args.log_dir.is_dir():
        parser.error("--log-dir must be an existing directory")
    return args


def main(argv):
    args = parse_args(argv)
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.manifest = args.manifest.resolve(strict=True)
    args.frontend, args.extended, args.mode = "indexed", False, "wall"
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "sections": {}, "lifetimes": {}}
    plan = error = None
    try:
        plan = load_plan()
        with tempfile.TemporaryDirectory(prefix="si-k8s-") as directory:
            run(args, Path(directory).resolve(), plan, result)
        result.update(corpus=CORPUS, candidateSHA256=scale.digest(args.broker),
                      system=runtime.observed_system(args.go, args.prepared.resolve() / "repository"))
    except (navigation.CandidateFailure, guard.EvidenceError) as caught:
        error = {"status": "FAIL", "reason": str(caught)}
    except (restart.Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError,
            subprocess.SubprocessError) as caught:
        error = {"status": "BLOCKED", "reason": str(caught)}
    verdict = reduce_result(result, plan) if plan else {"status": "BLOCKED", "reason": None, "criteria": {}}
    if error:
        result["error"] = error
        if error["status"] == "FAIL" or verdict["status"] == "PASS":
            verdict["status"] = error["status"]
        verdict["reason"] = "; ".join(filter(None, (error["reason"], verdict["reason"])))
    result.update(verdict)
    result["stage"] = "complete" if result["status"] == "PASS" else result["stage"]
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
