"""Qualify Hugo's optional deployment build graph and embedded-asset freshness (#250).

Hugo selects its deploy command with the withdeploy tag: the default build
compiles commands/deploy_off.go and the tagged build commands/deploy.go with
its cloud deployment graph. internal/warpc embeds WASM modules through
literal go:embed patterns, and its test embeds wasm/greet.wasm. No pattern
selects js/greet.js, the script that module is built from. The driver binds
the default and withdeploy campaign profiles, each with its independent
private gopls oracle, and serves both from one daemon on
the read-only prepared checkout and on disposable worktrees: clean attach and
warm rounds, at least 100 alternating batches, a type error in deploy.go, a
byte change to a selected embedded asset with all Go source unchanged, the
removal of that asset and its restoration, a byte change to the unselected
asset, a selection of the nested docs module that holds no Go source, and a
cache-preserving restart after an asset-only change. The binding, result and
budget rules are those of acceptance_prometheus.py, whose helpers this driver
reuses; each acceptance criterion of #250 is reduced from named cells.

With --calibrate the driver never starts goplsd. It measures the budgeted
metrics with each profile's independent private gopls on the same prepared
inputs and freezes the performance budget for the candidate digest.
"""

import argparse
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_profiles as profiles
import acceptance_prometheus as prometheus
import acceptance_restart as restart
import acceptance_runtime as runtime
import acceptance_tailscale as tailscale
import acceptance_verdict
import oracle_test_scope
import scale
import scale_indexed_mcp
import scale_request_path
import shared_index_oracle as oracle


CORPUS = "hugo"
REVISION = "2cb80348b17ecc7341d4f7cf1f1fe32f38346f03"
TARGET = "linux/amd64"
PROFILES = ("default", "deploy")
TAGS = {"default": [], "deploy": ["withdeploy"]}
DEPLOY_QUERY, WASM_QUERY = "hugo-deploy-command", "hugo-wasm-webp"
DISTINGUISHING = (DEPLOY_QUERY, WASM_QUERY)
DEPLOY_FILES = {"default": "commands/deploy_off.go", "deploy": "commands/deploy.go"}
WARPC, WARPC_DIR = "github.com/gohugoio/hugo/internal/warpc", "internal/warpc"
EMBEDDED = ["wasm/avif.wasm", "wasm/quickjs.wasm", "wasm/renderkatex.wasm", "wasm/webp.wasm"]
# The control is a file that no pattern of the package or its tests selects: wasm/greet.wasm is embedded
# by warpc_test.go, so its test variant and every package built for that variant depend on it.
ASSET, CONTROL_ASSET = f"{WARPC_DIR}/wasm/webp.wasm", f"{WARPC_DIR}/js/greet.js"
# go list reports a pattern without files as "pattern wasm/webp.wasm: no matching files found".
MISSING_ASSET = "no matching files found"
# How long a stale missing-asset diagnostic is observed after the first judged request, in seconds.
STALE_DIAGNOSTICS_LIMIT = 120
NESTED_MODULE = "docs"
# The explicit attach refusals the contract allows for a selected root without Go packages: unavailable_root for a
# root that is not Go (contracts.md), and workspace_load_failed, which initial validation returns for a module that
# loads no packages (internal/supervisor/barrier.go). Any other code, or an answer, fails the cell.
NESTED_REFUSALS = ("workspace_load_failed", "unavailable_root")
REPOSITORY = tailscale.REPOSITORY
# (worktree, profile). The deploy worktree also carries the default profile, so the type error in deploy.go has an
# unaffected profile inside the same checkout. The asset cells use the plain worktree.
WORKTREE_CONTEXTS = (("plain", "default"), ("deploy", "deploy"), ("deploy", "default"))
EDITED_WORKTREE, EDITED_PROFILE, BYSTANDER = "deploy", "deploy", "default"
EDITED_FILE = DEPLOY_FILES["deploy"]
IMPORTS_END = b'\t"github.com/spf13/cobra"\n)\n'
UNDEFINED = "goplsdHugoUndefined"
ASSET_WORKTREE, ASSET_PROFILE = "plain", "default"
# The asset change in the first lifetime inverts the last byte; the change between lifetimes another one.
BETWEEN_LIFETIMES_BYTE = -2
LOAD_FAILURE, TRANSIENT = tailscale.LOAD_FAILURE, tailscale.TRANSIENT
NAVIGATION_METRICS = tailscale.NAVIGATION_METRICS
RECOVERY_CASES = ("intentionalFailure",)
BUDGET_METRICS = (*NAVIGATION_METRICS, "recoveryMs")
BUDGETED_PROFILES = PROFILES
CELLS = ("profiles", "sdk", "implementations", "concurrent", "worktrees", "intentionalFailure", "assetChange",
         "assetMissing", "controlAsset", "nestedModule", "restart", "checkouts", "performance")
# Each acceptance criterion of #250 and the cells whose evidence decides it.
CRITERIA = {
    "tagIsolation": ("implementations", "concurrent", "worktrees", "intentionalFailure"),
    "embeddedFreshness": ("assetChange", "assetMissing", "controlAsset", "restart"),
    "assetRecovery": ("assetMissing",),
    "isolatedPatches": ("assetChange", "assetMissing", "controlAsset", "checkouts"),
    "oracleAgreement": ("concurrent", "worktrees", "intentionalFailure", "assetMissing", "nestedModule", "restart"),
    "checkoutPaths": ("concurrent", "worktrees", "checkouts"),
    "measuredLifecycle": ("concurrent", "intentionalFailure", "restart", "performance"),
    "perCellEvidence": CELLS,
}

Blocked = tailscale.Blocked
combine, isolation_problem, refusal_verdict = tailscale.combine, tailscale.isolation_problem, tailscale.refusal_verdict
retired_verdict, insert_line = tailscale.retired_verdict, tailscale.insert_line
cell_status, product_phase, evidence_failure = tailscale.cell_status, tailscale.product_phase, tailscale.evidence_failure
unexpected_status, safe_digest, git_environment = (tailscale.unexpected_status, tailscale.safe_digest,
                                                   tailscale.git_environment)
native_check, definition_file = prometheus.native_check, prometheus.definition_file


def remedy(name):
    return (f"prepare it with `shared_index_oracle.py prepare-profile --prepared PREPARED --profile {name} "
            "--native-preflight --go GO --directory NEW_DIRECTORY`, capture its oracle with `shared_index_oracle.py "
            "campaign-oracle` over the recorded query IDs, and pass both with --scope and --oracle")


def expected_recipe(name):
    """The tags and definition files the story pins for one profile."""
    return {"target": TARGET, "tags": TAGS[name], "indexTests": True,
            "definitionFiles": {DEPLOY_QUERY: ["checkout", DEPLOY_FILES[name]],
                                WASM_QUERY: ["checkout", f"{WARPC_DIR}/warpc.go"]},
            "embedFiles": {WARPC: EMBEDDED}}


def check_catalog():
    """Require the pinned profile and query catalogs to hold the probes and embedded files this story names."""
    catalog = {query["id"]: query for query in profiles.corpus_queries(CORPUS)}
    if any(name not in catalog or "definition" not in catalog[name]["operations"] for name in DISTINGUISHING):
        raise ValueError("the Hugo query catalog lacks a distinguishing definition probe")
    recipes = {}
    for name in PROFILES:
        recipe, modules, selected = profiles.load_recipe({"corpus": CORPUS}, name)
        wanted = expected_recipe(name)
        if (recipe["target"] != wanted["target"] or recipe["tags"] != wanted["tags"] or modules != ["."]
                or recipe["workspace"] != "off" or recipe["cgo"] or recipe["selection"] != "anchor-packages"
                or recipe["moduleMode"] != "readonly" or recipe["indexTests"] is not True
                or recipe.get("directoryFilters") or recipe.get("indexedRefusals") or recipe.get("hybridRefusals")
                or {key: recipe.get("definitionFiles", {}).get(key) for key in wanted["definitionFiles"]}
                != wanted["definitionFiles"] or recipe.get("embedFiles") != wanted["embedFiles"]
                or not set(DISTINGUISHING) <= {query["id"] for query in selected}):
            raise ValueError(f"the pinned {name} profile differs from the deployment and embedded-asset story")
        recipes[name] = recipe
    return recipes


def implementations_verdict(observed, recipes):
    """Each profile resolves newDeployCommand into its own tag-selected file, as its oracle does."""
    for name, row in sorted(observed.items()):
        wanted = recipes[name]["definitionFiles"][DEPLOY_QUERY]
        if definition_file(row["oracle"], DEPLOY_QUERY) != wanted:
            return "BLOCKED", f"the {name} oracle does not resolve {DEPLOY_QUERY} to {wanted[1]}"
        for query in DISTINGUISHING:
            if (row["product"] or {}).get(query) != row["oracle"].get(query):
                return "FAIL", (f"{name} resolved {query} to {definition_file(row['product'] or {}, query)}, "
                                f"not as its oracle does")
    missing = [name for name in PROFILES if name not in observed]
    if missing:
        return "BLOCKED", "no product evidence for " + ", ".join(missing)
    files = {tuple(definition_file(row["product"], DEPLOY_QUERY) or ()) for row in observed.values()}
    if len(files) != len(PROFILES):
        return "FAIL", "the profiles do not resolve newDeployCommand into two distinct files"
    return "PASS", None


def diagnostics_verdict(observed, oracle_states, marker_key="edited", unaffected=("bystander", "otherCheckout")):
    """The edited build reports the frozen error; the unaffected builds and the restored state do not."""
    if (oracle_states or {}).get(marker_key, {}).get("marker") is not True:
        return "BLOCKED", "private gopls did not report the frozen error"
    wanted = {marker_key: True, **{key: False for key in unaffected}, "restored": False}
    for key, marker in wanted.items():
        row = observed.get(key)
        if not isinstance(row, dict) or type(row.get("marker")) is not bool:
            return "BLOCKED", f"no native diagnostics were recorded for {key}"
        if row["marker"] is not marker:
            return "FAIL", f"native diagnostics for {key} {'lack' if marker else 'report'} the frozen error"
    return "PASS", None


def rebuild_verdict(before, after, *, required):
    """Judge type-check counters around an asset change: required needs a rebuild, otherwise none may happen."""
    if not isinstance(before, dict) or not isinstance(after, dict):
        return "BLOCKED", "no artifact counters were recorded"
    checks = after["typeChecks"] - before["typeChecks"]
    if after["storeErrors"] != before["storeErrors"]:
        return "FAIL", "the artifact store reported errors around the asset change"
    if required and checks <= 0:
        return "FAIL", "the selected asset changed but no package was type-checked again"
    if not required and checks:
        return "FAIL", f"the unselected asset changed and {checks} packages were type-checked again"
    return "PASS", None


def nested_verdict(row):
    """A selected nested module without Go source is refused with a preregistered code, never answered."""
    if not isinstance(row, dict) or row.get("outcome") not in ("REFUSED", "ACCEPTED"):
        return "BLOCKED", "no attach outcome was recorded for the nested module"
    if row.get("goFiles") != 0:
        return "BLOCKED", f"the nested module {NESTED_MODULE} is not free of Go source in preflight"
    if row["outcome"] == "ACCEPTED":
        return "FAIL", f"an attach to the nested module {NESTED_MODULE} answered instead of being refused"
    if row.get("errorCode") not in NESTED_REFUSALS:
        return "FAIL", f"the nested module attach was refused with {row.get('errorCode')!r}, not {NESTED_REFUSALS}"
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
    if budget is None:
        return "BLOCKED", ("no frozen Hugo performance budget; freeze one from an oracle-only calibration before "
                           "candidate timing and pass it with --budget")
    return prometheus.performance_verdict(measured, budget, candidate, started, missing_rows)


def reduce_cells(cells):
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
    try:
        return scale.manifest_entry_digest(path, CORPUS)
    except (OSError, ValueError):
        return None


EMBED_FIELDS = ("EmbedPatterns", "EmbedFiles", "TestEmbedPatterns", "TestEmbedFiles", "XTestEmbedPatterns",
                "XTestEmbedFiles")


def embedded_inputs(go, root, env, tags, timeout):
    """The embedded files of internal/warpc and its tests, and the non-Go files of its tree that none selects.

    A nested module below the package directory is its own build, so its files are not classified.
    """
    rows = list(oracle_test_scope.go_json(go, ["list", "-e", f"-json=ImportPath,Error,{','.join(EMBED_FIELDS)}",
                                               "-tags=" + ",".join(tags), "./" + WARPC_DIR], root,
                                          dict(env, **oracle_test_scope.OFFLINE), timeout, "embedded inputs"))
    if len(rows) != 1 or rows[0].get("ImportPath") != WARPC or rows[0].get("Error"):
        raise Blocked(f"go list does not load {WARPC} cleanly")
    row = rows[0]
    files = sorted(row.get("EmbedFiles") or ())
    tests = sorted({*(row.get("TestEmbedFiles") or ()), *(row.get("XTestEmbedFiles") or ())})
    return {"patterns": sorted(row.get("EmbedPatterns") or ()), "files": files,
            "testPatterns": sorted({*(row.get("TestEmbedPatterns") or ()), *(row.get("XTestEmbedPatterns") or ())}),
            "testFiles": tests, "unselected": unselected_files(Path(root) / WARPC_DIR, {*files, *tests})}


def unselected_files(package, selected):
    """The non-Go files below a package directory, outside nested modules, that no embed pattern selects."""
    found = []
    for directory, names, files in os.walk(package):
        here = Path(directory)
        names[:] = sorted(name for name in names if not (here / name / "go.mod").is_file())
        found.extend((here / name).relative_to(package).as_posix() for name in files
                     if not name.endswith(".go") and (here / name).is_file())
    return sorted(name for name in found if name not in selected)


def nested_go_files(root):
    """Count the Go source files of the nested module; its go.mod must exist."""
    module = Path(root) / NESTED_MODULE
    if not (module / "go.mod").is_file():
        raise Blocked(f"the nested module {NESTED_MODULE} has no go.mod")
    return sum(1 for path in module.rglob("*.go") if path.is_file())


def anchored(spec):
    """The anchor-packages selection: dependency filters over package directories, and the patterns they name."""
    filters = spec.get("directoryFilters")
    if not isinstance(filters, list) or len(filters) < 2 or filters[0] != "-":
        return False
    if not all(isinstance(item, str) and item.startswith("+") and item[1:] for item in filters[1:]):
        return False
    directories = {Path(item[1:]) for item in filters[1:]}
    if any(directory.is_absolute() or ".." in directory.parts for directory in directories):
        return False
    return spec["original"].get("patterns") == profiles.package_patterns(directories)


def settings(spec, go, cache):
    """The registered profile: GOWORK off and the profile's own anchor-package filters.

    Filters are relative to the selected root, so they are a profile setting
    that each worktree applies to itself, and the two profiles keep their
    different dependency selections.
    """
    return dict(tailscale.settings(spec, go, cache), settings={"directoryFilters": list(spec["directoryFilters"])})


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
            or spec["moduleMode"] != "readonly" or spec["indexTests"] is not True
            or spec["original"]["workspace"] != "off" or not anchored(spec)
            or {identity: Path(path).resolve() for identity, path in spec["original"]["roots"].items()}
            != {"checkout": repository}):
        raise Blocked(f"the {name} scope is not the pinned profile over the prepared repository")
    if record["analysisTarget"] != spec["target"] or record["indexTests"] is not spec["indexTests"]:
        raise Blocked(f"the {name} oracle reports a different source profile")
    if not set(DISTINGUISHING) <= set(record["answers"]):
        raise Blocked(f"the {name} oracle lacks a distinguishing probe")
    navigation.verify_definition_files(wanted["definitionFiles"], record["answers"])
    prometheus.selection_problem(name, record["answers"], profiles.load_recipe({"corpus": CORPUS}, name)[2])
    work.mkdir()
    (work / "environment").mkdir()
    env, fixed = oracle.campaign_environment(args.go, spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(spec["original"], env, work / "build")
    version = scale.run(args.go, "env", "GOVERSION", env=env, timeout=args.timeout)
    preflight = tailscale.native_preflight(args.go, repository, env, spec["tags"], args.timeout, scratch=work,
                                           tests=spec["indexTests"])
    if preflight["status"] != "PASS":
        raise Blocked(f"{name} lacks complete offline native inputs ({preflight['reason']}); {remedy(name)}")
    embedded = embedded_inputs(args.go, repository, env, spec["tags"], args.timeout)
    asset, control = Path(ASSET).relative_to(WARPC_DIR).as_posix(), Path(CONTROL_ASSET).relative_to(WARPC_DIR).as_posix()
    if embedded["files"] != EMBEDDED or asset not in embedded["patterns"] or control not in embedded["unselected"]:
        raise Blocked(f"the {name} build does not embed exactly the pinned WASM files: {embedded}")
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(args.go, repository, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                       spec["tags"], args.timeout, tests=spec["indexTests"])
    files = scope.selected_sources(packages, spec["indexTests"])
    inactive = [query["id"] for query in queries if scope.identify(repository / query["file"]) not in files]
    if inactive:
        raise Blocked(f"the {name} selection omits query sources: {', '.join(inactive)}")
    cache = Path(spec["moduleCache"]).resolve(strict=True)
    return SimpleNamespace(name=name, spec=spec, record=record, queries=queries, refusals=[],
                           expected=record["answers"], env=env, fixed=fixed, patterns=patterns, files=files,
                           version=version, cache=cache, ownCache=cache, aliases=dict(scope.selected_aliases),
                           preflight=preflight, embedded=embedded, packages=len(packages), scopePath=scope_path,
                           oraclePath=oracle_path, work=work, profile=tailscale.navigation_profile(spec))


def share_module_cache(args, bound, repository, work):
    """Give both profiles one module cache and check that each still loads offline and selects the same files."""
    shared = work / "module-cache"
    evidence = {"files": tailscale.union_module_cache(sorted({profile.ownCache for profile in bound.values()}),
                                                      shared),
                "profiles": {}}
    for name, profile in bound.items():
        env = dict(profile.env, GOMODCACHE=str(shared))
        fixed = dict(profile.fixed, modcache=shared)
        preflight = tailscale.native_preflight(args.go, repository, env, profile.spec["tags"], args.timeout,
                                               scratch=profile.work, tests=True)
        if preflight["status"] != "PASS":
            raise Blocked(f"{name} cannot load from the shared module cache: {preflight['reason']}")
        scope = oracle_test_scope.Scope({"checkout": repository}, fixed)
        packages = oracle_test_scope.graph(args.go, repository, dict(env, GOCACHE=str(profile.work / "shared-build")),
                                           profile.patterns, profile.spec["tags"], args.timeout, tests=True)
        if scope.selected_sources(packages, True) != profile.files:
            raise Blocked(f"{name} selects other files from the shared module cache")
        profile.env, profile.fixed, profile.cache = env, fixed, shared
        profile.aliases = dict(scope.selected_aliases)
        evidence["profiles"][name] = {"nativePreflight": preflight, "ownModuleCache": str(profile.ownCache)}
    return shared, evidence


def oracle_failure_states(args, root, edited, bystander):
    """Capture private gopls diagnostics for the intentional type error in deploy.go in one worktree."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    path = root / EDITED_FILE
    original, _ = insert_line(path, IMPORTS_END, f"var _ = {UNDEFINED}\n".encode())
    edited_env = prometheus.tagged_env(edited.env, edited.spec["tags"])
    try:
        states = {"edited": native_check(args, root, edited_env, EDITED_FILE, UNDEFINED),
                  "bystander": native_check(args, root, prometheus.tagged_env(bystander.env, bystander.spec["tags"]),
                                            DEPLOY_FILES[BYSTANDER], UNDEFINED)}
    finally:
        path.write_bytes(original)
    states["restored"] = native_check(args, root, edited_env, EDITED_FILE, UNDEFINED)
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the oracle edit did not restore the deploy worktree")
    if not states["edited"]["marker"] or states["bystander"]["marker"] or states["restored"]["marker"]:
        raise Blocked("private gopls does not separate the deploy type error from the default build")
    return states


@contextmanager
def moved_asset(root):
    """Move the selected asset out of its pattern and put it back byte for byte."""
    path = root / ASSET
    hidden = path.with_name(path.name + ".hidden")
    path.rename(hidden)
    try:
        yield
    finally:
        hidden.rename(path)


def oracle_missing_states(args, root, profile):
    """Capture private gopls diagnostics for the missing embedded asset, and their absence once it is back."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    env = prometheus.tagged_env(profile.env, profile.spec["tags"])
    relative = f"{WARPC_DIR}/warpc.go"
    with moved_asset(root):
        states = {"missing": native_check(args, root, env, relative, MISSING_ASSET)}
    states["restored"] = native_check(args, root, env, relative, MISSING_ASSET)
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the oracle asset removal did not restore the plain worktree")
    if not states["missing"]["marker"] or states["restored"]["marker"]:
        raise Blocked("private gopls does not report the missing embedded asset")
    return states


def difference(before, after):
    """The counters that changed between two index status readings."""
    return {key: after.get(key, 0) - before.get(key, 0) for key in sorted(set(before) | set(after))
            if after.get(key, 0) != before.get(key, 0)}


def changed_byte(path, index=-1):
    """Invert one byte of a file in place; return its original bytes.

    Each mutation of one asset uses its own index, so no two of them write
    content that the store has already seen.
    """
    original = path.read_bytes()
    if len(original) < abs(index):
        raise Blocked(f"{path.name} is too short")
    changed = bytearray(original)
    changed[index] ^= 0xFF
    path.write_bytes(bytes(changed))
    return original


class Story(prometheus.Story):
    """One daemon serving both Hugo profiles on the prepared checkout and its worktrees."""

    def registration(self, changed=False, conflicting=None):
        go = self.args.go
        registered = {name: settings(profile.spec, go, profile.cache) for name, profile in self.bound.items()}
        first = next(iter(self.bound))
        return {"root": str(self.repository), "discovery": "git", "directoryFilters": [], "defaultProfile": first,
                "profiles": registered}

    def diagnose(self, checkout, registered, relative, marker, frontend="hybrid"):
        """Native diagnostics with a required marker; the inherited default names the Prometheus error."""
        return super().diagnose(checkout, registered, relative, marker=marker, frontend=frontend)

    def index_status(self):
        """The service's numeric index counters, recorded around an asset change to explain the store counters."""
        index = scale_request_path.control(self.args, self.directory, self.env, "status").get("index") or {}
        flat = {key: value for key, value in index.items() if type(value) is int}
        for group in ("missReasons", "stageNanos"):
            for key, value in (index.get(group) or {}).items():
                if type(value) is int:
                    flat[f"{group}.{key}"] = value
        return flat

    def counters(self):
        return tailscale.store_counters(scale_indexed_mcp.service_state(self.args, self.directory, self.env))

    def concurrent(self):
        """Attach both profiles to the prepared checkout, time first and warm answers, then alternate batches."""
        rows = {}
        for name, profile in self.bound.items():
            view = self.view(REPOSITORY, name)
            deadline = time.monotonic() + self.args.timeout
            index_before = self.index_status()
            with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
                client = trace.call("attach", self.open_client, view, deadline)
                self.keep(view, client)
                answers, context, retried = self.ready_read(view, trace, deadline)
                # The index work behind the first answer, which explains the first-answer time.
                first_index = difference(index_before, self.index_status())
                if answers != view.expected:
                    raise navigation.CandidateFailure(f"{view.label} differs from its independent oracle")
                navigation.repeat_navigation(self.args.warm_repeats, trace, (answers, context),
                                             lambda view=view, trace=trace: self.read(view, trace))
            recorded = trace.record()
            self.remember(view, context)
            rows[name] = {"answers": answers, "context": context, "runtime": recorded, "tags": profile.spec["tags"],
                          "attachRetries": client.retries, "readRetries": retried, "firstAnswerIndex": first_index,
                          "metrics": tailscale.metrics_row(recorded, answers, self.args.warm_repeats),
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

    def worktrees(self):
        rows = {}
        for checkout, name in WORKTREE_CONTEXTS:
            if name not in self.bound:
                continue
            view = self.view(checkout, name)
            rows[view.label] = self.reconnect(view)
        alternation = self.alternate_batches(list(self.clients))
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = sorted({name for _, name in WORKTREE_CONTEXTS} - set(self.bound))
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"contexts": rows, "alternation": alternation, "isolation": dict(self.contexts)}}

    def unchanged(self, checkout, baseline, what):
        if guard.snapshot_checkout(self.trees[checkout])["sha256"] != baseline:
            raise navigation.CandidateFailure(f"{what} left the {checkout} worktree changed")

    def intentional_failure(self):
        """A type error in deploy.go fails only the withdeploy build of that worktree."""
        self.require(EDITED_PROFILE, BYSTANDER)
        states = self.extras.get("failureOracle")
        if states is None:
            raise Blocked(self.extras.get("failureOracleReason") or "no oracle diagnostics for the type error")
        root = self.trees[EDITED_WORKTREE]
        edited = self.view(EDITED_WORKTREE, EDITED_PROFILE)
        bystanders = [self.view(EDITED_WORKTREE, BYSTANDER), self.view(REPOSITORY, EDITED_PROFILE)]
        before = {view.label: self.await_answers(view, view.expected)["context"]["identity"] for view in bystanders}
        query = next(query for query in edited.queries if query["id"] == DEPLOY_QUERY)
        baseline = guard.snapshot_checkout(root)["sha256"]
        original, _ = insert_line(root / EDITED_FILE, IMPORTS_END, f"var _ = {UNDEFINED}\n".encode())
        try:
            refusals = {"resident": self.settled(lambda: self.refusal(edited, query)),
                        "new": self.settled(lambda: self.attach_refusal(edited, query)),
                        "hybrid": self.settled(lambda: self.hybrid_refusal(edited, query))}
            unaffected = {view.label: self.await_answers(view, view.expected, same_context=before[view.label])
                          for view in bystanders}
            diagnostics = {"edited": self.diagnose(EDITED_WORKTREE, EDITED_PROFILE, EDITED_FILE, marker=UNDEFINED),
                           "bystander": self.diagnose(EDITED_WORKTREE, BYSTANDER, DEPLOY_FILES[BYSTANDER],
                                                      marker=UNDEFINED),
                           "otherCheckout": self.diagnose(REPOSITORY, EDITED_PROFILE, EDITED_FILE, marker=UNDEFINED)}
            before_repair = self.quiet()
        finally:
            (root / EDITED_FILE).write_bytes(original)
            repaired_at = time.monotonic()
        repair = self.attach_answers(edited, since=repaired_at, tolerated=(*TRANSIENT, LOAD_FAILURE), keep=False)
        resident = self.existing(edited)
        status, reason = retired_verdict(resident)
        if status != "PASS":
            raise navigation.CandidateFailure(f"after the repair: {reason}")
        self.reconnect(edited)
        diagnostics["restored"] = self.diagnose(EDITED_WORKTREE, EDITED_PROFILE, EDITED_FILE, marker=UNDEFINED)
        self.unchanged(EDITED_WORKTREE, baseline, "the intentional type error")
        for frontend, row in refusals.items():
            status, reason = refusal_verdict(row, LOAD_FAILURE)
            if status != "PASS":
                raise navigation.CandidateFailure(f"the {frontend} withdeploy client during the type error: {reason}")
        status, reason = diagnostics_verdict(diagnostics, states)
        return {"status": status, "reason": reason,
                "evidence": {"refusals": refusals, "bystanders": unaffected, "diagnostics": diagnostics,
                             "oracle": states, "resident": resident, "beforeRepair": before_repair, "repair": repair,
                             "recoveryMs": repair["elapsedMs"]}}

    def asset_view(self):
        self.require(ASSET_PROFILE)
        view = self.view(ASSET_WORKTREE, ASSET_PROFILE)
        if view.label not in self.clients:
            self.reconnect(view)
        return view

    def asset_change(self):
        """Change only the selected asset's bytes: a successor generation and a rebuild, with unchanged answers."""
        view = self.asset_view()
        root = self.trees[ASSET_WORKTREE]
        baseline = guard.snapshot_checkout(root)["sha256"]
        identity = self.await_answers(view, view.expected)["context"]["identity"]
        before = self.counters()
        original = changed_byte(root / ASSET)
        try:
            changed = self.await_answers(view, view.expected, successor=identity)
            during = self.counters()
        finally:
            (root / ASSET).write_bytes(original)
        restored = self.await_answers(view, view.expected, successor=changed["context"]["identity"])
        after = self.counters()
        self.unchanged(ASSET_WORKTREE, baseline, "the asset change")
        status, reason = rebuild_verdict(before, during, required=True)
        return {"status": status, "reason": reason,
                "evidence": {"asset": ASSET, "before": identity, "changed": changed, "restored": restored,
                             "counters": {"before": before, "changed": during, "restored": after}}}

    def asset_missing(self):
        """Move the selected asset away: refusals and the native embed error, then recovery once it is back."""
        view = self.asset_view()
        states = self.extras.get("missingOracle")
        if states is None:
            raise Blocked(self.extras.get("missingOracleReason") or "no oracle diagnostics for the missing asset")
        root = self.trees[ASSET_WORKTREE]
        baseline = guard.snapshot_checkout(root)["sha256"]
        query = next(query for query in view.queries if query["id"] == WASM_QUERY)
        others = [self.view(REPOSITORY, name) for name in self.bound]
        before = {other.label: self.await_answers(other, other.expected)["context"]["identity"] for other in others}
        relative = f"{WARPC_DIR}/warpc.go"
        with moved_asset(root):
            refusals = {"resident": self.settled(lambda: self.refusal(view, query)),
                        "new": self.settled(lambda: self.attach_refusal(view, query)),
                        "hybrid": self.settled(lambda: self.hybrid_refusal(view, query))}
            unaffected = {other.label: self.await_answers(other, other.expected, same_context=before[other.label])
                          for other in others}
            diagnostics = {"missing": self.diagnose(ASSET_WORKTREE, ASSET_PROFILE, relative, marker=MISSING_ASSET)}
            restored_at = time.monotonic()
        repair = self.attach_answers(view, since=restored_at, tolerated=(*TRANSIENT, LOAD_FAILURE), keep=False)
        resident = self.existing(view)
        status, reason = retired_verdict(resident)
        if status != "PASS":
            raise navigation.CandidateFailure(f"after the asset came back: {reason}")
        self.reconnect(view)
        diagnostics["restored"] = self.diagnose(ASSET_WORKTREE, ASSET_PROFILE, relative, marker=MISSING_ASSET)
        if diagnostics["restored"]["marker"]:
            # Judged on the first request; recorded only to show whether the stale error clears later.
            diagnostics["laterRestored"] = self.until_cleared(relative)
        self.unchanged(ASSET_WORKTREE, baseline, "the asset removal")
        for frontend, row in refusals.items():
            status, reason = refusal_verdict(row, LOAD_FAILURE)
            if status != "PASS":
                raise navigation.CandidateFailure(f"the {frontend} client without the embedded asset: {reason}")
        status, reason = diagnostics_verdict(diagnostics, states, marker_key="missing", unaffected=())
        return {"status": status, "reason": reason,
                "evidence": {"refusals": refusals, "unaffected": unaffected, "diagnostics": diagnostics,
                             "oracle": states, "resident": resident, "repair": repair,
                             "recoveryMs": repair["elapsedMs"]}}

    def settled_counters(self, view, identity):
        """Wait for the service to go quiet, then read the counters around reads with no change at all.

        The type-check counter covers every context, so work that an earlier
        cell left running would otherwise count against the control asset.
        """
        quiet = self.quiet()
        before = self.counters()
        for _ in range(3):
            self.await_answers(view, view.expected, same_context=identity)
        after = self.counters()
        if after != before:
            raise Blocked(f"the type-check counters still moved with no change at all: {before} -> {after}")
        return after, quiet

    def until_cleared(self, relative, limit=STALE_DIAGNOSTICS_LIMIT):
        """Ask native diagnostics again every few seconds until the missing-asset error clears or the limit ends."""
        started = time.monotonic()
        while True:
            row = self.diagnose(ASSET_WORKTREE, ASSET_PROFILE, relative, marker=MISSING_ASSET)
            elapsed = (time.monotonic() - started) * 1000
            if not row["marker"] or elapsed >= limit * 1000:
                return dict(row, elapsedMs=elapsed, cleared=not row["marker"])
            time.sleep(5)

    def control_asset(self):
        """Change the unselected asset: answers stay current and no package is type-checked again."""
        view = self.asset_view()
        root = self.trees[ASSET_WORKTREE]
        baseline = guard.snapshot_checkout(root)["sha256"]
        identity = self.await_answers(view, view.expected)["context"]["identity"]
        before, quiet = self.settled_counters(view, identity)
        index_before = self.index_status()
        original = changed_byte(root / CONTROL_ASSET)
        try:
            # Each indexed read verifies the checkout's inputs first, so a read after the write has seen it.
            reads = [self.await_answers(view, view.expected, same_context=identity) for _ in range(3)]
            # Work the change started in the background counts too.
            after_change = self.quiet()
            during = self.counters()
            index_after = self.index_status()
        finally:
            (root / CONTROL_ASSET).write_bytes(original)
        self.await_answers(view, view.expected, same_context=identity)
        self.unchanged(ASSET_WORKTREE, baseline, "the control asset change")
        status, reason = rebuild_verdict(before, during, required=False)
        return {"status": status, "reason": reason,
                "evidence": {"asset": CONTROL_ASSET, "before": identity,
                             "generations": [row["context"]["identity"] for row in reads],
                             "quiet": {"before": quiet, "afterChange": after_change},
                             "counters": {"before": before, "changed": during},
                             "indexDifference": difference(index_before, index_after)}}

    def nested_module(self):
        """Select the nested docs module explicitly; then the root must still answer its oracle."""
        files = self.extras.get("nestedGoFiles")
        if files is None:
            raise Blocked(self.extras.get("nestedReason") or "the nested module was not classified in preflight")
        root = self.repository / NESTED_MODULE
        view = SimpleNamespace(**{**vars(self.view(REPOSITORY, ASSET_PROFILE)), "root": root,
                                  "label": f"{NESTED_MODULE}/{ASSET_PROFILE}"})
        deadline = time.monotonic() + self.args.timeout
        try:
            client = self.open_client(view, deadline)
        except (scale.RPCError, tailscale.LauncherExit) as error:
            row = {"outcome": "REFUSED", "errorCode": tailscale.attach_code(error), "message": str(error)[:300]}
        else:
            client.stack.close()
            row = {"outcome": "ACCEPTED", "errorCode": None}
        row["goFiles"] = files
        retained = {name: self.reconnect(self.view(REPOSITORY, name)) for name in self.bound}
        status, reason = nested_verdict(row)
        return {"status": status, "reason": reason, "evidence": {"attach": row, "retained": retained}}

    def restart(self, saved):
        """After a restart the prepared checkout restores both profiles; the asset-changed worktree rebuilds."""
        rows = {}
        before = self.counters()
        for name in self.bound:
            view = self.view(REPOSITORY, name)
            observed = self.reconnect(view)
            observed["metrics"] = runtime.metrics(observed["runtime"], view.expected)
            after = self.counters()
            observed["store"] = {key: after[key] - before[key] for key in tailscale.STORE_COUNTERS}
            if observed["store"]["storeErrors"] or observed["store"]["typeChecks"]:
                raise navigation.CandidateFailure(
                    f"after the restart {view.label} did not answer from restored artifacts: {observed['store']}")
            rows[view.label], before = observed, after
        if before["storeHits"] <= 0:
            raise navigation.CandidateFailure(f"the cache-preserving restart did not restore clean artifacts: {before}")
        view = self.view(ASSET_WORKTREE, ASSET_PROFILE)
        observed = self.reconnect(view)
        after = self.counters()
        observed["store"] = {key: after[key] - before[key] for key in tailscale.STORE_COUNTERS}
        rows[view.label] = observed
        if observed["store"]["storeErrors"]:
            raise navigation.CandidateFailure(f"the asset-changed worktree reported store errors: {observed['store']}")
        status, reason = ("PASS", None) if observed["store"]["typeChecks"] > 0 else (
            "FAIL", "the worktree whose embedded asset changed between lifetimes restored its old artifacts")
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        return {"status": status, "reason": reason, "evidence": {"saved": saved, "contexts": rows,
                                                                  "changedAsset": ASSET}}

    def run(self):
        with restart.owned_runtime() as directory:
            self.directory = directory
            self.result["serviceEnvironment"] = {key: self.env.get(key) for key in ("GOTOOLCHAIN", "GOPROXY", "GOSUMDB",
                                                                                      "GOFLAGS")}
            with self.service(1) as owner:
                self.phase("concurrent", self.register, record=False)
                self.phase("concurrent", self.concurrent)
                self.phase("worktrees", self.worktrees)
                self.phase("intentionalFailure", self.intentional_failure)
                self.phase("assetChange", self.asset_change)
                self.phase("assetMissing", self.asset_missing)
                self.phase("controlAsset", self.control_asset)
                self.phase("nestedModule", self.nested_module)
                self.close_clients()
                saved = self.phase("restart", lambda: tailscale.drained_store(
                    scale_indexed_mcp.wait_for_saves(self.args, directory, self.env)), record=False)
            self.result["lifetimes"] = {"first": owner.record()}
            if self.cells.get("restart", {}).get("status") == "BLOCKED":
                return
            # The asset-only change between lifetimes; the worktree is disposable and is not restored.
            self.result["betweenLifetimes"] = {"changedAsset": ASSET}
            changed_byte(self.trees[ASSET_WORKTREE] / ASSET, BETWEEN_LIFETIMES_BYTE)
            with self.service(2) as owner:
                self.phase("restart", lambda: self.restart(saved))
            self.result["lifetimes"]["second"] = owner.record()


def in_story_order(bound):
    return {name: bound[name] for name in PROFILES if name in bound}


def bind_profiles(args, prepared, repository, work, system):
    bound, blocked = {}, {}
    for index, (scope_path, oracle_path) in enumerate(zip(args.scope, args.oracle, strict=True)):
        try:
            profile = bind_profile(args, prepared, repository, scope_path.resolve(strict=True),
                                   oracle_path.resolve(strict=True), work / f"profile-{index}")
        except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as error:
            blocked[str(scope_path)] = {"reason": str(error)}
            continue
        if profile.name in bound:
            raise ValueError(f"the profile {profile.name} was supplied twice")
        bound[profile.name] = profile
    for name in PROFILES:
        if name not in bound:
            blocked.setdefault(name, {"reason": "not supplied or not bound", "remedy": remedy(name)})
    bound = in_story_order(bound)
    rows = {name: {"analysisTarget": profile.spec["target"], "tags": profile.spec["tags"],
                   "mode": "host-target analysis" if profile.spec["target"] == system["target"]
                   else "cross-target analysis", "execution": "none", "nativePreflight": profile.preflight,
                   "embedded": profile.embedded, "packages": profile.packages,
                   "selectedGoFiles": len(profile.files), "goVersion": profile.version,
                   "scopeSHA256": scale.digest(profile.scopePath), "oracleSHA256": scale.digest(profile.oraclePath)}
            for name, profile in bound.items()}
    cell = {"status": "BLOCKED" if blocked else "PASS",
            "reason": "; ".join(f"{name}: {row['reason']}" for name, row in blocked.items()) or None,
            "evidence": {"host": system, "profiles": rows, "blocked": blocked}}
    return bound, cell


def module_caches(bound):
    caches = {name: profile.ownCache for name, profile in bound.items()}
    caches.update(shared=next(iter(bound.values())).cache)
    return caches


def verified_source(prepared, repository):
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    if source.get("corpus") != CORPUS or source.get("revision") != REVISION:
        raise Blocked("the prepared source is not the pinned Hugo revision")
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
        result["system"] = {"error": f"{type(error).__name__}: {error}"}
    recipes = check_catalog()
    git_env = verified_source(prepared, repository)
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
                raise Blocked("no prepared Hugo profile passed its offline preflight; " + remedy("default"))
            problem = prometheus.warm_samples_problem(bound, args.warm_repeats, BUDGETED_PROFILES)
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
            base = prometheus.base_commit(repository, REVISION, git_env, args.timeout)
            names = sorted({checkout for checkout, name in WORKTREE_CONTEXTS if name in bound})
            trees = stack.enter_context(tailscale.worktrees(repository, base, names, work / "trees", git_env,
                                                            args.timeout, cleanup))
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the {name} worktree differs from the checkout the oracles saw")
            result["checkouts"]["base"] = base
            extras = {}
            result["stage"] = "oracle diagnostics"
            try:
                extras["nestedGoFiles"] = nested_go_files(repository)
            except OSError as error:
                extras["nestedReason"] = str(error)
            if EDITED_WORKTREE in trees and {EDITED_PROFILE, BYSTANDER} <= bound.keys():
                try:
                    extras["failureOracle"] = oracle_failure_states(args, trees[EDITED_WORKTREE],
                                                                    bound[EDITED_PROFILE], bound[BYSTANDER])
                except (OSError, ValueError, subprocess.SubprocessError) as error:
                    extras["failureOracleReason"] = str(error)
            if ASSET_WORKTREE in trees and ASSET_PROFILE in bound:
                try:
                    extras["missingOracle"] = oracle_missing_states(args, trees[ASSET_WORKTREE], bound[ASSET_PROFILE])
                except (OSError, ValueError, subprocess.SubprocessError) as error:
                    extras["missingOracleReason"] = str(error)
            result["preAgent"] = dict(extras)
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
    cells = result["cells"]
    if "checkouts" not in cells:
        observed = dict(result["checkouts"])
        # The asset worktree changed between lifetimes on purpose; it is disposable and judged by the restart cell.
        observed["worktrees"] = {name: digest for name, digest in (observed.get("worktrees") or {}).items()
                                 if name != ASSET_WORKTREE or "betweenLifetimes" not in result}
        cells["checkouts"] = tailscale.checkouts_verdict(observed)
    sdk["toolchainModules"]["after"] = {name: tailscale.toolchain_modules(cache)
                                        for name, cache in module_caches(bound).items()}
    sdk["sdkSHA256After"] = scale.digest(args.go)
    sdk["serviceEnvironment"] = result.get("serviceEnvironment") or {}
    status, reason = tailscale.sdk_verdict(sdk)
    cells["sdk"] = {"status": status, "reason": reason, "evidence": sdk}
    concurrent = (cells.get("concurrent") or {}).get("evidence", {}).get("profiles", {})
    product = {name: {"oracle": bound[name].expected, "product": row["answers"]} for name, row in concurrent.items()}
    status, reason = implementations_verdict(product, recipes) if product else ("BLOCKED", "no product answers")
    cells["implementations"] = {"status": status, "reason": reason, "evidence": {
        name: {arm: definition_file(row[arm], DEPLOY_QUERY) for arm in ("oracle", "product")}
        for name, row in product.items()}}
    recoveries = {cell: (cells.get(cell) or {}).get("evidence") for cell in RECOVERY_CASES}
    worst, missing = worst_metrics(concurrent, recoveries)
    status, reason = performance_verdict(worst, args.budget, scale.digest(args.broker),
                                         datetime.fromisoformat(result["startedAt"]), missing)
    cells["performance"] = {"status": status, "reason": reason,
                            "evidence": {"measured": worst, "budget": args.budget} if worst else {}}
    refusals = []
    for cell in ("intentionalFailure", "assetMissing"):
        refusals += list((((cells.get(cell) or {}).get("evidence") or {}).get("refusals") or {}).values())
    result["probes"] = {"acceptedByProfile": {name: row["probes"]["accepted"] for name, row in concurrent.items()},
                        "refused": sum(1 for row in refusals if isinstance(row, dict) and row.get("outcome") == "REFUSED"),
                        "fallbacks": sum(1 for row in refusals if isinstance(row, dict) and row.get("fallback")),
                        "navigation": "indexed; hybrid clients are used for refusals and native diagnostics"}


# Oracle-only calibration.


RECOVERY_NOTE = ("one resident private gopls serves deploy on the deploy worktree while both profiles' private gopls "
                 "stay loaded on the prepared checkout; it returns the frozen answers, is told about the type error "
                 "through workspace/didChangeWatchedFiles and must publish it, the sampled processes get the "
                 "candidate's bounded quiet wait, and it is told about the restore the same way; the time runs from "
                 "the restore to the end of the first complete pass with every frozen answer")


@contextmanager
def oracle_client(args, profile, root, build, trace):
    env = dict(profile.env, GOCACHE=str(build))
    scope = tailscale.checkout_scope(profile, profile.repository, root)
    options = {"buildFlags": ["-tags=" + ",".join(profile.spec["tags"])],
               "directoryFilters": list(profile.spec["directoryFilters"])}
    with tailscale.private_gopls(args, env, root, trace.tree) as (pid, peer):
        trace.call("initialize", peer.initialize, root, options=options)
        yield SimpleNamespace(pid=pid, peer=peer, ask=lambda trace: {
            query["id"]: navigation.query(peer, root, query, scope, profile.files, trace) for query in profile.queries})


def oracle_navigation(args, bound, repository, build, processes):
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
    while True:
        try:
            message = peer.receive(deadline)
        except TimeoutError as error:
            raise Blocked("the resident private gopls did not publish the frozen deploy type error") from error
        parameters = message.get("params") or {}
        if message.get("method") == "textDocument/publishDiagnostics" and oracle.location_path(parameters) == path:
            for item in parameters["diagnostics"]:
                if (item.get("severity") == 1 and item["range"]["start"]["line"] == line
                        and UNDEFINED in item["message"]):
                    return {key: item[key] for key in ("message", "range", "severity")}
        peer.observe(message)


def oracle_recoveries(args, profile, root, build, running):
    path = root / EDITED_FILE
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
                checked = native_check(args, root, prometheus.tagged_env(dict(profile.env, GOCACHE=str(build)),
                                                                         profile.spec["tags"]), EDITED_FILE, UNDEFINED)
                if not checked["marker"]:
                    raise Blocked("gopls check did not confirm the frozen deploy type error")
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
            raise Blocked("the oracle edit did not restore the deploy worktree")
        row = {"edited": edited, "restoredAtMs": trace.millis(restored), "answeredAtMs": trace.millis(answered),
               "recoveryMs": (answered - restored) / 1e6, "rejectedPasses": attempts, "runningOracles": len(loaded),
               "runtime": trace.record()}
    return {"intentionalFailure": row}, {"loaded": sorted(loaded.values()), "runtime": start.record()}


def calibrated_values(samples):
    values, missing = worst_metrics(samples.get("navigation", {}), samples.get("recovery", {}))
    if missing:
        raise Blocked("the calibration did not measure " + ", ".join(missing))
    return values


def calibrate(args, work, result):
    result["candidateSHA256"] = scale.digest(args.broker)
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    result["system"] = dict(runtime.observed_system(args.go, repository), goVersion=scale.run(args.go, "version"))
    check_catalog()
    git_env = verified_source(prepared, repository)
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
        problem = prometheus.warm_samples_problem(bound, args.warm_repeats, BUDGETED_PROFILES)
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
        result["loadBefore"] = tailscale.load_average()
        result["recoveryMethod"] = {"resident": EDITED_PROFILE, "pollSeconds": tailscale.POLL_SECONDS,
                                    "note": RECOVERY_NOTE}
        with ExitStack() as oracles:
            result["stage"] = "navigation"
            samples["navigation"], running = oracle_navigation(args, bound, repository, build, oracles)
            result["stage"] = "worktrees"
            base = prometheus.base_commit(repository, REVISION, git_env, args.timeout)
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
        with tempfile.TemporaryDirectory(prefix="si-hugo-calibration-", ignore_cleanup_errors=True) as directory:
            calibrate(args, Path(directory).resolve(), result)
        result["measured"] = calibrated_values(result["samples"])
        result.update(status="PASS", stage="complete")
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result["reason"] = str(error)
    except Exception as error:  # A malformed reply must still leave a result file.
        result["reason"] = f"{type(error).__name__}: {error}"
    result.setdefault("candidateSHA256", safe_digest(args.broker))
    profile_catalog = safe_entry_digest(profiles.PROFILES)
    query_catalog = safe_entry_digest(oracle.ACCEPTANCE_QUERIES)
    result.update(tool={"name": "acceptance_hugo.py", "mode": "calibrate", "driverSHA256": safe_digest(Path(__file__))},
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
                        help="prepared Hugo source (repository/, source.json)")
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
    overwritten = prometheus.overwritten_inputs(args)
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
        with tempfile.TemporaryDirectory(prefix="si-hugo-", ignore_cleanup_errors=True) as directory:
            run(args, Path(directory).resolve(), result)
        result["stage"] = "complete"
    except navigation.CandidateFailure as error:
        result.update(reason=str(error), productFailure=True)
    except restart.Blocked as error:
        result["reason"] = str(error)
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result.update(reason=str(error), productFailure=unexpected_status(result) == "FAIL")
    except Exception as error:  # A malformed reply must still leave a result file.
        result.update(reason=f"{type(error).__name__}: {error}", productFailure=unexpected_status(result) == "FAIL")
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
