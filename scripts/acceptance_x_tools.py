#!/usr/bin/env python3
"""Qualify nested gopls sources, test variants and exact positions on golang/tools (#245).

The driver binds the pinned x-tools-current source and its three prepared
profiles (root `tools`, `tools-without-tests` and nested `gopls-source`) and
refuses to start an oracle or agent until every offline input is present.
It then captures independent private-gopls answers for every valid source
state: the prepared profiles, a test-free mirror for the test-excluded
profile, a UTF-8/CRLF and //line patch in disposable clone A, parent edits
observed from the nested module in clone B, a test-created go.work over the
root and gopls modules in clone C, and the controlled method-reference
corpus. Only then do owned daemons replay those states through indexed,
hybrid and LSP frontends. The prepared checkout stays byte-identical.

The go.work in clone C selects modules that neither prepared cache holds.
Its steps read a union of the root and nested caches, hard-linked in the
driver's work directory, which the driver fills online once with what the
strict offline gate needs. That fill is the only online step; the prepared
caches are digested before it and again at the end of the run.

Every acceptance criterion maps to named cell checks. A wrong successful
answer is FAIL; a fixture, preparation or environment that cannot produce
the evidence is BLOCKED, and a criterion without evidence is never PASS.

With --calibrate no goplsd starts. The driver times the independent private
gopls on the root lane, on a restarted root lane and on the parent API repair
in clone B, writes that raw record to --output and freezes --budget from it:
time limits are twice the measurement, memory 1.5 times, recovery twice,
each rounded up to an integer.
"""

import argparse
from collections import Counter
from contextlib import ExitStack, contextmanager
from copy import deepcopy
from datetime import datetime, timezone
from fractions import Fraction
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import re
import shlex
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

import acceptance_capacity as capacity
import acceptance_edits as edits
import acceptance_freshness as freshness
import acceptance_guard as guard
import acceptance_navigation as navigation
import acceptance_profiles as profiles
import acceptance_ptah as ptah
import acceptance_restart as restart
import acceptance_runtime as runtime
import acceptance_verdict
import oracle_test_scope
import scale
import scale_indexed_mcp
import scale_request_path
import shared_index_oracle as oracle


FIXTURE = oracle.ACCEPTANCE_SOURCES.with_name("acceptance-x-tools.json")
PROFILE_KEYS = ("root", "rootWithoutTests", "nested")
PROBE_KINDS = {"root": {"field", "method", "interface-method"}, "nested": {"nested-parent", "generic"}}
REVISION = re.compile(r"[0-9a-f]{40}")
DIGEST = re.compile(r"[0-9a-f]{64}")
TRANSIENT = ("not_ready", "stale_generation", "timeout")
# A binding change may pass through these codes before the new binding answers.
BINDING_CHANGE = (*TRANSIENT, "unknown_context", "unavailable_root", "workspace_checksum_missing",
                  "unsupported_index_query")
# mcp_answers requires one generation per pass; an edit seen between two
# queries of a pass is retried like a transient refusal. IndexedMCP.decode_call
# reports the race first ("changed index generation"); navigation_context and
# indexed_batches report it only when the identity is unchanged.
GENERATION_RACES = ("changed index generation", "generation changed during", "generation changed between")
# Codes an existing connection may report while a change is still being picked up.
WAITING = ("not_ready", "timeout")
# After a retired-binding error, keep asking an existing connection this long.
RETIRED_WATCH_SECONDS = 10
MAX_BATCH = 16
CELLS = ("root", "rootPositions", "restart", "withoutTests", "nested", "parentEdits", "workspace", "methodBoundary")
# Each criterion of the issue names the cell checks that are its evidence.
CRITERIA = {
    "testScope": [("root", "oracle"), ("root", "testVariants"), ("withoutTests", "mirrorProof"),
                  ("withoutTests", "oracle"), ("withoutTests", "noTestLocations"), ("withoutTests", "refusals")],
    "methodsGenerics": [("methodBoundary", "supported"), ("methodBoundary", "indexedRefusals"),
                        ("methodBoundary", "hybridFallback"), ("root", "oracle"), ("root", "fixtureProbes"),
                        ("nested", "oracle"), ("nested", "fixtureProbes")],
    "exactPositions": [("rootPositions", "oracle"), ("rootPositions", "utf16"), ("rootPositions", "declarationFlag"),
                       ("rootPositions", "insideCodePoint"), ("rootPositions", "lineDirective")],
    "strictBatch": [("withoutTests", "mixedBatch"), ("withoutTests", "restoredLatest")],
    "oracleAgreement": [(cell, "oracle") for cell in CELLS if cell != "restart"]
                       + [("root", "batches"), ("parentEdits", "invalidAPI"), ("nested", "lsp")],
    "pathScope": [("rootPositions", "siblingIsolation"), ("nested", "nestedParent"), ("nested", "multiFolder"),
                  ("workspace", "bindings")],
    "lifecycle": [("root", "metrics"), ("restart", "store"), ("parentEdits", "recovery")],
}
BUDGET_METRICS = {"firstCorrectAnswerMs": ("root", "firstCorrectAnswerMs"),
                  "warmDefinitionP95Ms": ("root", "warmDefinitionP95Ms"),
                  "warmReferencesP95Ms": ("root", "warmReferencesP95Ms"),
                  "peakSampledMemoryBytes": ("root", "peakSampledMemoryBytes"),
                  "restartFirstCorrectAnswerMs": ("restart", "firstCorrectAnswerMs"),
                  "recoveryMs": ("parentEdits", "recoveryMs")}
IDENTITY = ("candidateSHA256", "backendSHA256", "backendManifestSHA256", "sdkSHA256", "fixtureSHA256",
            "sourceManifestSHA256", "queryCatalogSHA256", "profileManifestSHA256", "scopeSHA256", "sourceRevision")
# Offline Go commands read neither VCS mirrors nor the checksum database cache
# (GOPROXY and GOSUMDB are off), and both hold files that change in place.
UNSHARED_CACHE = (("cache", "vcs"), ("cache", "download", "sumdb"))
# The workspace fill is the driver's only online step. It uses Go's public
# proxy and checksum database, the profile's readonly module mode and the
# local toolchain, as the #241 driver fills its union module cache.
ONLINE_FILL = {"GOPROXY": "https://proxy.golang.org", "GOSUMDB": "sum.golang.org", "GOFLAGS": "-mod=readonly",
               "GOTOOLCHAIN": "local"}
ENVIRONMENT_ERRORS = (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError)


class Blocked(restart.Blocked):
    """The prepared fixture or environment cannot produce the evidence."""


# ---- fixture ---------------------------------------------------------------------------------------------------

def relative_path(name):
    if not isinstance(name, str) or not name:
        return False
    path = Path(name)
    return not path.is_absolute() and ".." not in path.parts and path.as_posix() == name


def valid_probe(probe):
    return (isinstance(probe, dict) and isinstance(probe.get("id"), str) and probe["id"].startswith("x-")
            and relative_path(probe.get("file")) and isinstance(probe.get("anchor"), str)
            and isinstance(probe.get("token"), str) and probe["token"] != "" and probe["anchor"].count(probe["token"]) == 1
            and probe.get("operations") in (["definition"], ["references"], ["definition", "references"])
            and type(probe.get("includeDeclaration")) is bool)


def valid_edit(edit):
    """A frozen edit replaces one exact text or inserts after a marker that follows an anchor."""
    if not isinstance(edit, dict) or not relative_path(edit.get("file")) or guard.protected(edit["file"]):
        return False
    if "before" in edit:
        return (isinstance(edit["before"], str) and isinstance(edit.get("after"), str) and edit["before"] != ""
                and edit["before"] != edit["after"])
    return all(isinstance(edit.get(key), str) and edit[key] != "" for key in ("anchor", "insertAfter", "insert"))


def separates_columns(prefix):
    """Whether text before a token on its line has more UTF-8 bytes than UTF-16 code units."""
    return len(prefix.encode()) != len(prefix.encode("utf-16-le")) // 2


def go_identifier(name):
    return (isinstance(name, str) and name != "" and not name[0].isdigit()
            and all(character == "_" or character.isalpha() or character.isdigit() for character in name))


def valid_code_point(point, patched):
    """The probe's token is an identifier that the patch adds, with one multi-byte character inside it.

    A byte offset inside that character falls inside the identifier, so only a
    code point boundary check can refuse it.
    """
    return (isinstance(point, dict) and isinstance(point.get("anchor"), str) and "\n" not in point["anchor"]
            and patched.count(point["anchor"]) == 1 and go_identifier(point.get("token"))
            and point["anchor"].count(point["token"]) == 1
            and isinstance(point.get("inside"), str) and len(point["inside"]) == 1
            and len(point["inside"].encode()) >= 2 and point["token"].count(point["inside"]) == 1)


def load_fixture(path=FIXTURE):
    """Read the frozen fixture and check it against the pinned profile and query catalogs."""
    fixture = json.loads(path.read_text(encoding="utf-8"))
    if (fixture.get("format") != 1 or fixture.get("corpus") != "x-tools-current"
            or not isinstance(fixture.get("revision"), str) or not REVISION.fullmatch(fixture["revision"])
            or type(fixture.get("warmRepeats")) is not int or not 1 <= fixture["warmRepeats"] <= 20):
        raise ValueError("invalid x/tools fixture manifest")
    named = fixture.get("profiles")
    if not isinstance(named, dict) or named.keys() != set(PROFILE_KEYS):
        raise ValueError("the x/tools fixture must name its root, test-excluded and nested profiles")
    # Every lane attaches a hybrid or LSP client, whose native keeper runs the
    # whole-module package preflight against that profile's module cache.
    preflights = fixture.get("nativePreflight")
    if (not isinstance(preflights, list) or len(preflights) != len(set(preflights))
            or set(preflights) != set(named.values())):
        raise ValueError("every x/tools profile needs a native preflight")
    probes = fixture.get("probes")
    if not isinstance(probes, dict) or probes.keys() != set(PROBE_KINDS):
        raise ValueError("the x/tools fixture must group its probes by root and nested module")
    names = []
    for group, rows in probes.items():
        if (not isinstance(rows, list) or not all(valid_probe(row) for row in rows)
                or {row.get("kind") for row in rows} != PROBE_KINDS[group]):
            raise ValueError(f"invalid {group} probes in the x/tools fixture")
        if any(row["file"].startswith("gopls/") != (group == "nested") for row in rows):
            raise ValueError("nested probes must start in the gopls module and root probes outside it")
        names.extend(row["id"] for row in rows)
    if len(names) != len(set(names)):
        raise ValueError("the x/tools fixture probes must be distinct")
    parent = fixture.get("nestedParent")
    nested = {row["id"]: row for row in probes["nested"]}
    if (not isinstance(parent, dict) or parent.get("probe") not in nested
            or nested[parent["probe"]]["kind"] != "nested-parent" or "definition" not in nested[parent["probe"]]["operations"]
            or not isinstance(parent.get("definition"), list) or len(parent["definition"]) != 2
            or parent["definition"][0] != "repository" or not relative_path(parent["definition"][1])
            or parent["definition"][1].startswith("gopls/") or not isinstance(parent.get("rootProbe"), str)):
        raise ValueError("the nested parent probe must resolve into the parent module of the repository")
    positions = fixture.get("positions")
    if (not valid_edit(positions) or "before" not in positions or positions.get("crlf") is not True
            or not isinstance(positions.get("token"), str) or positions["after"].count(positions["token"]) != 1
            or not separates_columns(positions["after"].split(positions["token"])[0].rsplit("\n", 1)[-1])):
        raise ValueError("the positions patch must put a multi-byte character before its token")
    if not valid_code_point(positions.get("codePoint"), positions["after"]):
        raise ValueError("the code point probe must name a multi-byte character inside an identifier of the patch")
    directive = positions.get("lineDirective")
    if (not valid_edit(directive) or "before" not in directive or directive["file"] == positions["file"]
            or not directive["after"].startswith("//line ") or not directive["after"].endswith("\n" + directive["before"])
            or directive.get("anchor") != directive["before"] or not isinstance(directive.get("token"), str)
            or directive["anchor"].count(directive["token"]) != 1):
        raise ValueError("the line directive patch must precede an anchored declaration in another file")
    changes = fixture.get("parentEdits")
    invalid = (changes or {}).get("invalidAPI")
    if (not isinstance(changes, dict) or not valid_edit(changes.get("body")) or "before" in changes["body"]
            or not valid_edit(invalid) or "before" not in invalid
            or not relative_path(invalid.get("diagnosticFile")) or not invalid["diagnosticFile"].startswith("gopls/")
            or not isinstance(invalid.get("diagnostic"), str) or invalid["diagnostic"] == ""
            or not isinstance(invalid.get("errorCodes"), list) or not invalid["errorCodes"]
            or set(invalid["errorCodes"]) & set(TRANSIENT)
            or invalid["file"].startswith("gopls/") or changes["body"]["file"].startswith("gopls/")):
        raise ValueError("the parent edits must change the parent module and name the consumer diagnostic")
    batch = fixture.get("mixedBatch")
    if not isinstance(batch, dict) or batch.get("operation") not in ("definition", "references"):
        raise ValueError("invalid mixed batch")
    workspace = fixture.get("workspace")
    if (not isinstance(workspace, dict) or workspace.get("modules") != [".", "gopls"]
            or workspace.get("editAuthority") != ["go.work", "go.work.sum"]):
        raise ValueError("the workspace lane must add root and gopls to a generated go.work")
    boundary = fixture.get("methodBoundary")
    if (not isinstance(boundary, dict) or not relative_path(boundary.get("corpus"))
            or boundary.get("refusalCode") != "unsupported_index_query"):
        raise ValueError("invalid method boundary fixture")
    check_catalog(fixture)
    return fixture


def check_catalog(fixture):
    """Require the named profiles and catalog queries to be the pinned campaign cells."""
    source = {"corpus": fixture["corpus"]}
    named = fixture["profiles"]
    root, root_modules, root_queries = profiles.load_recipe(source, named["root"])
    excluded, _, excluded_queries = profiles.load_recipe(source, named["rootWithoutTests"])
    nested, nested_modules, _ = profiles.load_recipe(source, named["nested"])
    if (root_modules != ["."] or root["workspace"] != "off" or not root["indexTests"]
            or excluded["root"] != "." or excluded["indexTests"] or nested_modules != ["gopls"]
            or nested["workspace"] != "off" or not nested["indexTests"]):
        raise ValueError("the x/tools profiles must be the root, test-excluded root and nested gopls modules")
    ids = {query["id"]: query for query in root_queries}
    batch, parent = fixture["mixedBatch"], fixture["nestedParent"]
    refusals = excluded.get("indexedRefusals", {})
    if (batch["supported"] not in {query["id"] for query in excluded_queries} or batch["refused"] not in refusals
            or ids.get(batch["refused"], {}).get("scope") != "test" or batch["operation"] not in ids[batch["refused"]]["operations"]
            or excluded.get("hybridRefusals") != refusals):
        raise ValueError("the mixed batch must pair a supported query with the preregistered test-file refusal")
    if parent["rootProbe"] not in ids or "definition" not in ids[parent["rootProbe"]]["operations"]:
        raise ValueError("the nested parent probe must compare with a root definition query")


def method_corpus(fixture):
    """Load the controlled method-reference corpus and split its queries."""
    corpus = json.loads(FIXTURE.with_name(fixture["methodBoundary"]["corpus"]).read_text(encoding="utf-8"))
    if (corpus.get("format") != 1 or not isinstance(corpus.get("module"), str) or not corpus.get("sources")
            or not all(relative_path(name) and name.endswith(".go") for name in corpus["sources"])):
        raise ValueError("invalid method reference corpus")
    supported, refused = [], []
    for row in corpus["queries"]:
        query = {"id": "m-" + re.sub(r"[^a-z0-9]+", "-", row["name"].lower()).strip("-"), "file": row["file"],
                 "anchor": row["anchor"], "token": row["token"], "operations": ["references"],
                 "includeDeclaration": True}
        if row["candidate"] == "complete":
            supported.append(dict(query, expectedLocations=row["expectedLocations"]))
        elif row["candidate"] == "refused":
            refused.append(query)
    if not supported or not refused or len({q["id"] for q in supported + refused}) != len(supported) + len(refused):
        raise ValueError("the method corpus must hold distinct supported and refused queries")
    return corpus, supported, refused


# ---- pure helpers and verdicts ---------------------------------------------------------------------------------

def worst(statuses):
    statuses = [status for status in statuses if status != "NOT APPLICABLE"]
    return "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses or not statuses else "PASS"


def finish(cell):
    """Derive a cell's status from its checks and error; a cell without either has no evidence."""
    checks = cell.setdefault("checks", {})
    error = cell.get("error")
    cell["status"] = worst([status for status, _ in checks.values()] + ([error[0]] if error else []))
    reasons = [f"{name}: {reason}" for name, (status, reason) in checks.items() if status != "PASS" and reason]
    if error:
        reasons.append(error[1])
    if not checks and not error:
        reasons.append("no evidence was recorded")
    cell["reason"] = "; ".join(reasons) or None
    return cell


def blocked_cell(reason):
    return finish({"checks": {}, "error": ["BLOCKED", reason]})


def apply_edit(data, edit):
    """Apply one frozen edit to bytes; a marker that does not resolve exactly once is a fixture error."""
    if "before" in edit:
        old, new = edit["before"].encode(), edit["after"].encode()
        if data.count(old) != 1:
            raise Blocked(f"the frozen edit does not occur exactly once in {edit['file']}")
        return data.replace(old, new)
    anchor = edit["anchor"].encode()
    if data.count(anchor) != 1:
        raise Blocked(f"the frozen edit anchor does not occur exactly once in {edit['file']}")
    marker = edit["insertAfter"].encode()
    start = data.find(marker, data.index(anchor) + len(anchor))
    if start < 0:
        raise Blocked(f"the frozen edit marker does not follow its anchor in {edit['file']}")
    cut = start + len(marker)
    return data[:cut] + edit["insert"].encode() + data[cut:]


def to_crlf(data):
    if b"\r" in data:
        raise Blocked("the positions file already contains carriage returns")
    return data.replace(b"\n", b"\r\n")


def byte_column(data, offset):
    return offset - (data.rfind(b"\n", 0, offset) + 1)


def utf16_verdict(data, offset, position, answers, identity):
    """The token must sit at different byte and UTF-16 columns of a CRLF file, with a later reference."""
    if b"\r\n" not in data or byte_column(data, offset) == position["character"]:
        return "BLOCKED", "the positions patch does not separate byte and UTF-16 columns in a CRLF file"
    definition = answers.get("definition") or []
    if [span[:4] for span in definition] != [[*identity, position["line"], position["character"]]]:
        return "FAIL", f"the definition {definition[:1]} does not start at the UTF-16 position {position}"
    later = [span for span in answers.get("references") or [] if tuple(span[:2]) == identity and span[2] > position["line"]]
    if not later:
        return "BLOCKED", "no reference follows the patched token in the CRLF file"
    return "PASS", None


def declaration_verdict(with_declaration, without_declaration, definition):
    """Both reference flags must be nonempty and differ by exactly the declaration."""
    if not with_declaration or not without_declaration or not definition:
        return "BLOCKED", "a known-positive reference set is empty"
    if definition[0] in without_declaration:
        return "FAIL", "includeDeclaration=false still returns the declaration"
    if sorted(without_declaration + [definition[0]]) != sorted(with_declaration):
        return "FAIL", "includeDeclaration=true is not the references without the declaration plus the declaration"
    return "PASS", None


def start_verdict(definition, identity, position, label):
    """The definition must be one span that starts at the token's exact UTF-16 position."""
    if [span[:4] for span in definition] != [[*identity, position["line"], position["character"]]]:
        return "FAIL", f"the {label} definition {definition[:1]} does not start at the UTF-16 position {position}"
    return "PASS", None


def code_point_verdict(rows):
    """An identifier answers at its first byte and refuses a byte offset inside one of its code points.

    The boundary answer shows that the refusal comes from the offset, not
    from a position outside any identifier.
    """
    if not rows:
        return "BLOCKED", "no code point probe was sent"
    for frontend, row in rows.items():
        boundary, inside = row.get("boundary") or {}, row.get("inside") or {}
        if boundary.get("outcome") != "ACCEPTED" or not boundary.get("locations") or boundary.get("errorCode"):
            return "FAIL", f"the {frontend} tool did not answer the identifier at its first byte: {summary(boundary)}"
        if not refused(inside):
            return "FAIL", f"the {frontend} tool did not refuse a byte offset inside a code point: {summary(inside)}"
    return "PASS", None


def directive_verdict(definition, identity, line):
    """A //line directive must not move the definition from its physical file and line."""
    if len(definition) != 1:
        return "FAIL", f"the line-directive probe has {len(definition)} definitions"
    if tuple(definition[0][:2]) != identity or definition[0][2] != line:
        return "FAIL", f"the definition {definition[0][:3]} is not at the physical location {[*identity, line]}"
    return "PASS", None


def refused(row, codes=None):
    """A refusal is a typed error with no locations, results or native fallback, seen before its deadline.

    Without frozen codes any final code counts; a transient one refuses nothing.
    """
    return (isinstance(row, dict) and row.get("outcome") == "REFUSED" and not row.get("fallback") and not row.get("late")
            and isinstance(row.get("errorCode"), str)
            and (row["errorCode"] not in TRANSIENT if codes is None else row["errorCode"] in codes))


def summary(row):
    return {key: row.get(key) for key in ("kind", "outcome", "errorCode", "code", "engine", "fallback", "late") if key in row}


def refusal_verdict(rows, codes, label):
    for name, row in rows.items():
        if not refused(row, codes):
            expected = "a typed error" if codes is None else sorted(codes)
            return "FAIL", f"{label} {name} was not refused with {expected}: {summary(row)}"
    return ("PASS", None) if rows else ("BLOCKED", f"no {label} refusal was recorded")


def preregistered_verdict(rows, profile):
    """Each frontend refuses each preregistered probe with its own declared code."""
    if not rows or not any(rows.values()):
        return "BLOCKED", "no test-file refusal was recorded"
    for frontend, observed in rows.items():
        expected = profile[frontend + "Refusals"]
        if set(observed) != set(expected):
            return "BLOCKED", f"the {frontend} refusals do not cover the preregistered probes"
        for name, row in observed.items():
            if not refused(row, {expected[name]}):
                return "FAIL", f"{frontend} test-file probe {name} was not refused with {expected[name]}: {summary(row)}"
    return "PASS", None


def batch_verdict(rows):
    """A mixed strict batch must fail as a whole with a typed error and no per-item results."""
    if not rows:
        return "BLOCKED", "no mixed batch was sent"
    for frontend, row in rows.items():
        if row.get("kind") != "error" or not isinstance(row.get("errorCode"), str):
            return "FAIL", f"the {frontend} mixed batch did not fail as a whole: {summary(row)}"
        if row["errorCode"] in TRANSIENT:
            return "FAIL", f"the {frontend} mixed batch was not judged, only refused with {row['errorCode']}"
        if row.get("results") or row.get("locations") or row.get("fallback"):
            return "FAIL", f"the {frontend} mixed batch returned partial results or a native fallback"
    return "PASS", None


def package_clause(data):
    match = re.search(rb"^package\s+(\w+)", data, re.MULTILINE)
    return match.group(1).decode() if match else None


def test_kinds(answers, read):
    """Classify the test files the answers reach as same-package or external test packages.

    read returns a file's bytes, or None for a root the lane does not own
    (the SDK or module cache), whose test files are not the checkout's.
    """
    kinds = {}
    for operations in answers.values():
        for spans in operations.values():
            for span in spans:
                key = tuple(span[:2])
                if key[1].endswith("_test.go") and key not in kinds:
                    data = read(key)
                    if data is None:
                        continue
                    name = package_clause(data)
                    kinds[key] = "external" if name and name.endswith("_test") else "internal"
    return kinds


def test_variant_verdict(kinds):
    missing = sorted({"internal", "external"} - set(kinds.values()))
    if missing:
        return "BLOCKED", f"the frozen probes reach no {' or '.join(missing)} test package file"
    return "PASS", None


def test_locations(answers):
    return sorted({span[1] for operations in answers.values() for spans in operations.values() for span in spans
                   if span[1].endswith("_test.go")})


def nested_parent_verdict(nested, root, fixture):
    """The nested import must resolve into the parent module, at the root context's own declaration.

    Both inputs are private-gopls oracles; the product is compared with them
    separately. An oracle that disagrees with the frozen fixture is BLOCKED.
    """
    parent = fixture["nestedParent"]
    spans = (nested.get(parent["probe"]) or {}).get("definition") or []
    if len(spans) != 1 or spans[0][:2] != parent["definition"]:
        return "BLOCKED", f"the nested oracle does not resolve the import to {parent['definition']}: {spans}"
    ours = (root.get(parent["rootProbe"]) or {}).get("definition") or []
    if len(ours) != 1 or ours[0][1:] != spans[0][1:]:
        return "BLOCKED", "the nested and root oracles disagree on the parent declaration"
    return "PASS", None


def fixture_probe_verdict(excluded, answers, group, fixture):
    """Every frozen probe kind must resolve inside the selected sources and be answered."""
    wanted = [row["id"] for row in fixture["probes"][group]]
    missing = {name: excluded[name] for name in wanted if name in excluded}
    if missing:
        return "BLOCKED", "unresolved fixture probes: " + ", ".join(f"{name} ({why})" for name, why in missing.items())
    if not set(wanted) <= set(answers):
        return "BLOCKED", "a fixture probe has no recorded answer"
    return "PASS", None


def compare(observed, expected, label):
    if observed == expected:
        return "PASS", None
    differing = sorted(name for name in set(observed) | set(expected) if observed.get(name) != expected.get(name))
    return "FAIL", f"{label} differs from the independent oracle for {differing[:5]}"


def batch_sizes_verdict(rows):
    for size in ("1", str(MAX_BATCH)):
        if not (rows.get(size) or {}).get("matches"):
            return "FAIL", f"the {size}-query batches differ from the independent oracle"
    if rows.get("operations", 0) < MAX_BATCH:
        return "BLOCKED", f"the root lane has fewer than {MAX_BATCH} operations for a full batch"
    return "PASS", None


def coverage(answers, refusals=None, fallback=0):
    refusals = refusals or {}
    return {"probes": len(answers) + len(refusals), "accepted": len(answers),
            "refused": sum(refused(row) for row in refusals.values()),
            "failed": sum(not refused(row) for row in refusals.values()), "fallback": fallback}


def steady_memory(record):
    """Median sampled memory after the first warm round started; None without such samples."""
    warm = [row["startMs"] for row in record["operations"] if type(row.get("round")) is int and row["round"] > 0]
    kind = record.get("memoryKind")
    if not warm or not kind:
        return None
    values = [row[kind] for row in record["ownedProcessSamples"] if row["startMs"] >= min(warm) and row.get(kind)]
    return statistics.median(values) if values else None


def budget_observations(cells):
    """Read each budget metric from the cell that records it, in a candidate run or a calibration."""
    return {name: ((cells.get(cell) or {}).get("metrics") or {}).get(key) for name, (cell, key) in BUDGET_METRICS.items()}


def performance_verdict(result, budget):
    """Compare recorded metrics with a frozen budget; a missing budget or metric blocks the verdict."""
    observed = budget_observations(result.get("cells") or {})
    if budget is None:
        return "BLOCKED", "no frozen x-tools-current performance and recovery budget was supplied", observed
    identity = result.get("identity") or {}
    try:
        frozen = acceptance_verdict.parse_timestamp(budget.get("frozenAt"))
        started = acceptance_verdict.parse_timestamp(result.get("startedAt"))
    except (TypeError, ValueError):
        frozen = started = None
    if (budget.get("format") != 1 or budget.get("corpus") != "x-tools-current"
            or budget.get("candidateSHA256") != identity.get("candidateSHA256")
            or not DIGEST.fullmatch(str(budget.get("baselineSHA256"))) or frozen is None or not frozen < started):
        return "BLOCKED", "the budget was not frozen for this candidate before the run", observed
    limits = budget.get("max") or {}
    exceeded = sorted(name for name, value in observed.items() if acceptance_verdict.metric(value)
                      and acceptance_verdict.metric(limits.get(name)) and value > limits[name])
    if exceeded:
        # A measured breach stands even when another limit or metric is missing.
        return "FAIL", "exceeded frozen limits: " + ", ".join(exceeded), observed
    missing = sorted(name for name in BUDGET_METRICS if not acceptance_verdict.metric(limits.get(name)))
    if missing:
        return "BLOCKED", "the budget lacks limits: " + ", ".join(missing), observed
    unmeasured = sorted(name for name, value in observed.items() if not acceptance_verdict.metric(value))
    if unmeasured:
        return "BLOCKED", "metrics were not recorded: " + ", ".join(unmeasured), observed
    return "PASS", None, observed


def evidence_verdict(result):
    identity = result.get("identity") or {}
    missing = [name for name in IDENTITY if not identity.get(name)]
    if missing:
        return "BLOCKED", "missing identity digests: " + ", ".join(missing)
    absent = [name for name in CELLS if (result.get("cells", {}).get(name) or {}).get("status") not in acceptance_verdict.VERDICTS]
    if absent:
        return "BLOCKED", "cells without a verdict: " + ", ".join(absent)
    checkout = (result.get("checkouts") or {}).get("repository") or {}
    if not checkout.get("afterSHA256") or checkout.get("afterSHA256") != checkout.get("beforeSHA256"):
        return "BLOCKED", "the prepared checkout guard has no matching before and after digests"
    if result.get("cleanup"):
        # A leftover worktree entry stays in the prepared repository's Git metadata.
        return "BLOCKED", "cleanup left owned resources behind: " + "; ".join(result["cleanup"][:3])
    changed_caches = sorted(name for name, row in (result.get("preparedModuleCaches") or {}).items()
                            if not row.get("after") or row.get("after") != row.get("before"))
    if changed_caches:
        return "BLOCKED", "a prepared module cache changed during the run: " + ", ".join(changed_caches)
    return "PASS", None


def reduce_result(result, budget=None):
    """Map recorded cell checks onto the issue's criteria; a check without evidence is BLOCKED."""
    cells = result.get("cells") or {}
    criteria = {}
    for name, needed in CRITERIA.items():
        statuses, reasons = [], []
        for cell, check in needed:
            row = (cells.get(cell) or {}).get("checks", {}).get(check) or ["BLOCKED", "no evidence"]
            statuses.append(row[0])
            if row[0] != "PASS":
                reasons.append(f"{cell}.{check}: {row[1]}")
        for cell in dict.fromkeys(cell for cell, _ in needed):
            # The error may follow the cell's last check, as a failed restore does, so it counts next to the checks.
            error = (cells.get(cell) or {}).get("error")
            if error:
                statuses.append(error[0])
                reasons.append(f"{cell}: {error[1]}")
        criteria[name] = {"status": worst(statuses), "reason": "; ".join(reasons) or None}
    status, reason, observed = performance_verdict(result, budget)
    criteria["performance"] = {"status": status, "reason": reason, "observed": observed}
    status, reason = evidence_verdict(result)
    criteria["evidence"] = {"status": status, "reason": reason}
    failed = [f"{name}: {row['reason']}" for name, row in criteria.items() if row["status"] != "PASS"]
    return {"status": worst([row["status"] for row in criteria.values()]), "reason": " | ".join(failed) or None,
            "criteria": criteria}


def relative_queries(queries, prefix):
    """Rebase repository-relative queries onto a module root, dropping those outside it."""
    result = []
    for query in deepcopy(queries):
        path = Path(query["file"])
        if prefix == Path(".") or path.is_relative_to(prefix):
            result.append(dict(query, file=path.relative_to(prefix).as_posix()))
    return result


def workspace_patterns(root_patterns, nested_patterns):
    nested = []
    for pattern in nested_patterns:
        tail = pattern.removeprefix("./")
        nested.append("./gopls" if tail in ("", ".") else "./gopls/" + tail)
    return list(root_patterns) + nested


def workspace_filters(root_filters, nested_filters):
    """Combine root and gopls directory filters in the root's coordinates; no root filter keeps everything."""
    if not root_filters:
        return []
    combined = list(root_filters)
    # A nested profile without filters keeps its whole module, which the root's filters would exclude.
    for item in nested_filters or ["+"]:
        if item != "-":
            moved = item[0] + "gopls" + ("/" + item[1:] if item[1:] else "")
            if moved not in combined:
                combined.append(moved)
    return combined


def admitted(directory, filters):
    """Apply gopls directory filters to a checkout-relative directory; the last matching one decides."""
    result = True
    for item in filters:
        prefix = item[1:]
        if not prefix or directory == prefix or directory.startswith(prefix + "/"):
            result = item[0] == "+"
    return result


def admit_imports(go, root, env, tags, patterns, filters, timeout):
    """Extend the workspace selection with every checkout package that it imports.

    gopls imports packages of the root module that the root profile filters
    out. goplsd refuses a selected package that needs an excluded directory
    (docs/runtime.md), so the joined selection has to be closed under imports.
    Both products receive the result. Returns the patterns, the filters and
    the added directories.
    """
    root, patterns, filters, added = Path(root).resolve(strict=True), list(patterns), list(filters), []
    while filters:
        packages = oracle_test_scope.graph(go, root, env, patterns, tags, timeout, tests=True)
        physical = {Path(package["Dir"]).resolve(strict=True) for package in packages.values() if package.get("Dir")}
        directories = sorted(path.relative_to(root).as_posix() for path in physical if path.is_relative_to(root))
        missing = [directory for directory in directories if not admitted(directory, filters)]
        if not missing:
            break
        if "." in missing:
            raise Blocked("the workspace selection imports the checkout's root package, which its filters exclude")
        for directory in missing:
            if not admitted(directory, filters):
                filters.append("+" + directory)
                patterns.append(f"./{directory}/...")
                added.append(directory)
    return patterns, filters, added


# ---- preparation and oracles -------------------------------------------------------------------------------------

def git_environment():
    return dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


def remedy(args, profile=None):
    if profile is None:
        return (f"run 'python3 scripts/shared_index_oracle.py prepare-source x-tools-current --prepared {args.prepared} "
                f"--go {args.go}'")
    return (f"run 'python3 scripts/shared_index_oracle.py prepare-profile --prepared {args.prepared} --profile {profile} "
            f"--go {args.go} --directory NEW_DIRECTORY --native-preflight' and pass --scope {profile}=NEW_DIRECTORY/scope.json")


def preflight(args, fixture):
    """Check every offline input before an oracle or agent starts; return the bound inputs."""
    if shutil.which("git") is None:
        raise Blocked("git is required for the disposable clones; install git")
    prepared = args.prepared.resolve()
    if not (prepared / "source.json").is_file() or not (prepared / "repository").is_dir():
        raise Blocked("the prepared x/tools source is missing; " + remedy(args))
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    if source.get("corpus") != fixture["corpus"] or source.get("revision") != fixture["revision"]:
        raise Blocked("the prepared source is not the pinned x-tools-current revision; " + remedy(args))
    repository = (prepared / "repository").resolve(strict=True)
    try:
        oracle.read_campaign_queries(prepared, [query["id"] for query in profiles.corpus_queries(fixture["corpus"])])
        oracle.verify_prepared_checkout(repository, source, git_environment())
    except (ValueError, subprocess.SubprocessError) as error:
        raise Blocked(f"the prepared source does not match its pins ({error}); " + remedy(args)) from error
    try:
        tools = navigation.native_tools(args.go, args.backend, args.manifest)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        raise Blocked(f"{error}; build the pinned private gopls and pass its manifest") from error
    # Bound by this corpus's profile entry, as prepare-profile records it.
    profile_digest = scale.manifest_entry_digest(profiles.PROFILES, source["corpus"])
    specs, preparations = {}, {}
    for key, name in fixture["profiles"].items():
        path = args.scope.get(name)
        if path is None or not path.is_file() or not path.with_name("preparation.json").is_file():
            raise Blocked(f"the prepared {name} profile is missing; " + remedy(args, name))
        spec = json.loads(path.read_text(encoding="utf-8"))
        preparation = json.loads(path.with_name("preparation.json").read_text(encoding="utf-8"))
        root = repository / profiles.load_recipe(source, name)[0]["root"]
        if (preparation.get("status") != "PASS" or preparation.get("profile") != name
                or preparation.get("sourceRevision") != fixture["revision"] or preparation.get("scopeSHA256") != scale.digest(path)
                or spec.get("profileID") != name or spec.get("profileManifestSHA256") != profile_digest
                or Path(spec["original"]["roots"]["checkout"]).resolve() != root.resolve()):
            raise Blocked(f"the {name} profile was prepared for other inputs; " + remedy(args, name))
        if preparation.get("sdkSHA256") != tools["sdkSHA256"]:
            raise Blocked(f"the {name} profile was prepared with another Go SDK; " + remedy(args, name))
        if not Path(spec["moduleCache"]).is_dir():
            raise Blocked(f"the {name} module cache is missing; " + remedy(args, name))
        if name in fixture["nativePreflight"] and (preparation.get("nativePreflight") or {}).get("status") != "PASS":
            raise Blocked(f"the {name} profile lacks a passing native preflight; " + remedy(args, name))
        if not spec["indexTests"] and (not (preparation.get("testExcludedProof") or {}).get("productionGraphSHA256")
                                       or not Path(spec.get("mirror", {}).get("roots", {}).get("checkout", "")).is_dir()):
            raise Blocked(f"the {name} profile lacks its verified test-free mirror; " + remedy(args, name))
        specs[key], preparations[key] = spec, preparation
    identity = {"candidateSHA256": scale.digest(args.broker), "backendSHA256": tools["backendSHA256"],
                "backendManifestSHA256": tools["backendManifestSHA256"], "sdkSHA256": tools["sdkSHA256"],
                "goVersion": tools["goVersion"], "fixtureSHA256": scale.digest(FIXTURE),
                "sourceManifestSHA256": source["sourceManifestSHA256"], "queryCatalogSHA256": source["queryCatalogSHA256"],
                "profileManifestSHA256": profile_digest, "sourceRevision": source["revision"],
                "methodCorpusSHA256": scale.digest(FIXTURE.with_name(fixture["methodBoundary"]["corpus"])),
                "scopeSHA256": {key: scale.digest(args.scope[name]) for key, name in fixture["profiles"].items()}}
    return SimpleNamespace(prepared=prepared, repository=repository, source=source, specs=specs,
                           preparations=preparations, identity=identity)


def eligible_queries(root, scope, files, queries):
    """Keep queries whose anchor resolves uniquely inside the selected sources; name the others."""
    eligible, excluded = [], {}
    for query in queries:
        path = root / query["file"]
        if not path.is_file():
            excluded[query["id"]] = "missing file"
        elif path.read_bytes().count(query["anchor"].encode()) != 1:
            excluded[query["id"]] = "anchor is not unique"
        elif scope.identify(path) not in files:
            excluded[query["id"]] = "outside the selected sources"
        else:
            eligible.append(query)
    return eligible, excluded


def build_lane(args, spec, work, roots, *, gowork, patterns, tests, filters, queries, name, module_cache=None):
    """Select one offline profile over an owned or prepared root."""
    work.mkdir(parents=True)
    # campaign_environment creates its home inside this directory.
    (work / "environment").mkdir()
    base = dict(spec, moduleCache=str(module_cache)) if module_cache else spec
    env, fixed = oracle.campaign_environment(args.go, base, work / "environment", args.timeout)
    env.update(GOWORK=gowork, GOCACHE=str(work / "build"))
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(args.go, roots["checkout"], dict(env, GOCACHE=str(work / "scope-build")),
                                       patterns, spec["tags"], args.timeout, tests=tests)
    files = scope.selected_sources(packages, tests)
    eligible, excluded = eligible_queries(roots["checkout"], scope, files, queries)
    if not eligible:
        raise Blocked(f"the {name} lane has no resolvable query: {excluded}")
    profile = {key: spec[key] for key in ("cgo", "target", "tags", "moduleMode")}
    profile.update(indexTests=tests, **{key: spec[key] for key in ("indexedRefusals", "hybridRefusals") if key in spec})
    return SimpleNamespace(name=name, root=roots["checkout"], roots=roots, env=env, scope=scope, files=files,
                           queries=eligible, excluded=excluded, profile=profile, filters=filters, tests=tests,
                           gowork=gowork, patterns=patterns, spec=spec)


def gopls_settings(lane):
    """The initialization options every private gopls of a lane receives."""
    tags = lane.profile["tags"]
    return {"buildFlags": ["-tags=" + ",".join(tags)] if tags else [], "directoryFilters": lane.filters}


@contextmanager
def private_gopls(args, lane, trace):
    """Start an independent private gopls over the lane's profile and wait for its initial workspace load."""
    with scale.lsp(args, lane.env, lane.root, "independent", None, trace.tree, profile_env={}) as peer:
        trace.call("initialize", peer.initialize, lane.root, options=gopls_settings(lane))
        yield peer


def native_pass(peer, lane, trace, queries=None):
    """Ask every query of the lane, or the given ones, once on a private gopls session."""
    return {query["id"]: navigation.query(peer, lane.root, query, lane.scope, lane.files, trace)
            for query in (lane.queries if queries is None else queries)}


def native_answers(args, lane, trace, queries=None):
    """Answer queries through an independent private gopls over the lane's profile."""
    with guard.read_only_checkout(lane.root), private_gopls(args, lane, trace) as peer:
        return native_pass(peer, lane, trace, queries)


def captured(args, lane, queries=None):
    with runtime.Trace() as trace:
        answers = native_answers(args, lane, trace, queries)
    return answers, deepcopy(trace.record())


def native_check(args, lane, relative):
    """Return private gopls's exit code and error diagnostics for one file, as acceptance_edits reads them."""
    checked = subprocess.run([str(args.backend), "check", "-severity=error", relative], cwd=lane.root, env=lane.env,
                             capture_output=True, text=True, timeout=args.timeout, check=False)
    return checked.returncode, checked.stdout


def clean_check(args, lane, relative):
    code, diagnostics = native_check(args, lane, relative)
    if code != 0 or diagnostics.strip():
        raise Blocked(f"private gopls reported an error diagnostic in {relative} for a valid source state")
    return {"file": relative, "exitCode": code, "errorDiagnostics": 0}


def frozen_diagnostic(args, lane, relative, text):
    code, diagnostics = native_check(args, lane, relative)
    if text not in diagnostics:
        raise Blocked("private gopls did not report the frozen consumer diagnostic")
    return {"file": relative, "message": text, "exitCode": code,
            "diagnosticsSHA256": hashlib.sha256(diagnostics.encode()).hexdigest()}


@contextmanager
def clones(repository, revision, work, names, problems):
    """Add detached worktrees outside the prepared checkout and always remove them again.

    Cleanup problems are appended to problems instead of replacing the run's
    own outcome.
    """
    env = git_environment()
    work.mkdir()
    added = []
    try:
        for name in names:
            scale.git(repository, "worktree", "add", "--quiet", "--detach", str(work / name), revision, env=env)
            added.append((work / name).resolve(strict=True))
        yield dict(zip(names, added))
    finally:
        for root in reversed(added):
            try:
                scale.git(repository, "worktree", "remove", "--force", str(root), env=env)
            except (OSError, subprocess.SubprocessError) as error:
                problems.append(f"git worktree remove {root.name} failed: {error}")
        for name in names:
            if (work / name).exists():
                try:
                    shutil.rmtree(work / name)
                except OSError as error:
                    problems.append(f"could not delete worktree {name}: {error.strerror or error}")
        try:
            listed = scale.git(repository, "worktree", "list", "--porcelain", "-z", env=env)
        except (OSError, subprocess.SubprocessError) as error:
            problems.append(f"git worktree list failed: {error}")
            listed = ""
        # A failed command can leave an entry without its directory, locked when add was killed.
        # git worktree prune would also drop the entries of worktrees this run does not own.
        # Git prints forward slashes on Windows too, so compare paths rather than text.
        owned = {(work / name).resolve() for name in names}
        for field in listed.split("\0"):
            left = field.removeprefix("worktree ")
            if field.startswith("worktree ") and Path(left).resolve() in owned:
                try:
                    scale.git(repository, "worktree", "remove", "--force", "--force", left, env=env)
                except (OSError, subprocess.SubprocessError) as error:
                    problems.append(f"the entry of worktree {Path(left).name} remains: {error}")


def changed(before, after, allowances):
    checked = guard.compare_checkouts(before, after, allowances)
    return checked["status"], sorted(item["path"] for item in checked["changes"])


def write_files(root, contents):
    """Replace or create files atomically, so a watcher never reads a partial file.

    acceptance_edits.write_files copies the mode of the file it replaces and
    therefore needs an existing file; go.work and go.work.sum are created.
    """
    existing = {name: data for name, data in contents.items() if (root / name).exists()}
    edits.write_files(root, existing, atomic=True)
    for name, data in contents.items():
        if name in existing:
            continue
        path = root / name
        with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as update:
            temp = Path(update.name)
        try:
            temp.chmod(0o644)
            temp.write_bytes(data)
            os.replace(temp, path)
        finally:
            temp.unlink(missing_ok=True)


def remove_files(root, names):
    for name in names:
        (root / name).unlink(missing_ok=True)


def token_line(text, token):
    """Return the line of text that holds token; a CRLF file cannot match an anchor that spans lines."""
    return next(line for line in text.split("\n") if token in line)


def positions_probes(fixture):
    positions, directive = fixture["positions"], fixture["positions"]["lineDirective"]
    point = positions["codePoint"]
    base = {"file": positions["file"], "anchor": token_line(positions["after"], positions["token"]),
            "token": positions["token"]}
    return [dict(base, id="x-positions-utf16", operations=["definition", "references"], includeDeclaration=True),
            dict(base, id="x-positions-without-declaration", operations=["references"], includeDeclaration=False),
            {"id": "x-line-directive", "file": directive["file"], "anchor": directive["anchor"],
             "token": directive["token"], "operations": ["definition", "references"], "includeDeclaration": True},
            {"id": "x-positions-code-point", "file": positions["file"], "anchor": point["anchor"],
             "token": point["token"], "operations": ["definition"], "includeDeclaration": True}]


def positions_contents(root, fixture):
    """Return the original and patched bytes of the positions and line-directive files."""
    positions, directive = fixture["positions"], fixture["positions"]["lineDirective"]
    original = {name: (root / name).read_bytes() for name in (positions["file"], directive["file"])}
    patched = {positions["file"]: to_crlf(apply_edit(original[positions["file"]], positions)),
               directive["file"]: apply_edit(original[directive["file"]], directive)}
    point = positions["codePoint"]
    if patched[positions["file"]].count(point["token"].encode()) != 1:
        raise Blocked("the code point identifier must occur once in the patched positions file")
    return original, patched


def inside_offset(data, start, fixture):
    """Return the byte offset one byte into the code point's multi-byte character, from its token's start."""
    point = fixture["positions"]["codePoint"]
    offset = start + point["token"].encode().index(point["inside"].encode()) + 1
    if not 0x80 <= data[offset] < 0xC0:
        raise Blocked("the code point offset does not fall inside a multi-byte character")
    return offset


def position_checks(answers, state, fixture):
    utf16, without, directive, point = (probe["id"] for probe in state.probes)
    file = fixture["positions"]["file"]
    data = state.patched[file]
    return {"utf16": list(utf16_verdict(data, state.tokenOffset, state.position, answers[utf16], ("checkout", file))),
            "declarationFlag": list(declaration_verdict(answers[utf16]["references"], answers[without]["references"],
                                                        answers[utf16]["definition"])),
            "lineDirective": list(directive_verdict(answers[directive]["definition"],
                                                    ("checkout", fixture["positions"]["lineDirective"]["file"]), state.line)),
            "codePointDefinition": list(start_verdict(answers[point]["definition"], ("checkout", file),
                                                      state.codePointPosition, "code point identifier"))}


def prepare_positions(args, fixture, root_lane, clone, ctx):
    """Capture the oracle of the UTF-8/CRLF and //line patch in clone A, then restore it."""
    lane = build_lane(args, root_lane.spec, ctx.work / "positions", {"checkout": clone}, gowork="off",
                      patterns=root_lane.patterns, tests=True, filters=root_lane.filters,
                      queries=root_lane.queries, name="positions")
    # The cell compares clone A before and after the patch with the prepared root oracle.
    if [query["id"] for query in lane.queries] != [query["id"] for query in root_lane.queries]:
        raise Blocked("clone A selects other root queries than the prepared checkout")
    baseline = guard.snapshot_checkout(clone)
    original, patched = positions_contents(clone, fixture)
    probes = positions_probes(fixture)
    write_files(clone, patched)
    try:
        status, paths = changed(baseline, guard.snapshot_checkout(clone), sorted(patched))
        if status != "PASS" or paths != sorted(patched):
            raise Blocked("the positions patch changed unexpected files")
        eligible, excluded = eligible_queries(clone, lane.scope, lane.files, probes)
        if excluded:
            raise Blocked(f"the positions probes do not resolve: {excluded}")
        answers, trace = captured(args, lane, eligible)
        offset, position = oracle.query_point(clone, probes[0])
        line = oracle.query_point(clone, probes[2])[1]["line"]
        point_offset, point_position = oracle.query_point(clone, probes[3])
    finally:
        write_files(clone, original)
    if guard.snapshot_checkout(clone)["sha256"] != baseline["sha256"]:
        raise Blocked("the positions oracle did not restore clone A")
    data = patched[fixture["positions"]["file"]]
    state = SimpleNamespace(lane=lane, baseline=baseline, original=original, patched=patched, probes=eligible,
                            answers=answers, trace=trace, tokenOffset=offset, position=position, line=line,
                            codePointOffset=point_offset, codePointPosition=point_position,
                            insideOffset=inside_offset(data, point_offset, fixture))
    unusable = {name: row for name, row in position_checks(answers, state, fixture).items() if row[0] != "PASS"}
    if unusable:
        raise Blocked(f"the positions oracle does not exercise the fixture: {unusable}")
    return state


def edits_lane(args, nested_lane, clone, work):
    """Select the nested profile in clone B, whose parent module the parent edits change."""
    lane = build_lane(args, nested_lane.spec, work, {"checkout": clone / "gopls", "repository": clone},
                      gowork="off", patterns=nested_lane.patterns, tests=True, filters=nested_lane.filters,
                      queries=nested_lane.queries, name="edits")
    if [query["id"] for query in lane.queries] != [query["id"] for query in nested_lane.queries]:
        raise Blocked("clone B selects other nested queries than the prepared checkout")
    return lane


def prepare_edits(args, fixture, nested_lane, nested_oracle, clone, ctx):
    """Capture private-gopls states for the parent edits observed from the nested module in clone B."""
    lane = edits_lane(args, nested_lane, clone, ctx.work / "edits")
    changes = fixture["parentEdits"]
    consumer = changes["invalidAPI"]["diagnosticFile"].removeprefix("gopls/")
    baseline = guard.snapshot_checkout(clone)
    states = {"baseline": {"diagnostics": clean_check(args, lane, consumer)}}
    for name in ("body", "invalidAPI"):
        edit = changes[name]
        original = (clone / edit["file"]).read_bytes()
        write_files(clone, {edit["file"]: apply_edit(original, edit)})
        try:
            status, paths = changed(baseline, guard.snapshot_checkout(clone), [edit["file"]])
            if status != "PASS" or paths != [edit["file"]]:
                raise Blocked(f"the {name} edit changed unexpected files")
            if name == "body":
                answers, trace = captured(args, lane)
                states[name] = {"answers": answers, "runtime": trace, "observable": answers != nested_oracle,
                                "diagnostics": clean_check(args, lane, consumer)}
            else:
                states[name] = {"diagnostic": frozen_diagnostic(args, lane, consumer, edit["diagnostic"])}
        finally:
            write_files(clone, {edit["file"]: original})
    states["restored"] = {"diagnostics": clean_check(args, lane, consumer)}
    if guard.snapshot_checkout(clone)["sha256"] != baseline["sha256"]:
        raise Blocked("the parent edit oracles did not restore clone B")
    return SimpleNamespace(lane=lane, baseline=baseline, states=states)


def prepared_caches(fixture, specs):
    """Name the module caches of the given prepared profiles, without repeats."""
    caches = {}
    for key, spec in specs.items():
        cache = Path(spec["moduleCache"]).resolve(strict=True)
        if not cache.is_dir():
            raise Blocked(f"the {fixture['profiles'][key]} module cache is not a directory")
        if cache not in caches.values():
            caches[fixture["profiles"][key]] = cache
    return caches


def same_bytes(first, second):
    if os.path.samefile(first, second):
        return True
    if first.stat().st_size != second.stat().st_size:
        return False
    with first.open("rb") as left, second.open("rb") as right:
        while True:
            chunk = left.read(1 << 20)
            if chunk != right.read(1 << 20):
                return False
            if not chunk:
                return True


def linkable(relative):
    """Whether the union may hard-link this module cache file.

    Go never writes an extracted module file or a downloaded zip in place:
    it extracts a module once and saves a zip under a temporary name that it
    renames. In cache/download it edits each version list in place, rewrites
    a missing or damaged zip hash in place (checkMod, then hashZip), and
    opens lock files for writing. Those files are small, so every file there
    except the zip is copied instead of being judged one by one.
    """
    parts = relative.parts
    return parts[0] != "cache" or (parts[:2] == ("cache", "download") and relative.suffix == ".zip")


def union_module_cache(caches, target):
    """Merge prepared module caches into the new directory target without changing them.

    Extracted module files and zips are hard-linked where the file system
    allows it and copied otherwise. The download metadata next to the zips
    is always copied, so a Go command that rewrites it in place changes only
    the union. Module path and version name every entry, so a file present
    in several caches must have the same bytes. Different bytes, a symbolic
    link or an interrupted extraction is BLOCKED. Each module's version list
    names the versions its cache holds, so the lists are merged instead.
    """
    target.mkdir()
    counts = {"linked": 0, "copied": 0, "metadata": 0, "shared": 0, "versionLists": 0}
    lists = {}
    for cache in caches:
        for directory, names, entries in os.walk(cache):
            base = Path(directory)
            relative = base.relative_to(cache)
            names[:] = [name for name in names if (relative / name).parts not in UNSHARED_CACHE]
            (target / relative).mkdir(exist_ok=True)
            for name in (*names, *entries):
                if (base / name).is_symlink() or restart.interrupted_cache_entry(relative / name):
                    raise Blocked(f"a prepared module cache holds a linked or interrupted entry: "
                                  f"{(relative / name).as_posix()}")
            for name in entries:
                source, destination = base / name, target / relative / name
                if name == "list" and base.name == "@v":
                    lines = source.read_text(encoding="utf-8").splitlines()
                    lists.setdefault(destination, set()).update(line.strip() for line in lines if line.strip())
                elif destination.exists():
                    if not same_bytes(source, destination):
                        raise Blocked(f"the prepared module caches hold different bytes for "
                                      f"{(relative / name).as_posix()}")
                    counts["shared"] += 1
                elif not linkable(relative / name):
                    shutil.copy2(source, destination)
                    counts["metadata"] += 1
                else:
                    try:
                        os.link(source, destination)
                        counts["linked"] += 1
                    except OSError:
                        shutil.copy2(source, destination)
                        counts["copied"] += 1
    for destination, versions in lists.items():
        # A new file, never a link, so a later rewrite cannot reach a prepared cache.
        # Go sorts the versions when it reads the list.
        destination.write_text("".join(version + "\n" for version in sorted(versions)), encoding="utf-8")
        counts["versionLists"] += 1
    return counts


def cache_files(cache):
    """Map each file below a module cache to its size and identity, without following links."""
    files = {}
    for directory, _, entries in os.walk(cache):
        for name in entries:
            path = Path(directory) / name
            info = path.lstat()
            files[path.relative_to(cache).as_posix()] = (info.st_size, info.st_ino, info.st_nlink, info.st_mtime_ns)
    return files


def cache_inventory(cache):
    """Digest every file's path, size and bytes below a module cache, without following links."""
    rows, total = [], 0
    for relative, (size, *_) in sorted(cache_files(cache).items()):
        path = cache / relative
        content = "link:" + os.readlink(path) if path.is_symlink() else scale.digest(path)
        rows.append(f"{relative}\t{size}\t{content}\n")
        total += size
    return {"files": len(rows), "bytes": total, "sha256": hashlib.sha256("".join(rows).encode()).hexdigest()}


def unescape_module(text):
    """Undo the module cache's case encoding, where !x stands for X."""
    return re.sub(r"!([a-z])", lambda match: match.group(1).upper(), text)


def added_modules(added):
    """Return path@version with the sizes of the go.mod and zip files a fill downloaded."""
    modules = {}
    for relative, size in sorted(added.items()):
        prefix, separator, name = relative.partition("/@v/")
        stem, _, extension = name.rpartition(".")
        if (separator and prefix.startswith("cache/download/") and not prefix.startswith("cache/download/sumdb/")
                and extension in ("mod", "zip")):
            module = unescape_module(prefix.removeprefix("cache/download/")) + "@" + unescape_module(stem)
            modules.setdefault(module, {})[extension] = size
    return modules


def run_go(go, words, root, env, timeout, commands):
    """Run one Go command of the online fill and record its exit code; a failure is BLOCKED naming it."""
    line = "go " + shlex.join(words)
    done = subprocess.run([str(go), *words], cwd=root, env=env, capture_output=True, text=True, timeout=timeout,
                          check=False)
    commands.append({"command": line, "exitCode": done.returncode})
    if done.returncode:
        raise Blocked(f"the online workspace fill failed: '{line}' exited {done.returncode}: "
                      + " ".join(done.stderr.split())[-400:])
    return done.stdout


def fill_workspace_cache(go, root, env, steps, timeout):
    """Download what the strict offline workspace gate needs into the union cache, online.

    env is the offline workspace environment whose GOMODCACHE is the union;
    the fill replaces only ONLINE_FILL and runs the gate's own commands, so
    it adds exactly the modules and checksums the gate reads. Downloads are
    verified against go.sum, go.work.sum or the checksum database. Version
    lists, zip hashes and lock files in the union are its own copies; zips
    and extracted files are links, and Go replaces a zip by renaming a new
    file. A linked file that still changed means a prepared cache changed,
    which is BLOCKED.
    """
    online = dict(env, **ONLINE_FILL)
    union = Path(online["GOMODCACHE"])
    before = cache_files(union)
    commands = []
    try:
        settings = json.loads(run_go(go, ["env", "-json", *ONLINE_FILL, "GONOSUMDB", "GOPRIVATE"], root, online,
                                     timeout, commands))
        for label, words in steps:
            output = run_go(go, words, root, online, timeout, commands)
            errors = package_errors(output) if "-e" in words else []
            if errors:
                raise Blocked(f"the online workspace fill reported package errors for '{label}': " + "; ".join(errors))
    finally:
        # Checked even after a failed download, since a prepared cache is what would have changed.
        after = cache_files(union)
        rewritten = [relative for relative, (size, inode, links, mtime) in before.items()
                     if links > 1 and relative in after and after[relative][1] == inode
                     and (after[relative][0], after[relative][3]) != (size, mtime)]
        if rewritten:
            raise Blocked(f"the online workspace fill rewrote a file linked to a prepared cache: {rewritten[0]}")
    added = {relative: row[0] for relative, row in after.items() if relative not in before}
    return {"online": True, "environment": settings, "commands": commands,
            "added": {"modules": added_modules(added), "files": len(added), "bytes": sum(added.values())},
            "inventory": cache_inventory(union)}


def prepared_cache_record(prepared):
    """Digest each prepared module cache again next to its digest from before the workspace was prepared."""
    record = {}
    for name, row in prepared.items():
        try:
            after = cache_inventory(row["path"])
        except OSError as error:
            after = {"error": error.strerror or str(error)}
        record[name] = {"before": row["before"], "after": after}
    return record


def module_patterns(modules):
    return ["./..." if module == "." else f"./{module}/..." for module in modules]


def package_errors(output):
    """Return the first package errors in concatenated go list -json output."""
    decoder, errors = json.JSONDecoder(), []
    whitespace = re.compile(r"\s*")
    offset = whitespace.match(output).end()
    while offset < len(output):
        package, end = decoder.raw_decode(output, offset)
        offset = whitespace.match(output, end).end()
        failures = [package["Error"]] if package.get("Error") else []
        failures += package.get("DepsErrors") or []
        errors.extend(f"{package.get('ImportPath')}: {failure.get('Err')}" for failure in failures)
    return errors[:3]


def workspace_steps(patterns, tags):
    """The Go commands of the strict offline workspace gate, which the online fill runs first."""
    return (("go list -m -json all", ["list", "-m", "-json", "all"]),
            ("go list -deps -test -e " + " ".join(patterns),
             ["list", "-deps", "-test", "-e", "-pgo=off", "-json=ImportPath,Error,DepsErrors", tags, *patterns]))


def check_workspace_modules(go, root, env, patterns, tags, timeout):
    """Resolve the generated workspace offline before any oracle reads it.

    A missing module or checksum is BLOCKED here, naming the command, instead
    of surfacing later as a product refusal. The online fill has already
    written any go.work.sum entries, so the inputs are pinned after this.
    """
    offline = dict(env, GOPROXY="off")
    steps = workspace_steps(patterns, tags)
    for label, words in steps:
        done = subprocess.run([str(go), *words], cwd=root, env=offline, capture_output=True, text=True,
                              timeout=timeout, check=False)
        if done.returncode:
            raise Blocked(f"offline '{label}' failed for the workspace lane: " + " ".join(done.stderr.split())[-400:])
        errors = package_errors(done.stdout) if "-e" in words else []
        if errors:
            raise Blocked(f"offline '{label}' reported package errors for the workspace lane: " + "; ".join(errors))
    return [label for label, _ in steps]


def prepare_workspace(args, fixture, root_lane, nested_lane, clone, ctx):
    """Create the go.work in clone C over a union module cache, capture both bindings and remove it.

    No prepared profile covers the generated workspace: its module graph
    joins both modules' requirements and needs modules that neither the root
    nor the nested cache holds. The driver therefore merges both caches into
    a union in its work directory, fills the union online with what the
    strict offline gate needs, and runs that gate. The oracles and the
    daemon of the workspace cell read only the union; run digests the
    prepared caches first and compares them again at its end.
    """
    work = ctx.work / "workspace"
    work.mkdir()
    if root_lane.env["GOFLAGS"] != ONLINE_FILL["GOFLAGS"]:
        raise Blocked("the online workspace fill needs a readonly module-mode profile")
    caches = prepared_caches(fixture, {"root": root_lane.spec, "nested": nested_lane.spec})
    union = work / "modcache"
    ctx.workspaceCache = {"union": union_module_cache(list(caches.values()), union)}
    baseline = guard.snapshot_checkout(clone)
    local = scale.environment(work, args.go, offline=True)
    Path(local["HOME"]).mkdir()
    local.update({key: root_lane.env[key] for key in ("GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED")},
                 GOMODCACHE=str(union), GOCACHE=str(work / "build"), GOWORK="off")
    tags = "-tags=" + ",".join(root_lane.profile["tags"])
    modules = fixture["workspace"]["modules"]
    patterns = module_patterns(modules)
    initialized = subprocess.run([str(args.go), "work", "init", *(module if module == "." else "./" + module
                                                                  for module in modules)],
                                 cwd=clone, env=local, capture_output=True, text=True, timeout=args.timeout, check=False)
    if initialized.returncode:
        raise Blocked("offline 'go work init' failed for the workspace lane: "
                      + " ".join(initialized.stderr.split())[:400])
    workspace = dict(local, GOWORK=str(clone / "go.work"))
    ctx.workspaceCache["fill"] = fill_workspace_cache(args.go, clone, workspace, workspace_steps(patterns, tags),
                                                      args.timeout)
    checked = check_workspace_modules(args.go, clone, workspace, patterns, tags, args.timeout)
    generated = sorted(name for name in fixture["workspace"]["editAuthority"] if (clone / name).exists())
    status, paths = changed(baseline, guard.snapshot_checkout(clone), generated)
    if status != "PASS" or paths != generated or "go.work" not in generated:
        raise Blocked("preparing the workspace changed files outside go.work and go.work.sum")
    inputs = {name: (clone / name).read_bytes() for name in generated}
    spec = root_lane.spec
    selection, filters, imported = admit_imports(
        args.go, clone, workspace, root_lane.profile["tags"], workspace_patterns(root_lane.patterns, nested_lane.patterns),
        workspace_filters(root_lane.filters, nested_lane.filters), args.timeout)
    # Without go.work the same filters admit the added root directories, and gopls is another module.
    alone = root_lane.patterns + [f"./{directory}/..." for directory in imported if directory.split("/")[0] != "gopls"]
    queries = deepcopy(root_lane.queries) + [dict(query, file="gopls/" + query["file"]) for query in nested_lane.queries]
    try:
        lane = build_lane(args, spec, work / "lane", {"checkout": clone}, gowork=str(clone / "go.work"), tests=True,
                          patterns=selection, filters=filters, queries=queries, name="workspace", module_cache=union)
        main_modules = profiles.main_modules(args.go, clone, clone, lane.env, modules, args.timeout)
        answers, trace = captured(args, lane)
        # The product receives these bytes; the oracle must have read the same ones.
        present = sorted(name for name in fixture["workspace"]["editAuthority"] if (clone / name).exists())
        if present != generated or any((clone / name).read_bytes() != data for name, data in inputs.items()):
            raise Blocked("go list or private gopls rewrote the workspace inputs after the offline module check")
    finally:
        remove_files(clone, generated)
    if guard.snapshot_checkout(clone)["sha256"] != baseline["sha256"]:
        raise Blocked("removing the workspace did not restore clone C")
    restored = build_lane(args, spec, work / "restored", {"checkout": clone}, gowork="off", patterns=alone,
                          tests=True, filters=filters, queries=deepcopy(root_lane.queries), name="workspace-restored",
                          module_cache=union)
    missing = sorted({query["id"] for query in restored.queries} - {query["id"] for query in lane.queries})
    if missing:
        raise Blocked(f"the workspace lane does not select the root-only queries {missing}")
    restored_answers, restored_trace = captured(args, restored)
    return SimpleNamespace(lane=lane, restored=restored, answers=answers, restoredAnswers=restored_answers,
                           inputs=inputs, generated=generated, baseline=baseline, filters=filters, modules=main_modules,
                           importedDirectories=imported, moduleChecks=checked,
                           traces={"workspace": trace, "restored": restored_trace},
                           workspaceSHA256={name: hashlib.sha256(data).hexdigest() for name, data in inputs.items()})


def prepare_method(args, fixture, spec, ctx):
    """Write the controlled method corpus into an owned module and capture its native references."""
    corpus, supported, refusals = method_corpus(fixture)
    work = ctx.work / "method"
    tree = work / "tree"
    tree.mkdir(parents=True)
    (tree / "go.mod").write_text(f"module {corpus['module']}\n\ngo {corpus['goVersion']}\n", encoding="utf-8")
    for name, text in corpus["sources"].items():
        (tree / name).parent.mkdir(parents=True, exist_ok=True)
        (tree / name).write_text(text, encoding="utf-8")
    empty = work / "modcache"
    empty.mkdir()
    lane = build_lane(args, spec, work / "lane", {"checkout": tree.resolve()}, gowork="off", patterns=["./..."],
                      tests=True, filters=[], queries=supported + refusals, name="method", module_cache=empty)
    if lane.excluded:
        raise Blocked(f"the method corpus queries do not resolve: {lane.excluded}")
    answers, trace = captured(args, lane)
    wrong = [query["id"] for query in supported if len(answers[query["id"]]["references"]) != query["expectedLocations"]]
    if wrong:
        raise Blocked(f"private gopls disagrees with the frozen method corpus counts: {wrong}")
    return SimpleNamespace(lane=lane, supported=supported, refused=refusals, answers=answers, trace=trace)


def prepare_without_tests(prepared, repository, fixture, lane):
    """Resolve the preregistered test-file refusals and the mixed batch before any agent starts.

    A refusal probe must point at a test file outside the test-excluded
    selection; anything else is a fixture problem, not a product answer.
    """
    names = sorted(lane.profile["indexedRefusals"])
    if sorted(lane.profile.get("hybridRefusals") or {}) != names:
        raise Blocked("the test-excluded profile must preregister the same indexed and hybrid refusals")
    _, catalog = oracle.read_campaign_queries(prepared, names)
    refusals = relative_queries(catalog, lane.root.relative_to(repository))
    if len(refusals) != len(names):
        raise Blocked("a preregistered refusal probe lies outside the test-excluded module")
    for query in refusals:
        source = lane.root / query["file"]
        if not source.is_file() or not query["file"].endswith("_test.go"):
            raise Blocked(f"the refusal probe {query['id']} does not name a test file")
        oracle.query_point(lane.root, query)
        if lane.scope.identify(source) in lane.files:
            raise Blocked(f"the refusal probe {query['id']} is inside the test-excluded selection")
    batch = fixture["mixedBatch"]
    supported = next((query for query in lane.queries if query["id"] == batch["supported"]), None)
    rejected = next((query for query in refusals if query["id"] == batch["refused"]), None)
    if supported is None or rejected is None:
        raise Blocked("the mixed batch queries do not resolve in the test-excluded lane")
    entries = [batch_entry(lane.root, supported, batch["operation"]), batch_entry(lane.root, rejected, batch["operation"])]
    return SimpleNamespace(refusals=refusals, entries=entries)


# ---- product helpers ---------------------------------------------------------------------------------------------

@contextmanager
def service(args, directory, env, name, trace, store=None):
    """Run one daemon lifetime with its own log; a restarted lifetime waits for its own socket."""
    stale = restart.socket_identity(directory / "broker.sock")
    with (args.log_dir / f"{name}.log").open("xb") as log, \
            scale_request_path.serve(SimpleNamespace(**vars(args), artifact_store=store), directory, env, log) as daemon, \
            trace.own(daemon.pid, "broker"):
        if stale is not None:
            restart.await_rebind(directory / "broker.sock", stale, daemon, args.timeout)
        yield daemon


def service_env(lane, work, *, discover_workspace=False):
    env = dict(lane.env, GOCACHE=str(work / "service-build"))
    if discover_workspace:
        # A profile with gowork "" discovers go.work per worktree; a daemon GOWORK would override it.
        env.pop("GOWORK", None)
    return env


def register(args, directory, env, lane, root, name, *, gowork=None, filters=None, discovery="git"):
    config = directory / f"project-{name}.json"
    profile = {"goos": lane.env["GOOS"], "goarch": lane.env["GOARCH"], "cgo": lane.env["CGO_ENABLED"],
               "gowork": lane.gowork if gowork is None else gowork, "indexTests": lane.tests,
               "tags": lane.profile["tags"], "buildFlags": [lane.env["GOFLAGS"]], "env": {}}
    scale.dump(config, {"root": str(root), "discovery": discovery,
                        "directoryFilters": lane.filters if filters is None else filters, "profiles": {"default": profile}})
    return scale_request_path.control(args, directory, env, "project", "add", "--config", config)


@contextmanager
def connection(args, directory, env, root, trace, frontend="indexed"):
    """One goplsd mcp process and one initialize call, without retries."""
    command = [args.broker, "mcp", "--root", root, "--runtime-dir", directory, "--" + frontend]
    with scale.process(command, env, root, f"x-tools-{frontend}", trace.tree) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=False)
        trace.call("initialize", peer.initialize, root)
        yield peer


@contextmanager
def editor_connection(args, directory, env, root, trace):
    """One goplsd lsp process and one initialize call, without retries."""
    command = [args.broker, "lsp", "--root", root, "--runtime-dir", directory]
    with scale.process(command, env, root, "x-tools-lsp", trace.tree) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout)
        trace.call("initialize", peer.initialize, root)
        yield peer
        peer.close()


@contextmanager
def attached_peer(open_connection, timeout, retries=None):
    """Attach through new processes until initialize stops reporting a transient code.

    docs/runtime.md asks a client that gets the retryable initialization
    timeout (-32803, code timeout) to keep the daemon and retry through a new
    goplsd invocation, not by sending initialize again on the same session.
    """
    deadline = time.monotonic() + timeout
    observed = [] if retries is None else retries
    with ExitStack() as stack:
        while True:
            try:
                # A failed attempt has already stopped its process when enter_context raises.
                peer = stack.enter_context(open_connection())
                if time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(f"a client attached only after the deadline, after the codes {observed}")
                break
            except scale.RPCError as error:
                if error.failure not in TRANSIENT or time.monotonic() >= deadline:
                    raise
                observed.append(error.failure)
            time.sleep(.2)
        yield peer


def client(args, directory, env, root, trace, frontend="indexed", retries=None):
    return attached_peer(lambda: connection(args, directory, env, root, trace, frontend), args.timeout, retries)


def editor(args, directory, env, root, trace, retries=None):
    return attached_peer(lambda: editor_connection(args, directory, env, root, trace), args.timeout, retries)


def read(peer, lane, trace, queries=None, frontend="indexed"):
    return navigation.mcp_answers(peer, lane.profile, frontend, lane.scope, lane.files, lane.root,
                                  lane.queries if queries is None else queries, trace)


def failure_code(error):
    """Return the typed code of an RPC or indexed-tool failure, or None."""
    if isinstance(error, scale.RPCError):
        return error.failure
    text = str(error)
    if text.startswith("indexed query failed: "):
        return text.removeprefix("indexed query failed: ")
    if any(marker in text for marker in GENERATION_RACES):
        return "not_ready"
    return None


def observe(peer, lane, trace, queries=None):
    """Reduce one saved-file pass to its answers and binding, or to its typed failure."""
    try:
        answers, context = read(peer, lane, trace, queries)
    except (scale.RPCError, ValueError) as error:
        return {"kind": "error", "code": failure_code(error), "error": str(error)[:400]}
    return {"kind": "ok", "answers": answers, "identity": context["identity"],
            "mainModules": context["scope"].get("mainModules")}


def ready_read(peer, lane, trace, deadline):
    """Read once the connection stops reporting transient codes; the caller judges the answer.

    The timings of a refused pass are moved out of the trace, so the warm
    round accounting sees one round-0 pass that ends at the first correct
    answer, measured from the trace start.
    """
    retries = []
    while True:
        mark = len(trace.operations)
        try:
            answers, context = read(peer, lane, trace)
        except (scale.RPCError, ValueError) as error:
            code = failure_code(error)
            if code not in TRANSIENT or time.monotonic() >= deadline:
                raise
            retries.append({"code": code, "operations": trace.operations[mark:]})
            del trace.operations[mark:]
        else:
            if time.monotonic() >= deadline:
                raise navigation.CandidateFailure("the first read ended after its deadline")
            return answers, context, retries
        time.sleep(.2)


def attached(args, directory, env, lane, trace, queries=None):
    """Return a probe that answers through a new indexed connection; the caller retries attach codes."""
    def probe():
        try:
            with connection(args, directory, env, lane.root, trace) as peer:
                return observe(peer, lane, trace, queries)
        except scale.RPCError as error:
            return {"kind": "error", "code": error.failure, "error": str(error), "stage": "attach"}
    return probe


def earlier(row, modules, successor):
    """Whether an answer comes from the binding or generation that the change under test replaces."""
    if row["mainModules"] != modules:
        return True
    identity = row["identity"]
    return (successor is not None and identity["contextId"] == successor["contextId"]
            and identity["generation"] <= successor["generation"])


def converge(probe, expected, deadline, *, label, modules=1, successor=None, tolerated=TRANSIENT, since=None):
    """Repeat a probe until the expected binding answers before the deadline; its first answer must equal the oracle."""
    since = time.monotonic() if since is None else since
    retries = Counter()
    while True:
        row = probe()
        finished = time.monotonic()
        if row["kind"] == "ok" and not earlier(row, modules, successor):
            if row["answers"] != expected:
                raise navigation.CandidateFailure(compare(row["answers"], expected, label)[1])
            if finished >= deadline:
                raise navigation.CandidateFailure(f"{label} reached the expected state only after the deadline: {dict(retries)}")
            return {"identity": row["identity"], "mainModules": row["mainModules"],
                    "elapsedMs": (finished - since) * 1000, "retries": dict(retries)}
        if row["kind"] != "ok" and row["code"] not in tolerated:
            raise navigation.CandidateFailure(f"{label} ended with {row['code']!r}: {row.get('error')}")
        retries[row.get("code") or "earlier-state"] += 1
        if time.monotonic() >= deadline:
            raise navigation.CandidateFailure(f"{label} did not reach the expected state: {dict(retries)}")
        time.sleep(.2)


def connection_outcome(row, expected, modules):
    """Classify one reply of an existing connection for retired_verdict."""
    if row["kind"] == "ok":
        return {"kind": "ok", "matches": row["mainModules"] == modules and row["answers"] == expected,
                "mainModules": row["mainModules"], "identity": row["identity"]}
    return {"kind": "error", "code": row.get("code"), "message": row.get("error")}


def existing_connection(probe, deadline, *, waiting=WAITING, watch=RETIRED_WATCH_SECONDS):
    """Probe an existing connection after a new connection saw the change, and return every outcome.

    It waits while the connection reports a waiting code and stops at the
    first answer. After the first retired-binding error it keeps asking until
    the deadline, cut to watch seconds, and at least once more. A reply that
    missed the uncut deadline is marked late.
    """
    outcomes, retired = [], False
    while True:
        outcome = probe()
        if not retired and time.monotonic() >= deadline:
            outcome = dict(outcome, late=True)
        outcomes.append(outcome)
        if outcome["kind"] != "error":
            return outcomes
        code = outcome["code"]
        if code in freshness.RETIRED:
            if not retired:
                retired, deadline = True, min(deadline, time.monotonic() + watch)
            elif time.monotonic() >= deadline:
                return outcomes
        elif retired or code not in waiting or time.monotonic() >= deadline:
            return outcomes
        time.sleep(.2)


def retired_verdict(outcomes, *, waiting=WAITING):
    """Judge every reply of an existing connection after a change.

    The connection may wait, follow the new state, or end with a
    retired-binding error. After such an error every later reply must be
    another retired-binding error or the current answer, and there must be
    at least one later reply. An answer from the old state always fails.
    """
    if not outcomes:
        return "FAIL", "the existing connection was not asked"
    retired_at = None
    for index, outcome in enumerate(outcomes):
        code = outcome.get("code")
        if outcome.get("kind") == "ok":
            if outcome.get("matches") is not True:
                return "FAIL", "the existing connection answered from a previous binding or source state"
        elif code in freshness.RETIRED:
            retired_at = index if retired_at is None else retired_at
        elif code is None:
            return "FAIL", f"the existing connection failed without a typed code: {outcome.get('message')}"
        elif retired_at is not None:
            return "FAIL", f"the existing connection reported {code!r} after a retired-binding error"
        elif code not in waiting:
            return "FAIL", f"the existing connection ended with {code!r}, not a retired-binding error"
    if any(outcome.get("late") and outcome.get("code") not in waiting for outcome in outcomes):
        return "FAIL", "the existing connection settled only after the deadline"
    if outcomes[-1].get("kind") == "ok":
        return "PASS", None
    if retired_at is None:
        return "FAIL", "the existing connection was still not ready at the deadline"
    if retired_at == len(outcomes) - 1:
        return "FAIL", "the existing connection was asked only once after a retired-binding error"
    return "PASS", None


def refused_state(probe, deadline):
    """Repeat a probe until it is refused with a final code; earlier answers predate the change.

    A reply that missed the deadline is marked late, which refused does not accept.
    """
    attempts = Counter()
    while True:
        row = probe()
        late = time.monotonic() >= deadline
        if late or row["outcome"] == "REFUSED" and row["errorCode"] not in TRANSIENT:
            return dict(row, attempts=dict(attempts), late=late)
        attempts[row["errorCode"] or row["outcome"]] += 1
        time.sleep(.2)


def tool_outcome(peer, name, arguments):
    """Reduce one raw tool call to its outcome, typed code, location or result count and fallback."""
    try:
        response = peer.call("tools/call", {"name": name, "arguments": arguments})
    except scale.RPCError as error:
        return {"kind": "error", "outcome": "REFUSED", "errorCode": error.failure, "fallback": False,
                "locations": 0, "results": 0}
    payload = response.get("structuredContent") or {}
    kind, _, _ = capacity.classify({"result": response})
    # classify reports an error without a code as "unknown"; only a code the broker sent is typed.
    code = ((response.get("_meta") or {}).get(scale_indexed_mcp.ERROR_META) or {}).get("code") if kind == "error" else None
    rejected = response.get("isError") is True and not payload.get("locations") and not payload.get("results")
    return {"kind": kind, "outcome": "REFUSED" if rejected else "ACCEPTED", "errorCode": code,
            "fallback": payload.get("engine") == "native-gopls", "locations": len(payload.get("locations") or []),
            "results": len(payload.get("results") or []), "engine": payload.get("engine")}


def refusal(peer, root, query, frontend):
    """Ask every operation of one query and classify the replies as accepted or refused."""
    offset, _ = oracle.query_point(root, query)
    prefix = "goplsd_index_" if frontend == "indexed" else "goplsd_"
    rows = {}
    for operation in query["operations"]:
        arguments = {"uri": (root / query["file"]).as_uri(), "byteOffset": offset}
        if operation == "references":
            arguments["includeDeclaration"] = query["includeDeclaration"]
        rows[operation] = tool_outcome(peer, prefix + operation, arguments)
    first = next(iter(rows.values()))
    if any(row["outcome"] != first["outcome"] or row["errorCode"] != first["errorCode"] for row in rows.values()):
        first = {"outcome": "MIXED", "errorCode": None, "fallback": any(row["fallback"] for row in rows.values())}
    return {"outcome": first["outcome"], "errorCode": first["errorCode"], "fallback": first["fallback"], "operations": rows}


def attach_refusal(args, directory, env, lane, query, frontend, trace):
    """Ask through a new connection; refused_state repeats a transient attach code."""
    try:
        with connection(args, directory, env, lane.root, trace, frontend) as peer:
            return refusal(peer, lane.root, query, frontend)
    except scale.RPCError as error:
        return {"outcome": "REFUSED", "errorCode": error.failure, "fallback": False, "stage": "attach"}


def batch_entry(root, query, operation):
    offset, _ = oracle.query_point(root, query)
    entry = {"operation": operation, "uri": (root / query["file"]).as_uri(), "byteOffset": offset}
    if operation == "references":
        entry["includeDeclaration"] = query["includeDeclaration"]
    return entry


def hybrid_single(peer, lane, query):
    """Ask one hybrid references single and normalize its locations."""
    offset, _ = oracle.query_point(lane.root, query)
    arguments = {"uri": (lane.root / query["file"]).as_uri(), "byteOffset": offset,
                 "includeDeclaration": query["includeDeclaration"]}
    try:
        response = peer.call("tools/call", {"name": "goplsd_references", "arguments": arguments})
    except scale.RPCError as error:
        return {"kind": "error", "code": error.failure}
    payload = response.get("structuredContent") or {}
    if response.get("isError"):
        return {"kind": "error", "code": capacity.classify({"result": response})[1]}
    try:
        locations = navigation.normalized_locations(lane.scope, lane.files, payload.get("locations"))
    except (OSError, ValueError) as error:
        return {"kind": "invalid", "engine": payload.get("engine"), "error": str(error)}
    return {"kind": "ok", "engine": payload.get("engine"), "coverage": payload.get("coverage"),
            "references": [list(span) for span in locations]}


def hybrid_verdict(rows, refused_ids, expected):
    """Supported singles stay on the index; preregistered refusals use only the native-workspace fallback."""
    for name, row in rows.items():
        engine = "native-gopls" if name in refused_ids else "shared-index"
        if row.get("kind") != "ok" or row.get("engine") != engine:
            return "FAIL", f"hybrid {name} did not answer through {engine}: {row}"
        if engine == "native-gopls" and row.get("coverage") != "native-workspace":
            return "FAIL", f"hybrid {name} fell back outside the native workspace"
        if row["references"] != expected[name]["references"]:
            return "FAIL", f"hybrid {name} differs from the independent oracle"
    return ("PASS", None) if rows else ("BLOCKED", "no hybrid single was recorded")


@contextmanager
def product_phase():
    """Treat an error after oracle preflight as a candidate failure, as campaign replay does."""
    try:
        yield
    except (restart.Blocked, navigation.CandidateFailure):
        raise
    except (oracle_test_scope.TestScopeBlocked, *ENVIRONMENT_ERRORS) as error:
        raise navigation.CandidateFailure(scale.error_text(error)) from error


def evidence_failure(error, result):
    """A guarded checkout changed: FAIL once the product ran, BLOCKED while preflight or the oracles ran."""
    if result.get("phase") == "product":
        return navigation.CandidateFailure(str(error))
    return Blocked(f"preflight or an oracle changed a guarded checkout: {error}")


def unexpected_status(result):
    """The status of an error no handler expected: BLOCKED before the product phase, FAIL after."""
    return "FAIL" if result.get("phase") == "product" else "BLOCKED"


def run_cell(result, name, function, *arguments):
    cell = result["cells"].setdefault(name, {"checks": {}})
    result["stage"] = name
    try:
        with product_phase():
            function(cell, *arguments)
    except navigation.CandidateFailure as error:
        cell["error"] = ["FAIL", str(error)]
    except restart.Blocked as error:
        cell["error"] = ["BLOCKED", str(error)]
    except Exception as error:  # A malformed product reply fails this cell; the other cells still run.
        cell["error"] = ["FAIL", scale.failure_reason(error)]
    finish(cell)


# ---- product cells -----------------------------------------------------------------------------------------------

def root_cells(cell, args, ctx, result):
    """Root lane on the prepared checkout and clone A, then a cache-preserving restart."""
    lane, expected, repeats = ctx.lanes["root"], ctx.oracles["root"], ctx.fixture["warmRepeats"]
    env = service_env(lane, ctx.work / "root-service")
    store = ctx.work / "store"
    store.mkdir(mode=0o700)
    with restart.owned_runtime() as directory:
        with runtime.Trace() as owner, service(args, directory, env, "root", owner, store) as daemon:
            register(args, directory, env, lane, lane.root, "root")
            attach = []
            with runtime.Trace() as trace, trace.own(daemon.pid, "broker"), \
                    client(args, directory, env, lane.root, trace, retries=attach) as peer:
                # One timed pass per round; ready_read drops the timings of a pass refused as not ready.
                answers, context, waited = ready_read(peer, lane, trace, time.monotonic() + args.timeout)
                cell["attach"] = {"retries": attach, "notReady": waited}
                cell["checks"]["oracle"] = list(compare(answers, expected, "the root lane"))
                cell["checks"]["testVariants"] = list(test_variant_verdict(ctx.testKinds))
                cell["checks"]["fixtureProbes"] = list(fixture_probe_verdict(lane.excluded, answers, "root", ctx.fixture))
                navigation.repeat_navigation(repeats, trace, answers, lambda: read(peer, lane, trace)[0])
                recorded = deepcopy(trace.record())
                try:
                    metrics = runtime.navigation_metrics(recorded, answers, repeats)
                    metrics["steadySampledMemoryBytes"] = steady_memory(recorded)
                    cell["checks"]["metrics"] = ["PASS", None]
                except ValueError as error:
                    metrics = {}
                    cell["checks"]["metrics"] = ["BLOCKED", f"the warm trace is incomplete: {error}"]
                cell["batches"] = {"operations": sum(len(query["operations"]) for query in lane.queries)}
                for size in (1, MAX_BATCH):
                    batched, batch_context = navigation.indexed_batches(peer, lane.profile, lane.scope, lane.files,
                                                                        lane.root, lane.queries, trace, size)
                    cell["batches"][str(size)] = {"matches": batched == expected,
                                                  "generation": batch_context["identity"]["generation"]}
                cell["checks"]["batches"] = list(batch_sizes_verdict(cell["batches"]))
                cell.update(context=context, metrics=metrics, runtime=recorded, coverage=coverage(answers),
                            testFiles={"/".join(key): kind for key, kind in ctx.testKinds.items()})
                if ctx.positions is None:
                    result["cells"]["rootPositions"] = blocked_cell(ctx.blocked.get("rootPositions", "no positions oracle"))
                else:
                    run_cell(result, "rootPositions", positions_phase, args, ctx, directory, env, daemon, peer)
                result["stage"] = "root"
            try:
                saved = scale_indexed_mcp.wait_for_saves(args, directory, env)
            except (OSError, ValueError, subprocess.SubprocessError) as error:
                saved = {"error": scale.error_text(error)}
        run_cell(result, "restart", restart_phase, args, ctx, directory, env, store,
                 {"saved": saved, "runtime": deepcopy(owner.record())})


def positions_phase(cell, args, ctx, directory, env, daemon, prepared_peer):
    """Clone A: UTF-8/CRLF and //line patch, an offset inside a code point, sibling isolation, restore."""
    lane, expected, state, fixture = ctx.lanes["root"], ctx.oracles["root"], ctx.positions, ctx.fixture
    clone = state.lane
    with runtime.Trace() as trace, trace.own(daemon.pid, "broker"), \
            client(args, directory, env, clone.root, trace) as peer:
        baseline = converge(lambda: observe(peer, clone, trace), expected, time.monotonic() + args.timeout,
                            label="clone A before the patch")
        sibling_before = observe(prepared_peer, lane, trace)
        if sibling_before["kind"] != "ok":
            raise navigation.CandidateFailure(f"the prepared checkout failed before clone A's patch: {sibling_before}")
        write_files(clone.root, state.patched)
        try:
            patched = converge(lambda: observe(peer, clone, trace, state.probes), state.answers,
                               time.monotonic() + args.timeout, successor=baseline["identity"],
                               label="clone A after the patch")
            cell["checks"]["oracle"] = ["PASS", None]
            cell["checks"].update(position_checks(state.answers, state, fixture))
            uri = (clone.root / fixture["positions"]["file"]).as_uri()
            boundary = {"uri": uri, "byteOffset": state.codePointOffset}
            inside_point = {"uri": uri, "byteOffset": state.insideOffset}
            points = {"indexed": {"boundary": tool_outcome(peer, "goplsd_index_definition", boundary),
                                  "inside": tool_outcome(peer, "goplsd_index_definition", inside_point)}}
            with client(args, directory, env, clone.root, trace, "hybrid") as hybrid:
                points["hybrid"] = {"boundary": tool_outcome(hybrid, "goplsd_definition", boundary),
                                    "inside": tool_outcome(hybrid, "goplsd_definition", inside_point)}
            cell["insideCodePoint"] = points
            cell["checks"]["insideCodePoint"] = list(code_point_verdict(points))
            inside = {frontend: row["inside"] for frontend, row in points.items()}
            sibling = observe(prepared_peer, lane, trace)
            isolated = (sibling["kind"] == "ok" and sibling["answers"] == expected
                        and sibling["identity"] == sibling_before["identity"])
            cell["checks"]["siblingIsolation"] = (["PASS", None] if isolated else
                                                  ["FAIL", f"the prepared checkout changed with clone A's patch: {summary(sibling)}"])
        finally:
            write_files(clone.root, state.original)
        restored = converge(lambda: observe(peer, clone, trace), expected, time.monotonic() + args.timeout,
                            successor=patched["identity"], label="clone A after the restore")
    if guard.snapshot_checkout(clone.root)["sha256"] != state.baseline["sha256"]:
        raise navigation.CandidateFailure("clone A differs from its baseline after the restore")
    cell.update(baseline=baseline, patched=patched, restored=restored, runtime=deepcopy(trace.record()),
                coverage=coverage(state.answers, inside))


def restart_phase(cell, args, ctx, directory, env, store, first):
    lane, expected = ctx.lanes["root"], ctx.oracles["root"]
    cell["firstLifetime"] = first
    saved = first["saved"]
    if not saved.get("saved") or saved.get("failed") or saved.get("dropped") or saved.get("error"):
        cell["checks"]["store"] = ["FAIL", f"the first lifetime did not leave a drained artifact store: {saved}"]
        return
    started = time.monotonic()
    with runtime.Trace() as owner, service(args, directory, env, "root-restart", owner, store):
        register(args, directory, env, lane, lane.root, "root")
        with runtime.Trace() as trace:
            answered = converge(attached(args, directory, env, lane, trace), expected, started + args.timeout,
                                label="the restarted root lane", since=started)
        counters = scale_indexed_mcp.service_state(args, directory, env)
    hits, errors = counters.get("storeHits"), counters.get("storeErrors")
    cell["checks"]["store"] = (["PASS", None] if type(hits) is int and hits > 0 and errors == 0 else
                               ["FAIL", f"the restart restored {hits} artifacts with {errors} store errors"])
    cell.update(first=answered, counters=counters, runtime=deepcopy(owner.record()),
                metrics={"firstCorrectAnswerMs": answered["elapsedMs"]})


def without_tests_phase(cell, args, ctx):
    """Test-excluded lane: mirror oracle, explicit test-file refusals, a mixed strict batch, restored latest."""
    lane, expected, fixture = ctx.lanes["rootWithoutTests"], ctx.oracles["rootWithoutTests"], ctx.fixture
    cell["mirrorProof"] = ctx.mirrorProof
    cell["checks"]["mirrorProof"] = ["PASS", None]
    env = service_env(lane, ctx.work / "without-service")
    refusals, entries = ctx.withoutTests.refusals, ctx.withoutTests.entries
    with restart.owned_runtime() as directory, runtime.Trace() as trace, \
            service(args, directory, env, "without-tests", trace):
        register(args, directory, env, lane, lane.root, "without-tests")
        with client(args, directory, env, lane.root, trace) as indexed, \
                client(args, directory, env, lane.root, trace, "hybrid") as hybrid:
            first = converge(lambda: observe(indexed, lane, trace), expected, time.monotonic() + args.timeout,
                             label="the test-excluded lane")
            cell["checks"]["oracle"] = ["PASS", None]
            # The product equals the mirror oracle here, so a test file in it is a mirror problem.
            leaked = test_locations(expected)
            cell["checks"]["noTestLocations"] = (["PASS", None] if not leaked else
                                                 ["BLOCKED", f"the test-free mirror oracle names test files: {leaked[:3]}"])
            rows = {frontend: navigation.navigation_refusals(peer, lane.scope, lane.files, lane.root, refusals,
                                                             lane.profile, frontend, trace)
                    for frontend, peer in (("indexed", indexed), ("hybrid", hybrid))}
            flat = {f"{frontend}/{name}": row for frontend, observed in rows.items() for name, row in observed.items()}
            cell["checks"]["refusals"] = list(preregistered_verdict(rows, lane.profile))
            mixed = {"indexed": tool_outcome(indexed, "goplsd_index_batch", {"queries": entries}),
                     "hybrid": tool_outcome(hybrid, "goplsd_index_batch", {"queries": entries})}
            cell["checks"]["mixedBatch"] = list(batch_verdict(mixed))
            latest, _ = navigation.indexed_batches(indexed, lane.profile, lane.scope, lane.files, lane.root, lane.queries,
                                                   trace, MAX_BATCH)
            cell["checks"]["restoredLatest"] = list(compare(latest, expected, "the latest batch after the failed batch"))
        cell.update(first=first, refusals=rows, mixedBatch=mixed, runtime=deepcopy(trace.record()),
                    coverage=coverage(expected, flat))


def nested_phase(cell, args, ctx):
    """Nested gopls lane: parent-module navigation, a native LSP client and a refused two-folder client."""
    lane, expected, fixture = ctx.lanes["nested"], ctx.oracles["nested"], ctx.fixture
    env = service_env(lane, ctx.work / "nested-service")
    with restart.owned_runtime() as directory, runtime.Trace() as trace, service(args, directory, env, "nested", trace):
        register(args, directory, env, lane, lane.root, "nested")
        with client(args, directory, env, lane.root, trace) as peer:
            first = converge(lambda: observe(peer, lane, trace), expected, time.monotonic() + args.timeout,
                             label="the nested lane")
        cell["checks"]["oracle"] = ["PASS", None]
        cell["checks"]["fixtureProbes"] = list(fixture_probe_verdict(lane.excluded, expected, "nested", fixture))
        if fixture["nestedParent"]["probe"] not in expected:
            cell["checks"]["nestedParent"] = ["BLOCKED", "the nested parent probe did not resolve"]
        elif "root" not in ctx.oracles:
            cell["checks"]["nestedParent"] = ["BLOCKED", "the root oracle is missing"]
        else:
            cell["checks"]["nestedParent"] = list(nested_parent_verdict(expected, ctx.oracles["root"], fixture))
        with editor(args, directory, env, lane.root, trace) as lsp:
            native = {query["id"]: navigation.query(lsp, lane.root, query, lane.scope, lane.files, trace)
                      for query in lane.queries}
        cell["checks"]["lsp"] = list(compare(native, expected, "the goplsd lsp client"))
        cell["multiFolder"] = multi_folder(args, directory, env, lane.root, ctx.inputs.repository)
        cell["checks"]["multiFolder"] = (["PASS", None] if cell["multiFolder"].get("code") == "ambiguous_context" else
                                         ["FAIL", f"a two-folder LSP client was not refused as ambiguous: {cell['multiFolder']}"])
        cell.update(first=first, runtime=deepcopy(trace.record()), coverage=coverage(expected))


def multi_folder(args, directory, env, root, parent):
    """Initialize goplsd lsp with the nested and parent folders; it must refuse rather than pick one."""
    folders = [{"uri": path.as_uri(), "name": path.name} for path in (root, parent)]
    with scale.process([args.broker, "lsp", "--root", root, "--runtime-dir", directory], env, root,
                       "x-tools-two-folders", None) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout)
        try:
            peer.call("initialize", {"processId": os.getpid(), "rootUri": root.as_uri(), "workspaceFolders": folders,
                                     "capabilities": {}})
        except scale.RPCError as error:
            return {"kind": "error", "code": error.failure}
        except (EOFError, TimeoutError) as error:
            return {"kind": "closed", "code": None, "error": str(error)}
    return {"kind": "ok", "code": None}


def parent_edits_phase(cell, args, ctx):
    """Clone B: a parent body edit and an invalid public API edit observed by the nested consumer."""
    state, fixture, expected = ctx.edits, ctx.fixture, ctx.oracles["nested"]
    lane, invalid, body = state.lane, fixture["parentEdits"]["invalidAPI"], fixture["parentEdits"]["body"]
    repository = lane.roots["repository"]
    consumer = invalid["diagnosticFile"].removeprefix("gopls/")
    probe = next((query for query in lane.queries if query["file"] == consumer), lane.queries[0])
    env = service_env(lane, ctx.work / "edits-service")

    def deadline():
        return time.monotonic() + args.timeout

    with restart.owned_runtime() as directory, runtime.Trace() as trace, service(args, directory, env, "parent-edits", trace):
        register(args, directory, env, lane, lane.root, "parent-edits")
        with client(args, directory, env, lane.root, trace) as peer:
            def resident():
                return observe(peer, lane, trace)

            baseline = converge(resident, expected, deadline(), label="clone B before the parent edits")
            original = (repository / body["file"]).read_bytes()
            write_files(repository, {body["file"]: apply_edit(original, body)})
            try:
                edited = converge(resident, state.states["body"]["answers"], deadline(), successor=baseline["identity"],
                                  label="the nested lane after the parent body edit")
            finally:
                write_files(repository, {body["file"]: original})
            restored = converge(resident, expected, deadline(), successor=edited["identity"],
                                label="the nested lane after the body edit was restored")
            cell["checks"]["oracle"] = ["PASS", None]
            original = (repository / invalid["file"]).read_bytes()
            write_files(repository, {invalid["file"]: apply_edit(original, invalid)})
            try:
                limit = deadline()
                rows = {"resident": refused_state(lambda: refusal(peer, lane.root, probe, "indexed"), limit)}
                for frontend in ("indexed", "hybrid"):
                    rows[frontend] = refused_state(lambda frontend=frontend: attach_refusal(
                        args, directory, env, lane, probe, frontend, trace), limit)
            finally:
                write_files(repository, {invalid["file"]: original})
                repaired_at = time.monotonic()
            cell["checks"]["invalidAPI"] = list(refusal_verdict(rows, set(invalid["errorCodes"]), "the invalid API state"))
            repair = converge(attached(args, directory, env, lane, trace), expected, repaired_at + args.timeout,
                              tolerated=(*TRANSIENT, restart.LOAD_FAILURE), since=repaired_at,
                              label="a new connection after the API repair")
            # The resident may still report the load failure until it sees the repair.
            waiting = (*WAITING, restart.LOAD_FAILURE)
            ending = existing_connection(lambda: connection_outcome(resident(), expected, 1), deadline(), waiting=waiting)
            cell["checks"]["recovery"] = list(retired_verdict(ending, waiting=waiting))
    if guard.snapshot_checkout(repository)["sha256"] != state.baseline["sha256"]:
        raise navigation.CandidateFailure("clone B differs from its baseline after the parent edits")
    cell.update(baseline=baseline, body={"edited": edited, "restored": restored, "observable": state.states["body"]["observable"]},
                invalidAPI={"probe": probe["id"], "refusals": rows, "diagnostic": state.states["invalidAPI"]},
                repair=repair, residentAfterRepair=ending, metrics={"recoveryMs": repair["elapsedMs"]},
                runtime=deepcopy(trace.record()))


def workspace_phase(cell, args, ctx):
    """Clone C: add the generated go.work, reconnect to both modules, remove it and reconnect to the root alone."""
    ws = ctx.workspace
    lane, alone, root = ws.lane, ws.restored, ws.lane.root
    root_ids = {query["id"] for query in alone.queries}
    root_queries = [query for query in lane.queries if query["id"] in root_ids]
    joined_root = {name: ws.answers[name] for name in root_ids}
    env = service_env(lane, ctx.work / "workspace-service", discover_workspace=True)

    def deadline():
        return time.monotonic() + args.timeout

    with restart.owned_runtime() as directory, runtime.Trace() as trace, service(args, directory, env, "workspace", trace):
        register(args, directory, env, alone, root, "workspace", gowork="", filters=ws.filters)
        with client(args, directory, env, root, trace) as before:
            initial = converge(lambda: observe(before, alone, trace), ws.restoredAnswers, deadline(),
                               label="clone C before go.work")
            try:
                # Sums first, so the new binding never sees a go.work without them.
                write_files(root, {name: ws.inputs[name] for name in ws.generated if name != "go.work"})
                write_files(root, {"go.work": ws.inputs["go.work"]})
                joined = converge(attached(args, directory, env, lane, trace), ws.answers, deadline(), modules=2,
                                  tolerated=BINDING_CHANGE, label="a new connection after go.work was added")
                # A new connection already answers from the workspace, so the old binding cannot be merely late.
                added_ending = existing_connection(
                    lambda: connection_outcome(observe(before, lane, trace, root_queries), joined_root, 2), deadline())
                with client(args, directory, env, root, trace) as during:
                    converge(lambda: observe(during, lane, trace), ws.answers, deadline(), modules=2,
                             tolerated=BINDING_CHANGE, label="a workspace connection")
                    remove_files(root, ws.generated)
                    rebound = converge(attached(args, directory, env, alone, trace), ws.restoredAnswers, deadline(),
                                       modules=1, tolerated=BINDING_CHANGE,
                                       label="a new connection after go.work was removed")
                    removed_ending = existing_connection(
                        lambda: connection_outcome(observe(during, lane, trace, root_queries), ws.restoredAnswers, 1),
                        deadline())
            finally:
                remove_files(root, ws.generated)
    cell["checks"]["oracle"] = ["PASS", None]
    added, removed = retired_verdict(added_ending), retired_verdict(removed_ending)
    failures = [reason for status, reason in (added, removed) if status != "PASS"]
    if guard.snapshot_checkout(root)["sha256"] != ws.baseline["sha256"]:
        failures.append("clone C differs from its baseline after the workspace removal")
    if joined["identity"]["contextId"] in (initial["identity"]["contextId"], rebound["identity"]["contextId"]):
        failures.append("the workspace and root-only bindings share one context")
    cell["checks"]["bindings"] = ["FAIL", "; ".join(failures)] if failures else ["PASS", None]
    cell.update(initial=initial, joined=joined, rebound=rebound, mainModules=ws.modules, generated=ws.generated,
                existing={"workspaceAdded": added_ending, "workspaceRemoved": removed_ending},
                workspaceSHA256=ws.workspaceSHA256, runtime=deepcopy(trace.record()), coverage=coverage(ws.answers))


def method_phase(cell, args, ctx):
    """Method corpus: supported cases match, constraint and local-type cases refuse, hybrid falls back."""
    method = ctx.method
    lane, code = method.lane, ctx.fixture["methodBoundary"]["refusalCode"]
    expected = {query["id"]: method.answers[query["id"]] for query in method.supported}
    env = service_env(lane, ctx.work / "method-service")
    with restart.owned_runtime() as directory, runtime.Trace() as trace, \
            service(args, directory, env, "method-boundary", trace):
        register(args, directory, env, lane, lane.root, "method-boundary", discovery="none")
        with client(args, directory, env, lane.root, trace) as indexed, \
                client(args, directory, env, lane.root, trace, "hybrid") as hybrid:
            first = converge(lambda: observe(indexed, lane, trace, method.supported), expected,
                             time.monotonic() + args.timeout, label="the supported method cases")
            cell["checks"]["supported"] = ["PASS", None]
            refusals = {query["id"]: refusal(indexed, lane.root, query, "indexed") for query in method.refused}
            cell["checks"]["indexedRefusals"] = list(refusal_verdict(refusals, {code}, "method boundary"))
            singles = {query["id"]: hybrid_single(hybrid, lane, query) for query in method.supported + method.refused}
            cell["checks"]["hybridFallback"] = list(hybrid_verdict(singles, {query["id"] for query in method.refused},
                                                                   method.answers))
    cell["checks"]["oracle"] = [worst([cell["checks"]["supported"][0], cell["checks"]["hybridFallback"][0]]),
                                cell["checks"]["hybridFallback"][1]]
    fallback = sum(row.get("engine") == "native-gopls" for row in singles.values())
    cell.update(first=first, refusals=refusals, hybrid=singles, runtime=deepcopy(trace.record()),
                coverage=coverage(expected, refusals, fallback))


# ---- oracle calibration ------------------------------------------------------------------------------------------

# The project owner's rule for #240: each limit is the independent private
# gopls measurement on the same host times its factor, rounded up.
RULE = {"timeFactor": 2.0, "memoryFactor": 1.5, "recoveryFactor": 2.0}
FACTORS = {"firstCorrectAnswerMs": "timeFactor", "warmDefinitionP95Ms": "timeFactor",
           "warmReferencesP95Ms": "timeFactor", "peakSampledMemoryBytes": "memoryFactor",
           "restartFirstCorrectAnswerMs": "timeFactor", "recoveryMs": "recoveryFactor"}
# The candidate's repair probe asks again after this pause; the calibration does the same.
POLL_SECONDS = .2
FILE_CHANGED = 2  # LSP FileChangeType.Changed
RESTART_NOTE = ("private gopls has no artifact store: the second lifetime is a new process on the same tree and "
                "environment, without the first lifetime's in-memory state; only gopls's own file cache under the "
                "lane's environment remains")
RECOVERY_NOTE = ("one resident private gopls in clone B is told about each change of the parent file through "
                 "workspace/didChangeWatchedFiles and asked full passes until it answers the valid state; the time "
                 "runs from the restore to the end of that pass")


def unmeasured(observed):
    """Name the budget metrics without a positive measurement."""
    return sorted(name for name in BUDGET_METRICS
                  if not acceptance_verdict.metric(observed.get(name)) or observed[name] <= 0)


def freeze_budget(observed, baseline, candidate, frozen_at, rule=RULE):
    """Apply the owner's rule to the oracle measurements; a metric without a positive value blocks."""
    missing = unmeasured(observed)
    if missing:
        raise Blocked("the calibration did not measure " + ", ".join(missing))
    if not DIGEST.fullmatch(str(baseline)) or not DIGEST.fullmatch(str(candidate)):
        raise ValueError("the budget needs the SHA-256 of the raw calibration and of the candidate")
    # Fraction keeps the product exact, so an integral limit is not raised by a rounding error.
    limits = {name: math.ceil(Fraction(observed[name]) * Fraction(rule[FACTORS[name]])) for name in BUDGET_METRICS}
    return {"format": 1, "corpus": "x-tools-current", "candidateSHA256": candidate, "baselineSHA256": baseline,
            "frozenAt": frozen_at, "rule": dict(rule), "oracle": {name: observed[name] for name in BUDGET_METRICS},
            "max": limits}


def oracle_lifetime(args, lane, repeats):
    """Time one private gopls lifetime from its process start: a first pass, then the warm rounds.

    The checkout guard walks the tree outside the trace, so the walk is not timed.
    """
    with guard.read_only_checkout(lane.root):
        with runtime.Trace() as trace:
            with private_gopls(args, lane, trace) as peer:
                answers = native_pass(peer, lane, trace)
                navigation.repeat_navigation(repeats, trace, answers, lambda: native_pass(peer, lane, trace))
    return answers, deepcopy(trace.record())


def oracle_restart(args, lane, expected):
    """Start a fresh private gopls on the same tree after the first exited; time its first correct pass.

    Like the candidate's restart, the time runs from the start of the new
    lifetime to the end of the first pass that equals the first lifetime.
    """
    with guard.read_only_checkout(lane.root):
        with runtime.Trace() as trace:
            with private_gopls(args, lane, trace) as peer:
                answers = native_pass(peer, lane, trace)
                elapsed = trace.millis(time.monotonic_ns())
    if answers != expected:
        raise Blocked(compare(answers, expected, "the restarted private gopls")[1])
    return {"metrics": {"firstCorrectAnswerMs": elapsed}, "artifactStore": None, "note": RESTART_NOTE,
            "runtime": deepcopy(trace.record())}


def native_until(peer, lane, trace, accept, deadline, failure):
    """Ask full passes until accept takes one; a failed pass counts as None and is asked again."""
    attempts = Counter()
    while True:
        try:
            answers = native_pass(peer, lane, trace)
        except ValueError as error:  # scale.RPCError is a ValueError.
            answers, reason = None, scale.failure_reason(error)[:200]
        else:
            reason = "earlier-state"
        if accept(answers):
            return {"answers": answers, "at": time.monotonic(), "attempts": dict(attempts)}
        attempts[reason] += 1
        if time.monotonic() >= deadline:
            raise Blocked(f"{failure}: {dict(attempts)}")
        time.sleep(POLL_SECONDS)


def oracle_recovery(args, fixture, lane):
    """Time private gopls from restoring the frozen invalid parent API to the correct nested answer."""
    invalid = fixture["parentEdits"]["invalidAPI"]
    repository = lane.roots["repository"]
    changed_file = {"changes": [{"uri": (repository / invalid["file"]).as_uri(), "type": FILE_CHANGED}]}
    original = (repository / invalid["file"]).read_bytes()
    edited = apply_edit(original, invalid)
    with guard.read_only_checkout(lane.root):
        with runtime.Trace() as trace:
            with private_gopls(args, lane, trace) as peer:
                baseline = native_pass(peer, lane, trace)
                write_files(repository, {invalid["file"]: edited})
                try:
                    peer.send(method="workspace/didChangeWatchedFiles", params=changed_file)
                    broken = native_until(peer, lane, trace, lambda answers: answers != baseline,
                                          time.monotonic() + args.timeout,
                                          "private gopls did not observe the invalid API edit")
                finally:
                    write_files(repository, {invalid["file"]: original})
                    restored_at = time.monotonic()
                peer.send(method="workspace/didChangeWatchedFiles", params=changed_file)
                repaired = native_until(peer, lane, trace, lambda answers: answers == baseline,
                                        restored_at + args.timeout,
                                        "private gopls did not answer the valid state after the restore")
    return {"metrics": {"recoveryMs": (repaired["at"] - restored_at) * 1000}, "note": RECOVERY_NOTE,
            "edit": invalid["file"], "answers": baseline, "invalidState": {"attempts": broken["attempts"]},
            "repair": {"attempts": repaired["attempts"]}, "runtime": deepcopy(trace.record())}


def lane_scope(lane):
    """Describe a calibrated lane without its private paths."""
    return {"name": lane.name, "roots": sorted(lane.roots), "patterns": lane.patterns, "tests": lane.tests,
            "gowork": lane.gowork, "tags": lane.profile["tags"], "settings": gopls_settings(lane),
            "queries": [query["id"] for query in lane.queries], "excluded": lane.excluded}


def host_load():
    return list(os.getloadavg()) if hasattr(os, "getloadavg") else None


def calibrate(args, work, record):
    """Measure every budget metric on the independent private gopls; goplsd is never started.

    The cells use the candidate run's names, so budget_observations reads both.
    """
    fixture = load_fixture()
    inputs = preflight(args, fixture)
    record["identity"].update(inputs.identity)
    repeats, cleanup = fixture["warmRepeats"], record.setdefault("cleanup", [])
    record.update(stage="lanes", oracle={"backend": "independent private gopls", "warmRepeats": repeats,
                                         "pollSeconds": POLL_SECONDS},
                  hostLoad={"start": host_load()}, cells={})
    cells = record["cells"]
    with guard.read_only_checkout(inputs.repository) as checkout:
        record["checkouts"] = {"repository": checkout}
        lanes = {}
        for key in ("root", "nested"):
            roots, queries = lane_inputs(fixture, inputs, key)
            lanes[key] = profile_lane(args, inputs.specs[key], work / f"lane-{key}", roots, queries,
                                      fixture["profiles"][key])
        record["scope"] = {key: dict(lane_scope(lane), profile=fixture["profiles"][key]) for key, lane in lanes.items()}
        record["stage"] = "root"
        answers, first = oracle_lifetime(args, lanes["root"], repeats)
        cells["root"] = {"answers": answers, "runtime": first}
        cells["root"]["metrics"] = runtime.navigation_metrics(first, answers, repeats)
        record["stage"] = "restart"
        cells["restart"] = oracle_restart(args, lanes["root"], answers)
        record["stage"] = "parentEdits"
        with clones(inputs.repository, fixture["revision"], work / "clones", ("b",), cleanup) as trees:
            clone = trees["b"]
            baseline = guard.snapshot_checkout(clone)["sha256"]
            if baseline != guard.snapshot_checkout(inputs.repository)["sha256"]:
                raise Blocked("the disposable clone differs from the prepared checkout bytes")
            lane = edits_lane(args, lanes["nested"], clone, work / "edits")
            record["scope"]["parentEdits"] = dict(lane_scope(lane), profile=fixture["profiles"]["nested"])
            cells["parentEdits"] = oracle_recovery(args, fixture, lane)
            if guard.snapshot_checkout(clone)["sha256"] != baseline:
                raise Blocked("the recovery calibration did not restore clone B")
    record["hostLoad"]["end"] = host_load()
    if cleanup:
        raise Blocked("cleanup left owned resources behind: " + "; ".join(cleanup[:3]))


def write_new(path, value):
    """Write a JSON file that must not exist; a frozen budget and its raw record are never replaced."""
    with path.open("x", encoding="utf-8") as stream:
        stream.write(json.dumps(value, sort_keys=True, indent=2, default=str) + "\n")


def calibration_main(args):
    """Write the raw calibration record, then freeze the budget only if every metric was measured."""
    record = {"format": 1, "kind": "oracle calibration", "corpus": "x-tools-current", "status": "BLOCKED",
              "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(), "rule": dict(RULE),
              "tool": {"driver": "scripts/acceptance_x_tools.py", "driverSHA256": scale.digest(Path(__file__)),
                       "mode": "calibrate", "python": platform.python_version()}}
    try:
        args.go = scale.resolve_go(scale.absolute_program(args.go))
        record["identity"] = input_digests(args)
        record["system"] = system_evidence(args)
        args.manifest = args.manifest.resolve(strict=True)
        args.backend_manifest = args.manifest
        with tempfile.TemporaryDirectory(prefix="si-x-tools-calibration-") as directory:
            calibrate(args, Path(directory).resolve(), record)
        record["metrics"] = budget_observations(record["cells"])
        missing = unmeasured(record["metrics"])
        if missing:
            raise Blocked("the calibration did not measure " + ", ".join(missing))
        record.update(status="PASS", stage="complete")
    except Exception as error:  # Nothing a calibration observes is a candidate failure.
        known = isinstance(error, (restart.Blocked, oracle_test_scope.TestScopeBlocked, *ENVIRONMENT_ERRORS))
        record.update(status="BLOCKED", reason=scale.error_text(error) if known else scale.failure_reason(error))
    record["recordedAt"] = datetime.now(timezone.utc).isoformat()
    write_new(args.output, record)
    if record["status"] != "PASS":
        return 1
    write_new(args.budget, freeze_budget(record["metrics"], scale.digest(args.output),
                                         record["identity"]["candidateSHA256"], datetime.now(timezone.utc).isoformat()))
    return 0


# ---- driver ------------------------------------------------------------------------------------------------------

DEPENDENTS = {"root": ("root", "rootPositions", "restart", "workspace"), "rootWithoutTests": ("withoutTests",),
              "nested": ("nested", "parentEdits", "workspace")}


def oracle_step(ctx, cells, label, function, *arguments, **keywords):
    """Run one oracle preparation; a failure blocks the dependent cells, never the others."""
    try:
        return function(*arguments, **keywords)
    except Exception as error:  # Nothing the product did can fail an oracle step.
        expected = isinstance(error, (oracle_test_scope.TestScopeBlocked, *ENVIRONMENT_ERRORS))
        reason = scale.error_text(error) if expected else scale.failure_reason(error)
        for cell in cells:
            ctx.blocked.setdefault(cell, f"{label}: {reason}")
        return None


def lane_inputs(fixture, inputs, key):
    """Return the original roots of one prepared profile and its catalog and fixture queries."""
    spec = inputs.specs[key]
    catalog = {query["id"]: query for query in profiles.corpus_queries(fixture["corpus"])}
    _, _, selected = profiles.load_recipe(inputs.source, fixture["profiles"][key])
    roots = {identity: Path(path).resolve(strict=True) for identity, path in spec["original"]["roots"].items()}
    probes = fixture["probes"]["nested" if key == "nested" else "root"]
    queries = relative_queries([catalog[query["id"]] for query in selected] + probes,
                               roots["checkout"].relative_to(inputs.repository))
    return roots, queries


def profile_lane(args, spec, work, roots, queries, name):
    """Select a prepared profile over its original roots, for its oracle and for the calibration."""
    original = spec["original"]
    return build_lane(args, spec, work, roots, gowork=original["workspace"], patterns=original["patterns"],
                      tests=spec["indexTests"], filters=spec["directoryFilters"], queries=queries, name=name)


def prepared_lanes(args, ctx):
    """Select the three prepared profiles and capture their oracles, the test-free one from its mirror."""
    fixture, inputs = ctx.fixture, ctx.inputs
    for key, name in fixture["profiles"].items():
        spec, cells = inputs.specs[key], DEPENDENTS[key]
        roots, queries = lane_inputs(fixture, inputs, key)
        lane = oracle_step(ctx, cells, f"{name} lane", profile_lane, args, spec, ctx.work / f"lane-{key}", roots,
                           queries, name)
        if lane is None:
            continue
        ctx.lanes[key] = lane
        target = lane
        if not spec["indexTests"]:
            ctx.withoutTests = oracle_step(ctx, cells, "test-file refusals", prepare_without_tests, inputs.prepared,
                                           inputs.repository, fixture, lane)
            if ctx.withoutTests is None:
                continue
            mirror = {identity: Path(path).resolve(strict=True) for identity, path in spec["mirror"]["roots"].items()}
            target = oracle_step(ctx, cells, "test-free mirror", build_lane, args, spec, ctx.work / f"mirror-{key}",
                                 mirror, gowork=spec["mirror"]["workspace"], patterns=spec["mirror"]["patterns"],
                                 tests=False, filters=spec["directoryFilters"], queries=lane.queries, name=name + "-mirror")
            if target is None:
                continue
            if target.excluded:
                ctx.blocked["withoutTests"] = f"the mirror omits queries the original selects: {target.excluded}"
                continue
            ctx.mirrorProof = oracle_step(ctx, cells, "mirror proof", oracle_test_scope.verify, args.go,
                                          (lane.roots, lane.env, lane.patterns), (target.roots, target.env, target.patterns),
                                          lane.scope.fixed, spec["tags"], args.timeout)
            if ctx.mirrorProof is None:
                continue
        observed = oracle_step(ctx, cells, f"{name} oracle", captured, args, target)
        if observed is None:
            continue
        ctx.oracles[key], ctx.oracleTraces[key] = observed
        if key == "root":
            owned = lane.scope.owned
            ctx.testKinds = oracle_step(ctx, ["root"], "test variants", test_kinds, observed[0],
                                        lambda identity: (owned[identity[0]] / identity[1]).read_bytes()
                                        if identity[0] in owned else None) or {}


def oracle_record(ctx):
    record = {"blocked": ctx.blocked, "answers": ctx.oracles, "runtime": ctx.oracleTraces,
              "excluded": {key: lane.excluded for key, lane in ctx.lanes.items()},
              "mirrorProof": ctx.mirrorProof, "testFiles": {"/".join(key): kind for key, kind in ctx.testKinds.items()}}
    if ctx.positions:
        record["positions"] = {"answers": ctx.positions.answers, "runtime": ctx.positions.trace,
                               "codePointOffset": ctx.positions.codePointOffset,
                               "insideOffset": ctx.positions.insideOffset}
    if ctx.edits:
        record["parentEdits"] = ctx.edits.states
    if ctx.workspaceCache:
        # Kept when a later workspace step blocks, so a failed fill still shows what it ran.
        record["workspaceCache"] = ctx.workspaceCache
    if ctx.workspace:
        record["workspace"] = {"answers": ctx.workspace.answers, "restored": ctx.workspace.restoredAnswers,
                               "mainModules": ctx.workspace.modules, "workspaceSHA256": ctx.workspace.workspaceSHA256,
                               "moduleChecks": ctx.workspace.moduleChecks,
                               "importedDirectories": ctx.workspace.importedDirectories, "runtime": ctx.workspace.traces}
    if ctx.method:
        record["methodBoundary"] = {"answers": ctx.method.answers, "runtime": ctx.method.trace}
    return record


def product_cells(args, ctx, result):
    """Run every cell whose oracle exists; a cell without one stays BLOCKED with the oracle's reason."""
    phases = (("root", root_cells, (args, ctx, result)), ("withoutTests", without_tests_phase, (args, ctx)),
              ("nested", nested_phase, (args, ctx)), ("parentEdits", parent_edits_phase, (args, ctx)),
              ("workspace", workspace_phase, (args, ctx)), ("methodBoundary", method_phase, (args, ctx)))
    for name, function, arguments in phases:
        if name in ctx.blocked:
            result["cells"][name] = blocked_cell(ctx.blocked[name])
        else:
            run_cell(result, name, function, *arguments)
    for name in CELLS:
        if "status" not in result["cells"].get(name, {}):
            reason = ctx.blocked.get(name) or ("the root lane failed before this cell"
                                               if name in ("rootPositions", "restart") else "not executed")
            result["cells"][name] = blocked_cell(reason)


def run(args, work, result):
    fixture = load_fixture()
    inputs = preflight(args, fixture)
    result.setdefault("identity", {}).update(inputs.identity)
    result.update(stage="oracles", phase="oracles")
    ctx = SimpleNamespace(work=work, fixture=fixture, inputs=inputs, lanes={}, oracles={}, oracleTraces={}, blocked={},
                          positions=None, edits=None, workspace=None, method=None, mirrorProof=None, testKinds={},
                          withoutTests=None, workspaceCache=None)
    cleanup = result.setdefault("cleanup", [])
    try:
        with guard.read_only_checkout(inputs.repository) as checkout:
            result["checkouts"] = {"repository": checkout}
            with clones(inputs.repository, fixture["revision"], work / "clones", ("a", "b", "c"), cleanup) as trees:
                prepared = guard.snapshot_checkout(inputs.repository)["sha256"]
                if any(guard.snapshot_checkout(tree)["sha256"] != prepared for tree in trees.values()):
                    raise Blocked("a disposable clone differs from the prepared checkout bytes")
                with guard.read_only_checkout(inputs.specs["rootWithoutTests"]["mirror"]["roots"]["checkout"]) as mirror:
                    result["checkouts"]["mirror"] = mirror
                    prepared_lanes(args, ctx)
                root, nested = ctx.lanes.get("root"), ctx.lanes.get("nested")
                ctx.method = oracle_step(ctx, ["methodBoundary"], "method oracle", prepare_method, args, fixture,
                                         inputs.specs["root"], ctx)
                if root is not None and "root" in ctx.oracles:
                    ctx.positions = oracle_step(ctx, ["rootPositions"], "positions oracle", prepare_positions, args,
                                                fixture, root, trees["a"], ctx)
                if nested is not None and "nested" in ctx.oracles:
                    ctx.edits = oracle_step(ctx, ["parentEdits"], "parent edit oracles", prepare_edits, args, fixture,
                                            nested, ctx.oracles["nested"], trees["b"], ctx)
                # The test-excluded daemon reads a cache of its own, so all three are compared, also without a workspace.
                caches = {name: {"path": cache, "before": cache_inventory(cache)}
                          for name, cache in prepared_caches(fixture, inputs.specs).items()}
                if root is not None and nested is not None:
                    ctx.workspace = oracle_step(ctx, ["workspace"], "workspace oracles", prepare_workspace, args,
                                                fixture, root, nested, trees["c"], ctx)
                result["oracle"] = oracle_record(ctx)
                # The guard reports only on exit; a change made by an oracle must not be charged to the product.
                if guard.snapshot_checkout(inputs.repository)["sha256"] != checkout["beforeSHA256"]:
                    raise Blocked("capturing the oracles changed the prepared checkout")
                result["phase"] = "product"
                product_cells(args, ctx, result)
                # The workspace daemon read the union too, so the prepared caches are compared after it stopped.
                result["preparedModuleCaches"] = prepared_cache_record(caches)
    except guard.EvidenceError as error:
        raise evidence_failure(error, result) from error


def input_digests(args):
    """Digest the inputs that exist, so a result BLOCKED in preflight still names them."""
    files = {"candidateSHA256": args.broker, "backendSHA256": args.backend, "backendManifestSHA256": args.manifest,
             "sdkSHA256": args.go, "fixtureSHA256": FIXTURE, "profileManifestSHA256": profiles.PROFILES,
             "queryCatalogSHA256": oracle.ACCEPTANCE_QUERIES, "sourceManifestSHA256": oracle.ACCEPTANCE_SOURCES}
    observed = {}
    for name, file in files.items():
        try:
            observed[name] = scale.digest(Path(file))
        except OSError:
            observed[name] = None
    try:
        observed["goVersion"] = scale.run(args.go, "version")
    except (OSError, subprocess.SubprocessError):
        observed["goVersion"] = None
    return observed


def system_evidence(args):
    """Record the host, as far as it can be observed, before any check that may block."""
    repository = args.prepared / "repository"
    place = next((path for path in (repository, args.prepared, args.output.parent) if path.is_dir()), Path.cwd())
    system = {"platform": platform.platform(), "logicalCPUs": os.cpu_count()}
    try:
        system.update(runtime.observed_system(args.go, place.resolve()))
    except (ImportError, *ENVIRONMENT_ERRORS) as error:
        system["error"] = scale.error_text(error)
    return system


def write_result(path, result):
    """Replace the result file once it is complete; an unexpected value in a reply must not lose the whole record."""
    try:
        ptah.write_result(path, result)
    except (TypeError, ValueError):
        ptah.write_result(path, json.loads(json.dumps(result, sort_keys=True, default=str)))


def scope_argument(text):
    name, separator, path = text.partition("=")
    if not separator or not name or not path:
        raise argparse.ArgumentTypeError("use PROFILE=PATH/scope.json")
    return name, Path(path).resolve()


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--prepared", type=Path, required=True, help="prepare-source directory for x-tools-current")
    parser.add_argument("--scope", type=scope_argument, action="append", required=True,
                        help="PROFILE=PATH of a prepared scope.json; give tools, tools-without-tests and gopls-source")
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--calibrate", action="store_true",
                        help="time only the independent private gopls, write the raw record to --output and freeze "
                             "--budget from it; goplsd is not started and --broker is only digested")
    parser.add_argument("--budget", type=Path,
                        help="frozen x-tools-current performance and recovery budget; with --calibrate, the new "
                             "budget file to write")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--log-dir", type=Path, help="a new directory for the service logs; not used with --calibrate")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    if not args.output.resolve().parent.is_dir():
        parser.error("the --output directory must exist")
    if args.calibrate:
        if args.budget is None:
            parser.error("--calibrate needs --budget, the new budget file to write")
        if not args.budget.resolve().parent.is_dir():
            parser.error("the --budget directory must exist")
        if args.budget.resolve() == args.output.resolve():
            parser.error("--budget and --output must be different files")
        for option, target in (("--output", args.output), ("--budget", args.budget)):
            if target.exists() or target.is_symlink():
                parser.error(f"{option} must name a new file with --calibrate")
    elif args.log_dir is None:
        parser.error("--log-dir is required unless --calibrate is given")
    # The checkout guard ends before the results are written, and it would charge a log to the candidate.
    repository = (args.prepared / "repository").resolve()
    for option, target in (("--output", args.output), ("--log-dir", args.log_dir),
                           ("--budget", args.budget if args.calibrate else None)):
        if target is not None and target.resolve().is_relative_to(repository):
            parser.error(f"{option} must be outside the prepared checkout")
    names = [name for name, _ in args.scope]
    if len(names) != len(set(names)):
        parser.error("each --scope profile must be unique")
    args.scope = dict(args.scope)
    return args


def main(argv):
    args = parse_args(argv)
    if args.calibrate:
        return calibration_main(args)
    result = {"status": "BLOCKED", "stage": "preflight", "phase": "preflight",
              "startedAt": datetime.now(timezone.utc).isoformat(), "cells": {}}
    budget = None
    try:
        args.go = scale.resolve_go(scale.absolute_program(args.go))
        result["identity"] = input_digests(args)
        result["system"] = system_evidence(args)
        args.manifest = args.manifest.resolve(strict=True)
        args.backend_manifest = args.manifest
        args.extended, args.mode = False, "wall"
        if args.budget is not None:
            budget = json.loads(args.budget.read_text(encoding="utf-8"))
            if not isinstance(budget, dict):
                raise Blocked("--budget is not a JSON object")
        args.log_dir.mkdir(parents=True)
        with tempfile.TemporaryDirectory(prefix="si-x-tools-") as directory:
            run(args, Path(directory).resolve(), result)
        result.update(reduce_result(result, budget), stage="complete")
    except navigation.CandidateFailure as error:
        result.update(status="FAIL", reason=str(error))
    except (oracle_test_scope.TestScopeBlocked, *ENVIRONMENT_ERRORS) as error:
        result.update(status="BLOCKED", reason=scale.error_text(error))
    except Exception as error:  # A malformed reply must still leave a result file.
        result.update(status=unexpected_status(result), reason=scale.failure_reason(error))
    if result["cells"] and "criteria" not in result:
        reduced = reduce_result(result, budget)
        result["criteria"] = reduced["criteria"]
        if reduced["status"] == "FAIL" and result["status"] != "FAIL":
            # What the cells confirmed stands when a later step, such as the cleanup, ends the run.
            result.update(status="FAIL", reason=f"{reduced['reason']} | {result['reason']}")
    write_result(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
