#!/usr/bin/env python3
"""Guard acceptance checkouts and reduce per-cell evidence to a campaign verdict.

checkout-snapshot records every file below a checkout without its absolute
path. checkout-compare fails on any change that is not a named harness
mutation. verdict reads per-cell evidence against a plan of required cells
and the campaign source pins, and reports PASS only when every required cell
has current, consistent PASS or NOT_APPLICABLE evidence.
"""

import argparse
from datetime import datetime
import hashlib
import json
import os
from pathlib import Path
import stat
import sys


FORMAT = 1
STATUSES = ("PASS", "FAIL", "BLOCKED", "NOT_APPLICABLE")
CELL_FIELDS = ("scenario", "corpus", "profile", "mode", "host", "check")
PROBE_FIELDS = ("total", "accepted", "refused", "expectedRefused", "failed", "fallbacks")
# Reads and proposals may never change these. A harness mutation must name
# each one exactly; a directory allowance does not cover them.
PROTECTED_NAMES = frozenset({"go.mod", "go.sum", "go.work", "go.work.sum"})

EXIT_PASS, EXIT_FAIL, EXIT_INVALID, EXIT_BLOCKED = 0, 1, 2, 3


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
        records = [(Path(path).name, load_json(path)) for path in args.evidence]
        result = campaign_verdict(load_json(args.plan), records, load_pins(args.sources))
        write_json(result, args.output)
        return {"PASS": EXIT_PASS, "FAIL": EXIT_FAIL}.get(result["verdict"], EXIT_BLOCKED)
    except EvidenceError as error:
        print(f"acceptance_verdict: {error}", file=sys.stderr)
        return EXIT_INVALID


if __name__ == "__main__":
    sys.exit(main())
