"""Qualify Prometheus build-tag-selected label implementations (#246).

Prometheus defines labels.Labels and its helpers three times, in files that
build tags select: the default stringlabels, slicelabels and dedupelabels.
The driver binds the pinned five-module workspace to one prepared campaign
profile per implementation, plus the default profile without tests, each with
its independent private gopls oracle. Every supplied profile must pass an
offline native preflight of every workspace module before any agent starts;
a missing or incomplete profile is BLOCKED with the preparation command that
supplies it. The profiles then share one module cache, so registered profiles
differ only in their tags and test scope. One daemon serves all of them at
once on the read-only prepared checkout and on disposable worktrees: clean
attach and warm rounds, at least 100 alternating batches, the test-scope
refusal, a type error in one tag-selected file, a one-profile tag change, a
profile with conflicting tags and its repair, and a cache-preserving restart.
Each cell keeps its raw evidence, and each acceptance criterion of the issue
is reduced from named cells. Anything that goes wrong before the product
phase is BLOCKED; after it, a wrong answer or an unexplained error is FAIL. A
criterion without evidence is BLOCKED, never PASS.

With --calibrate the driver never starts goplsd. It measures the budgeted
metrics with each implementation profile's independent private gopls on the
same prepared inputs, writes the raw samples, and freezes the performance
budget for the candidate digest by the rule of acceptance_tailscale.py.
"""

import argparse
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import hashlib
import json
import math
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_overlays as overlays
import acceptance_profiles as profiles
import acceptance_restart as restart
import acceptance_runtime as runtime
import acceptance_tailscale as tailscale
import acceptance_verdict
import oracle_test_scope
import scale
import scale_indexed_mcp
import shared_index_oracle as oracle


CORPUS = "prometheus"
REVISION = "24980420784ae1e9a04e1b0ba8269181ae726984"
TARGET = "linux/amd64"
# Each implementation profile and the value of labels.ImplementationName that it selects.
IMPLEMENTATIONS = {"string-labels": "stringlabels", "slice-labels": "slicelabels", "dedupe-labels": "dedupelabels"}
WITHOUT_TESTS = "string-labels-without-tests"
PROFILES = (*IMPLEMENTATIONS, WITHOUT_TESTS)
TAGS = {"string-labels": [], "slice-labels": ["slicelabels"], "dedupe-labels": ["dedupelabels"], WITHOUT_TESTS: []}
WORKSPACE_MODULES = (".", "compliance", "documentation/examples/remote_storage", "internal/tools",
                     "web/ui/mantine-ui/src/promql/tools")
TYPE_QUERY, IMPLEMENTATION_QUERY = "tsdb-labels-type", "prometheus-label-implementation"
PARSER_QUERY, TEST_QUERY = "promql-generated-parser", "engine-test-constructor"
DISTINGUISHING = (TYPE_QUERY, IMPLEMENTATION_QUERY)
PARSER_FILE = "promql/parser/generated_parser.y.go"
TEST_REFUSAL = "unsupported_index_query"
REPOSITORY = tailscale.REPOSITORY
# (worktree, profile). The slice worktree also carries the default profile, so its type error has an unaffected
# profile inside the same checkout.
WORKTREE_CONTEXTS = (("string", "string-labels"), ("slice", "slice-labels"), ("dedupe", "dedupe-labels"),
                     ("slice", "string-labels"))
EDITED_WORKTREE, EDITED_PROFILE, BYSTANDER = "slice", "slice-labels", "string-labels"
SHARED_FILE = "model/labels/labels_common.go"
# The undefined name goes after the import block: a declaration before it is a syntax error, not a type error.
IMPORTS_END = b'\t"github.com/cespare/xxhash/v2"\n)\n'
UNDEFINED = "goplsdPrometheusUndefined"
# Both alternative tags select two implementations of the same package, which redeclare every label symbol.
CONFLICTING, CONFLICTING_TAGS, REDECLARED = "conflicting-labels", ["slicelabels", "dedupelabels"], "redeclared"
# The tag change gives this registered name the settings of the other profile.
CHANGED_PROFILE, CHANGED_TO = "slice-labels", "dedupe-labels"
LOAD_FAILURE, TRANSIENT, ATTACH_RETRY = tailscale.LOAD_FAILURE, tailscale.TRANSIENT, tailscale.ATTACH_RETRY
ALTERNATING_BATCHES = 100
NAVIGATION_METRICS = tailscale.NAVIGATION_METRICS
RECOVERY_CASES = ("intentionalFailure",)
BUDGET_METRICS = (*NAVIGATION_METRICS, "recoveryMs")
# The budget covers the implementation profiles. The test-free profile is a correctness lane: its oracle was
# measured on a test-free mirror, which private gopls on the checkout cannot reproduce for timing.
BUDGETED_PROFILES = tuple(IMPLEMENTATIONS)
# The shared reducer reports a p95 only from this many warm samples of one operation.
WARM_P95_SAMPLES = 20
CELLS = ("profiles", "sdk", "implementations", "parser", "tests", "concurrent", "worktrees", "intentionalFailure",
         "profileChange", "conflictingTags", "restart", "checkouts", "performance")
# Each acceptance criterion of #246 and the cells whose evidence decides it.
CRITERIA = {
    "typeInvalidPhases": ("intentionalFailure", "conflictingTags", "performance"),
    "selectedDeclaration": ("implementations", "concurrent", "worktrees", "profileChange", "restart"),
    "effectiveTags": ("implementations", "concurrent", "profileChange", "conflictingTags"),
    "invalidTagsNotCached": ("conflictingTags",),
    "distinguishingProbes": ("implementations", "parser", "tests"),
    "oracleAgreement": ("concurrent", "parser", "tests", "worktrees", "intentionalFailure", "profileChange",
                        "conflictingTags", "restart"),
    "checkoutPaths": ("concurrent", "worktrees", "checkouts"),
    "measuredLifecycle": ("concurrent", "intentionalFailure", "restart", "performance"),
    "perCellEvidence": CELLS,
}
COMMIT_ENV = tailscale.COMMIT_ENV

Blocked = tailscale.Blocked
combine, isolation_problem, refusal_verdict = tailscale.combine, tailscale.isolation_problem, tailscale.refusal_verdict
retired_verdict, edit_point, insert_line = tailscale.retired_verdict, tailscale.edit_point, tailscale.insert_line
cell_status, failure_code, attach_code = tailscale.cell_status, tailscale.failure_code, tailscale.attach_code
product_phase, evidence_failure = tailscale.product_phase, tailscale.evidence_failure
unexpected_status, safe_digest, git, git_environment = (tailscale.unexpected_status, tailscale.safe_digest,
                                                       tailscale.git, tailscale.git_environment)


def remedy(name):
    return (f"prepare it with `shared_index_oracle.py prepare-profile --prepared PREPARED --profile {name} "
            "--native-preflight --go GO --directory NEW_DIRECTORY`, capture its oracle with `shared_index_oracle.py "
            "campaign-oracle` over the recorded query IDs, and pass both with --scope and --oracle")


def label_file(implementation):
    return f"model/labels/labels_{implementation}.go"


def expected_recipe(name):
    """The tags, test scope, definition files and refusals the story pins for one profile."""
    implementation = IMPLEMENTATIONS.get(name, "stringlabels")
    labels = ["checkout", label_file(implementation)]
    tests = name != WITHOUT_TESTS
    return {"target": TARGET, "tags": TAGS[name], "indexTests": tests, "implementation": implementation,
            "definitionFiles": {TYPE_QUERY: labels, IMPLEMENTATION_QUERY: labels,
                                PARSER_QUERY: ["checkout", PARSER_FILE]},
            "refusals": {} if tests else {TEST_QUERY: TEST_REFUSAL}}


def check_catalog():
    """Require the pinned profile and query catalogs to hold the probes this story names."""
    catalog = {query["id"]: query for query in profiles.corpus_queries(CORPUS)}
    if any(name not in catalog or "definition" not in catalog[name]["operations"]
           for name in (*DISTINGUISHING, PARSER_QUERY, TEST_QUERY)):
        raise ValueError("the Prometheus query catalog lacks a distinguishing definition probe")
    if catalog[TEST_QUERY]["scope"] != "test":
        raise ValueError(f"{TEST_QUERY} is not a test-scope probe")
    recipes = {}
    for name in PROFILES:
        recipe, modules, selected = profiles.load_recipe({"corpus": CORPUS}, name)
        wanted = expected_recipe(name)
        ids = {query["id"] for query in selected}
        refusals = wanted["refusals"]
        if (recipe["target"] != wanted["target"] or recipe["tags"] != wanted["tags"]
                or modules != list(WORKSPACE_MODULES) or recipe["workspace"] != "committed" or recipe["cgo"]
                or recipe["selection"] != "main-modules" or recipe["moduleMode"] != "readonly"
                or recipe["indexTests"] is not wanted["indexTests"] or recipe.get("directoryFilters")
                or recipe.get("indexedAdmission")
                or {key: recipe.get("definitionFiles", {}).get(key) for key in wanted["definitionFiles"]}
                != wanted["definitionFiles"]
                or recipe.get("indexedRefusals", {}) != refusals or recipe.get("hybridRefusals", {}) != refusals
                or not {*DISTINGUISHING, PARSER_QUERY} <= ids or (TEST_QUERY in ids) is not wanted["indexTests"]):
            raise ValueError(f"the pinned {name} profile differs from the label-implementation story")
        recipes[name] = recipe
    return recipes


def definition_file(answers, query):
    """Return the one [root, path] that a query's definitions name, or None."""
    return tailscale.definition_file(answers, query)


def declared_value(root, answers, implementation):
    """Report whether the ImplementationName definition line names implementation as a string constant."""
    spans = (answers.get(IMPLEMENTATION_QUERY) or {}).get("definition") or ()
    if len(spans) != 1 or spans[0][0] != "checkout":
        return False
    _, path, line, *_ = spans[0]
    try:
        text = (Path(root) / path).read_text(encoding="utf-8").splitlines()
    except (OSError, UnicodeError):
        return False
    return 0 <= line < len(text) and f'"{implementation}"' in text[line]


def implementations_verdict(observed, recipes):
    """Judge the label type and ImplementationName definitions of every implementation profile.

    observed maps a profile to its oracle and product answers and whether the
    product's ImplementationName definition line holds the profile's value.
    The files must differ between the three profiles, so an empty or shared
    answer cannot pass.
    """
    for name, row in sorted(observed.items()):
        for query in DISTINGUISHING:
            wanted = recipes[name]["definitionFiles"][query]
            if definition_file(row["oracle"], query) != wanted:
                return "BLOCKED", f"the {name} oracle does not resolve {query} to {wanted[1]}"
            if (row["product"] or {}).get(query) != row["oracle"].get(query):
                return "FAIL", (f"{name} resolved {query} to {definition_file(row['product'] or {}, query)}, "
                                f"not {wanted[1]}")
        if row.get("declaredValue") is not True:
            return "FAIL", f"{name}'s ImplementationName definition does not declare {expected_recipe(name)['implementation']!r}"
    missing = [name for name in IMPLEMENTATIONS if name not in observed]
    if missing:
        return "BLOCKED", "no product evidence for " + ", ".join(missing)
    files = {tuple(definition_file(row["product"], IMPLEMENTATION_QUERY) or ()) for row in observed.values()}
    if len(files) != len(IMPLEMENTATIONS):
        return "FAIL", "the implementation profiles do not resolve three distinct implementation files"
    return "PASS", None


def parser_verdict(observed):
    """The generated PromQL parser resolves into its generated file, with the oracle's references, in every profile."""
    for name, row in sorted(observed.items()):
        if definition_file(row["oracle"], PARSER_QUERY) != ["checkout", PARSER_FILE]:
            return "BLOCKED", f"the {name} oracle does not resolve {PARSER_QUERY} into {PARSER_FILE}"
        if not (row["oracle"].get(PARSER_QUERY) or {}).get("references"):
            return "BLOCKED", f"the {name} oracle has no references for {PARSER_QUERY}"
        if (row["product"] or {}).get(PARSER_QUERY) != row["oracle"].get(PARSER_QUERY):
            return "FAIL", f"{name} navigated the generated parser differently from its oracle"
    missing = [name for name in PROFILES if name not in observed]
    if missing:
        return "BLOCKED", "no product evidence for " + ", ".join(missing)
    return "PASS", None


def tests_verdict(included, excluded, refusals):
    """Judge test inclusion: the test probe answers with tests and is refused without them.

    included and excluded hold the default profile's and the test-free
    profile's oracle and product answers. The two oracles must differ on a
    shared probe, so the test setting is observable apart from the refusal.
    """
    if not included or not excluded:
        return "BLOCKED", "no product evidence for the default and test-free profiles"
    wanted = included["oracle"].get(TEST_QUERY)
    if not wanted or not wanted.get("definition"):
        return "BLOCKED", f"the default oracle has no answer for {TEST_QUERY}"
    if (included["product"] or {}).get(TEST_QUERY) != wanted:
        return "FAIL", f"the default profile answered {TEST_QUERY} differently from its oracle"
    if TEST_QUERY in excluded["oracle"]:
        return "BLOCKED", f"the test-free oracle answers {TEST_QUERY}"
    shared = sorted(query for query in excluded["oracle"] if query in included["oracle"]
                    and excluded["oracle"][query] != included["oracle"][query])
    if not shared:
        return "BLOCKED", "the test-free and default oracles agree on every shared probe"
    if excluded["product"] != excluded["oracle"]:
        return "FAIL", "the test-free profile answered differently from its oracle"
    for frontend in ("indexed", "hybrid"):
        status, reason = refusal_verdict((refusals or {}).get(frontend), TEST_REFUSAL)
        if status != "PASS":
            return status, f"the test-free {frontend} probe of {TEST_QUERY}: {reason}"
    return "PASS", None


def diagnostics_verdict(observed, oracle_states):
    """The edited slicelabels build reports the type error; the default build and the other checkout do not."""
    wanted = {"edited": True, "bystander": False, "otherCheckout": False, "restored": False}
    if (oracle_states or {}).get("edited", {}).get("marker") is not True:
        return "BLOCKED", "private gopls did not report the frozen slicelabels type error"
    for key, marker in wanted.items():
        row = observed.get(key)
        if not isinstance(row, dict) or type(row.get("marker")) is not bool:
            return "BLOCKED", f"no native diagnostics were recorded for {key}"
        if row["marker"] is not marker:
            return "FAIL", f"native diagnostics for {key} {'lack' if marker else 'report'} the slicelabels type error"
    return "PASS", None


def conflicting_verdict(row, oracle_states):
    """Judge the conflicting-tags lane: refused while invalid, native errors shown, repaired to the valid answers."""
    if (oracle_states or {}).get("conflicting", {}).get("marker") is not True:
        return "BLOCKED", "private gopls did not report the redeclarations of the conflicting tags"
    if (oracle_states or {}).get("valid", {}).get("marker") is not False:
        return "BLOCKED", "private gopls reports redeclarations for the valid slicelabels tags"
    for frontend in ("indexed", "hybrid"):
        status, reason = refusal_verdict((row.get("refusals") or {}).get(frontend), LOAD_FAILURE)
        if status != "PASS":
            return status, f"the conflicting {frontend} probe: {reason}"
    diagnostics = row.get("diagnostics")
    if not isinstance(diagnostics, dict) or type(diagnostics.get("marker")) is not bool:
        return "BLOCKED", "no native diagnostics were recorded for the conflicting tags"
    if diagnostics["marker"] is not True:
        return "FAIL", "native diagnostics for the conflicting tags lack the redeclarations"
    for key in ("valid", "repaired", "retained"):
        if (row.get(key) or {}).get("status") != "PASS":
            return "FAIL", f"no correct {key} answers around the conflicting tags"
    return "PASS", None


def worst_metrics(navigation_rows, recovery):
    """Keep measured breaches visible even when another required row is incomplete."""
    measured, missing = {}, []

    def include(name, row, keys):
        for key in keys:
            value = row.get(key) if isinstance(row, dict) else None
            if not acceptance_verdict.metric(value):
                missing.append(f"{name}.{key}")
            else:
                measured[key] = max(measured.get(key, value), value)

    for name in BUDGETED_PROFILES:
        row = navigation_rows.get(name)
        include(name, row.get("metrics") if isinstance(row, dict) else None, NAVIGATION_METRICS)
    for name in RECOVERY_CASES:
        include(name, recovery.get(name), ("recoveryMs",))
    return measured, missing


def performance_verdict(measured, budget, candidate, started, missing_rows=()):
    """Judge measured metrics against a budget frozen for this candidate before timing began."""
    if budget is None:
        return "BLOCKED", ("no frozen Prometheus performance budget; freeze one from an oracle-only calibration "
                           "before candidate timing and pass it with --budget")
    maxima = budget.get("max") if isinstance(budget, dict) else None
    try:
        frozen = acceptance_verdict.parse_timestamp(budget["frozenAt"])
    except (KeyError, TypeError, ValueError):
        return "BLOCKED", "the budget lacks a time-zone-qualified frozenAt"
    if (budget.get("format") != 1 or budget.get("candidateSHA256") != candidate or not isinstance(maxima, dict)
            or maxima.keys() != set(BUDGET_METRICS)
            or not all(acceptance_verdict.metric(value) for value in maxima.values())):
        return "BLOCKED", "the budget does not name this candidate with finite limits for known metrics"
    if frozen >= started:
        return "BLOCKED", "the budget was frozen after candidate timing began"
    missing = sorted(key for key in maxima if not acceptance_verdict.metric(measured.get(key)))
    exceeded = sorted(key for key, limit in maxima.items() if key not in missing and measured[key] > limit)
    if exceeded:
        return "FAIL", "performance limit exceeded: " + ", ".join(exceeded)
    if missing_rows:
        return "BLOCKED", "no measurement for " + ", ".join(missing_rows)
    if missing:
        return "BLOCKED", "no measurement for " + ", ".join(missing)
    return "PASS", None


def reduce_cells(cells):
    """Reduce each criterion from its named cells; a missing or unproved cell blocks it."""
    criteria = {}
    for name, needed in CRITERIA.items():
        statuses = {cell: cell_status(cells.get(cell)) for cell in needed}
        failed = [cell for cell, status in statuses.items() if status == "FAIL"]
        blocked = [cell for cell, status in statuses.items() if status == "BLOCKED"]
        criteria[name] = {"status": "FAIL" if failed else "BLOCKED" if blocked else "PASS", "cells": list(needed),
                          "failed": failed, "blocked": blocked}
    statuses = {row["status"] for row in criteria.values()}
    return "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS", criteria


def safe_entry_digest(path):
    """Digest Prometheus's own entry of a shared manifest, so another corpus's edits keep this record valid."""
    try:
        return scale.manifest_entry_digest(path, CORPUS)
    except (OSError, ValueError):
        return None


def module_patterns():
    return profiles.package_patterns(Path(module) for module in WORKSPACE_MODULES)


def workspace_env(env, root):
    """The environment of one checkout: its own committed go.work, never the prepared checkout's."""
    return dict(env, GOWORK=str(Path(root) / "go.work"))


def tagged_env(env, tags):
    """Build flags for the gopls command line, which reads no client settings."""
    flags = [flag for flag in env.get("GOFLAGS", "").split() if not flag.startswith("-tags=")]
    return dict(env, GOFLAGS=" ".join([*flags, "-tags=" + ",".join(tags)]))


def native_preflight(go, root, env, tags, timeout, *, scratch, tests=True):
    """Check offline that goplsd's attach preflight can load every workspace module with these tags.

    It runs what the product runs: the module graph listing when a module or
    the workspace declares a local replacement or tests are excluded, then
    `go list -e -json ./...` in each workspace module. A failure names the
    command.
    """
    offline = dict(workspace_env(env, root), **oracle_test_scope.OFFLINE, GOVCS="*:off")
    directory = Path(tempfile.mkdtemp(prefix="preflight-", dir=scratch))
    try:
        modules = profiles.prepare_module_metadata(go, directory, root, root, list(WORKSPACE_MODULES), offline,
                                                   offline, timeout, test_excluded=not tests)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        return {"status": "BLOCKED", "reason": f"offline `go list -m -json all` failed: {error}"}
    command = ["list", "-e", "-json=ImportPath,Error,DepsErrors,Incomplete", "-tags=" + ",".join(tags), "./..."]
    counts, broken = {}, []
    for module in WORKSPACE_MODULES:
        try:
            rows = list(oracle_test_scope.go_json(go, command, Path(root) / module, offline, timeout,
                                                  "offline native package inputs"))
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            return {"status": "BLOCKED", "reason": f"offline `go list -e -json ./...` failed in {module}: {error}"}
        broken += sorted(row.get("ImportPath") or "?" for row in rows if not row.get("ImportPath") or row.get("Error")
                         or row.get("DepsErrors") or row.get("Incomplete"))
        counts[module] = len(rows)
    if broken or not any(counts.values()):
        return {"status": "BLOCKED", "reason": "incomplete native package metadata: " + ", ".join(broken[:5] or ["none"])}
    return {"status": "PASS", "packagesByModule": counts,
            "moduleGraph": "not listed: no local replacement" if modules is None else modules}


def native_check(args, root, env, relative, marker):
    """Run private gopls check on one file and record whether its output holds marker."""
    checked = subprocess.run([str(args.backend), "check", "-severity=error", relative], cwd=root, env=env,
                             capture_output=True, text=True, timeout=args.timeout, check=False)
    output = checked.stdout + checked.stderr
    if checked.returncode != 0:
        # It exits with 0 when it reports diagnostics too, so any other status says nothing about them.
        raise Blocked(f"gopls check ended with status {checked.returncode} for {relative}")
    return {"file": relative, "exitCode": checked.returncode, "marker": marker in output,
            "outputSHA256": hashlib.sha256(output.encode()).hexdigest(), "excerpt": output[:600]}


def base_commit(repository, revision, env, timeout):
    """Commit the prepared checkout's exact bytes, including the go.work.sum fixture, for the worktrees.

    A copy of the index takes the staged, untracked and ignored files:
    Prometheus ignores /go.work.sum, and the worktrees must hold every file
    that the checkout snapshot covers. Only objects are written, so the
    prepared checkout and its index stay as the oracle saw them.
    """
    if git(repository, "rev-parse", "HEAD", env=env, timeout=timeout) != revision:
        raise Blocked("the prepared checkout is not at the pinned revision")
    with tempfile.TemporaryDirectory(prefix="prom-index-") as scratch:
        index = Path(scratch) / "index"
        shutil.copyfile(Path(git(repository, "rev-parse", "--absolute-git-dir", env=env, timeout=timeout)) / "index",
                        index)
        git(repository, "add", "--all", "--force", env=env, timeout=timeout, index=index)
        tree = git(repository, "write-tree", env=env, timeout=timeout, index=index)
    if tree == git(repository, "rev-parse", "HEAD^{tree}", env=env, timeout=timeout):
        return revision
    return git(repository, "commit-tree", tree, "-p", revision, "-m", "prometheus acceptance base", env=env,
               timeout=timeout)


def settings(spec, go, cache):
    """The registered profile for one prepared scope: each checkout's own go.work, the verified SDK, one cache."""
    goos, goarch = spec["target"].split("/")
    return {"go": str(go), "goos": goos, "goarch": goarch, "cgo": "0", "gowork": "",
            "indexTests": spec["indexTests"], "tags": list(spec["tags"]), "buildFlags": ["-mod=" + spec["moduleMode"]],
            "env": {"GOMODCACHE": str(cache)}}


def navigation_profile(spec, tags=None):
    profile = {key: spec[key] for key in ("target", "indexTests", "cgo", "tags")}
    if tags is not None:
        profile["tags"] = list(tags)
    return profile


def bind_profile(args, prepared, repository, scope_path, oracle_path, work):
    """Bind one prepared scope to its oracle and check its offline native inputs before any agent starts."""
    spec = json.loads(scope_path.read_text(encoding="utf-8"))
    record = json.loads(oracle_path.read_text(encoding="utf-8"))
    name = spec.get("profileID")
    if name not in PROFILES:
        raise Blocked(f"the scope names profile {name!r}, which is not part of this story")
    wanted = expected_recipe(name)
    _, queries = restart.verify_inputs(args, record, prepared, scope_path)
    if (spec["target"] != wanted["target"] or spec["tags"] != wanted["tags"] or spec["cgo"] is not False
            or spec["moduleMode"] != "readonly" or spec["indexTests"] is not wanted["indexTests"]
            or spec.get("directoryFilters") or spec["original"]["workspace"] != str(repository / "go.work")
            or spec["original"].get("patterns") != module_patterns()
            or {identity: Path(path).resolve() for identity, path in spec["original"]["roots"].items()}
            != {"checkout": repository}
            or spec.get("indexedRefusals", {}) != wanted["refusals"]
            or spec.get("hybridRefusals", {}) != wanted["refusals"]):
        raise Blocked(f"the {name} scope is not the pinned profile over the prepared workspace")
    if record["analysisTarget"] != spec["target"] or record["indexTests"] is not spec["indexTests"]:
        raise Blocked(f"the {name} oracle reports a different source profile")
    if not {*DISTINGUISHING, PARSER_QUERY} <= set(record["answers"]):
        raise Blocked(f"the {name} oracle lacks a distinguishing probe")
    if (TEST_QUERY in record["answers"]) is not wanted["indexTests"]:
        raise Blocked(f"the {name} oracle does not match its test scope for {TEST_QUERY}")
    selection_problem(name, record["answers"], profiles.load_recipe({"corpus": CORPUS}, name)[2])
    navigation.verify_definition_files(wanted["definitionFiles"], record["answers"])
    refusals = oracle.read_campaign_queries(prepared, sorted(wanted["refusals"]))[1] if wanted["refusals"] else []
    work.mkdir()
    (work / "environment").mkdir()
    env, fixed = oracle.campaign_environment(args.go, spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(spec["original"], env, work / "build")
    version = scale.run(args.go, "env", "GOVERSION", env=env, timeout=args.timeout)
    preflight = native_preflight(args.go, repository, env, spec["tags"], args.timeout, scratch=work,
                                 tests=spec["indexTests"])
    if preflight["status"] != "PASS":
        raise Blocked(f"{name} lacks complete offline native inputs ({preflight['reason']}); {remedy(name)}")
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(args.go, repository, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                       spec["tags"], args.timeout, tests=spec["indexTests"])
    files = scope.selected_sources(packages, spec["indexTests"])
    inactive = [query["id"] for query in queries if scope.identify(repository / query["file"]) not in files]
    if inactive:
        raise Blocked(f"the {name} selection omits query sources: {', '.join(inactive)}")
    cache = Path(spec["moduleCache"]).resolve(strict=True)
    return SimpleNamespace(name=name, spec=spec, record=record, queries=queries, refusals=refusals,
                           expected=record["answers"], env=env, fixed=fixed, patterns=patterns, files=files,
                           version=version, cache=cache, ownCache=cache, aliases=dict(scope.selected_aliases),
                           preflight=preflight, packages=len(packages), scopePath=scope_path, oraclePath=oracle_path,
                           work=work, profile=navigation_profile(spec))


def selection_problem(name, answered, selected):
    """Require the oracle to answer exactly the profile's pinned query selection; refused queries are not in it."""
    wanted = {query["id"] for query in selected}
    missing, extra = sorted(wanted - set(answered)), sorted(set(answered) - wanted)
    if missing or extra:
        raise Blocked(f"the {name} oracle does not answer its pinned query selection: missing {missing}, extra {extra}")


def warm_samples_problem(bound, repeats, budgeted):
    """Name a budgeted profile whose warm rounds cannot give a p95 for a timed operation, before any timing."""
    for name in budgeted:
        if name not in bound:
            continue
        for operation in ("definition", "references"):
            count = repeats * sum(operation in query["operations"] for query in bound[name].queries)
            if count < WARM_P95_SAMPLES:
                return (f"--warm-repeats {repeats} gives {name} {count} warm {operation} samples; "
                        f"a p95 needs {WARM_P95_SAMPLES}")
    return None


def overwritten_inputs(args):
    """The destination options that name an input file of the run."""
    inputs = {Path(path).resolve() for path in [*args.scope, *args.oracle, args.manifest, args.broker, args.backend,
                                                Path(args.prepared) / "source.json"]}
    if args.budget:
        inputs.add(args.budget.resolve())
    return [name for name in ("output", "budget_output")
            if getattr(args, name) is not None and getattr(args, name).resolve() in inputs]


def share_module_cache(args, bound, repository, work):
    """Give every bound profile one module cache and check that each still loads offline and selects the same files.

    With one cache per prepared profile the profile keys would differ through
    GOMODCACHE alone, and a key that ignored the tags could never be caught.
    """
    shared = work / "module-cache"
    evidence = {"files": tailscale.union_module_cache(sorted({profile.ownCache for profile in bound.values()}),
                                                      shared),
                "profiles": {}}
    for name, profile in bound.items():
        env = dict(profile.env, GOMODCACHE=str(shared))
        fixed = dict(profile.fixed, modcache=shared)
        preflight = native_preflight(args.go, repository, env, profile.spec["tags"], args.timeout,
                                     scratch=profile.work, tests=profile.spec["indexTests"])
        if preflight["status"] != "PASS":
            raise Blocked(f"{name} cannot load from the shared module cache: {preflight['reason']}")
        scope = oracle_test_scope.Scope({"checkout": repository}, fixed)
        packages = oracle_test_scope.graph(args.go, repository, dict(env, GOCACHE=str(profile.work / "shared-build")),
                                           profile.patterns, profile.spec["tags"], args.timeout,
                                           tests=profile.spec["indexTests"])
        if scope.selected_sources(packages, profile.spec["indexTests"]) != profile.files:
            raise Blocked(f"{name} selects other files from the shared module cache")
        profile.env, profile.fixed, profile.cache = env, fixed, shared
        profile.aliases = dict(scope.selected_aliases)
        evidence["profiles"][name] = {"nativePreflight": preflight, "ownModuleCache": str(profile.ownCache)}
    return shared, evidence


def oracle_failure_states(args, root, edited, bystander):
    """Capture private gopls diagnostics for the intentional slicelabels type error in one worktree."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    relative = label_file(IMPLEMENTATIONS[edited.name])
    path = root / relative
    original, _ = insert_line(path, IMPORTS_END, f"var _ = {UNDEFINED}\n".encode())
    edited_env = tagged_env(workspace_env(edited.env, root), edited.spec["tags"])
    try:
        states = {"edited": native_check(args, root, edited_env, relative, UNDEFINED),
                  "bystander": native_check(args, root, tagged_env(workspace_env(bystander.env, root),
                                                                   bystander.spec["tags"]), SHARED_FILE, UNDEFINED)}
    finally:
        path.write_bytes(original)
    states["restored"] = native_check(args, root, edited_env, relative, UNDEFINED)
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the oracle edit did not restore the slice worktree")
    if not states["edited"]["marker"] or states["bystander"]["marker"] or states["restored"]["marker"]:
        raise Blocked("private gopls does not separate the slicelabels type error from the default build")
    return states


def oracle_conflict_states(args, root, profile):
    """Capture private gopls loading errors for the conflicting tags and their absence for the valid tags."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    relative = label_file(IMPLEMENTATIONS[profile.name])
    states = {"conflicting": native_check(args, root, tagged_env(workspace_env(profile.env, root), CONFLICTING_TAGS),
                                          relative, REDECLARED),
              "valid": native_check(args, root, tagged_env(workspace_env(profile.env, root), profile.spec["tags"]),
                                    relative, REDECLARED)}
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the conflicting-tags oracle changed the slice worktree")
    if not states["conflicting"]["marker"] or states["valid"]["marker"]:
        raise Blocked("private gopls does not separate the conflicting tags from the valid slicelabels tags")
    return states


class Story(tailscale.Story):
    """One daemon serving every bound profile on the prepared checkout and its worktrees."""

    def view(self, checkout, registered, profile=None, tags=None):
        view = super().view(checkout, registered, profile)
        if tags is not None:
            view.profile = dict(view.profile, tags=list(tags))
        return view

    @contextmanager
    def launched(self, view, frontend="indexed"):
        """One initialized `goplsd mcp` launcher; an exit before initialize ends is reported with its typed code."""
        command = [self.args.broker, "mcp", "--root", view.root, "--runtime-dir", self.directory, "--" + frontend,
                   "--profile", view.registered]
        attached = False
        try:
            with scale.process(command, self.env, view.root, f"prometheus-{frontend}-{view.registered}", None) as proc:
                peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), self.args.timeout, lsp=False)
                peer.initialize(view.root)
                attached = True
                yield peer
        except (EOFError, RuntimeError) as error:
            if attached:
                raise
            raise tailscale.LauncherExit(f"the {view.label} launcher exited before it attached: {error}") from error

    def hybrid_refusal(self, view, query):
        """Attach a hybrid client and ask one query; a refused attach is recorded with its typed code."""
        deadline, retries = time.monotonic() + self.args.timeout, []
        while True:
            try:
                with self.launched(view, "hybrid") as peer:
                    row = self.classify(peer, view, query, "goplsd_")
                break
            except (scale.RPCError, tailscale.LauncherExit) as error:
                code = attach_code(error)
                if code in ATTACH_RETRY and time.monotonic() < deadline:
                    retries.append(code)
                    time.sleep(.5)
                    continue
                row = {"outcome": "REFUSED", "errorCode": code, "fallback": False, "stage": "attach",
                       "message": str(error)[:300]}
                break
        return dict(row, attachRetries=retries, late=time.monotonic() >= deadline)

    def classify(self, peer, view, query, prefix):
        """Ask every operation of one query through one tool family and classify the replies."""
        offset, _ = oracle.query_point(view.root, query)
        rows = {}
        for operation in query["operations"]:
            arguments = {"uri": (view.root / query["file"]).as_uri(), "byteOffset": offset}
            if operation == "references":
                arguments["includeDeclaration"] = query["includeDeclaration"]
            try:
                response = peer.call("tools/call", {"name": prefix + operation, "arguments": arguments})
            except scale.RPCError as error:
                rows[operation] = {"outcome": "REFUSED", "errorCode": error.failure, "fallback": False}
                continue
            payload = response.get("structuredContent") or {}
            code = (response.get("_meta") or {}).get(scale_indexed_mcp.ERROR_META, {}).get("code")
            refused = response.get("isError") is True and not payload.get("locations")
            fallback = payload.get("engine") in (navigation.NATIVE_ENGINE, navigation.EMBEDDED_ENGINE)
            rows[operation] = {"outcome": "REFUSED" if refused else "ACCEPTED", "errorCode": code,
                               "fallback": fallback}
        outcome = next(iter(rows.values()))
        if any(row != outcome for row in rows.values()):
            outcome = {"outcome": "MIXED", "errorCode": None, "fallback": any(row["fallback"] for row in rows.values())}
        return dict(outcome, operations=rows)

    def diagnose(self, checkout, registered, relative, marker=UNDEFINED, frontend="hybrid"):
        """Ask a hybrid or native MCP client for native diagnostics of one file; record whether marker appears.

        A hybrid client binds an indexed lease, so it is refused at attach for
        a profile that never loaded. The native frontend has no index and
        reports the diagnostics of any profile its backend can open.
        """
        root = self.root(checkout)
        deadline, retries = time.monotonic() + self.args.timeout, []
        selection = ["--root", root, *(["--hybrid"] if frontend == "hybrid" else []), "--profile", registered]
        while True:
            agent = overlays.Agent(self.args, self.directory, self.env, root, selection)
            try:
                refused = agent.open()
            except BaseException:
                agent.close()
                raise
            if refused is None:
                break
            agent.close()
            if refused not in ATTACH_RETRY or time.monotonic() >= deadline:
                raise navigation.CandidateFailure(f"the {checkout}/{registered} {frontend} attach was refused: {refused}")
            retries.append(refused)
            time.sleep(.5)
        try:
            while True:
                (kind, code, result), closed = agent.tool("go_diagnostics", {"files": [str(root / relative)]})
                if kind == "ok":
                    tailscale.in_time(deadline, f"native diagnostics for {checkout}/{registered} arrived")
                    break
                if closed or code != "not_ready" or time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(
                        f"native diagnostics for {checkout}/{registered} ended with {kind} {code!r}")
                retries.append(code)
                time.sleep(.5)
        finally:
            agent.close()
        text = tailscale.diagnostic_text(result)
        if not text:
            raise navigation.CandidateFailure(f"native diagnostics for {checkout}/{registered} returned no text")
        return {"file": relative, "profile": registered, "checkout": checkout, "frontend": frontend,
                "marker": marker in text, "retries": retries, "textSHA256": hashlib.sha256(text.encode()).hexdigest(),
                "excerpt": text.replace(str(root), "<checkout>")[:600]}

    # Registration.

    def registration(self, changed=False, conflicting=None):
        """Every bound profile; changed gives one name another profile's tags, and conflicting adds a profile.

        conflicting is "invalid" for both alternative tags and "repaired" for
        the slicelabels settings under the same name.
        """
        go = self.args.go
        registered = {name: settings(profile.spec, go, profile.cache) for name, profile in self.bound.items()}
        if changed:
            other = self.bound[CHANGED_TO]
            registered[CHANGED_PROFILE] = settings(other.spec, go, other.cache)
        if conflicting:
            base = self.bound[EDITED_PROFILE]
            registered[CONFLICTING] = settings(base.spec, go, base.cache)
            if conflicting == "invalid":
                registered[CONFLICTING]["tags"] = list(CONFLICTING_TAGS)
        first = next(iter(self.bound))
        return {"root": str(self.repository), "discovery": "git", "directoryFilters": [], "defaultProfile": first,
                "profiles": registered}

    def update_project(self, name, **variant):
        config = self.work / name
        scale.dump(config, self.registration(**variant))
        update = self.control("project", "update", "--id", self.project["id"], "--revision",
                              str(self.project["revision"]), "--config", config)
        self.project = update["project"]
        return {key: update.get(key) for key in ("committed", "affectedLeases", "detachedLeases", "action",
                                                 "drainError")}

    def unchanged_worktree(self, root, baseline, what):
        """After the driver restored its edit, any other difference was written by the product."""
        if guard.snapshot_checkout(root)["sha256"] != baseline:
            raise navigation.CandidateFailure(f"{what} left the slice worktree changed")

    def alternate_batches(self, labels, batches=ALTERNATING_BATCHES):
        """Send each open client's complete query set in strict batches, rotating the profile order each round."""
        order = []
        rounds = math.ceil(batches / len(labels))
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            for number in range(rounds):
                shift = number % len(labels)
                for label in labels[shift:] + labels[:shift]:
                    view = self.views[label]
                    peer = self.clients[label].peer
                    if label not in self.batch_limits:
                        self.batch_limits[label] = tailscale.edits.batch_limit(peer, view.profile, trace)
                    answers, context = navigation.indexed_batches(peer, view.profile, view.scope, view.files, view.root,
                                                                  view.queries, trace, self.batch_limits[label])
                    if answers != view.expected:
                        raise navigation.CandidateFailure(
                            f"{label} answered another identity's result in round {number}")
                    # A generation may advance; the context and the profile key a view attached to may not.
                    attached = self.contexts[label]
                    if (context["profileKey"] != attached["profileKey"]
                            or context["identity"]["contextId"] != attached["contextId"]):
                        raise navigation.CandidateFailure(
                            f"{label} answered from another context or profile key in round {number}")
                    order.append({"round": number, "label": label, "generation": context["identity"]["generation"]})
        return {"rounds": rounds, "batches": order, "runtime": trace.record()}

    # Cells.

    def concurrent(self):
        """Attach every profile to the prepared checkout, time its first and warm answers, then alternate batches."""
        rows = {}
        for name, profile in self.bound.items():
            view = self.view(REPOSITORY, name)
            deadline = time.monotonic() + self.args.timeout
            with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
                client = trace.call("attach", self.open_client, view, deadline)
                self.keep(view, client)
                answers, context, retried = self.ready_read(view, trace, deadline)
                if answers != view.expected:
                    raise navigation.CandidateFailure(f"{view.label} differs from its independent oracle")
                navigation.repeat_navigation(self.args.warm_repeats, trace, (answers, context),
                                             lambda view=view, trace=trace: self.read(view, trace))
            recorded = trace.record()
            self.remember(view, context)
            rows[name] = {"answers": answers, "context": context, "runtime": recorded, "tags": profile.spec["tags"],
                          "indexTests": profile.spec["indexTests"], "attachRetries": client.retries,
                          "readRetries": retried,
                          "metrics": tailscale.metrics_row(recorded, answers, self.args.warm_repeats),
                          "declaredValue": declared_value(self.repository, answers,
                                                          expected_recipe(name)["implementation"]),
                          "probes": {"accepted": sum(len(operations) for operations in answers.values()),
                                     "refused": 0, "fallbacks": 0}}
            self.doctor[name] = self.doctor_row(name)
        alternation = self.alternate_batches([f"{REPOSITORY}/{name}" for name in self.bound])
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = self.missing(*PROFILES)
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"profiles": rows, "alternation": alternation, "contexts": dict(self.contexts),
                             "execution": "source analysis only"}}

    def test_scope(self):
        """The test-free profile refuses the test probe in both frontends, without a native fallback."""
        self.require(WITHOUT_TESTS)
        view = self.view(REPOSITORY, WITHOUT_TESTS)
        query = next(query for query in self.bound[WITHOUT_TESTS].refusals if query["id"] == TEST_QUERY)
        rows = {"indexed": self.settled(lambda: self.refusal(view, query)),
                "hybrid": self.settled(lambda: self.hybrid_refusal(view, query))}
        return {"status": "PASS", "reason": None, "evidence": {"refusals": rows}}

    def worktrees(self):
        """Attach each implementation to its own worktree, plus the default profile on the slice worktree."""
        rows = {}
        for checkout, name in WORKTREE_CONTEXTS:
            if name not in self.bound:
                continue
            view = self.view(checkout, name)
            # Locations outside this worktree fail normalization against its own scope.
            rows[view.label] = self.reconnect(view)
        alternation = self.alternate_batches(list(self.clients))
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = sorted({name for _, name in WORKTREE_CONTEXTS} - set(self.bound))
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"contexts": rows, "alternation": alternation, "isolation": dict(self.contexts)}}

    def intentional_failure(self):
        """A type error in the slicelabels file fails only the slicelabels build of that worktree."""
        self.require(EDITED_PROFILE, BYSTANDER)
        states = self.extras.get("failureOracle")
        if states is None:
            raise Blocked(self.extras.get("failureOracleReason") or "no oracle diagnostics for the type error")
        root = self.trees[EDITED_WORKTREE]
        relative = label_file(IMPLEMENTATIONS[EDITED_PROFILE])
        edited = self.view(EDITED_WORKTREE, EDITED_PROFILE)
        bystanders = [self.view(EDITED_WORKTREE, BYSTANDER), self.view(REPOSITORY, EDITED_PROFILE)]
        before = {view.label: self.await_answers(view, view.expected)["context"]["identity"] for view in bystanders}
        query = next(query for query in edited.queries if query["id"] == IMPLEMENTATION_QUERY)
        baseline = guard.snapshot_checkout(root)["sha256"]
        original, _ = insert_line(root / relative, IMPORTS_END, f"var _ = {UNDEFINED}\n".encode())
        try:
            refusals = {"resident": self.settled(lambda: self.refusal(edited, query)),
                        "new": self.settled(lambda: self.attach_refusal(edited, query)),
                        "hybrid": self.settled(lambda: self.hybrid_refusal(edited, query))}
            unaffected = {view.label: self.await_answers(view, view.expected, same_context=before[view.label])
                          for view in bystanders}
            diagnostics = {"edited": self.diagnose(EDITED_WORKTREE, EDITED_PROFILE, relative),
                           "bystander": self.diagnose(EDITED_WORKTREE, BYSTANDER, SHARED_FILE),
                           "otherCheckout": self.diagnose(REPOSITORY, EDITED_PROFILE, relative)}
            # The diagnostics started private gopls under the daemon, which go on working after they answered.
            # The oracle's recovery starts with idle processes, so this one does too.
            before_repair = self.quiet()
        finally:
            (root / relative).write_bytes(original)
            repaired_at = time.monotonic()
        # A new client times the repair first; the resident one is watched after it.
        repair = self.attach_answers(edited, since=repaired_at, tolerated=(*TRANSIENT, LOAD_FAILURE), keep=False)
        resident = self.existing(edited)
        status, reason = retired_verdict(resident)
        if status != "PASS":
            raise navigation.CandidateFailure(f"after the repair: {reason}")
        self.reconnect(edited)
        diagnostics["restored"] = self.diagnose(EDITED_WORKTREE, EDITED_PROFILE, relative)
        self.unchanged_worktree(root, baseline, "the intentional type error")
        for frontend, row in refusals.items():
            status, reason = refusal_verdict(row, LOAD_FAILURE)
            if status != "PASS":
                raise navigation.CandidateFailure(f"the {frontend} slicelabels client during the type error: {reason}")
        status, reason = diagnostics_verdict(diagnostics, states)
        return {"status": status, "reason": reason,
                "evidence": {"refusals": refusals, "bystanders": unaffected, "diagnostics": diagnostics,
                             "oracle": states, "resident": resident, "beforeRepair": before_repair, "repair": repair,
                             "recoveryMs": repair["elapsedMs"]}}

    def profile_change(self):
        """Give one registered name the dedupelabels tags, reconnect it, then change it back."""
        self.require(CHANGED_PROFILE, CHANGED_TO)
        other = self.bound[CHANGED_TO]
        open_views = [self.views[label] for label in self.clients]
        changed_views = [self.view(view.checkout, CHANGED_PROFILE, profile=other)
                         for view in open_views if view.registered == CHANGED_PROFILE]
        others = [self.view(REPOSITORY, name) for name in self.bound if name != CHANGED_PROFILE]
        original_key = self.contexts[f"{REPOSITORY}/{CHANGED_PROFILE}"]["profileKey"]
        changed = self.update_project("project-changed.json", changed=True)
        existing = {}
        for view in open_views:
            # Every open connection is watched; the one whose profile changed must retire, never answer.
            outcomes = self.existing(view)
            existing[view.label] = outcomes
            status, reason = retired_verdict(outcomes, allow_answer=view.registered != CHANGED_PROFILE)
            if status != "PASS":
                raise navigation.CandidateFailure(f"{view.label} after the tag change: {reason}")
        self.close_clients()
        for view in changed_views:
            self.contexts.pop(view.label, None)
        followed = {view.label: self.reconnect(view) for view in changed_views}
        changed_key = self.contexts[f"{REPOSITORY}/{CHANGED_PROFILE}"]["profileKey"]
        if changed_key == original_key:
            raise navigation.CandidateFailure("the changed profile kept the profile key of its previous tags")
        retained = {view.label: self.reconnect(view) for view in others}
        restored = self.update_project("project-restored.json")
        self.close_clients()
        reverted = {}
        for view in changed_views:
            original = self.view(view.checkout, CHANGED_PROFILE)
            reverted[original.label] = self.reconnect(original)
        return {"status": "PASS", "reason": None,
                "evidence": {"update": changed, "restore": restored, "existing": existing, "followed": followed,
                             "retained": retained, "reverted": reverted,
                             "profileKeys": {"original": original_key, "changed": changed_key}}}

    def conflicting_tags(self):
        """Register both alternative tags under a new name, require refusals and native errors, then repair it."""
        self.require(EDITED_PROFILE)
        states = self.extras.get("conflictOracle")
        if states is None:
            raise Blocked(self.extras.get("conflictOracleReason") or "no oracle loading errors for the conflicting tags")
        base = self.bound[EDITED_PROFILE]
        relative = label_file(IMPLEMENTATIONS[EDITED_PROFILE])
        valid = self.view(REPOSITORY, EDITED_PROFILE)
        query = next(query for query in valid.queries if query["id"] == IMPLEMENTATION_QUERY)
        invalid = self.view(REPOSITORY, CONFLICTING, profile=base, tags=CONFLICTING_TAGS)
        row = {"registration": {"invalid": self.update_project("project-conflicting.json", conflicting="invalid")}}
        row["refusals"] = {"indexed": self.settled(lambda: self.attach_refusal(invalid, query)),
                           "hybrid": self.settled(lambda: self.hybrid_refusal(invalid, query))}
        # The hybrid refusal above is the preregistered attach result for a profile that never loaded, so the
        # native errors come from the native frontend.
        row["diagnostics"] = self.diagnose(REPOSITORY, CONFLICTING, relative, marker=REDECLARED, frontend="native")
        # The failure must not reach the valid profile that shares every other setting.
        row["valid"] = self.reconnect(valid)
        row["registration"]["repaired"] = self.update_project("project-repaired.json", conflicting="repaired")
        repaired = self.view(REPOSITORY, CONFLICTING, profile=base)
        row["repaired"] = self.attach_answers(repaired, tolerated=(*TRANSIENT, LOAD_FAILURE), keep=False)
        # The repaired name has the valid profile's settings; whether it shares that key is recorded, not judged.
        self.contexts.pop(repaired.label, None)
        row["repairedProfileKey"] = row["repaired"]["context"]["profileKey"]
        row["validProfileKey"] = self.contexts[valid.label]["profileKey"]
        row["registration"]["removed"] = self.update_project("project-unconflicted.json")
        row["retained"] = self.reconnect(valid)
        status, reason = conflicting_verdict(row, states)
        return {"status": status, "reason": reason, "evidence": dict(row, oracle=states)}

    def restart(self, saved):
        """After a cache-preserving restart every profile restores its own answers, distinguishing probes included."""
        rows = {}
        views = [self.view(REPOSITORY, name) for name in self.bound]
        before = tailscale.store_counters(scale_indexed_mcp.service_state(self.args, self.directory, self.env))
        for view in views:
            observed = self.reconnect(view)
            observed["metrics"] = runtime.metrics(observed["runtime"], view.expected)
            after = tailscale.store_counters(scale_indexed_mcp.service_state(self.args, self.directory, self.env))
            observed["store"] = {key: after[key] - before[key] for key in tailscale.STORE_COUNTERS}
            if observed["store"]["storeErrors"] or observed["store"]["typeChecks"]:
                raise navigation.CandidateFailure(
                    f"after the restart {view.label} did not answer from restored artifacts: {observed['store']}")
            rows[view.label], before = observed, after
        store = before
        if store["storeHits"] <= 0:
            raise navigation.CandidateFailure(f"the cache-preserving restart did not restore clean artifacts: {store}")
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = self.missing(*PROFILES)
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"saved": saved, "store": store, "contexts": rows}}

    def run(self):
        with restart.owned_runtime() as directory:
            self.directory = directory
            self.result["serviceEnvironment"] = {key: self.env.get(key) for key in ("GOTOOLCHAIN", "GOPROXY", "GOSUMDB",
                                                                                      "GOFLAGS")}
            with self.service(1) as owner:
                self.phase("concurrent", self.register, record=False)
                self.phase("concurrent", self.concurrent)
                self.phase("tests", self.test_scope)
                self.phase("worktrees", self.worktrees)
                self.phase("intentionalFailure", self.intentional_failure)
                self.phase("profileChange", self.profile_change)
                self.phase("conflictingTags", self.conflicting_tags)
                self.close_clients()
                saved = self.phase("restart", lambda: tailscale.drained_store(
                    scale_indexed_mcp.wait_for_saves(self.args, directory, self.env)), record=False)
            self.result["lifetimes"] = {"first": owner.record()}
            if self.cells.get("restart", {}).get("status") == "BLOCKED":
                return
            with self.service(2) as owner:
                self.phase("restart", lambda: self.restart(saved))
            self.result["lifetimes"]["second"] = owner.record()


def in_story_order(bound):
    """Order bound profiles as PROFILES does, whatever the order of --scope.

    `concurrent` attaches them in this order, and each trace samples the
    daemon with every earlier context loaded. The test-free profile comes
    last, so the budgeted rows hold the same three implementations as the
    calibration's three private gopls processes.
    """
    return {name: bound[name] for name in PROFILES if name in bound}


def bind_profiles(args, prepared, repository, work, system):
    """Bind every supplied profile; report each pinned profile that is missing or incomplete with its remedy."""
    bound, blocked = {}, {}
    for index, (scope_path, oracle_path) in enumerate(zip(args.scope, args.oracle, strict=True)):
        try:
            profile = bind_profile(args, prepared, repository, scope_path.resolve(strict=True),
                                   oracle_path.resolve(strict=True), work / f"profile-{index}")
        except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as error:
            blocked[str(scope_path)] = {"reason": scale.error_text(error)}
            continue
        if profile.name in bound:
            raise ValueError(f"the profile {profile.name} was supplied twice")
        bound[profile.name] = profile
    for name in PROFILES:
        if name not in bound:
            blocked.setdefault(name, {"reason": "not supplied or not bound", "remedy": remedy(name)})
    bound = in_story_order(bound)
    rows = {name: {"analysisTarget": profile.spec["target"], "tags": profile.spec["tags"],
                   "indexTests": profile.spec["indexTests"],
                   "mode": "host-target analysis" if profile.spec["target"] == system["target"]
                   else "cross-target analysis", "execution": "none", "nativePreflight": profile.preflight,
                   "packages": profile.packages, "selectedGoFiles": len(profile.files), "goVersion": profile.version,
                   "scopeSHA256": scale.digest(profile.scopePath), "oracleSHA256": scale.digest(profile.oraclePath)}
            for name, profile in bound.items()}
    cell = {"status": "BLOCKED" if blocked else "PASS",
            "reason": "; ".join(f"{name}: {row['reason']}" for name, row in blocked.items()) or None,
            "evidence": {"host": system, "profiles": rows, "blocked": blocked}}
    return bound, cell


def module_caches(bound):
    """Every prepared module cache and the shared one the product uses."""
    caches = {name: profile.ownCache for name, profile in bound.items()}
    caches.update(shared=next(iter(bound.values())).cache)
    return caches


def verified_source(args, prepared, repository):
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    if source.get("corpus") != CORPUS or source.get("revision") != REVISION:
        raise Blocked("the prepared source is not the pinned Prometheus revision")
    git_env = git_environment()
    oracle.verify_prepared_checkout(repository, source, git_env)
    return git_env


def run(args, work, result):
    cells = result["cells"]
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    try:
        result["system"] = dict(runtime.observed_system(args.go, repository), goVersion=scale.run(args.go, "version"))
    except (AttributeError, ImportError, OSError, ValueError, subprocess.SubprocessError) as error:
        result["system"] = {"error": scale.failure_reason(error)}
    recipes = check_catalog()
    git_env = verified_source(args, prepared, repository)
    system = result["system"]
    if "error" in system:
        raise Blocked(f"the host identity could not be recorded: {system['error']}")
    bound, sdk, story = {}, None, None
    cleanup = result.setdefault("worktreeCleanup", [])
    try:
        with ExitStack() as stack:
            upstream = stack.enter_context(guard.read_only_checkout(repository))
            result["checkouts"] = {"repository": upstream}
            result["stage"] = "profiles"
            bound, cells["profiles"] = bind_profiles(args, prepared, repository, work, system)
            if not bound:
                raise Blocked("no prepared Prometheus profile passed its offline preflight; " + remedy("string-labels"))
            problem = warm_samples_problem(bound, args.warm_repeats, BUDGETED_PROFILES)
            if problem:
                raise Blocked(problem)
            if {profile.record["checkouts"]["source"]["afterSHA256"] for profile in bound.values()} \
                    != {upstream["beforeSHA256"]}:
                raise Blocked("source bytes do not match the independent oracles")
            result["stage"] = "shared module cache"
            shared, result["moduleCache"] = share_module_cache(args, bound, repository, work)
            sdk = {"resolved": {"path": str(args.go), "sha256": scale.digest(args.go),
                                "version": next(iter(bound.values())).version,
                                "goVersionOutput": scale.run(args.go, "version")},
                   "label": "standard Go SDK pinned by the campaign profiles",
                   "profileVersions": {name: profile.version for name, profile in bound.items()},
                   "pinnedVersions": {name: recipes[name]["sdk"] for name in bound},
                   "toolchainModules": {"before": {name: tailscale.toolchain_modules(cache)
                                                   for name, cache in module_caches(bound).items()}}}
            result["stage"] = "worktrees"
            base = base_commit(repository, REVISION, git_env, args.timeout)
            names = sorted({checkout for checkout, name in WORKTREE_CONTEXTS if name in bound})
            trees = stack.enter_context(tailscale.worktrees(repository, base, names, work / "trees", git_env,
                                                            args.timeout, cleanup))
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the {name} worktree differs from the checkout the oracles saw")
            result["checkouts"]["base"] = base
            extras = {}
            if EDITED_WORKTREE in trees and {EDITED_PROFILE, BYSTANDER} <= bound.keys():
                result["stage"] = "oracle diagnostics"
                try:
                    extras["failureOracle"] = oracle_failure_states(args, trees[EDITED_WORKTREE],
                                                                    bound[EDITED_PROFILE], bound[BYSTANDER])
                except (OSError, ValueError, subprocess.SubprocessError) as error:
                    extras["failureOracleReason"] = scale.error_text(error)
                try:
                    extras["conflictOracle"] = oracle_conflict_states(args, trees[EDITED_WORKTREE],
                                                                      bound[EDITED_PROFILE])
                except (OSError, ValueError, subprocess.SubprocessError) as error:
                    extras["conflictOracleReason"] = scale.error_text(error)
            result["preAgent"] = {key: value for key, value in extras.items()}
            result["stage"] = "pre-product checks"
            if guard.snapshot_checkout(repository)["sha256"] != upstream["beforeSHA256"]:
                raise Blocked("preflight or an oracle changed the prepared checkout")
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the oracle diagnostics left the {name} worktree changed")
            cached = tailscale.cache_state(shared)
            story = Story(args, work, repository, trees, bound, extras, result)
            try:
                with product_phase(result):
                    story.run()
            except navigation.CandidateFailure as error:
                result.update(reason=str(error), failedStage=result["stage"], productFailure=True)
            finally:
                result["checkouts"]["worktrees"] = {name: guard.snapshot_checkout(root)["sha256"]
                                                    for name, root in trees.items()}
                result["checkouts"]["moduleCacheChanges"] = tailscale.changed_files(cached,
                                                                                   tailscale.cache_state(shared))
    except guard.EvidenceError as error:
        cells["checkouts"] = evidence_failure(error, result)
    if sdk is not None:
        sdk["doctor"] = story.doctor if story else {}
        reduce_story(args, result, bound, recipes, sdk)


def reduce_story(args, result, bound, recipes, sdk):
    """Derive the cells that judge evidence recorded across phases."""
    cells = result["cells"]
    if "checkouts" not in cells:
        cells["checkouts"] = tailscale.checkouts_verdict(result["checkouts"])

    sdk["toolchainModules"]["after"] = {name: tailscale.toolchain_modules(cache)
                                        for name, cache in module_caches(bound).items()}
    sdk["sdkSHA256After"] = scale.digest(args.go)
    sdk["serviceEnvironment"] = result.get("serviceEnvironment") or {}
    status, reason = tailscale.sdk_verdict(sdk)
    cells["sdk"] = {"status": status, "reason": reason, "evidence": sdk}

    concurrent = (cells.get("concurrent") or {}).get("evidence", {}).get("profiles", {})
    product = {name: {"oracle": bound[name].expected, "product": row["answers"],
                      "declaredValue": row.get("declaredValue")} for name, row in concurrent.items()}
    implementations = {name: row for name, row in product.items() if name in IMPLEMENTATIONS}
    status, reason = implementations_verdict(implementations, recipes) if implementations \
        else ("BLOCKED", "no product answers")
    cells["implementations"] = {"status": status, "reason": reason, "evidence": {
        name: {"files": {query: {arm: definition_file(row[arm], query) for arm in ("oracle", "product")}
                         for query in DISTINGUISHING},
               "declaredValue": row["declaredValue"], "implementation": IMPLEMENTATIONS[name]}
        for name, row in implementations.items()}}
    status, reason = parser_verdict(product) if product else ("BLOCKED", "no product answers")
    cells["parser"] = {"status": status, "reason": reason, "evidence": {
        name: {arm: row[arm].get(PARSER_QUERY) for arm in ("oracle", "product")} for name, row in product.items()}}
    # A refusal phase that failed or was blocked keeps its own verdict; one never reached is blocked.
    probed = cells.get("tests")
    if probed is None:
        cells["tests"] = {"status": "BLOCKED", "reason": "the test-scope refusals were not probed"}
    elif probed.get("status") == "PASS":
        refusals = probed["evidence"]["refusals"]
        status, reason = tests_verdict(product.get("string-labels"), product.get(WITHOUT_TESTS), refusals)
        cells["tests"] = {"status": status, "reason": reason, "evidence": {"refusals": refusals, "probe": TEST_QUERY}}

    recoveries = {cell: (cells.get(cell) or {}).get("evidence") for cell in RECOVERY_CASES}
    worst, missing = worst_metrics(concurrent, recoveries)
    status, reason = performance_verdict(worst, args.budget, scale.digest(args.broker),
                                         datetime.fromisoformat(result["startedAt"]), missing)
    cells["performance"] = {"status": status, "reason": reason,
                            "evidence": {"measured": worst, "budget": args.budget} if worst else {}}
    result["probes"] = probe_counts(cells)


def probe_counts(cells):
    """Accepted navigation operations by profile, preregistered refusals and native fallbacks."""
    concurrent = (cells.get("concurrent") or {}).get("evidence", {}).get("profiles", {})
    refusals = []
    for cell in ("tests", "intentionalFailure", "conflictingTags"):
        refusals += list((((cells.get(cell) or {}).get("evidence") or {}).get("refusals") or {}).values())
    return {"acceptedByProfile": {name: row["probes"]["accepted"] for name, row in concurrent.items()},
            "refused": sum(1 for row in refusals if isinstance(row, dict) and row.get("outcome") == "REFUSED"),
            "fallbacks": sum(1 for row in refusals if isinstance(row, dict) and row.get("fallback")),
            "navigation": "indexed; hybrid clients are used for refusals and native diagnostics"}


# Oracle-only calibration.


RECOVERY_NOTE = ("one resident private gopls serves slice-labels on the slice worktree while every implementation "
                 "profile's private gopls stays loaded on the prepared checkout; it returns the frozen answers, is "
                 "told about the type error through workspace/didChangeWatchedFiles and must publish it, the sampled "
                 "processes get the candidate's bounded quiet wait, and it is told about the restore the same way; "
                 "the time runs from the restore to the end of the first complete pass that returns every frozen "
                 "answer")


@contextmanager
def oracle_client(args, profile, root, build, trace):
    """One initialized private gopls for a profile in one checkout, bound to that checkout's own go.work."""
    env = dict(workspace_env(profile.env, root), GOCACHE=str(build))
    scope = tailscale.checkout_scope(profile, profile.repository, root)
    options = {"buildFlags": ["-tags=" + ",".join(profile.spec["tags"])], "directoryFilters": []}
    with tailscale.private_gopls(args, env, root, trace.tree) as (pid, peer):
        trace.call("initialize", peer.initialize, root, options=options)
        yield SimpleNamespace(pid=pid, peer=peer, ask=lambda trace: {
            query["id"]: navigation.query(peer, root, query, scope, profile.files, trace) for query in profile.queries})


def oracle_navigation(args, bound, repository, build, processes):
    """Time one private gopls per implementation profile on the prepared checkout as `concurrent` times a client."""
    rows, running = {}, {}
    for name in BUDGETED_PROFILES:
        profile = bound[name]
        with tailscale.sampled_oracles(running) as trace:
            client = processes.enter_context(oracle_client(args, profile, repository, build, trace))
            answers = client.ask(trace)
            if answers != profile.expected:
                raise Blocked(f"the {name} private gopls differs from its frozen oracle record")
            navigation.repeat_navigation(args.warm_repeats, trace, answers,
                                         lambda client=client, trace=trace: client.ask(trace))
        running[client.pid] = name
        recorded = trace.record()
        rows[name] = {"tags": profile.spec["tags"], "runningOracles": len(running), "runtime": recorded,
                      "metrics": tailscale.metrics_row(recorded, answers, args.warm_repeats)}
    return rows, running


def published_error(peer, path, line, deadline):
    """Read what the resident private gopls publishes until it reports the undefined name at line of path."""
    while True:
        try:
            message = peer.receive(deadline)
        except TimeoutError as error:
            raise Blocked("the resident private gopls did not publish the frozen slicelabels type error") from error
        parameters = message.get("params") or {}
        if message.get("method") == "textDocument/publishDiagnostics" and oracle.location_path(parameters) == path:
            for item in parameters["diagnostics"]:
                if (item.get("severity") == 1 and item["range"]["start"]["line"] == line
                        and UNDEFINED in item["message"]):
                    return {key: item[key] for key in ("message", "range", "severity")}
        peer.observe(message)


def oracle_recoveries(args, profile, root, build, running):
    """The private gopls counterpart of the intentionalFailure recovery.

    One resident private gopls serves the worktree, as the daemon keeps one
    context for it, and the processes in running stay loaded next to it.
    """
    relative = label_file(IMPLEMENTATIONS[profile.name])
    path = root / relative
    changed = {"changes": [{"uri": path.as_uri(), "type": tailscale.FILE_CHANGED}]}
    baseline = guard.snapshot_checkout(root)["sha256"]
    with ExitStack() as processes:
        with tailscale.sampled_oracles(running) as start:
            resident = processes.enter_context(oracle_client(args, profile, root, build, start))
        loaded = {**running, resident.pid: f"{profile.name} on the {EDITED_WORKTREE} worktree"}
        with tailscale.sampled_oracles(loaded) as trace:
            if resident.ask(trace) != profile.expected:
                raise Blocked("the resident private gopls differs from its frozen oracle record before the edit")
            original, inserted = insert_line(path, IMPORTS_END, f"var _ = {UNDEFINED}\n".encode())
            try:
                resident.peer.send(method="workspace/didChangeWatchedFiles", params=changed)
                deadline = time.monotonic() + args.timeout
                published = published_error(resident.peer, path, inserted, deadline)
                _, attempts = tailscale.resident_until(
                    resident, trace, lambda answers: answers != profile.expected, deadline,
                    "the resident private gopls kept the frozen answers during the type error")
                checked = native_check(args, root, tagged_env(workspace_env(dict(profile.env, GOCACHE=str(build)),
                                                                            root), profile.spec["tags"]),
                                       relative, UNDEFINED)
                if not checked["marker"]:
                    raise Blocked("gopls check did not confirm the frozen slicelabels type error")
                edited = {"published": published, "answers": "differ from the frozen answers",
                          "rejectedPasses": attempts, "independentCheck": checked,
                          # The candidate waits the same way before its repair.
                          "beforeRestore": tailscale.quiet_wait(trace.tree.cpu_seconds) if trace.tree else None}
            finally:
                path.write_bytes(original)
                restored = time.monotonic_ns()
                deadline = time.monotonic() + args.timeout
            resident.peer.send(method="workspace/didChangeWatchedFiles", params=changed)
            answered, attempts = tailscale.resident_until(
                resident, trace, lambda answers: answers == profile.expected, deadline,
                "the resident private gopls did not return the frozen answers after the restore")
        if guard.snapshot_checkout(root)["sha256"] != baseline:
            raise Blocked("the oracle edit did not restore the slice worktree")
        row = {"edited": edited, "restoredAtMs": trace.millis(restored), "answeredAtMs": trace.millis(answered),
               "recoveryMs": (answered - restored) / 1e6, "rejectedPasses": attempts, "runningOracles": len(loaded),
               "runtime": trace.record()}
    return {"intentionalFailure": row}, {"loaded": sorted(loaded.values()), "runtime": start.record()}


def calibrated_values(samples):
    """Reduce the samples as reduce_story reduces the product's; every budgeted metric must be measured."""
    values, missing = worst_metrics(samples.get("navigation", {}), samples.get("recovery", {}))
    if missing:
        raise Blocked("the calibration did not measure " + ", ".join(missing))
    return values


def calibrate(args, work, result):
    """Measure the budgeted metrics with each profile's independent private gopls; goplsd is never started."""
    result["candidateSHA256"] = scale.digest(args.broker)
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    result["system"] = dict(runtime.observed_system(args.go, repository), goVersion=scale.run(args.go, "version"))
    check_catalog()
    git_env = verified_source(args, prepared, repository)
    result["oracle"] = dict(navigation.native_tools(args.go, args.backend, args.manifest),
                            engine="independent private gopls", command="gopls serve")
    samples = result["samples"]
    with ExitStack() as stack:
        upstream = stack.enter_context(guard.read_only_checkout(repository))
        result["checkouts"] = {"repository": upstream}
        result["stage"] = "profiles"
        bound, cell = bind_profiles(args, prepared, repository, work, result["system"])
        result["profiles"] = {key: cell["evidence"][key] for key in ("profiles", "blocked")}
        if cell["status"] != "PASS":
            raise Blocked("the calibration needs every pinned profile: " + cell["reason"])
        problem = warm_samples_problem(bound, args.warm_repeats, BUDGETED_PROFILES)
        if problem:
            raise Blocked(problem)
        if {profile.record["checkouts"]["source"]["afterSHA256"] for profile in bound.values()} \
                != {upstream["beforeSHA256"]}:
            raise Blocked("source bytes do not match the independent oracles")
        result["stage"] = "shared module cache"
        _, result["moduleCache"] = share_module_cache(args, bound, repository, work)
        for profile in bound.values():
            profile.repository = repository
        build = work / "calibration-build"
        result["cacheStates"] = {"module": "prepared, shared by every profile",
                                 "goBuild": "empty at the start, shared by every oracle process"}
        result["warmRepeats"] = args.warm_repeats
        result["budgetedProfiles"] = list(BUDGETED_PROFILES)
        result["loadBefore"] = tailscale.load_average()
        result["recoveryMethod"] = {"resident": EDITED_PROFILE, "pollSeconds": tailscale.POLL_SECONDS,
                                    "note": RECOVERY_NOTE}
        with ExitStack() as oracles:
            result["stage"] = "navigation"
            samples["navigation"], running = oracle_navigation(args, bound, repository, build, oracles)
            result["stage"] = "worktrees"
            base = base_commit(repository, REVISION, git_env, args.timeout)
            trees = stack.enter_context(tailscale.worktrees(repository, base, [EDITED_WORKTREE], work / "trees",
                                                            git_env, args.timeout,
                                                            result.setdefault("worktreeCleanup", [])))
            root = trees[EDITED_WORKTREE]
            if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                raise Blocked(f"the {EDITED_WORKTREE} worktree differs from the checkout the oracles saw")
            result["stage"] = "recovery"
            samples["recovery"], samples["recoveryResident"] = oracle_recoveries(
                args, bound[EDITED_PROFILE], root, build, running)
        result["loadAfter"] = tailscale.load_average()


def calibration_main(args):
    """Write the raw calibration and, only when every budgeted metric was measured, the frozen budget."""
    result = {"status": "BLOCKED", "stage": "preflight", "mode": "calibration",
              "scope": "independent private gopls calibration", "startedAt": datetime.now(timezone.utc).isoformat(),
              "samples": {}}
    try:
        result["inputs"] = tailscale.input_digests(args)
        if args.budget_output.exists() or not args.budget_output.parent.is_dir():
            raise Blocked("--budget-output must name a new file in an existing directory; "
                          "a frozen budget is never replaced")
        args.go = scale.resolve_go(scale.absolute_program(args.go))
        args.manifest = args.manifest.resolve(strict=True)
        with tempfile.TemporaryDirectory(prefix="si-prometheus-calibration-", ignore_cleanup_errors=True) as directory:
            calibrate(args, Path(directory).resolve(), result)
        result["measured"] = calibrated_values(result["samples"])
        result.update(status="PASS", stage="complete")
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result["reason"] = scale.error_text(error)
    except Exception as error:  # A malformed reply must still leave a result file.
        result["reason"] = scale.failure_reason(error)
    result.setdefault("candidateSHA256", safe_digest(args.broker))
    profile_catalog = safe_entry_digest(profiles.PROFILES)
    query_catalog = safe_entry_digest(oracle.ACCEPTANCE_QUERIES)
    result.update(tool={"name": "acceptance_prometheus.py", "mode": "calibrate",
                        "driverSHA256": safe_digest(Path(__file__))},
                  corpus=CORPUS, sourceRevision=REVISION, profileCatalogSHA256=profile_catalog,
                  queryCatalogSHA256=query_catalog)
    if not tailscale.save_result(args.output, result) or result["status"] != "PASS":
        return 1
    try:
        tailscale.write_budget(args.budget_output, tailscale.freeze_budget(
            result["measured"], scale.digest(args.output), result["candidateSHA256"], datetime.now(timezone.utc)))
    except OSError as error:
        print(f"no budget was published: {error}", file=sys.stderr)
        return 1
    return 0


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True,
                        help="prepared Prometheus source (repository/, source.json)")
    parser.add_argument("--scope", type=Path, action="append", required=True,
                        help="a prepared profile's scope.json; repeat once per profile")
    parser.add_argument("--oracle", type=Path, action="append", required=True,
                        help="the campaign-oracle result for the --scope in the same position")
    parser.add_argument("--broker", type=scale.absolute_program, required=True,
                        help="the candidate goplsd; with --calibrate only its digest is recorded")
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--budget", type=Path, help="a performance budget frozen for this candidate")
    parser.add_argument("--calibrate", action="store_true",
                        help="measure the budgeted metrics with independent private gopls only and freeze a budget")
    parser.add_argument("--budget-output", type=Path, help="with --calibrate, the new budget file to write")
    parser.add_argument("--warm-repeats", type=int, default=5)
    parser.add_argument("--output", type=Path, required=True,
                        help="the result file; with --calibrate, the raw calibration")
    parser.add_argument("--log-dir", type=Path, help="a new directory for the service logs")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or not 1 <= args.warm_repeats <= 20:
        parser.error("--timeout must be positive and --warm-repeats between 1 and 20")
    if len(args.scope) != len(args.oracle):
        parser.error("give one --oracle for each --scope")
    if args.calibrate:
        if args.budget or args.log_dir:
            parser.error("--calibrate starts no service and freezes a new budget; it takes no --budget or --log-dir")
        if args.budget_output is None or args.budget_output.resolve() == args.output.resolve():
            parser.error("--calibrate needs --budget-output, a file other than --output")
    elif args.budget_output or args.log_dir is None:
        parser.error("--budget-output needs --calibrate, and a candidate run needs --log-dir")
    overwritten = overwritten_inputs(args)
    if overwritten:
        parser.error(", ".join("--" + name.replace("_", "-") for name in overwritten) + " must not name an input file")
    repository = (args.prepared / "repository").resolve()
    for name in ("output", "budget_output", "log_dir"):
        destination = getattr(args, name)
        if destination is not None and destination.resolve().is_relative_to(repository):
            parser.error(f"--{name.replace('_', '-')} must be outside the prepared checkout")
    return args


def main(argv):
    args = parse_args(argv)
    if args.calibrate:
        return calibration_main(args)
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "cells": {}}
    try:
        result["inputs"] = tailscale.input_digests(args)
        args.go = scale.resolve_go(scale.absolute_program(args.go))
        args.manifest = args.manifest.resolve(strict=True)
        args.budget = json.loads(args.budget.read_text(encoding="utf-8")) if args.budget else None
        args.log_dir.mkdir(parents=True)
        args.frontend, args.extended, args.mode = "indexed", True, "wall"
        with tempfile.TemporaryDirectory(prefix="si-prometheus-", ignore_cleanup_errors=True) as directory:
            run(args, Path(directory).resolve(), result)
        result["stage"] = "complete"
    except navigation.CandidateFailure as error:
        result.update(reason=str(error), productFailure=True)
    except restart.Blocked as error:
        result["reason"] = str(error)
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result.update(reason=scale.error_text(error), productFailure=unexpected_status(result) == "FAIL")
    except Exception as error:  # A malformed reply must still leave a result file.
        result.update(reason=scale.failure_reason(error), productFailure=unexpected_status(result) == "FAIL")
    status, criteria = reduce_cells(result["cells"])
    if result.get("productFailure"):
        status = "FAIL"
    elif status == "PASS" and result.get("reason"):
        status = "BLOCKED"
    profile_catalog = safe_entry_digest(profiles.PROFILES)
    query_catalog = safe_entry_digest(oracle.ACCEPTANCE_QUERIES)
    result.update(status=status, criteria=criteria, corpus=CORPUS, sourceRevision=REVISION,
                  candidateSHA256=safe_digest(args.broker), driverSHA256=safe_digest(Path(__file__)),
                  profileCatalogSHA256=profile_catalog, queryCatalogSHA256=query_catalog)
    return 0 if tailscale.save_result(args.output, result) and status == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
