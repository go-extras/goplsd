#!/usr/bin/env python3
"""Guard acceptance checkouts and the MCP tool catalog an acceptance run sees.

checkout-snapshot records every file below a checkout without its absolute
path. checkout-compare fails on any change that is not a named harness
mutation; go.mod, go.sum, go.work, go.work.sum and vendor files need an exact
allowance. catalog-check compares an observed MCP tools/list result with the
catalog that the selected mode and profile admit.
"""

import argparse
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sys


FORMAT = 1
# Reads and proposals may never change these. A harness mutation must name
# each one exactly; a directory allowance does not cover them.
PROTECTED_NAMES = frozenset({"go.mod", "go.sum", "go.work", "go.work.sum"})

EXIT_PASS, EXIT_FAIL, EXIT_INVALID = 0, 1, 2

ROOT = Path(__file__).resolve().parent.parent
# The native catalog captured from the pinned backend, and the Go source that
# names the tools a hybrid profile admits by default.
NATIVE_CATALOG = ROOT / "internal/service/hybrid_catalog.json"
# The tools that only the embedded engine has. All of them are on by default.
ENGINE_CATALOG = ROOT / "internal/service/engine_catalog.json"
ENGINE_OVERRIDES = ROOT / "internal/service/engine_overrides.json"
HYBRID_SOURCE = ROOT / "internal/service/hybrid.go"
INDEXED_TOOLS = ("goplsd_index_definition", "goplsd_index_references", "goplsd_index_batch")
HYBRID_TOOLS = ("goplsd_definition", "goplsd_references")


class EvidenceError(ValueError):
    """Input that cannot be checked at all."""


def hash_file(path, observed):
    digest = hashlib.sha256()
    flags = os.O_RDONLY | getattr(os, "O_BINARY", 0) | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    with os.fdopen(os.open(path, flags), "rb") as file:
        opened = os.fstat(file.fileno())
        if not stat.S_ISREG(opened.st_mode) or not os.path.samestat(opened, observed):
            raise EvidenceError("checkout file binding changed during manifest capture")
        for block in iter(lambda: file.read(1 << 20), b""):
            digest.update(block)
        after = os.fstat(file.fileno())
        if (opened.st_size, opened.st_mtime_ns, opened.st_ctime_ns) != (after.st_size, after.st_mtime_ns, after.st_ctime_ns):
            raise EvidenceError("checkout file changed during manifest capture")
    return digest.hexdigest()


def manifest_digest(entries):
    return hashlib.sha256(json.dumps(entries, sort_keys=True).encode()).hexdigest()


def snapshot_checkout(root):
    """Return a manifest of every entry below root, keyed by slash path.

    Git metadata is skipped. Symlinks are recorded by target and never
    followed, so a link cannot pull outside content into the manifest.
    """
    root = Path(root)
    if not root.is_dir():
        raise EvidenceError(f"checkout is not a directory: {root.name}")
    def unreadable(error):
        raise EvidenceError("checkout directory could not be enumerated") from error

    entries = {}
    for directory, names, files in os.walk(root, followlinks=False, onerror=unreadable):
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
                entries[relative] = {"type": "file", "sha256": hash_file(path, info),
                                     "executable": bool(info.st_mode & stat.S_IXUSR)}
            else:
                entries[relative] = {"type": "other"}
        names[:] = [name for name in names if not (base / name).is_symlink()]
    return {"format": FORMAT, "entries": entries, "sha256": manifest_digest(entries)}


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
        if manifest.get("sha256") != manifest_digest(manifest["entries"]):
            raise EvidenceError("checkout manifest digest does not match its entries")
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


@contextmanager
def read_only_checkout(root):
    before = snapshot_checkout(root)
    evidence = {"beforeSHA256": before["sha256"]}
    try:
        yield evidence
    finally:
        after = snapshot_checkout(root)
        evidence["afterSHA256"] = after["sha256"]
        comparison = compare_checkouts(before, after)
        if comparison["violations"]:
            paths = [entry["path"] for entry in comparison["changes"][:5]]
            raise EvidenceError(f"read-only check changed {comparison['violations']} checkout files: {paths}")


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
    checked by name only; their schemas come from this repository. The tools
    of the embedded engine are optional, because the private backend does not
    have them, unless settings turn them on. They also tell which of the two
    answered: the engine offers some native tools with other arguments. If the
    settings turn them all off, the schemas must still belong to one of the
    two. expected_names is an exact list.
    """
    tools = observed.get("tools") if isinstance(observed, dict) else None
    if not isinstance(tools, list) or any(not isinstance(tool, dict) or not tool.get("name") for tool in tools):
        raise EvidenceError("observed catalog needs a tools list with named tools")
    names = [tool["name"] for tool in tools]
    if mode != "indexed":
        engine, settings = native_catalog(ENGINE_CATALOG), settings or {}
        disabled = all(settings.get(name) is False for name in engine)
        offered = {name: tool for name, tool in engine.items() if name in names or settings.get(name)}
        settings = {name: value for name, value in settings.items() if name not in engine or name in offered}
        catalog = {**catalog, **offered}
        defaults = [*(default_hybrid_tools() if defaults is None else defaults), *offered]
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
        if foreign := sorted(name for name in present if name.startswith("goplsd_")):
            problems.append({"problem": "goplsd tool in the native catalog", "tools": foreign})
        if unknown := sorted(present - set(catalog) - own):
            problems.append({"problem": "outside the captured catalog", "tools": unknown})
    references = [catalog]
    if mode != "indexed":
        embedded = {**catalog, **native_catalog(ENGINE_OVERRIDES)}
        if offered.keys() & present:
            references = [embedded]
        elif disabled:
            references = [catalog, embedded]
    drifted = min((sorted({tool["name"] for tool in tools
                           if tool["name"] in known and tool["name"] not in own
                           and canonical_schema(tool) != canonical_schema(known[tool["name"]])})
                   for known in references), key=len)
    if drifted:
        problems.append({"problem": "schema differs from the captured catalog", "tools": drifted})
    if not tools:
        problems.append({"problem": "empty catalog", "tools": []})
    return {"format": FORMAT, "mode": mode, "status": "FAIL" if problems else "PASS",
            "tools": sorted(present), "problems": problems}


def load_json(path):
    try:
        return json.loads(Path(path).read_text())
    except (OSError, json.JSONDecodeError) as error:
        raise EvidenceError(f"cannot read {Path(path).name}: {error}") from error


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
    catalog = commands.add_parser("catalog-check", help="compare an observed tools/list result with the admitted catalog")
    catalog.add_argument("observed", help="the tools/list result JSON")
    catalog.add_argument("--mode", required=True, choices=["native", "hybrid", "indexed"])
    catalog.add_argument("--mcp-tools", help="JSON object of the profile's mcpTools settings")
    catalog.add_argument("--index-available", action="store_true", help="the hybrid profile also admits the shared index")
    catalog.add_argument("--expect", action="append", help="an exact expected tool name; repeat for each tool")
    catalog.add_argument("--output", default="-")
    args = parser.parse_args(argv)
    try:
        if args.command == "checkout-snapshot":
            write_json(snapshot_checkout(args.checkout), args.output)
            return EXIT_PASS
        if args.command == "checkout-compare":
            result = compare_checkouts(load_json(args.before), load_json(args.after), args.allow)
            write_json(result, args.output)
            return EXIT_PASS if result["status"] == "PASS" else EXIT_FAIL
        settings = load_json(args.mcp_tools) if args.mcp_tools else None
        if settings is not None and (not isinstance(settings, dict) or
                                     any(not isinstance(value, bool) for value in settings.values())):
            raise EvidenceError("mcpTools settings must map tool names to booleans")
        result = check_catalog(load_json(args.observed), args.mode, native_catalog(), settings,
                               args.index_available, expected_names=args.expect)
        write_json(result, args.output)
        return EXIT_PASS if result["status"] == "PASS" else EXIT_FAIL
    except EvidenceError as error:
        print(f"acceptance_guard: {error}", file=sys.stderr)
        return EXIT_INVALID


if __name__ == "__main__":
    sys.exit(main())
