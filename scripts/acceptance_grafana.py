"""Qualify Grafana's 44-module polyglot workspace under frontend watcher noise (#244).

Grafana commits a go.work with 44 modules, a separately selectable logger
module in pkg/infra/log, generated wiring in pkg/server/wire_gen.go and a large
TypeScript frontend under public/. The driver binds three campaign profiles,
each with its independent private gopls oracle: the committed workspace, the
same workspace with public/app/features excluded by a directory filter, and
pkg/infra/log alone with GOWORK off. One daemon serves them on the read-only
prepared checkout and on two disposable worktrees: clean attach and warm
rounds with at least 100 alternating batches, a frozen burst of 1,000 create,
write, rename and delete events on frontend-like files in the excluded
directory under each workspace scope, atomic Go edits in the root module and
in pkg/infra/log saved during a third burst, the atomic replacement, rename
and deletion of the generated file, a Go fixture in the excluded directory
that a profile update includes again, an idle settle after every client
detached, and a cache-preserving restart. The binding, result and budget
rules are those of acceptance_hugo.py and acceptance_prometheus.py, whose
helpers this driver reuses; each acceptance criterion of #244 is reduced from
named cells.

With --calibrate the driver never starts goplsd. It measures the budgeted
metrics with each profile's independent private gopls on the same prepared
inputs, replays the same burst around the root edit, and freezes the
performance budget for the candidate digest.
"""

import argparse
from collections import Counter
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import random
import subprocess
import sys
import tempfile
import threading
import time
from types import SimpleNamespace

import acceptance_guard as guard
import acceptance_hugo as hugo
import acceptance_navigation as navigation
import acceptance_overlays as overlays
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


CORPUS = "grafana"
REVISION = "560afb4f431b1979ec4d804a0e1be2ed48cc4090"
TARGET = "linux/amd64"
COMMITTED, FILTERED, LOGGER = "committed-workspace", "filtered-workspace", "logger-module"
PROFILES = (COMMITTED, FILTERED, LOGGER)
WORKSPACE_PROFILES = (COMMITTED, FILTERED)
MODULE_COUNT = 44
LOGGER_ROOT = "pkg/infra/log"
ROOTS = {COMMITTED: ".", FILTERED: ".", LOGGER: LOGGER_ROOT}
# The declared non-Go directory: TypeScript only at the pinned revision, and the filtered profile's exclusion.
EXCLUDED = "public/app/features"
FILTERS = {COMMITTED: [], FILTERED: ["-" + EXCLUDED], LOGGER: []}
# Both workspace profiles declare a 768 MiB broker inventory budget; the logger module keeps the default.
INVENTORY_BYTES = 768 << 20
INVENTORY_LIMITS = {COMMITTED: INVENTORY_BYTES, FILTERED: INVENTORY_BYTES, LOGGER: None}
WORKSPACE_DEFINITIONS = {"settings-workspace-logger": ["checkout", "pkg/infra/log/log.go"],
                         "server-generated-routes-loader": ["checkout", "pkg/server/wire_gen.go"]}
DEFINITION_FILES = {COMMITTED: WORKSPACE_DEFINITIONS, FILTERED: WORKSPACE_DEFINITIONS,
                    LOGGER: {"logger-constructor": ["checkout", "log.go"]}}
REPOSITORY = tailscale.REPOSITORY
# The edits worktree carries the default-scope burst, the Go edits and the generated file; the scope worktree
# carries the filtered burst and the excluded fixture. The committed profile attaches to the scope worktree only
# for the fixture, so no unfiltered context watches the filtered burst.
EDITS, SCOPE = "edits", "scope"
WORKTREE_CONTEXTS = ((EDITS, COMMITTED), (EDITS, LOGGER), (SCOPE, FILTERED))

# The frozen burst.
NOISE_DIRECTORY = f"{EXCLUDED}/goplsd-noise"
NOISE_EVENTS, NOISE_SEED, NOISE_FILES = 1000, 244, 48
NOISE_INTERVAL_MS = 50
NOISE_KINDS = ("create", "write", "rename", "delete")
NOISE_SUFFIXES = (".tsx", ".ts", ".scss", ".json", ".md")
# Complete probe passes timed before a burst, as its quiet latency baseline.
QUIET_PASSES = 3
# The burst holds before these events while an edit is saved, so each edit lands at the same place in every replay.
ROOT_EVENT, LOG_EVENT = 300, 600

# The Go edits: one new declaration line before the edited symbol, which also adds a reference to it.
SETTINGS_FILE, LOG_FILE = "pkg/setting/setting.go", "pkg/infra/log/log.go"
ROOT_QUERY, LOG_QUERY = "settings-constructor", "logger-constructor"
CROSS_MODULE_QUERY = "settings-workspace-logger"
ROOT_NAME, LOG_NAME = "goplsdGrafanaRootEdit", "goplsdGrafanaLogEdit"
GENERATED_FILE, ROUTES_FILE = "pkg/server/wire_gen.go", "pkg/server/routes_loader.go"
GENERATED_QUERY, GENERATED_TOKEN = "server-generated-routes-loader", "InitializeCloudRoutesLoader"
GENERATED_NAME = "goplsdGrafanaGeneratedEdit"
# gopls reports a call to a function that no selected file declares as "undefined: NAME".
MISSING_GENERATED = f"undefined: {GENERATED_TOKEN}"
MOVED_SUFFIX = ".goplsd-moved"

# The excluded fixture and the selected package that imports it.
MODULE_PATH = "github.com/grafana/grafana"
LOG_PACKAGE = f"{MODULE_PATH}/{LOGGER_ROOT}"
FIXTURE_DIRECTORY = f"{EXCLUDED}/goplsdacceptance"
FIXTURE_FILE = f"{FIXTURE_DIRECTORY}/fixture.go"
FIXTURE_PACKAGE = f"{MODULE_PATH}/{FIXTURE_DIRECTORY}"
CONSUMER_DIRECTORY = "pkg/goplsdacceptanceconsumer"
CONSUMER_FILE = f"{CONSUMER_DIRECTORY}/consumer.go"
CONSUMER_SOURCE = ("// Package goplsdacceptanceconsumer is a disposable selected package that imports the excluded "
                   "fixture.\npackage goplsdacceptanceconsumer\n\n"
                   f'import "{FIXTURE_PACKAGE}"\n\nvar Consumer = goplsdacceptance.Logger0\n').encode()
REINCLUDED = [*FILTERS[FILTERED], "+" + FIXTURE_DIRECTORY]
REFUSAL_QUERY = ROOT_QUERY

# Idle unleased keepers expire after the TTL; the margin covers the eviction tick.
IDLE_MARGIN_SECONDS = 120
SETTLE_SAMPLE_SECONDS = 30
SETTLED_FIELDS = ("contexts", "clients", "editors", "pending", "active", "queued", "closing")
CONTEXT_COUNTERS = ("checkoutWakeups", "observedUpdates", "indexedInventoryScans", "indexedProofAttempts", "physicalWatches",
                    "inventoryFiles", "inventoryBytes")
MANAGER_COUNTERS = ("deliveries", "freshnessFailures", "watcherFailures", "indexedInventoryScans",
                    "indexedInventorySeeds", "indexedProofAttempts", "restarts")

LOAD_FAILURE, TRANSIENT = tailscale.LOAD_FAILURE, tailscale.TRANSIENT
NAVIGATION_METRICS = tailscale.NAVIGATION_METRICS
RECOVERY_CASES = ("noiseEdits",)
BUDGET_METRICS = (*NAVIGATION_METRICS, "recoveryMs")
BUDGETED_PROFILES = PROFILES
CELLS = ("profiles", "sdk", "concurrent", "worktrees", "noiseDefault", "noiseFiltered", "noiseEdits",
         "generatedFile", "excludedFixture", "settle", "restart", "checkouts", "performance")
# Each acceptance criterion of #244 and the cells whose evidence decides it.
CRITERIA = {
    "editsNeverLost": ("noiseEdits", "generatedFile"),
    "excludedScope": ("concurrent", "excludedFixture"),
    "noiseWithoutTypeChecks": ("noiseDefault", "noiseFiltered"),
    "boundedRecovery": ("noiseDefault", "noiseFiltered", "noiseEdits", "settle", "performance"),
    "oracleAgreement": ("concurrent", "worktrees", "noiseEdits", "generatedFile", "excludedFixture", "restart"),
    "checkoutPaths": ("concurrent", "worktrees", "checkouts"),
    "measuredLifecycle": ("concurrent", "noiseEdits", "generatedFile", "restart", "performance"),
    "perCellEvidence": CELLS,
}

Blocked = tailscale.Blocked
combine, isolation_problem, refusal_verdict = tailscale.combine, tailscale.isolation_problem, tailscale.refusal_verdict
retired_verdict, cell_status, product_phase = tailscale.retired_verdict, tailscale.cell_status, tailscale.product_phase
evidence_failure, unexpected_status, safe_digest = (tailscale.evidence_failure, tailscale.unexpected_status,
                                                    tailscale.safe_digest)
git_environment, difference = tailscale.git_environment, hugo.difference


def remedy(name):
    return (f"prepare it with `shared_index_oracle.py prepare-profile --prepared PREPARED --profile {name} "
            "--native-preflight --go GO --directory NEW_DIRECTORY`, capture its oracle with `shared_index_oracle.py "
            "campaign-oracle` over the recorded query IDs, and pass both with --scope and --oracle")


def check_catalog():
    """Require the pinned catalogs to hold the three profiles and the probes this story edits.

    Returns the recipes and the 44 workspace modules in catalog order.
    """
    catalog = {query["id"]: query for query in profiles.corpus_queries(CORPUS)}
    for name in (ROOT_QUERY, LOG_QUERY, GENERATED_QUERY):
        if name not in catalog or set(catalog[name]["operations"]) != {"definition", "references"}:
            raise ValueError(f"the Grafana query catalog lacks the definition and references probe {name}")
    recipes, modules = {}, None
    for name in PROFILES:
        recipe, listed, selected = profiles.load_recipe({"corpus": CORPUS}, name)
        workspace = name in WORKSPACE_PROFILES
        if (recipe["target"] != TARGET or recipe["tags"] or recipe["cgo"] or recipe["moduleMode"] != "readonly"
                or recipe["indexTests"] is not True or recipe["root"] != ROOTS[name]
                or recipe["workspace"] != ("committed" if workspace else "off")
                or recipe["selection"] != ("main-modules" if workspace else "anchor-packages")
                or recipe.get("directoryFilters", []) != FILTERS[name]
                or recipe.get("maxInventoryBytes") != INVENTORY_LIMITS[name]
                or recipe.get("definitionFiles") != DEFINITION_FILES[name]
                or recipe.get("indexedRefusals") or recipe.get("hybridRefusals")):
            raise ValueError(f"the pinned {name} profile differs from the noise and scope story")
        ids = {query["id"] for query in selected}
        if workspace:
            if (len(listed) != MODULE_COUNT or listed[0] != "." or LOGGER_ROOT not in listed
                    or modules not in (None, listed)
                    or not {ROOT_QUERY, LOG_QUERY, GENERATED_QUERY, CROSS_MODULE_QUERY} <= ids):
                raise ValueError(f"the pinned {name} profile does not select the {MODULE_COUNT} workspace modules")
            modules = listed
        elif listed != [LOGGER_ROOT] or LOG_QUERY not in ids:
            raise ValueError(f"the pinned {name} profile does not select {LOGGER_ROOT} alone")
        recipes[name] = recipe
    return recipes, modules


# The frozen burst.


def noise_plan(seed=NOISE_SEED, events=NOISE_EVENTS, limit=NOISE_FILES):
    """The frozen burst: exactly events create, write, rename and delete operations on frontend-like files.

    At most limit files exist at once, and the last operations delete every
    file still present, so a complete replay leaves its directory empty.
    """
    rng = random.Random(seed)
    live, plan, serial = [], [], 0

    def fresh():
        nonlocal serial
        serial += 1
        return f"noise-{serial:04d}{rng.choice(NOISE_SUFFIXES)}"

    def content(name):
        value = rng.randrange(1 << 30)
        suffix = Path(name).suffix
        if suffix == ".scss":
            return f".goplsd-noise {{ order: {value}; }}\n"
        if suffix == ".json":
            return f'{{"goplsdNoise": {value}}}\n'
        if suffix == ".md":
            return f"# Noise {value}\n"
        return f"export const goplsdNoise = {value};\n"

    # A create costs two events with its final delete, a delete none: it replaces the final one.
    while (remaining := events - len(plan) - len(live)) > 0:
        choices = []
        if len(live) < limit and remaining >= 2:
            choices += ["create"] * 3
        if live:
            choices += ["write"] * 4 + ["rename"] * 2
        if len(live) > 1:
            choices += ["delete"] * 2
        kind = rng.choice(choices)
        if kind == "create":
            name = fresh()
            live.append(name)
            plan.append({"kind": kind, "name": name, "content": content(name)})
        elif kind == "write":
            name = rng.choice(live)
            plan.append({"kind": kind, "name": name, "content": content(name)})
        elif kind == "rename":
            index = rng.randrange(len(live))
            target = fresh()
            plan.append({"kind": kind, "name": live[index], "target": target})
            live[index] = target
        else:
            plan.append({"kind": kind, "name": live.pop(rng.randrange(len(live)))})
    plan.extend({"kind": "delete", "name": name} for name in sorted(live))
    return plan


def plan_summary(plan, interval_ms):
    kinds = Counter(event["kind"] for event in plan)
    return {"directory": NOISE_DIRECTORY, "seed": NOISE_SEED, "events": len(plan), "maxFiles": NOISE_FILES,
            "kinds": {kind: kinds[kind] for kind in NOISE_KINDS}, "intervalMs": interval_ms,
            "holds": {"rootEdit": ROOT_EVENT, "logEdit": LOG_EVENT},
            "editReplay": "indexed batches against private-gopls LSP answers",
            "sha256": hashlib.sha256(json.dumps(plan, sort_keys=True).encode()).hexdigest()}


def apply_noise(directory, event):
    """Apply one planned event in place, as frontend tools and file managers do."""
    path = directory / event["name"]
    if event["kind"] == "create":
        with path.open("x", encoding="utf-8") as stream:
            stream.write(event["content"])
    elif event["kind"] == "write":
        path.write_text(event["content"], encoding="utf-8")
    elif event["kind"] == "rename":
        path.rename(directory / event["target"])
    else:
        path.unlink()


class Burst:
    """Apply the frozen plan in one new directory from a thread, one event per interval.

    holds names event indexes before which the thread waits until the caller
    resumes it, so an edit is saved at the same place in every replay; the pace
    continues after a hold. The directory is created for the burst and removed
    with any leftover file when it ends.
    """

    def __init__(self, directory, plan, interval, holds=(), timeout=600):
        self.directory, self.plan, self.interval, self.timeout = directory, plan, interval, timeout
        self.holds = {index: (threading.Event(), threading.Event()) for index in holds}
        self.stop, self.done, self.ready = threading.Event(), threading.Event(), threading.Event()
        self.applied, self.error, self.started, self.ended, self.paused = 0, None, None, None, 0.0
        self.held, self.held_at = {}, {}
        self.thread = threading.Thread(target=self.run, name="grafana-noise", daemon=True)

    def __enter__(self):
        if self.directory.exists() or not self.directory.parent.is_dir():
            raise Blocked(f"the noise directory {self.directory.name} exists already or has no parent")
        self.directory.mkdir()
        self.thread.start()
        if 0 not in self.holds:
            self.ready.wait()
        return self

    def __exit__(self, kind, value, traceback):
        if kind is not None:
            self.stop.set()
        # A hold the caller never reached must not keep the thread waiting.
        for _, resumed in self.holds.values():
            resumed.set()
        self.thread.join()
        self.cleanup()
        return False

    def run(self):
        self.started = time.monotonic()
        try:
            for index, event in enumerate(self.plan):
                if self.stop.is_set():
                    break
                if index in self.holds:
                    reached, resumed = self.holds[index]
                    held = time.monotonic()
                    self.held_at[index] = held
                    reached.set()
                    if not resumed.wait(self.timeout):
                        self.error = f"the burst was not resumed before event {index}"
                        break
                    self.held[index] = (time.monotonic() - held) * 1000
                    self.paused += time.monotonic() - held
                    if self.stop.is_set():
                        break
                apply_noise(self.directory, event)
                self.applied = index + 1
                if index == 0:
                    self.ready.set()
                delay = self.started + self.paused + (index + 1) * self.interval - time.monotonic()
                if delay > 0:
                    self.stop.wait(delay)
        except OSError as error:
            self.error = scale.failure_reason(error)
        finally:
            self.ended = time.monotonic()
            self.ready.set()
            for reached, _ in self.holds.values():
                reached.set()
            self.done.set()

    def hold(self, index):
        """Wait until the burst stops before event index; a burst that ended or failed first blocks the caller."""
        reached, _ = self.holds[index]
        if not reached.wait(self.timeout) or self.error or self.applied != index or self.done.is_set():
            raise Blocked(f"the burst did not hold before event {index}: {self.error or 'it ended first'}")

    def resume(self, index):
        self.holds[index][1].set()

    def cleanup(self):
        if self.directory.is_dir():
            for path in self.directory.iterdir():
                path.unlink()
            self.directory.rmdir()

    def record(self):
        elapsed = (self.ended - self.started) * 1000 if self.started is not None and self.ended is not None else None
        return {"events": len(self.plan), "applied": self.applied, "intervalMs": self.interval * 1000,
                "elapsedMs": elapsed, "heldMs": {str(index): value for index, value in sorted(self.held.items())},
                "error": self.error}


def atomic_write(path, data):
    """Write data beside path and rename it over path, as an editor's atomic save does."""
    temporary = path.with_name(f".{path.name}.goplsd-save")
    temporary.write_bytes(data)
    os.replace(temporary, path)


# The edits and the expected answers they produce.


def insert_declaration(original, line, name, token, label):
    """Insert `var name = token` as a whole line before zero-based line, which must declare func token.

    Returns the new bytes and the column of token on the inserted line.
    """
    lines = original.split(b"\n")
    if not 0 <= line < len(lines) or not lines[line].startswith(f"func {token}(".encode()):
        raise Blocked(f"line {line + 1} of {label} does not declare func {token}")
    offset = sum(len(item) + 1 for item in lines[:line])
    prefix = f"var {name} = "
    return original[:offset] + f"{prefix}{token}\n".encode() + original[offset:], len(prefix)


def with_references(answers, target, spans):
    """Add spans to the references of every query that resolves to the same declaration as target."""
    definition = answers[target]["definition"]
    result = {}
    for query, operations in answers.items():
        row = dict(operations)
        if "references" in row and operations.get("definition") == definition:
            row["references"] = sorted([*row["references"], *spans])
        result[query] = row
    return result


def edited_answers(answers, relative, line, column, token, target):
    """The answers after `var NAME = token` is inserted at zero-based line of relative, which declares target."""
    span = ["checkout", relative, line, column, line, column + len(token)]
    return with_references(tailscale.shift_answers(answers, relative, line), target, [span])


def declaration_edit(root, query, name):
    """The edit that inserts a reference to the query's function on a new line before its declaration."""
    original = (root / query["file"]).read_bytes()
    _, position = oracle.query_point(root, query)
    data, column = insert_declaration(original, position["line"], name, query["token"], query["file"])
    return data, position["line"], column


def edit_plan(bound, root):
    """The frozen root and logger edits in one checkout and the answers each saved state must produce."""
    committed, logger = bound[COMMITTED], bound[LOGGER]
    queries = {query["id"]: query for query in committed.queries}
    root_data, root_line, root_column = declaration_edit(root, queries[ROOT_QUERY], ROOT_NAME)
    log_data, log_line, log_column = declaration_edit(root, queries[LOG_QUERY], LOG_NAME)
    root_token, log_token = queries[ROOT_QUERY]["token"], queries[LOG_QUERY]["token"]
    committed_root = edited_answers(committed.expected, SETTINGS_FILE, root_line, root_column, root_token, ROOT_QUERY)
    logger_file = Path(LOG_FILE).relative_to(LOGGER_ROOT).as_posix()
    return SimpleNamespace(
        root=root_data, log=log_data,
        committedRoot=committed_root,
        committedBoth=edited_answers(committed_root, LOG_FILE, log_line, log_column, log_token, LOG_QUERY),
        committedLog=edited_answers(committed.expected, LOG_FILE, log_line, log_column, log_token, LOG_QUERY),
        loggerLog=edited_answers(logger.expected, logger_file, log_line, log_column, log_token, LOG_QUERY),
        record={"root": {"file": SETTINGS_FILE, "line": root_line, "column": root_column, "declaration": ROOT_NAME,
                         "sha256": hashlib.sha256(root_data).hexdigest()},
                "log": {"file": LOG_FILE, "line": log_line, "column": log_column, "declaration": LOG_NAME,
                        "sha256": hashlib.sha256(log_data).hexdigest()}})


def generated_plan(profile, root):
    """The valid frozen variant of the generated file: a new reference before InitializeCloudRoutesLoader."""
    spans = profile.expected[GENERATED_QUERY]["definition"]
    if len(spans) != 1 or spans[0][:2] != ["checkout", GENERATED_FILE]:
        raise Blocked(f"the oracle does not resolve {GENERATED_QUERY} into one declaration in {GENERATED_FILE}")
    line = spans[0][2]
    original = (root / GENERATED_FILE).read_bytes()
    variant, column = insert_declaration(original, line, GENERATED_NAME, GENERATED_TOKEN, GENERATED_FILE)
    return SimpleNamespace(variant=variant, expected=edited_answers(profile.expected, GENERATED_FILE, line, column,
                                                                     GENERATED_TOKEN, GENERATED_QUERY),
                           record={"file": GENERATED_FILE, "line": line, "column": column,
                                   "declaration": GENERATED_NAME, "sha256": hashlib.sha256(variant).hexdigest()})


def fixture_lines(calls):
    return ["// Package goplsdacceptance is a disposable acceptance fixture in an excluded directory.",
            "package goplsdacceptance", "", f'import "{LOG_PACKAGE}"', "",
            *(f'var Logger{index} = log.New("goplsd-acceptance-{index}")' for index in range(calls))]


def fixture_source(calls):
    return ("\n".join(fixture_lines(calls)) + "\n").encode()


def fixture_spans(calls):
    """The references to log.New that the fixture adds once a scope selects it."""
    spans = []
    for number, text in enumerate(fixture_lines(calls)):
        if "log.New(" in text:
            column = text.index("log.New(") + len("log.")
            spans.append(["checkout", FIXTURE_FILE, number, column, number, column + len("New")])
    return spans


# Verdicts.


def noise_verdict(before, after):
    """Noise in a non-Go directory may not type-check any unchanged package again."""
    if not isinstance(before, dict) or not isinstance(after, dict):
        return "BLOCKED", "no artifact counters were recorded around the burst"
    if after["storeErrors"] != before["storeErrors"]:
        return "FAIL", "the artifact store reported errors during the burst"
    checks = after["typeChecks"] - before["typeChecks"]
    if checks:
        return "FAIL", f"the noise alone type-checked {checks} packages again"
    return "PASS", None


def edit_diagnostics_verdict(observed, oracle_states):
    """The edited files must have no errors in either private gopls or the native editor."""
    if not isinstance(oracle_states, dict) or any(
            (oracle_states.get(key) or {}).get("clean") is not True for key in ("committed", "logger")):
        return "BLOCKED", "private gopls did not check the frozen edits clean"
    for key in ("root", "log"):
        row = observed.get(key)
        if not isinstance(row, dict) or type(row.get("clean")) is not bool:
            return "BLOCKED", f"no native diagnostics were recorded for the {key} edit"
        if not row["clean"]:
            return "FAIL", f"native diagnostics report an error after the valid {key} edit"
    return "PASS", None


def generated_verdict(cases, oracle_states):
    """Each way of removing the generated file reports the frozen error natively and clears it once restored."""
    verdicts = []
    for name in ("renamed", "deleted"):
        row = cases.get(name)
        if not isinstance(row, dict):
            return "BLOCKED", f"the {name} case was not recorded"
        status, reason = hugo.diagnostics_verdict(row.get("diagnostics") or {}, oracle_states, marker_key="missing",
                                                  unaffected=())
        verdicts.append((status, f"{name}: {reason}" if reason else None))
    return combine(*verdicts)


def settle_verdict(detached, settled):
    """After the idle TTL and its margin no context, client, editor or request may remain.

    Backend processes have no documented idle exit, so they are recorded and
    may not grow while every client is detached.
    """
    fields = (*SETTLED_FIELDS, "backends")
    if (not isinstance(detached, dict) or not isinstance(settled, dict)
            or any(type(row.get(key)) is not int for row in (detached, settled) for key in fields)):
        return "BLOCKED", "the service did not report its contexts, requests and backends"
    held = [f"{key}={settled[key]}" for key in SETTLED_FIELDS if settled[key]]
    if held:
        return "FAIL", "after the idle TTL and its margin the service still holds " + ", ".join(held)
    if settled["backends"] > detached["backends"]:
        return "FAIL", f"backend processes grew from {detached['backends']} to {settled['backends']} while idle"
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


def performance_verdict(measured, budget, candidate, started, missing_rows=(), plan=None):
    if budget is None:
        return "BLOCKED", ("no frozen Grafana performance budget; freeze one from an oracle-only calibration before "
                           "candidate timing and pass it with --budget")
    if plan is not None and budget.get("noisePlan") != plan:
        return "BLOCKED", "the frozen budget was calibrated for a different noise plan or interval"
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


def latency(recorded):
    """Request latency of every answered navigation operation in one trace."""
    rows = [row for row in recorded["operations"]
            if row["status"] == "returned" and row["operation"] in runtime.NAVIGATION_OPERATIONS]
    return {operation: scale.stats([row["elapsedMs"] for row in rows if row["operation"] == operation])
            for operation in runtime.NAVIGATION_OPERATIONS}


def flat_index(index):
    """The numeric index counters, with the miss reasons and stage times flattened."""
    flat = {key: value for key, value in index.items() if type(value) is int}
    for group in ("missReasons", "stageNanos"):
        for key, value in (index.get(group) or {}).items():
            if type(value) is int:
                flat[f"{group}.{key}"] = value
    return flat


def overhead_difference(before, after):
    """Record coalesced checkout watcher wakeups, publication, scans, and loads separately."""
    context = difference(before["context"], after["context"])
    manager = difference(before["manager"], after["manager"])
    index = difference(before["index"], after["index"])
    return {"watcherWakeups": context.get("checkoutWakeups", 0),
            "publishedUpdatesAfterWakeup": context.get("observedUpdates", 0),
            "inventoryScans": {"context": context.get("indexedInventoryScans", 0),
                               "service": manager.get("indexedInventoryScans", 0)},
            "packageLoads": index.get("metadataJobs", 0), "metadataReuses": index.get("metadataReuses", 0),
            "typeChecks": index.get("typeChecks", 0), "watcherFailures": manager.get("watcherFailures", 0),
            "freshnessFailures": manager.get("freshnessFailures", 0),
            "changed": {"context": context, "service": manager, "index": index}}


# Binding.


def module_root(profile, checkout):
    return checkout if profile.relativeRoot == "." else checkout / profile.relativeRoot


def profile_scope(profile, repository, checkout):
    """The scope of one profile in one checkout: its module root, and the checkout around a nested root."""
    root = module_root(profile, checkout)
    roots = {"checkout": root} if root == checkout else {"checkout": root, "repository": checkout}
    scope = oracle_test_scope.Scope(roots, profile.fixed)
    scope.selected_aliases = tailscale.rebind_aliases(profile.aliases, repository, checkout)
    return scope


def scope_problem(name, spec, repository, modules):
    """Why a prepared scope is not the pinned profile over the prepared checkout, or None."""
    workspace = name in WORKSPACE_PROFILES
    original = spec.get("original") or {}
    root = repository if ROOTS[name] == "." else (repository / ROOTS[name]).resolve()
    wanted = {"checkout": str(root)} if root == repository else {"checkout": str(root), "repository": str(repository)}
    roots = {identity: str(Path(value).resolve()) for identity, value in (original.get("roots") or {}).items()}
    if roots != wanted:
        return f"its roots are {sorted(roots)} at other paths"
    selected = original.get("workspace")
    if workspace and (selected in (None, "off") or Path(selected).resolve() != repository / "go.work"):
        return "it does not select the prepared checkout's committed go.work"
    if not workspace and selected != "off":
        return "it does not turn GOWORK off"
    patterns = profiles.package_patterns({Path(module) for module in modules}) if workspace else ["./..."]
    if original.get("patterns") != patterns:
        return "it does not select the pinned packages"
    if (spec.get("target") != TARGET or spec.get("tags") != [] or spec.get("cgo") is not False
            or spec.get("moduleMode") != "readonly" or spec.get("indexTests") is not True):
        return "its build profile differs"
    if spec.get("directoryFilters") != FILTERS[name]:
        return f"its directory filters are {spec.get('directoryFilters')!r}, not {FILTERS[name]!r}"
    if spec.get("maxInventoryBytes") != INVENTORY_LIMITS[name]:
        return f"its inventory budget is {spec.get('maxInventoryBytes')!r}, not {INVENTORY_LIMITS[name]!r}"
    if spec.get("indexedRefusals") or spec.get("hybridRefusals"):
        return "it preregisters refusals"
    return None


def workspace_preflight(go, root, env, modules, timeout, *, scratch):
    """Check offline that goplsd's attach preflight can load every workspace module of one checkout.

    It runs what the product runs: the module graph listing when a module or
    the workspace declares a local replacement, then `go list -e -json ./...`
    in each workspace module. A failure names the command.
    """
    offline = dict(prometheus.workspace_env(env, root), **oracle_test_scope.OFFLINE, GOVCS="*:off")
    directory = Path(tempfile.mkdtemp(prefix="preflight-", dir=scratch))
    try:
        graph = profiles.prepare_module_metadata(go, directory, root, root, list(modules), offline, offline, timeout,
                                                 test_excluded=False)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        return {"status": "BLOCKED", "reason": f"offline `go list -m -json all` failed: {error}"}
    command = ["list", "-e", "-json=ImportPath,Error,DepsErrors,Incomplete", "-tags=", "./..."]
    counts, broken = {}, []
    for module in modules:
        try:
            rows = list(oracle_test_scope.go_json(go, command, Path(root) / module, offline, timeout,
                                                  "offline native package inputs"))
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            return {"status": "BLOCKED", "reason": f"offline `go list -e -json ./...` failed in {module}: {error}"}
        broken += sorted(row.get("ImportPath") or "?" for row in rows if not row.get("ImportPath") or row.get("Error")
                         or row.get("DepsErrors") or row.get("Incomplete"))
        counts[module] = len(rows)
    if broken or not any(counts.values()):
        return {"status": "BLOCKED",
                "reason": "incomplete native package metadata: " + ", ".join(broken[:5] or ["none"])}
    return {"status": "PASS", "packagesByModule": counts, "emptyModules": sorted(key for key, count in counts.items()
                                                                                 if not count),
            "moduleGraph": "not listed: no local replacement" if graph is None else graph}


def native_preflight(go, repository, name, env, modules, timeout, scratch):
    if name in WORKSPACE_PROFILES:
        return workspace_preflight(go, repository, env, modules, timeout, scratch=scratch)
    return tailscale.native_preflight(go, repository / LOGGER_ROOT, env, [], timeout, scratch=scratch, tests=True)


def bind_profile(args, prepared, repository, scope_path, oracle_path, work, modules):
    """Bind one prepared scope to its oracle and check its offline native inputs before any agent starts."""
    spec = json.loads(scope_path.read_text(encoding="utf-8"))
    record = json.loads(oracle_path.read_text(encoding="utf-8"))
    name = spec.get("profileID")
    if name not in PROFILES:
        raise Blocked(f"the scope names profile {name!r}, which is not part of this story")
    _, queries = restart.verify_inputs(args, record, prepared, scope_path)
    problem = scope_problem(name, spec, repository, modules)
    if problem:
        raise Blocked(f"the {name} scope is not the pinned profile over the prepared checkout: {problem}")
    if record["analysisTarget"] != spec["target"] or record["indexTests"] is not spec["indexTests"]:
        raise Blocked(f"the {name} oracle reports a different source profile")
    prometheus.selection_problem(name, record["answers"], profiles.load_recipe({"corpus": CORPUS}, name)[2])
    navigation.verify_definition_files(DEFINITION_FILES[name], record["answers"])
    relative = ROOTS[name]
    if relative != ".":
        # Query files are relative to the selected root, as the oracle asked them.
        for query in queries:
            query["file"] = Path(query["file"]).relative_to(relative).as_posix()
    work.mkdir()
    (work / "environment").mkdir()
    env, fixed = oracle.campaign_environment(args.go, spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(spec["original"], env, work / "build")
    version = scale.run(args.go, "env", "GOVERSION", env=env, timeout=args.timeout)
    preflight = native_preflight(args.go, repository, name, env, modules, args.timeout, work)
    if preflight["status"] != "PASS":
        raise Blocked(f"{name} lacks complete offline native inputs ({preflight['reason']}); {remedy(name)}")
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(args.go, roots["checkout"], dict(env, GOCACHE=str(work / "scope-build")),
                                       patterns, spec["tags"], args.timeout, tests=True)
    files = scope.selected_sources(packages, True)
    inactive = [query["id"] for query in queries if scope.identify(roots["checkout"] / query["file"]) not in files]
    if inactive:
        raise Blocked(f"the {name} selection omits query sources: {', '.join(inactive)}")
    cache = Path(spec["moduleCache"]).resolve(strict=True)
    return SimpleNamespace(name=name, spec=spec, record=record, queries=queries, expected=record["answers"], env=env,
                           fixed=fixed, patterns=patterns, files=files, version=version, cache=cache, ownCache=cache,
                           aliases=dict(scope.selected_aliases), preflight=preflight, packages=len(packages),
                           scopePath=scope_path, oraclePath=oracle_path, work=work,
                           profile=tailscale.navigation_profile(spec), relativeRoot=relative)


def filter_scope(bound):
    """Compare the filtered workspace with the committed one; the filter may drop only files below EXCLUDED.

    Equal oracle answers show that no selected module or probe was filtered
    away; any other difference blocks the filtered profile.
    """
    if not {COMMITTED, FILTERED} <= bound.keys():
        return {"compared": False}
    committed, filtered = bound[COMMITTED], bound[FILTERED]
    removed = sorted(committed.files - filtered.files)
    below = [item for item in removed if item[0] == "checkout" and item[1].startswith(EXCLUDED + "/")]
    outside = [f"{root}:{relative}" for root, relative in removed if (root, relative) not in below]
    outside += [f"{root}:{relative}" for root, relative in sorted(filtered.files - committed.files)]
    row = {"compared": True, "committedFiles": len(committed.files), "filteredFiles": len(filtered.files),
           "removedBelowFilter": len(below),
           "patternsEqual": committed.spec["original"]["patterns"] == filtered.spec["original"]["patterns"],
           "answersEqual": committed.expected == filtered.expected}
    if outside:
        row["problem"] = f"the filter changes selected files outside {EXCLUDED}: " + ", ".join(outside[:5])
    elif not row["patternsEqual"]:
        row["problem"] = "the filtered profile selects other workspace modules than the committed one"
    elif not row["answersEqual"]:
        row["problem"] = "the filtered oracle answers differently from the committed oracle"
    return row


def in_story_order(bound):
    return {name: bound[name] for name in PROFILES if name in bound}


def bind_profiles(args, prepared, repository, work, system, modules):
    bound, blocked = {}, {}
    for index, (scope_path, oracle_path) in enumerate(zip(args.scope, args.oracle, strict=True)):
        try:
            profile = bind_profile(args, prepared, repository, scope_path.resolve(strict=True),
                                   oracle_path.resolve(strict=True), work / f"profile-{index}", modules)
        except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as error:
            blocked[str(scope_path)] = {"reason": scale.error_text(error)}
            continue
        if profile.name in bound:
            raise ValueError(f"the profile {profile.name} was supplied twice")
        bound[profile.name] = profile
    scope = filter_scope(bound)
    if scope.get("problem"):
        blocked[FILTERED] = {"reason": scope["problem"]}
        bound.pop(FILTERED)
    for name in PROFILES:
        if name not in bound:
            blocked.setdefault(name, {"reason": "not supplied or not bound", "remedy": remedy(name)})
    bound = in_story_order(bound)
    rows = {name: {"analysisTarget": profile.spec["target"], "root": profile.relativeRoot,
                   "workspace": "committed" if name in WORKSPACE_PROFILES else "off",
                   "directoryFilters": profile.spec["directoryFilters"],
                   "maxInventoryBytes": profile.spec.get("maxInventoryBytes"),
                   "mode": "host-target analysis" if profile.spec["target"] == system["target"]
                   else "cross-target analysis", "execution": "none", "nativePreflight": profile.preflight,
                   "packages": profile.packages, "selectedGoFiles": len(profile.files), "goVersion": profile.version,
                   "scopeSHA256": scale.digest(profile.scopePath), "oracleSHA256": scale.digest(profile.oraclePath)}
            for name, profile in bound.items()}
    cell = {"status": "BLOCKED" if blocked else "PASS",
            "reason": "; ".join(f"{name}: {row['reason']}" for name, row in blocked.items()) or None,
            "evidence": {"host": system, "profiles": rows, "blocked": blocked, "filterScope": scope}}
    return bound, cell


def share_module_cache(args, bound, repository, work, modules):
    """Give every profile one module cache and check that each still loads offline and selects the same files."""
    shared = work / "module-cache"
    evidence = {"files": tailscale.union_module_cache(sorted({profile.ownCache for profile in bound.values()}),
                                                      shared),
                "profiles": {}}
    for name, profile in bound.items():
        env = dict(profile.env, GOMODCACHE=str(shared))
        fixed = dict(profile.fixed, modcache=shared)
        preflight = native_preflight(args.go, repository, name, env, modules, args.timeout, profile.work)
        if preflight["status"] != "PASS":
            raise Blocked(f"{name} cannot load from the shared module cache: {preflight['reason']}")
        root = module_root(profile, repository)
        roots = {"checkout": root} if root == repository else {"checkout": root, "repository": repository}
        scope = oracle_test_scope.Scope(roots, fixed)
        packages = oracle_test_scope.graph(args.go, root, dict(env, GOCACHE=str(profile.work / "shared-build")),
                                           profile.patterns, profile.spec["tags"], args.timeout, tests=True)
        if scope.selected_sources(packages, True) != profile.files:
            raise Blocked(f"{name} selects other files from the shared module cache")
        profile.env, profile.fixed, profile.cache = env, fixed, shared
        profile.aliases = dict(scope.selected_aliases)
        evidence["profiles"][name] = {"nativePreflight": preflight, "ownModuleCache": str(profile.ownCache)}
    return shared, evidence


def module_caches(bound):
    caches = {name: profile.ownCache for name, profile in bound.items()}
    caches.update(shared=next(iter(bound.values())).cache)
    return caches


def verified_source(prepared, repository):
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    if source.get("corpus") != CORPUS or source.get("revision") != REVISION:
        raise Blocked("the prepared source is not the pinned Grafana revision")
    git_env = git_environment()
    oracle.verify_prepared_checkout(repository, source, git_env)
    return git_env


def frontend_directory(repository):
    """The declared non-Go directory must hold frontend source and no Go file; the driver's paths must be free."""
    directory = repository / EXCLUDED
    if not directory.is_dir():
        raise Blocked(f"the prepared checkout has no {EXCLUDED}")
    go_files = frontend = 0
    for _, _, names in os.walk(directory):
        go_files += sum(name.endswith(".go") for name in names)
        frontend += sum(name.endswith((".ts", ".tsx")) for name in names)
    if go_files or not frontend:
        raise Blocked(f"{EXCLUDED} holds {go_files} Go and {frontend} TypeScript files; it must hold only frontend "
                      "source")
    taken = [relative for relative in (NOISE_DIRECTORY, FIXTURE_DIRECTORY, CONSUMER_DIRECTORY)
             if (repository / relative).exists()]
    if taken:
        raise Blocked("the prepared checkout already holds " + ", ".join(taken))
    return {"directory": EXCLUDED, "goFiles": 0, "typeScriptFiles": frontend}


# Pre-agent oracle evidence.


def document_diagnostics(peer, root, relative, marker):
    """Record errors from one complete LSP document diagnostic report."""
    method = "textDocument/diagnostic"
    report = peer.call(method, {"textDocument": {"uri": (root / relative).as_uri()}})
    # The qualified private gopls sends an empty kind in its full report.
    if (not isinstance(report, dict) or report.get("kind") not in ("full", "")
            or not isinstance(report.get("items"), list)):
        raise ValueError(f"{method} returned no full report for {relative}")
    errors = []
    for item in report["items"]:
        if not isinstance(item, dict) or not isinstance(item.get("message"), str):
            raise ValueError(f"{method} returned a malformed diagnostic for {relative}")
        if item.get("severity", 1) == 1:
            errors.append(item["message"].replace(str(root), "<root>"))
    output = "\n".join(sorted(errors))
    return {"file": relative, "method": method, "marker": any(marker in error for error in errors),
            "clean": not errors, "diagnostics": len(errors),
            "outputSHA256": hashlib.sha256(output.encode()).hexdigest(), "excerpt": output[:600]}


def checkout_env(profile, root):
    """The gopls command-line environment of one profile in one checkout, with that checkout's own go.work."""
    env = prometheus.tagged_env(profile.env, profile.spec["tags"])
    return prometheus.workspace_env(env, root) if profile.name in WORKSPACE_PROFILES else env


def oracle_diagnostics(args, profile, checkout, files):
    """Ask the independent gopls for file diagnostics in the selected build profile."""
    root = module_root(profile, checkout)
    options = {"buildFlags": ["-tags=" + ",".join(profile.spec["tags"])],
               "directoryFilters": list(profile.spec["directoryFilters"])}
    with tailscale.private_gopls(args, checkout_env(profile, checkout), root, None) as (_, peer):
        peer.initialize(root, options=options)
        rows = [document_diagnostics(peer, root, relative, marker) for relative, marker in files]
    return {"clean": all(row["clean"] for row in rows), "files": rows}


def edits_oracle(args, bound, root, plan):
    """Private gopls must find the frozen edits clean in the workspace and the logger module."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    originals = {relative: (root / relative).read_bytes() for relative in (SETTINGS_FILE, LOG_FILE)}
    try:
        (root / SETTINGS_FILE).write_bytes(plan.root)
        (root / LOG_FILE).write_bytes(plan.log)
        states = {"committed": oracle_diagnostics(args, bound[COMMITTED], root,
                                                  [(SETTINGS_FILE, ROOT_NAME), (LOG_FILE, LOG_NAME)]),
                  "logger": oracle_diagnostics(args, bound[LOGGER], root,
                                               [(Path(LOG_FILE).relative_to(LOGGER_ROOT).as_posix(), LOG_NAME)])}
    finally:
        for relative, data in originals.items():
            (root / relative).write_bytes(data)
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the oracle edits did not restore the edits worktree")
    if not all(row["clean"] for row in states.values()):
        raise Blocked("private gopls reports errors in the frozen edits")
    return states


def generated_oracle(args, profile, root):
    """Private gopls reports the missing declaration in routes_loader.go until it is restored."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    path = root / GENERATED_FILE
    files = [(ROUTES_FILE, MISSING_GENERATED)]
    os.replace(path, path.with_name(path.name + MOVED_SUFFIX))
    try:
        states = {"missing": oracle_diagnostics(args, profile, root, files)["files"][0]}
    finally:
        os.replace(path.with_name(path.name + MOVED_SUFFIX), path)
    states["restored"] = oracle_diagnostics(args, profile, root, files)["files"][0]
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the generated-file oracle did not restore the edits worktree")
    if not states["missing"]["marker"] or states["restored"]["marker"]:
        raise Blocked(f"private gopls does not report {MISSING_GENERATED!r} only while the generated file is away")
    return states


@contextmanager
def oracle_client(args, profile, repository, checkout, build, trace, filters=None, files=None):
    """One initialized private gopls for a profile in one checkout, started inside trace.

    It yields the process ID, the LSP peer and ask, which asks every query of
    the profile once. filters and files replace the profile's directory
    filters and selected files, for the re-included fixture.
    """
    root = module_root(profile, checkout)
    env = dict(checkout_env(profile, checkout), GOCACHE=str(build))
    scope = profile_scope(profile, repository, checkout)
    selected = profile.files if files is None else files
    options = {"buildFlags": ["-tags=" + ",".join(profile.spec["tags"])],
               "directoryFilters": list(profile.spec["directoryFilters"] if filters is None else filters)}
    with tailscale.private_gopls(args, env, root, trace.tree) as (pid, peer):
        trace.call("initialize", peer.initialize, root, options=options)
        yield SimpleNamespace(pid=pid, peer=peer, ask=lambda trace: {
            query["id"]: navigation.query(peer, root, query, scope, selected, trace) for query in profile.queries})


def fixture_oracle(args, profile, repository, root):
    """Capture native diagnostics for the importer and navigation with the fixture included again."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    fixture = root / FIXTURE_FILE
    files = set(profile.files) | {("checkout", FIXTURE_FILE)}
    expected = with_references(profile.expected, LOG_QUERY, fixture_spans(2))
    fixture.parent.mkdir()
    try:
        fixture.write_bytes(fixture_source(2))
        with runtime.Trace() as trace, oracle_client(args, profile, repository, root, profile.work / "fixture-build",
                                                     trace, filters=REINCLUDED, files=files) as client:
            answers = client.ask(trace)
        consumer = root / CONSUMER_FILE
        consumer.parent.mkdir()
        try:
            consumer.write_bytes(CONSUMER_SOURCE)
            diagnostics = oracle_diagnostics(args, profile, root, [(CONSUMER_FILE, FIXTURE_PACKAGE)])["files"][0]
        finally:
            consumer.unlink(missing_ok=True)
            consumer.parent.rmdir()
    finally:
        if fixture.exists():
            fixture.unlink()
        fixture.parent.rmdir()
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the fixture oracle did not restore the scope worktree")
    if answers != expected:
        raise Blocked("private gopls with the fixture directory included again does not answer as the fixture "
                      "predicts")
    return {"answers": answers, "filters": REINCLUDED, "fixtureSHA256": hashlib.sha256(fixture_source(2)).hexdigest(),
            "spans": fixture_spans(2), "consumerDiagnostics": diagnostics}


def pre_agent(args, bound, repository, trees):
    """Capture every edited state's oracle evidence; a failure blocks only the cells that need it."""
    extras = {}

    def attempt(key, method):
        try:
            extras[key] = method()
        except (OSError, KeyError, ValueError, EOFError, RuntimeError, subprocess.SubprocessError) as error:
            extras[key + "Reason"] = scale.failure_reason(error)

    if {COMMITTED, LOGGER} <= bound.keys():
        attempt("edits", lambda: edit_plan(bound, trees[EDITS]))
        if "edits" in extras:
            attempt("editsOracle", lambda: edits_oracle(args, bound, trees[EDITS], extras["edits"]))
    if COMMITTED in bound:
        attempt("generated", lambda: generated_plan(bound[COMMITTED], trees[EDITS]))
        attempt("generatedOracle", lambda: generated_oracle(args, bound[COMMITTED], trees[EDITS]))
    if FILTERED in bound:
        attempt("fixtureOracle", lambda: fixture_oracle(args, bound[FILTERED], repository, trees[SCOPE]))
    return extras


def pre_agent_record(extras):
    """The JSON evidence of the pre-agent states: plans by digest, oracle answers by digest."""
    record = {key: value for key, value in extras.items() if key.endswith("Reason")}
    for key in ("edits", "generated"):
        if key in extras:
            record[key] = extras[key].record
    for key in ("editsOracle", "generatedOracle"):
        if key in extras:
            record[key] = extras[key]
    if "fixtureOracle" in extras:
        row = dict(extras["fixtureOracle"])
        row["answersSHA256"] = hashlib.sha256(json.dumps(row.pop("answers"), sort_keys=True).encode()).hexdigest()
        record["fixtureOracle"] = row
    return record


def settings(spec, go, cache, filters=None):
    """The registered profile: each checkout's own go.work for the workspace profiles, GOWORK off for the logger.

    Filters are relative to the selected root, so they are a profile setting
    that each worktree applies to itself.
    """
    goos, goarch = spec["target"].split("/")
    row = {"go": str(go), "goos": goos, "goarch": goarch, "cgo": "0",
           "gowork": "off" if spec["original"]["workspace"] == "off" else "", "indexTests": spec["indexTests"],
           "tags": list(spec["tags"]), "buildFlags": ["-mod=" + spec["moduleMode"]], "env": {"GOMODCACHE": str(cache)}}
    filters = spec["directoryFilters"] if filters is None else filters
    if filters:
        row["settings"] = {"directoryFilters": list(filters)}
    return row


class Story(prometheus.Story):
    """One daemon serving the three Grafana profiles on the prepared checkout and two worktrees."""

    def __init__(self, args, work, repository, trees, bound, extras, result, plan):
        super().__init__(args, work, repository, trees, bound, extras, result)
        self.plan, self.interval = plan, args.noise_interval_ms / 1000

    # Views and clients.

    def client_root(self, checkout, registered):
        return module_root(self.bound[registered], self.root(checkout))

    def view(self, checkout, registered, profile=None):
        """What one (checkout, registered profile) client must answer, from the profile's root in that checkout."""
        source = self.bound[registered] if profile is None else profile
        checkout_root = self.root(checkout)
        key = (checkout, source.name)
        if key not in self.scopes:
            self.scopes[key] = profile_scope(source, self.repository, checkout_root)
        return SimpleNamespace(label=f"{checkout}/{registered}", checkout=checkout, registered=registered,
                               root=module_root(source, checkout_root), scope=self.scopes[key], files=source.files,
                               profile=source.profile, queries=source.queries, expected=source.expected)

    def attached(self, view):
        """Attach a view's client unless one is open; return its current identity once it answers its oracle."""
        if view.label not in self.clients:
            self.reconnect(view)
        return self.await_answers(view, view.expected)["context"]["identity"]

    def diagnose(self, checkout, registered, relative, marker):
        """Ask the native editor for diagnostics of one saved file in the registered profile."""
        root = self.client_root(checkout, registered)
        command = [str(self.args.broker), "lsp", "--root", str(root), "--profile", registered,
                   "--runtime-dir", str(self.directory)]
        try:
            with scale.process(command, self.env, root, "lsp-launcher", None) as proc:
                peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), self.args.timeout)
                peer.initialize(root)
                row = document_diagnostics(peer, root, relative, marker)
                peer.close()
        except (EOFError, OSError, RuntimeError, ValueError) as error:
            raise navigation.CandidateFailure(f"native diagnostics for {checkout}/{registered}: {error}") from error
        return dict(row, profile=registered, checkout=checkout, frontend="lsp")

    def doctor_row(self, registered, expected=None):
        try:
            report = self.control("doctor", "--root", self.client_root(REPOSITORY, registered), "--profile", registered)
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            return {"error": scale.error_text(error)[:300], "expected": expected}
        return {"goVersions": sorted(set(tailscale.doctor_values(report, "goVersion"))), "expected": expected,
                "goPaths": sorted({str(Path(value).resolve()) for value in tailscale.doctor_values(report, "goPath")})}

    def unchanged(self, checkout, baseline, what):
        """After the driver restored its change, any other difference was written by the product."""
        if guard.snapshot_checkout(self.trees[checkout])["sha256"] != baseline:
            raise navigation.CandidateFailure(f"{what} left the {checkout} worktree changed")

    # Registration and service.

    def registration(self, reincluded=False):
        """Every bound profile; reincluded adds the fixture directory back to the filtered profile."""
        go = self.args.go
        registered = {name: settings(profile.spec, go, profile.cache) for name, profile in self.bound.items()}
        if reincluded:
            profile = self.bound[FILTERED]
            registered[FILTERED] = settings(profile.spec, go, profile.cache, filters=REINCLUDED)
        return {"root": str(self.repository), "discovery": "git", "directoryFilters": [],
                "defaultProfile": next(iter(self.bound)), "profiles": registered}

    @contextmanager
    def service(self, number):
        """One daemon with the profiles' inventory budget and the driver's idle TTL, both checked in its status."""
        options = SimpleNamespace(**vars(self.args), artifact_store=self.store, service_idle_ttl=self.args.idle_ttl)
        with (self.args.log_dir / f"service-{number}.log").open("xb") as log, \
                runtime.Trace() as owner, \
                scale_request_path.serve(options, self.directory, self.env, log,
                                         inventory_bytes=INVENTORY_BYTES) as daemon, \
                owner.own(daemon.pid, "broker"):
            self.daemon = daemon
            try:
                limits = self.control("status")["manager"]["limits"]
                self.result.setdefault("serviceLimits", {})[str(number)] = limits
                if (limits.get("maxInventoryBytes") != INVENTORY_BYTES
                        or limits.get("idleTtl") != self.args.idle_ttl * 1_000_000_000):
                    raise Blocked("the service does not report the pinned inventory budget and idle TTL")
                yield owner
            finally:
                self.close_clients()

    # Counters.

    def index_status(self):
        return flat_index(self.control("status").get("index") or {})

    def counters(self):
        return tailscale.store_counters(scale_indexed_mcp.service_state(self.args, self.directory, self.env))

    def overhead(self, identity):
        """The counters of one context, the service and the index, read from one status."""
        status = self.control("status")
        manager = status.get("manager") or {}
        row = next((item for item in manager.get("contexts") or [] if item.get("contextId") == identity["contextId"]),
                   None)
        if row is None:
            raise navigation.CandidateFailure(f"status does not list context {identity['contextId']}")
        return {"context": {key: row.get(key, 0) for key in CONTEXT_COUNTERS},
                "manager": {key: manager.get(key, 0) for key in MANAGER_COUNTERS},
                "index": flat_index(status.get("index") or {})}

    def settled_counters(self, view, identity):
        """Wait for the service to go quiet, then read the counters around reads with no change at all.

        The type-check counter covers every context, so work that an earlier
        cell left running would otherwise count against the burst.
        """
        quiet = self.quiet()
        before = self.counters()
        for _ in range(3):
            self.await_answers(view, view.expected, same_context=identity)
        after = self.counters()
        if after != before:
            raise Blocked(f"the type-check counters still moved with no change at all: {before} -> {after}")
        return after, quiet

    def service_sample(self, seconds):
        status = self.control("status")
        manager = status.get("manager") or {}
        contexts = manager.get("contexts") or []
        return {"seconds": round(seconds, 1), "contexts": len(contexts),
                "clients": sum(row.get("clients", 0) for row in contexts), "editors": len(status.get("editors") or []),
                "backends": len(status.get("backendProcesses") or []), "pending": manager.get("pending"),
                "active": manager.get("active"), "queued": manager.get("queued"), "closing": manager.get("closing"),
                "lastEviction": manager.get("lastEviction")}

    # Probe replay.

    def replay(self, view, until, expected=None, *, burst=None):
        """Ask the view's queries pass after pass until until(passes) holds; every answer must be the expected one.

        A transient refusal is retried and counted; it never counts as a pass.
        Returns the passes, the retries and the latency of the answered
        operations.
        """
        expected = view.expected if expected is None else expected
        passes, retries, identity, windows = 0, Counter(), None, []
        deadline = time.monotonic() + self.args.timeout
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            while not until(passes) or (passes == 0 and burst is None):
                mark = len(trace.operations)
                started = time.monotonic()
                try:
                    answers, context = self.read(view, trace)
                    answered = time.monotonic()
                except (scale.RPCError, ValueError) as error:
                    code = tailscale.failure_code(error)
                    if code not in TRANSIENT:
                        raise
                    del trace.operations[mark:]
                    retries[code] += 1
                    if time.monotonic() >= deadline:
                        raise navigation.CandidateFailure(f"{view.label} kept refusing with {code} during the replay")
                    time.sleep(tailscale.POLL_SECONDS)
                    continue
                if answers != expected:
                    raise navigation.CandidateFailure(f"{view.label} answered differently from its oracle during the "
                                                      "replay")
                passes += 1
                if burst is not None:
                    windows.append({"startedMs": (started - burst.started) * 1000,
                                    "answeredMs": (answered - burst.started) * 1000,
                                    "duringBurst": burst.started <= started and (
                                        burst.ended is None or answered <= burst.ended)})
                trace.round += 1
                identity = context["identity"]
                deadline = time.monotonic() + self.args.timeout
        recorded = trace.record()
        row = {"passes": passes, "retries": dict(retries), "latency": latency(recorded), "identity": identity,
               "runtime": recorded}
        if burst is not None:
            row.update(passWindows=windows, inBurstPasses=sum(window["duringBurst"] for window in windows))
        return row

    def post_burst(self, view, burst):
        """Time from the last event until no request is pending or active and the probes answer again."""
        deadline, polls = burst.ended + self.args.timeout, 0
        while True:
            manager = self.control("status").get("manager") or {}
            polls += 1
            tailscale.in_time(deadline, "the pending request check completed")
            if not any(manager.get(key) for key in ("pending", "active", "queued")):
                break
            time.sleep(max(0, min(tailscale.POLL_SECONDS, deadline - time.monotonic())))
        drained = time.monotonic()
        answer = self.await_answers(view, view.expected, deadline=deadline, since=burst.ended)
        return {"drainedMs": (drained - burst.ended) * 1000, "answeredMs": answer["elapsedMs"],
                "statusPolls": polls, "answerRetries": answer["retries"], "context": answer["context"]}

    def saved_step(self, burst, expectations, identities, *, saved=None, next_hold=None):
        """Read each view right after a save; generation is "successor", "same" (context) or None."""
        rows = {}
        for view, expected, generation in expectations:
            previous = identities[view.label]
            row = self.await_answers(view, expected, successor=previous if generation == "successor" else None,
                                     same_context=previous if generation == "same" else None, since=saved,
                                     read=self.batch_answers if burst is not None else None)
            identities[view.label] = row["context"]["identity"]
            if burst is not None:
                answered = saved + row["elapsedMs"] / 1000
                end = burst.held_at.get(next_hold, burst.ended)
                row = dict(row, duringBurst=end is None or answered <= end)
            rows[view.label] = row
        return rows

    # Cells.

    def concurrent(self):
        """Attach every profile to the prepared checkout, time first and warm answers, then alternate batches."""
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
            rows[name] = {"answers": answers, "context": context, "runtime": recorded, "root": profile.relativeRoot,
                          "directoryFilters": profile.spec["directoryFilters"], "attachRetries": client.retries,
                          "readRetries": retried, "firstAnswerIndex": first_index,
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

    def noise(self, checkout, registered):
        """Replay the probes while the frozen burst runs in the excluded directory of one worktree.

        Nothing but non-Go files changes, so no package may be type-checked
        again. Watcher wakeups, inventory scans, package loads and request
        latency are recorded separately; the requests must drain after the
        burst and the probes answer again.
        """
        self.require(registered)
        view = self.view(checkout, registered)
        identity = self.attached(view)
        root = self.trees[checkout]
        baseline = guard.snapshot_checkout(root)["sha256"]
        before, quiet_before = self.settled_counters(view, identity)
        quiet = self.replay(view, lambda passes: passes >= QUIET_PASSES)
        status_before = self.overhead(identity)
        with Burst(root / NOISE_DIRECTORY, self.plan, self.interval, timeout=self.args.timeout) as burst:
            during = self.replay(view, lambda passes: burst.done.is_set(), burst=burst)
        if burst.error:
            raise Blocked(f"the burst could not be applied: {burst.error}")
        settled = self.post_burst(view, burst)
        quiet_after = self.quiet()
        after = self.counters()
        status_after = self.overhead(identity)
        self.unchanged(checkout, baseline, "the burst")
        status, reason = noise_verdict(before, after)
        if status == "PASS" and not during["inBurstPasses"]:
            status, reason = "FAIL", "no complete oracle-correct navigation pass during the burst"
        return {"status": status, "reason": reason,
                "evidence": {"profile": registered, "checkout": checkout, "burst": burst.record(),
                             "planSHA256": self.result["noisePlan"]["sha256"], "quiet": quiet, "duringBurst": during,
                             "postBurst": settled, "counters": {"before": before, "after": after},
                             "overhead": overhead_difference(status_before, status_after),
                             "quietWaits": {"before": quiet_before, "after": quiet_after}}}

    def noise_edits(self):
        """Save real Go edits in the root module and in pkg/infra/log during a burst; no saved state may be lost.

        The burst holds before fixed events while each edit is saved
        atomically, then goes on while the edited symbol and its consumers are
        read in both profiles. Each first answer must come from a successor
        generation and match the answers the saved state predicts. Native
        diagnostics are read for both edited files, then both edits are
        restored one at a time.
        """
        self.require(COMMITTED, LOGGER)
        plan, states = self.extras.get("edits"), self.extras.get("editsOracle")
        if plan is None or states is None:
            raise Blocked(self.extras.get("editsReason") or self.extras.get("editsOracleReason")
                          or "no frozen edit plan")
        root = self.trees[EDITS]
        workspace, logger = self.view(EDITS, COMMITTED), self.view(EDITS, LOGGER)
        identities = {view.label: self.attached(view) for view in (workspace, logger)}
        # Discover and exercise the advertised batch sizes before timing a save.
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            for view in (workspace, logger):
                answers, context = self.batch_answers(view, trace)
                if answers != view.expected or context["identity"] != identities[view.label]:
                    raise navigation.CandidateFailure(f"{view.label} batch baseline differs from its attached oracle")
        baseline = guard.snapshot_checkout(root)["sha256"]
        originals = {relative: (root / relative).read_bytes() for relative in (SETTINGS_FILE, LOG_FILE)}
        logger_file = Path(LOG_FILE).relative_to(LOGGER_ROOT).as_posix()
        steps, diagnostics = {}, {}
        try:
            with Burst(root / NOISE_DIRECTORY, self.plan, self.interval, holds=(ROOT_EVENT, LOG_EVENT),
                       timeout=self.args.timeout) as burst:
                burst.hold(ROOT_EVENT)
                atomic_write(root / SETTINGS_FILE, plan.root)
                root_saved = time.monotonic()
                burst.resume(ROOT_EVENT)
                steps["root"] = self.saved_step(burst, ((workspace, plan.committedRoot, "successor"),
                                                        (logger, logger.expected, "same")), identities,
                                                saved=root_saved, next_hold=LOG_EVENT)
                burst.hold(LOG_EVENT)
                atomic_write(root / LOG_FILE, plan.log)
                log_saved = time.monotonic()
                burst.resume(LOG_EVENT)
                steps["log"] = self.saved_step(burst, ((workspace, plan.committedBoth, "successor"),
                                                       (logger, plan.loggerLog, "successor")), identities,
                                               saved=log_saved)
                diagnostics["root"] = self.diagnose(EDITS, COMMITTED, SETTINGS_FILE, marker=ROOT_NAME)
                diagnostics["log"] = self.diagnose(EDITS, LOGGER, logger_file, marker=LOG_NAME)
                diagnostics["duringBurst"] = not burst.done.is_set()
            if burst.error:
                raise Blocked(f"the burst could not be applied: {burst.error}")
            atomic_write(root / SETTINGS_FILE, originals[SETTINGS_FILE])
            steps["rootRestored"] = self.saved_step(None, ((workspace, plan.committedLog, "successor"),
                                                           (logger, plan.loggerLog, "same")), identities)
            atomic_write(root / LOG_FILE, originals[LOG_FILE])
            steps["logRestored"] = self.saved_step(None, ((workspace, workspace.expected, "successor"),
                                                          (logger, logger.expected, "successor")), identities)
        finally:
            for relative, data in originals.items():
                if (root / relative).read_bytes() != data:
                    atomic_write(root / relative, data)
        self.unchanged(EDITS, baseline, "the Go edits")
        status, reason = edit_diagnostics_verdict(diagnostics, states)
        late = [f"{name} / {label}" for name in ("root", "log") for label, row in steps[name].items()
                if not row["duringBurst"]]
        if status == "PASS" and late:
            status, reason = "FAIL", "no in-burst saved-generation answer for " + ", ".join(late)
        return {"status": status, "reason": reason,
                "evidence": {"edits": plan.record, "burst": burst.record(), "steps": steps,
                             "diagnostics": diagnostics, "oracle": states,
                             "recoveryMs": steps["root"][workspace.label]["elapsedMs"]}}

    def missing_generated(self, view, query, remove, restore):
        """Remove the generated file one way: refusals and the native error; then restore it and recover."""
        remove()
        try:
            refusals = {"resident": self.settled(lambda: self.refusal(view, query)),
                        "new": self.settled(lambda: self.attach_refusal(view, query)),
                        "hybrid": self.settled(lambda: self.hybrid_refusal(view, query))}
            diagnostics = {"missing": self.diagnose(EDITS, COMMITTED, ROUTES_FILE, marker=MISSING_GENERATED)}
        finally:
            restore()
            restored_at = time.monotonic()
        repair = self.attach_answers(view, since=restored_at, tolerated=(*TRANSIENT, LOAD_FAILURE), keep=False)
        resident = self.existing(view)
        status, reason = retired_verdict(resident)
        if status != "PASS":
            raise navigation.CandidateFailure(f"after the generated file came back: {reason}")
        self.reconnect(view)
        diagnostics["restored"] = self.diagnose(EDITS, COMMITTED, ROUTES_FILE, marker=MISSING_GENERATED)
        for frontend, row in refusals.items():
            status, reason = refusal_verdict(row, LOAD_FAILURE)
            if status != "PASS":
                raise navigation.CandidateFailure(f"the {frontend} client without the generated file: {reason}")
        return {"refusals": refusals, "diagnostics": diagnostics, "resident": resident, "repair": repair,
                "recoveryMs": repair["elapsedMs"]}

    def generated_file(self):
        """Replace the generated file atomically with a valid frozen variant, then move and delete it.

        The variant must publish a successor generation with its new
        reference; a moved or deleted file must be refused with the defined
        load error and reported natively, and each restore must recover.
        """
        self.require(COMMITTED)
        generated, states = self.extras.get("generated"), self.extras.get("generatedOracle")
        if generated is None or states is None:
            raise Blocked(self.extras.get("generatedReason") or self.extras.get("generatedOracleReason")
                          or "no frozen generated variant")
        root = self.trees[EDITS]
        view = self.view(EDITS, COMMITTED)
        identity = self.attached(view)
        baseline = guard.snapshot_checkout(root)["sha256"]
        path = root / GENERATED_FILE
        moved = path.with_name(path.name + MOVED_SUFFIX)
        original = path.read_bytes()
        query = next(query for query in view.queries if query["id"] == GENERATED_QUERY)
        cases = {}
        try:
            atomic_write(path, generated.variant)
            cases["replaced"] = self.await_answers(view, generated.expected, successor=identity)
            atomic_write(path, original)
            cases["restoredByReplace"] = self.await_answers(view, view.expected,
                                                            successor=cases["replaced"]["context"]["identity"])
            cases["renamed"] = self.missing_generated(view, query, lambda: os.replace(path, moved),
                                                      lambda: os.replace(moved, path))
            cases["deleted"] = self.missing_generated(view, query, path.unlink, lambda: atomic_write(path, original))
        finally:
            if moved.exists():
                os.replace(moved, path)
            if not path.exists() or path.read_bytes() != original:
                atomic_write(path, original)
        self.unchanged(EDITS, baseline, "the generated-file cases")
        status, reason = generated_verdict(cases, states)
        return {"status": status, "reason": reason,
                "evidence": {"variant": generated.record, "cases": cases, "oracle": states}}

    def excluded_fixture(self):
        """A Go fixture in the excluded directory follows the declared scope.

        The filtered profile must not see the fixture as it is added and
        changed, while the committed profile on the same worktree sees each
        version. A selected package that imports the fixture must be refused
        with the defined load error, and its removal must recover. A profile
        update that includes the fixture directory again retires the filtered
        connections; the reconnected profile must answer as private gopls with
        those filters does.
        """
        self.require(FILTERED, COMMITTED)
        fixture_oracle_row = self.extras.get("fixtureOracle")
        if fixture_oracle_row is None:
            raise Blocked(self.extras.get("fixtureOracleReason") or "no oracle for the included fixture")
        root = self.trees[SCOPE]
        baseline = guard.snapshot_checkout(root)["sha256"]
        filtered, committed = self.view(SCOPE, FILTERED), self.view(SCOPE, COMMITTED)
        # Fresh clients keep these view objects as the stored ones, whose expectations follow the fixture.
        for view in (filtered, committed):
            self.reconnect(view)
        identities = {view.label: self.await_answers(view, view.expected)["context"]["identity"]
                      for view in (filtered, committed)}
        original_key = self.contexts[filtered.label]["profileKey"]
        fixture, consumer = root / FIXTURE_FILE, root / CONSUMER_FILE
        query = next(query for query in filtered.queries if query["id"] == REFUSAL_QUERY)
        selected = set(committed.files) | {("checkout", FIXTURE_FILE)}
        steps = {}
        try:
            fixture.parent.mkdir()
            committed.files = selected
            for calls, step in ((1, "added"), (2, "changed")):
                atomic_write(fixture, fixture_source(calls))
                committed.expected = with_references(self.bound[COMMITTED].expected, LOG_QUERY, fixture_spans(calls))
                steps[step] = self.saved_step(None, ((filtered, filtered.expected, "same"),
                                                     (committed, committed.expected, "successor")), identities)
            consumer.parent.mkdir()
            atomic_write(consumer, CONSUMER_SOURCE)
            refusals = {"resident": self.settled(lambda: self.refusal(filtered, query)),
                        "new": self.settled(lambda: self.attach_refusal(filtered, query)),
                        "hybrid": self.settled(lambda: self.hybrid_refusal(filtered, query))}
            diagnostics = self.diagnose(SCOPE, FILTERED, CONSUMER_FILE, marker=FIXTURE_PACKAGE)
            steps["consumer"] = {
                "refusals": refusals, "committed": self.await_answers(committed, committed.expected),
                "diagnostics": diagnostics}
            if diagnostics["outputSHA256"] != fixture_oracle_row["consumerDiagnostics"]["outputSHA256"]:
                raise navigation.CandidateFailure("native diagnostics for the filtered importer differ from the oracle")
            consumer.unlink()
            consumer.parent.rmdir()
            removed_at = time.monotonic()
            repair = self.attach_answers(filtered, since=removed_at, tolerated=(*TRANSIENT, LOAD_FAILURE), keep=False)
            resident = self.existing(filtered)
            status, reason = retired_verdict(resident)
            if status != "PASS":
                raise navigation.CandidateFailure(f"after the importer was removed: {reason}")
            steps["consumerRemoved"] = {"repair": repair, "resident": resident, "reconnected": self.reconnect(filtered)}
            for frontend, row in refusals.items():
                status, reason = refusal_verdict(row, LOAD_FAILURE)
                if status != "PASS":
                    raise navigation.CandidateFailure(f"the {frontend} filtered client with the importer: {reason}")
            steps["reincluded"] = self.reinclusion(fixture_oracle_row, selected, original_key)
        finally:
            for path in (consumer, fixture):
                if path.exists():
                    path.unlink()
                if path.parent.is_dir() and not any(path.parent.iterdir()):
                    path.parent.rmdir()
        plain = self.view(SCOPE, COMMITTED)
        steps["removed"] = {"committed": self.reconnect(plain),
                            "filtered": self.reconnect(self.view(SCOPE, FILTERED))}
        self.unchanged(SCOPE, baseline, "the excluded fixture")
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        return {"status": "PASS", "reason": None,
                "evidence": {"fixture": FIXTURE_FILE, "importer": CONSUMER_FILE, "steps": steps,
                             "oracle": {key: value for key, value in fixture_oracle_row.items() if key != "answers"}}}

    def reinclusion(self, fixture_oracle_row, selected, original_key):
        """Include the fixture directory again through a profile update, reconnect, and restore the registration."""
        update = self.update_project("project-reincluded.json", reincluded=True)
        existing = {}
        for label in list(self.clients):
            view = self.views[label]
            outcomes = self.existing(view)
            existing[label] = outcomes
            # A connection of the changed profile must retire; the others may follow the current state.
            status, reason = retired_verdict(outcomes, allow_answer=view.registered != FILTERED)
            if status != "PASS":
                raise navigation.CandidateFailure(f"{label} after the filter update: {reason}")
        self.close_clients()
        included = self.view(SCOPE, FILTERED)
        included.files, included.expected = selected, fixture_oracle_row["answers"]
        elsewhere = self.view(REPOSITORY, FILTERED)
        for view in (included, elsewhere):
            self.contexts.pop(view.label, None)
        row = {"update": update, "existing": existing, "included": self.reconnect(included),
               "repository": self.reconnect(elsewhere)}
        if row["included"]["context"]["profileKey"] == original_key:
            raise navigation.CandidateFailure("the updated filtered profile kept the profile key of its old filters")
        row["restore"] = self.update_project("project-restored.json")
        self.close_clients()
        for view in (included, elsewhere):
            self.contexts.pop(view.label, None)
        row["excludedAgain"] = {"scope": self.reconnect(self.view(SCOPE, FILTERED)),
                                "repository": self.reconnect(self.view(REPOSITORY, FILTERED))}
        row["profileKeys"] = {"original": original_key, "included": row["included"]["context"]["profileKey"],
                              "restored": self.contexts[f"{SCOPE}/{FILTERED}"]["profileKey"]}
        return row

    def settle(self):
        """Detach every client, wait the idle TTL and its margin, and require that contexts and requests drained."""
        self.close_clients()
        seconds = self.args.idle_ttl + IDLE_MARGIN_SECONDS
        started = time.monotonic()
        samples = [self.service_sample(0)]
        while (remaining := started + seconds - time.monotonic()) > 0:
            time.sleep(min(SETTLE_SAMPLE_SECONDS, remaining))
            samples.append(self.service_sample(time.monotonic() - started))
        status, reason = settle_verdict(samples[0], samples[-1])
        return {"status": status, "reason": reason,
                "evidence": {"idleTTLSeconds": self.args.idle_ttl, "marginSeconds": IDLE_MARGIN_SECONDS,
                             "samples": samples}}

    def restart(self, saved):
        """After a cache-preserving restart every profile restores its answers on the prepared checkout."""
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
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = self.missing(*PROFILES)
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"saved": saved, "store": before, "contexts": rows}}

    def run(self):
        with restart.owned_runtime() as directory:
            self.directory = directory
            self.result["serviceEnvironment"] = {key: self.env.get(key) for key in ("GOTOOLCHAIN", "GOPROXY", "GOSUMDB",
                                                                                      "GOFLAGS")}
            with self.service(1) as owner:
                self.phase("concurrent", self.register, record=False)
                self.phase("concurrent", self.concurrent)
                self.phase("worktrees", self.worktrees)
                self.phase("noiseDefault", lambda: self.noise(EDITS, COMMITTED))
                self.phase("noiseFiltered", lambda: self.noise(SCOPE, FILTERED))
                self.phase("noiseEdits", self.noise_edits)
                self.phase("generatedFile", self.generated_file)
                self.phase("excludedFixture", self.excluded_fixture)
                self.phase("settle", self.settle)
                saved = self.phase("restart", lambda: tailscale.drained_store(
                    scale_indexed_mcp.wait_for_saves(self.args, directory, self.env)), record=False)
            self.result["lifetimes"] = {"first": owner.record()}
            if self.cells.get("restart", {}).get("status") == "BLOCKED":
                return
            with self.service(2) as owner:
                self.phase("restart", lambda: self.restart(saved))
            self.result["lifetimes"]["second"] = owner.record()


def run(args, work, result):
    cells = result["cells"]
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    try:
        result["system"] = dict(runtime.observed_system(args.go, repository), goVersion=scale.run(args.go, "version"))
    except (AttributeError, ImportError, OSError, ValueError, subprocess.SubprocessError) as error:
        result["system"] = {"error": scale.failure_reason(error)}
    recipes, modules = check_catalog()
    git_env = verified_source(prepared, repository)
    system = result["system"]
    if "error" in system:
        raise Blocked(f"the host identity could not be recorded: {system['error']}")
    result["frontend"] = frontend_directory(repository)
    plan = noise_plan()
    result["noisePlan"] = plan_summary(plan, args.noise_interval_ms)
    bound, sdk, story = {}, None, None
    cleanup = result.setdefault("worktreeCleanup", [])
    try:
        with ExitStack() as stack:
            upstream = stack.enter_context(guard.read_only_checkout(repository))
            result["checkouts"] = {"repository": upstream}
            result["stage"] = "profiles"
            bound, cells["profiles"] = bind_profiles(args, prepared, repository, work, system, modules)
            if not bound:
                raise Blocked("no prepared Grafana profile passed its offline preflight; " + remedy(COMMITTED))
            problem = prometheus.warm_samples_problem(bound, args.warm_repeats, BUDGETED_PROFILES)
            if problem:
                raise Blocked(problem)
            if {profile.record["checkouts"]["source"]["afterSHA256"] for profile in bound.values()} \
                    != {upstream["beforeSHA256"]}:
                raise Blocked("source bytes do not match the independent oracles")
            result["stage"] = "shared module cache"
            shared, result["moduleCache"] = share_module_cache(args, bound, repository, work, modules)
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
            trees = stack.enter_context(tailscale.worktrees(repository, base, [EDITS, SCOPE], work / "trees", git_env,
                                                            args.timeout, cleanup))
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the {name} worktree differs from the checkout the oracles saw")
            result["checkouts"]["base"] = base
            result["stage"] = "oracle diagnostics"
            extras = pre_agent(args, bound, repository, trees)
            result["preAgent"] = pre_agent_record(extras)
            result["stage"] = "pre-product checks"
            if guard.snapshot_checkout(repository)["sha256"] != upstream["beforeSHA256"]:
                raise Blocked("preflight or an oracle changed the prepared checkout")
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the oracle diagnostics left the {name} worktree changed")
            cached = tailscale.cache_state(shared)
            story = Story(args, work, repository, trees, bound, extras, result, plan)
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


def probe_counts(cells, concurrent):
    refusals = []
    generated = ((cells.get("generatedFile") or {}).get("evidence") or {}).get("cases") or {}
    for case in ("renamed", "deleted"):
        refusals += list(((generated.get(case) or {}).get("refusals") or {}).values())
    fixture = ((cells.get("excludedFixture") or {}).get("evidence") or {}).get("steps") or {}
    refusals += list(((fixture.get("consumer") or {}).get("refusals") or {}).values())
    return {"acceptedByProfile": {name: row["probes"]["accepted"] for name, row in concurrent.items()},
            "refused": sum(1 for row in refusals if isinstance(row, dict) and row.get("outcome") == "REFUSED"),
            "fallbacks": sum(1 for row in refusals if isinstance(row, dict) and row.get("fallback")),
            "navigation": "indexed; hybrid refusals and native LSP file diagnostics"}


def reduce_story(args, result, bound, recipes, sdk):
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
    recoveries = {cell: (cells.get(cell) or {}).get("evidence") for cell in RECOVERY_CASES}
    worst, missing = worst_metrics(concurrent, recoveries)
    status, reason = performance_verdict(worst, args.budget, scale.digest(args.broker),
                                         datetime.fromisoformat(result["startedAt"]), missing, result["noisePlan"])
    cells["performance"] = {"status": status, "reason": reason,
                            "evidence": {"measured": worst, "budget": args.budget} if worst else {}}
    result["probes"] = probe_counts(cells, concurrent)


# Oracle-only calibration.


RECOVERY_NOTE = ("one resident private gopls serves the committed workspace on the edits worktree while every "
                 "profile's private gopls stays loaded on the prepared checkout; the frozen burst runs in the excluded "
                 "directory and holds before the root edit's event while the edit is saved atomically, as in the "
                 "candidate's noiseEdits cell; the resident process is told about the save through "
                 "workspace/didChangeWatchedFiles, and the time runs from the save to the end of the first complete "
                 "pass with the edited answers; the candidate reads the same operations through indexed batches")


def oracle_navigation(args, bound, repository, build, processes):
    rows, running = {}, {}
    for name in BUDGETED_PROFILES:
        profile = bound[name]
        with tailscale.sampled_oracles(running) as trace:
            client = processes.enter_context(oracle_client(args, profile, repository, repository, build, trace))
            answers = client.ask(trace)
            if answers != profile.expected:
                raise Blocked(f"the {name} private gopls differs from its frozen oracle record")
            navigation.repeat_navigation(args.warm_repeats, trace, answers,
                                         lambda client=client, trace=trace: client.ask(trace))
        running[client.pid] = name
        recorded = trace.record()
        rows[name] = {"root": profile.relativeRoot, "directoryFilters": profile.spec["directoryFilters"],
                      "runningOracles": len(running), "runtime": recorded,
                      "metrics": tailscale.metrics_row(recorded, answers, args.warm_repeats)}
    return rows, running


def oracle_recoveries(args, bound, repository, root, build, running, plan):
    profile = bound[COMMITTED]
    edits = edit_plan(bound, root)
    path = root / SETTINGS_FILE
    changed = {"changes": [{"uri": path.as_uri(), "type": tailscale.FILE_CHANGED}]}
    baseline = guard.snapshot_checkout(root)["sha256"]
    original = path.read_bytes()
    with ExitStack() as processes:
        with tailscale.sampled_oracles(running) as start:
            resident = processes.enter_context(oracle_client(args, profile, repository, root, build, start))
        loaded = {**running, resident.pid: f"{COMMITTED} on the {EDITS} worktree"}
        with tailscale.sampled_oracles(loaded) as trace:
            if resident.ask(trace) != profile.expected:
                raise Blocked("the resident private gopls differs from its frozen oracle record before the edit")
            try:
                with Burst(root / NOISE_DIRECTORY, plan, args.noise_interval_ms / 1000, holds=(ROOT_EVENT,),
                           timeout=args.timeout) as burst:
                    burst.hold(ROOT_EVENT)
                    atomic_write(path, edits.root)
                    saved = time.monotonic_ns()
                    burst.resume(ROOT_EVENT)
                    resident.peer.send(method="workspace/didChangeWatchedFiles", params=changed)
                    deadline = time.monotonic() + args.timeout
                    answered, attempts = tailscale.resident_until(
                        resident, trace, lambda answers: answers == edits.committedRoot, deadline,
                        "the resident private gopls did not answer the edited state")
                    during = not burst.done.is_set()
                if burst.error:
                    raise Blocked(f"the burst could not be applied: {burst.error}")
            finally:
                atomic_write(path, original)
            resident.peer.send(method="workspace/didChangeWatchedFiles", params=changed)
            tailscale.resident_until(resident, trace, lambda answers: answers == profile.expected,
                                     time.monotonic() + args.timeout,
                                     "the resident private gopls did not return the frozen answers after the restore")
        if guard.snapshot_checkout(root)["sha256"] != baseline:
            raise Blocked("the oracle edit did not restore the edits worktree")
        row = {"edit": edits.record["root"], "savedAtMs": trace.millis(saved), "answeredAtMs": trace.millis(answered),
               "recoveryMs": (answered - saved) / 1e6, "rejectedPasses": attempts, "duringBurst": during,
               "burst": burst.record(), "runningOracles": len(loaded), "runtime": trace.record()}
    return {"noiseEdits": row}, {"loaded": sorted(loaded.values()), "runtime": start.record()}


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
    _, modules = check_catalog()
    git_env = verified_source(prepared, repository)
    result["frontend"] = frontend_directory(repository)
    result["oracle"] = dict(navigation.native_tools(args.go, args.backend, args.manifest),
                            engine="independent private gopls", command="gopls serve")
    plan = noise_plan()
    result["noisePlan"] = plan_summary(plan, args.noise_interval_ms)
    samples = result["samples"]
    with ExitStack() as stack:
        upstream = stack.enter_context(guard.read_only_checkout(repository))
        result["checkouts"] = {"repository": upstream}
        result["stage"] = "profiles"
        bound, cell = bind_profiles(args, prepared, repository, work, result["system"], modules)
        result["profiles"] = {key: cell["evidence"][key] for key in ("profiles", "blocked", "filterScope")}
        if cell["status"] != "PASS":
            raise Blocked("the calibration needs every pinned profile: " + cell["reason"])
        problem = prometheus.warm_samples_problem(bound, args.warm_repeats, BUDGETED_PROFILES)
        if problem:
            raise Blocked(problem)
        if {profile.record["checkouts"]["source"]["afterSHA256"] for profile in bound.values()} \
                != {upstream["beforeSHA256"]}:
            raise Blocked("source bytes do not match the independent oracles")
        result["stage"] = "shared module cache"
        _, result["moduleCache"] = share_module_cache(args, bound, repository, work, modules)
        build = work / "calibration-build"
        result["cacheStates"] = {"module": "prepared, shared by every profile",
                                 "goBuild": "empty at the start, shared by every oracle process"}
        result["warmRepeats"] = args.warm_repeats
        result["loadBefore"] = tailscale.load_average()
        result["recoveryMethod"] = {"resident": COMMITTED, "pollSeconds": tailscale.POLL_SECONDS,
                                    "note": RECOVERY_NOTE}
        with ExitStack() as oracles:
            result["stage"] = "navigation"
            samples["navigation"], running = oracle_navigation(args, bound, repository, build, oracles)
            result["stage"] = "worktrees"
            base = prometheus.base_commit(repository, REVISION, git_env, args.timeout)
            trees = stack.enter_context(tailscale.worktrees(repository, base, [EDITS], work / "trees", git_env,
                                                            args.timeout, result.setdefault("worktreeCleanup", [])))
            root = trees[EDITS]
            if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                raise Blocked(f"the {EDITS} worktree differs from the checkout the oracles saw")
            result["stage"] = "recovery"
            samples["recovery"], samples["recoveryResident"] = oracle_recoveries(
                args, bound, repository, root, build, running, plan)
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
        args.manifest = args.manifest.resolve(strict=True)
        with tempfile.TemporaryDirectory(prefix="si-grafana-calibration-", ignore_cleanup_errors=True) as directory:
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
    result.update(tool={"name": "acceptance_grafana.py", "mode": "calibrate",
                        "driverSHA256": safe_digest(Path(__file__))},
                  corpus=CORPUS, sourceRevision=REVISION, profileCatalogSHA256=profile_catalog,
                  queryCatalogSHA256=query_catalog)
    if not tailscale.save_result(args.output, result) or result["status"] != "PASS":
        return 1
    try:
        budget = tailscale.freeze_budget(result["measured"], scale.digest(args.output), result["candidateSHA256"],
                                        datetime.now(timezone.utc))
        tailscale.write_budget(args.budget_output, dict(budget, noisePlan=result["noisePlan"]))
    except OSError as error:
        print(f"no budget was published: {error}", file=sys.stderr)
        return 1
    return 0


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True,
                        help="prepared Grafana source (repository/, source.json)")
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
    # The logger module has one references probe, so a warm p95 needs twenty rounds.
    parser.add_argument("--warm-repeats", type=int, default=20)
    parser.add_argument("--idle-ttl", type=int, default=300, help="the service's --idle-ttl in seconds")
    parser.add_argument("--noise-interval-ms", type=int, default=NOISE_INTERVAL_MS,
                        help="the pause between two events of the frozen burst")
    parser.add_argument("--output", type=Path, required=True,
                        help="the result file; with --calibrate, the raw calibration")
    parser.add_argument("--log-dir", type=Path, help="a new directory for the service logs")
    parser.add_argument("--timeout", type=int, default=1800)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or not 1 <= args.warm_repeats <= 20:
        parser.error("--timeout must be positive and --warm-repeats between 1 and 20")
    if args.idle_ttl <= 0 or not 1 <= args.noise_interval_ms <= 1000:
        parser.error("--idle-ttl must be positive and --noise-interval-ms between 1 and 1000")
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
    overwritten.extend(sdk_destinations(args, scale.absolute_program(args.go)))
    if overwritten:
        parser.error(", ".join("--" + name.replace("_", "-") for name in overwritten) + " must not name an input file")
    repository = (args.prepared / "repository").resolve()
    for name in ("output", "budget_output", "log_dir"):
        destination = getattr(args, name)
        if destination is not None and destination.resolve().is_relative_to(repository):
            parser.error(f"--{name.replace('_', '-')} must be outside the prepared checkout")
    return args


def sdk_destinations(args, executable):
    return [name for name in ("output", "budget_output") if getattr(args, name) is not None
            and getattr(args, name).resolve() == executable.resolve()]


def main(argv):
    args = parse_args(argv)
    try:
        args.go = scale.resolve_go(scale.absolute_program(args.go))
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        print(f"cannot resolve the analysis SDK: {error}", file=sys.stderr)
        return 2
    overwritten = sdk_destinations(args, args.go)
    if overwritten:
        print(", ".join("--" + name.replace("_", "-") for name in overwritten) +
              " must not name the analysis SDK executable", file=sys.stderr)
        return 2
    if args.calibrate:
        return calibration_main(args)
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "cells": {}}
    try:
        result["inputs"] = tailscale.input_digests(args)
        args.manifest = args.manifest.resolve(strict=True)
        args.budget = json.loads(args.budget.read_text(encoding="utf-8")) if args.budget else None
        if args.budget is not None and args.budget.get("noisePlan") != plan_summary(noise_plan(), args.noise_interval_ms):
            raise Blocked("the frozen budget was calibrated for a different noise plan or interval")
        args.log_dir.mkdir(parents=True)
        args.frontend, args.extended, args.mode = "indexed", True, "wall"
        with tempfile.TemporaryDirectory(prefix="si-grafana-", ignore_cleanup_errors=True) as directory:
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
