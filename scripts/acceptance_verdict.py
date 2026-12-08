#!/usr/bin/env python3
"""Guard acceptance checkouts and reduce per-cell evidence to a campaign verdict.

checkout-snapshot records every file below a checkout without its absolute
path. checkout-compare fails on any change that is not a named harness
mutation. anchors-check validates a frozen anchor set and, given the pinned
source tree, that every anchor resolves uniquely. catalog-check compares an observed MCP tools/list result with the
catalog that the selected mode and profile admit. verdict reads per-cell
evidence against a plan of required cells and the campaign source pins, and
reports PASS only when every required cell has current, consistent PASS or
NOT_APPLICABLE evidence.
"""

import argparse
from datetime import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys


FORMAT = 1
STATUSES = ("PASS", "FAIL", "BLOCKED", "NOT_APPLICABLE")
CELL_FIELDS = ("scenario", "corpus", "profile", "mode", "host", "check")
PROBE_FIELDS = ("total", "accepted", "refused", "expectedRefused", "failed", "fallbacks")
# Reads and proposals may never change these. A harness mutation must name
# each one exactly; a directory allowance does not cover them.
PROTECTED_NAMES = frozenset({"go.mod", "go.sum", "go.work", "go.work.sum"})

EXIT_PASS, EXIT_FAIL, EXIT_INVALID, EXIT_BLOCKED = 0, 1, 2, 3

ROOT = Path(__file__).resolve().parent.parent
# The native catalog captured from the pinned backend, and the Go source that
# names the tools a hybrid profile admits by default.
NATIVE_CATALOG = ROOT / "internal/service/hybrid_catalog.json"
HYBRID_SOURCE = ROOT / "internal/service/hybrid.go"
INDEXED_TOOLS = ("goplsd_index_definition", "goplsd_index_references", "goplsd_index_batch")
HYBRID_TOOLS = ("goplsd_definition", "goplsd_references")


class EvidenceError(ValueError):
    """Input that cannot be judged at all."""


def hash_file(path):
    digest = hashlib.sha256()
    with open(path, "rb") as file:
        for block in iter(lambda: file.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def snapshot_checkout(root):
    """Return a manifest of every entry below root, keyed by slash path.

    Git metadata is skipped. Symlinks are recorded by target and never
    followed, so a link cannot pull outside content into the manifest.
    """
    root = Path(root)
    if not root.is_dir():
        raise EvidenceError(f"checkout is not a directory: {root.name}")
    entries = {}
    for directory, names, files in os.walk(root, followlinks=False):
        names[:] = sorted(name for name in names if name != ".git")
        base = Path(directory)
        for name in sorted(files) + [name for name in names if (base / name).is_symlink()]:
            if name == ".git":
                continue
            path = base / name
            relative = path.relative_to(root).as_posix()
            info = path.lstat()
            if stat.S_ISLNK(info.st_mode):
                entries[relative] = {"type": "symlink", "target": os.readlink(path)}
            elif stat.S_ISREG(info.st_mode):
                entries[relative] = {"type": "file", "sha256": hash_file(path),
                                     "executable": bool(info.st_mode & stat.S_IXUSR)}
            else:
                entries[relative] = {"type": "other"}
        names[:] = [name for name in names if not (base / name).is_symlink()]
    digest = hashlib.sha256(json.dumps(entries, sort_keys=True).encode()).hexdigest()
    return {"format": FORMAT, "entries": entries, "sha256": digest}


def protected(relative):
    parts = relative.split("/")
    return parts[-1] in PROTECTED_NAMES or "vendor" in parts[:-1]


def allowed(relative, allowances):
    if relative in allowances:
        return True
    if protected(relative):
        return False
    return any(entry.endswith("/") and relative.startswith(entry) for entry in allowances)


def compare_checkouts(before, after, allowances=()):
    """Return a result naming every change outside the allowed mutations."""
    for manifest in (before, after):
        if manifest.get("format") != FORMAT or not isinstance(manifest.get("entries"), dict):
            raise EvidenceError("checkout manifest has an unsupported format")
    allowances = set(allowances)
    for entry in allowances:
        if entry.startswith("/") or ".." in entry.split("/") or not entry:
            raise EvidenceError(f"allowance must be a relative path: {entry!r}")
    old, new = before["entries"], after["entries"]
    changes = []
    for relative in sorted(set(old) | set(new)):
        if old.get(relative) == new.get(relative):
            continue
        kind = "added" if relative not in old else "removed" if relative not in new else "changed"
        changes.append({"path": relative, "change": kind, "protected": protected(relative),
                        "allowed": allowed(relative, allowances)})
    violations = [change for change in changes if not change["allowed"]]
    return {"format": FORMAT, "status": "FAIL" if violations else "PASS",
            "changes": changes, "violations": len(violations)}


def native_catalog(path=NATIVE_CATALOG):
    tools = json.loads(Path(path).read_text())
    catalog = {tool["name"]: tool for tool in tools}
    if len(catalog) != len(tools):
        raise EvidenceError("the captured native catalog repeats a tool")
    return catalog


def default_hybrid_tools(path=HYBRID_SOURCE):
    """Read the default admitted native tools from the hybrid Go source."""
    match = re.search(r"defaultHybridNativeTools\s*=\s*\[\]string\{([^}]*)\}", Path(path).read_text())
    if not match:
        raise EvidenceError("cannot find the default hybrid native tools")
    return re.findall(r'"([^"]+)"', match.group(1))


def canonical_schema(tool):
    return json.dumps({key: tool.get(key) for key in ("inputSchema", "outputSchema")}, sort_keys=True)


def expected_tools(mode, catalog, settings=None, index_available=False, defaults=None):
    """Return the tool names that mode admits, or None when only the captured
    catalog bounds them (native mode follows the backend's own defaults)."""
    if mode == "indexed":
        return set(INDEXED_TOOLS)
    if mode == "native":
        return None
    if mode != "hybrid":
        raise EvidenceError(f"unknown catalog mode: {mode!r}")
    settings = settings or {}
    unknown = set(settings) - set(catalog)
    if unknown:
        raise EvidenceError(f"mcpTools names tools outside the captured catalog: {sorted(unknown)}")
    defaults = default_hybrid_tools() if defaults is None else defaults
    admitted = {name for name in catalog if settings.get(name, name in defaults)}
    return admitted | set(HYBRID_TOOLS) | ({"goplsd_index_batch"} if index_available else set())


def check_catalog(observed, mode, catalog, settings=None, index_available=False, defaults=None, expected_names=None):
    """Compare a tools/list result with the admitted catalog.

    Native tools must keep the captured names and schemas. goplsd tools are
    checked by name only; their schemas come from this repository.
    """
    tools = observed.get("tools") if isinstance(observed, dict) else None
    if not isinstance(tools, list) or any(not isinstance(tool, dict) or not tool.get("name") for tool in tools):
        raise EvidenceError("observed catalog needs a tools list with named tools")
    names = [tool["name"] for tool in tools]
    problems = []
    duplicates = sorted({name for name in names if names.count(name) > 1})
    if duplicates:
        problems.append({"problem": "duplicate", "tools": duplicates})
    expected = expected_tools(mode, catalog, settings, index_available, defaults)
    if expected_names is not None:
        expected = set(expected_names)
    present = set(names)
    if expected is not None:
        if missing := sorted(expected - present):
            problems.append({"problem": "missing", "tools": missing})
        if unexpected := sorted(present - expected):
            problems.append({"problem": "unexpected", "tools": unexpected})
    own = set(INDEXED_TOOLS) | set(HYBRID_TOOLS)
    if mode == "native":
        if foreign := sorted(present & own):
            problems.append({"problem": "goplsd tool in the native catalog", "tools": foreign})
        if unknown := sorted(present - set(catalog) - own):
            problems.append({"problem": "outside the captured catalog", "tools": unknown})
    drifted = sorted({tool["name"] for tool in tools
                      if tool["name"] in catalog and tool["name"] not in own
                      and canonical_schema(tool) != canonical_schema(catalog[tool["name"]])})
    if drifted:
        problems.append({"problem": "schema differs from the captured catalog", "tools": drifted})
    if not tools:
        problems.append({"problem": "empty catalog", "tools": []})
    return {"format": FORMAT, "mode": mode, "status": "FAIL" if problems else "PASS",
            "tools": sorted(present), "problems": problems}


ANCHOR_OPERATIONS = {"definition", "references"}
MIN_ANCHORS, MIN_PACKAGES = 12, 4


def check_anchors(anchors, source=None):
    """Validate an anchor set; with source, resolve every anchor in that tree.

    The rules match shared_index_oracle.query_point: the anchor occurs once in
    its file and the token once in the anchor.
    """
    problems = []
    if anchors.get("format") != FORMAT or not anchors.get("corpus"):
        raise EvidenceError("anchor set needs format 1 and a corpus")
    if not re.fullmatch(r"[0-9a-f]{40}", anchors.get("revision") or ""):
        raise EvidenceError("anchor set needs a full Git revision")
    queries, probes = anchors.get("queries", []), anchors.get("boundaryProbes", [])
    ids = [entry.get("id") for entry in queries + probes]
    if any(not identifier for identifier in ids) or len(set(ids)) != len(ids):
        problems.append("every anchor needs a unique id")
    if len(queries) < MIN_ANCHORS:
        problems.append(f"needs at least {MIN_ANCHORS} positive anchors, has {len(queries)}")
    packages = {entry.get("file", "").rsplit("/", 1)[0] for entry in queries}
    if len(packages) < MIN_PACKAGES:
        problems.append(f"needs anchors in at least {MIN_PACKAGES} packages, has {len(packages)}")
    for entry in queries + probes:
        name = entry.get("id") or "?"
        file, anchor, token = entry.get("file"), entry.get("anchor"), entry.get("token")
        if not file or not anchor or not token or file.startswith("/") or ".." in file.split("/"):
            problems.append(f"{name}: needs a relative file, an anchor and a token")
            continue
        if anchor.count(token) != 1:
            problems.append(f"{name}: token must occur once in its anchor")
        operations = entry.get("operations")
        if not operations or not set(operations) <= ANCHOR_OPERATIONS or not isinstance(entry.get("includeDeclaration"), bool):
            problems.append(f"{name}: needs operations from {sorted(ANCHOR_OPERATIONS)} and includeDeclaration")
    for entry in probes:
        if entry.get("expect") != "refused" or not entry.get("reason"):
            problems.append(f"{entry.get('id') or '?'}: a boundary probe needs expect refused and a reason")
    if source is not None:
        source = Path(source)
        head = subprocess.run(["git", "-C", str(source), "rev-parse", "HEAD"], capture_output=True, text=True)
        if head.returncode != 0 or head.stdout.strip() != anchors["revision"]:
            problems.append("source tree is not at the anchored revision")
        for entry in queries + probes:
            path = source / entry.get("file", "")
            if not path.is_file():
                problems.append(f"{entry.get('id')}: file is missing in the source tree")
                continue
            count = path.read_bytes().count(entry["anchor"].encode())
            if count != 1:
                problems.append(f"{entry.get('id')}: anchor occurs {count} times")
    return {"format": FORMAT, "corpus": anchors["corpus"], "status": "FAIL" if problems else "PASS",
            "anchors": len(queries), "boundaryProbes": len(probes), "packages": len(packages), "problems": problems}


def parse_time(value, what):
    if not isinstance(value, str):
        raise EvidenceError(f"{what} needs an ISO 8601 timestamp")
    try:
        parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as error:
        raise EvidenceError(f"{what} is not an ISO 8601 timestamp") from error
    if parsed.tzinfo is None:
        raise EvidenceError(f"{what} needs a time zone")
    return parsed


def cell_key(cell, what):
    if not isinstance(cell, dict):
        raise EvidenceError(f"{what} has no cell")
    unknown = set(cell) - set(CELL_FIELDS) - {"required"}
    if unknown:
        raise EvidenceError(f"{what} has unknown cell fields: {sorted(unknown)}")
    if not cell.get("scenario") or not cell.get("check"):
        raise EvidenceError(f"{what} needs a scenario and a check")
    return tuple(cell.get(field) or "" for field in CELL_FIELDS)


def key_name(key):
    return "/".join(part or "-" for part in key)


def judge(record, plan, pins, not_before):
    """Return (status, reasons) for one evidence record after validation."""
    status = record["status"]
    reasons = []
    expected = dict(plan.get("candidate", {}))
    corpus = record["cell"].get("corpus")
    if corpus:
        expected.update(plan.get("fixtures", {}).get(corpus, {}))
        if corpus in pins:
            expected["corpus"] = pins[corpus]
    revisions = record.get("revisions", {})
    for name, value in sorted(expected.items()):
        if revisions.get(name) != value:
            reasons.append(f"revision {name} does not match the plan")
    if parse_time(record.get("recordedAt"), "recordedAt") < not_before:
        reasons.append("evidence predates the plan")
    if reasons:
        # Evidence for another candidate or fixture says nothing about this one.
        return "STALE", reasons
    probes = record.get("probes")
    if status == "PASS" and probes is not None:
        if probes["failed"]:
            return "FAIL", ["a PASS cell reports failed probes"]
        if probes["refused"] != probes["expectedRefused"]:
            return "FAIL", ["a PASS cell reports unexpected refusals"]
        if probes["accepted"] == 0:
            return "FAIL", ["a PASS cell has no accepted probe"]
    return status, [record["reason"]] if record.get("reason") else []


def validate_record(record, what):
    if not isinstance(record, dict) or record.get("format") != FORMAT:
        raise EvidenceError(f"{what} has an unsupported format")
    key = cell_key(record.get("cell"), what)
    status = record.get("status")
    if status not in STATUSES:
        raise EvidenceError(f"{what} has status {status!r}; use one of {', '.join(STATUSES)}")
    if status != "PASS" and not (isinstance(record.get("reason"), str) and record["reason"].strip()):
        raise EvidenceError(f"{what} needs a reason for {status}")
    if not isinstance(record.get("revisions", {}), dict):
        raise EvidenceError(f"{what} has invalid revisions")
    probes = record.get("probes")
    if probes is not None:
        if not isinstance(probes, dict) or set(probes) != set(PROBE_FIELDS) or any(
                not isinstance(probes[field], int) or probes[field] < 0 for field in PROBE_FIELDS):
            raise EvidenceError(f"{what} needs non-negative integer probe counts: {', '.join(PROBE_FIELDS)}")
        if probes["accepted"] + probes["refused"] + probes["failed"] != probes["total"]:
            raise EvidenceError(f"{what} probe counts do not add up to the total")
        if probes["expectedRefused"] > probes["total"] or probes["fallbacks"] > probes["accepted"]:
            raise EvidenceError(f"{what} has inconsistent refusal or fallback counts")
    return key


def campaign_verdict(plan, records, pins):
    """Reduce evidence records to a campaign verdict.

    records is a list of (name, record). pins maps a corpus id to its pinned
    revision. Each required plan cell needs exactly one record.
    """
    if plan.get("format") != FORMAT or not isinstance(plan.get("cells"), list) or not plan["cells"]:
        raise EvidenceError("plan needs format 1 and a non-empty cells list")
    not_before = parse_time(plan.get("notBefore"), "plan notBefore")
    planned = {}
    for index, cell in enumerate(plan["cells"]):
        key = cell_key(cell, f"plan cell {index}")
        if key in planned:
            raise EvidenceError(f"plan lists {key_name(key)} twice")
        planned[key] = cell.get("required", True)
    found = {}
    for name, record in records:
        key = validate_record(record, name)
        if key in found:
            # Two answers for one cell must not be resolved silently.
            raise EvidenceError(f"{key_name(key)} has evidence in {found[key][0]} and {name}")
        found[key] = (name, record)

    cells, totals = [], {}
    for key, required in planned.items():
        if key not in found:
            cells.append({"cell": key_name(key), "required": required, "status": "MISSING",
                          "reasons": ["no evidence"]})
            continue
        name, record = found[key]
        status, reasons = judge(record, plan, pins, not_before)
        cells.append({"cell": key_name(key), "required": required, "status": status,
                      "reasons": reasons, "evidence": name})
        probes = record.get("probes")
        if probes is not None and status not in ("STALE",):
            group = totals.setdefault(f"{key[1] or '-'}/{key[2] or '-'}", dict.fromkeys(PROBE_FIELDS, 0))
            for field in PROBE_FIELDS:
                group[field] += probes[field]
    unplanned = sorted(key_name(key) for key in found if key not in planned)

    required = [cell for cell in cells if cell["required"]]
    if any(cell["status"] == "FAIL" for cell in required):
        verdict = "FAIL"
    elif all(cell["status"] in ("PASS", "NOT_APPLICABLE") for cell in required):
        verdict = "PASS"
    else:
        # BLOCKED, MISSING and STALE all leave the campaign without evidence.
        verdict = "BLOCKED"
    for group in totals.values():
        group["fallbackRate"] = round(group["fallbacks"] / group["total"], 4) if group["total"] else 0.0
    return {"format": FORMAT, "verdict": verdict, "cells": cells, "probes": totals, "unplanned": unplanned}


def load_json(path):
    try:
        return json.loads(Path(path).read_text())
    except (OSError, json.JSONDecodeError) as error:
        raise EvidenceError(f"cannot read {Path(path).name}: {error}") from error


def load_pins(path):
    if path is None:
        return {}
    sources = load_json(path)
    pins = {}
    for corpus in sources.get("corpora", []):
        if not corpus.get("id") or not corpus.get("revision"):
            raise EvidenceError("source pins need an id and a revision for every corpus")
        pins[corpus["id"]] = corpus["revision"]
    return pins


def write_json(value, path):
    text = json.dumps(value, indent=2, sort_keys=True) + "\n"
    if path is None or path == "-":
        sys.stdout.write(text)
    else:
        Path(path).write_text(text)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    snapshot = commands.add_parser("checkout-snapshot", help="record every file below a checkout")
    snapshot.add_argument("checkout")
    snapshot.add_argument("--output", default="-")
    compare = commands.add_parser("checkout-compare", help="fail on changes outside named harness mutations")
    compare.add_argument("before")
    compare.add_argument("after")
    compare.add_argument("--allow", action="append", default=[],
                         help="a relative path, or a directory ending in /, that the harness mutates")
    compare.add_argument("--output", default="-")
    anchors = commands.add_parser("anchors-check", help="validate a frozen anchor set against its pinned source")
    anchors.add_argument("anchors")
    anchors.add_argument("--source", help="the pinned repository checkout")
    anchors.add_argument("--output", default="-")
    catalog = commands.add_parser("catalog-check", help="compare an observed tools/list result with the admitted catalog")
    catalog.add_argument("observed", help="the tools/list result JSON")
    catalog.add_argument("--mode", required=True, choices=["native", "hybrid", "indexed"])
    catalog.add_argument("--mcp-tools", help="JSON object of the profile's mcpTools settings")
    catalog.add_argument("--index-available", action="store_true", help="the hybrid profile also admits the shared index")
    catalog.add_argument("--expect", action="append", help="an exact expected tool name; repeat for each tool")
    catalog.add_argument("--output", default="-")
    verdict = commands.add_parser("verdict", help="reduce per-cell evidence to a campaign verdict")
    verdict.add_argument("--plan", required=True)
    verdict.add_argument("--sources", help="campaign source pins (acceptance-sources.json)")
    verdict.add_argument("--output", default="-")
    verdict.add_argument("evidence", nargs="+")
    args = parser.parse_args(argv)
    try:
        if args.command == "checkout-snapshot":
            write_json(snapshot_checkout(args.checkout), args.output)
            return EXIT_PASS
        if args.command == "checkout-compare":
            result = compare_checkouts(load_json(args.before), load_json(args.after), args.allow)
            write_json(result, args.output)
            return EXIT_PASS if result["status"] == "PASS" else EXIT_FAIL
        if args.command == "anchors-check":
            result = check_anchors(load_json(args.anchors), args.source)
            write_json(result, args.output)
            return EXIT_PASS if result["status"] == "PASS" else EXIT_FAIL
        if args.command == "catalog-check":
            settings = load_json(args.mcp_tools) if args.mcp_tools else None
            if settings is not None and (not isinstance(settings, dict) or
                                         any(not isinstance(value, bool) for value in settings.values())):
                raise EvidenceError("mcpTools settings must map tool names to booleans")
            result = check_catalog(load_json(args.observed), args.mode, native_catalog(), settings,
                                   args.index_available, expected_names=args.expect)
            write_json(result, args.output)
            return EXIT_PASS if result["status"] == "PASS" else EXIT_FAIL
        records = [(Path(path).name, load_json(path)) for path in args.evidence]
        result = campaign_verdict(load_json(args.plan), records, load_pins(args.sources))
        write_json(result, args.output)
        return {"PASS": EXIT_PASS, "FAIL": EXIT_FAIL}.get(result["verdict"], EXIT_BLOCKED)
    except EvidenceError as error:
        print(f"acceptance_verdict: {error}", file=sys.stderr)
        return EXIT_INVALID


if __name__ == "__main__":
    sys.exit(main())
