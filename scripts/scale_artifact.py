#!/usr/bin/env python3
"""Measure an experimental root-neutral lexical artifact against native gopls."""

import argparse
import hashlib
import json
from pathlib import Path
import random
import shutil
import subprocess
import tempfile
import time
import tracemalloc
from types import SimpleNamespace

import scale
import scale_warm

FORMAT = 1
FILE_FIELDS = ("GoFiles", "CgoFiles", "CFiles", "CXXFiles", "MFiles", "HFiles", "FFiles",
               "SFiles", "SwigFiles", "SwigCXXFiles", "SysoFiles", "EmbedFiles")
MAX_SOURCE = 1 << 20
MAX_TREE_BYTES = 64 << 20
CASES = (
    "identical", "divergent", "same_size_old_mtime", "module_replace", "workspace_replace",
    "build_tags", "generated", "symlink", "overlay", "corruption", "older_schema", "unsupported",
)


class Unverifiable(ValueError):
    pass


def encoded(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode("utf-8")


def fingerprint(value):
    return hashlib.sha256(encoded(value)).hexdigest()


def json_stream(raw):
    decode = json.JSONDecoder()
    raw = raw.lstrip()
    while raw:
        value, end = decode.raw_decode(raw)
        yield value
        raw = raw[end:].lstrip()


def bounded_file(file, limit):
    with file.open("rb") as stream:
        value = stream.read(limit + 1)
    if len(value) > limit:
        raise Unverifiable("input exceeds proof budget")
    return value


def scoped_path(path, root, sdk, modules):
    for label, base in (("workspace", root), ("sdk", sdk), ("modules", modules)):
        if path.is_relative_to(base):
            return f"{label}/{path.relative_to(base).as_posix()}"
    raise Unverifiable("external replace or unrecognized package root")


def module_identity(item, root, sdk, modules):
    if not item:
        return None
    directory = item.get("Dir")
    return {
        "path": item.get("Path"),
        "version": item.get("Version"),
        "sum": item.get("Sum"),
        "directory": scoped_path(Path(directory).resolve(), root, sdk, modules) if directory else None,
        "replace": module_identity(item.get("Replace"), root, sdk, modules),
    }


def context_key(go, env, root, tags, overlay):
    if overlay is not None:
        raise Unverifiable("unsaved overlay bypasses the shared disk artifact")
    env = dict(env, **scale.profile(root), GOFLAGS=" ".join(tags))
    platform_view = json.loads(scale.run(go, "env", "-json", "GOROOT", "GOVERSION", "GOOS", "GOARCH", "CGO_ENABLED", "GOMODCACHE", "GOEXPERIMENT", "GOAMD64", "GOARM64", cwd=root, env=env))
    sdk = Path(platform_view.pop("GOROOT")).resolve()
    modules = Path(platform_view.pop("GOMODCACHE")).resolve()
    package_rows = []
    remaining = MAX_TREE_BYTES
    approved = {}
    for item in json_stream(scale.run(go, "list", "-deps", "-json", ".", cwd=root, env=env)):
        if item.get("Error") or item.get("DepsErrors") or item.get("Incomplete") or item.get("CgoFiles") or item.get("SwigFiles") or item.get("SwigCXXFiles"):
            raise Unverifiable("unsupported or incomplete package selection")
        directory = item.get("Dir")
        selected = []
        if directory:
            path = Path(directory).resolve()
            for field in FILE_FIELDS:
                for member in item.get(field, []):
                    file = (path / member).resolve()
                    physical = scoped_path(file, root, sdk, modules)
                    data = bounded_file(file, min(remaining, MAX_SOURCE))
                    remaining -= len(data)
                    sha = hashlib.sha256(data).hexdigest()
                    selected.append((field, member, physical, sha))
                    if item.get("Match") and file.is_relative_to(root):
                        approved[file] = sha
        package_rows.append((
            item["ImportPath"], item.get("Name"), sorted(item.get("Imports", [])),
            item.get("ImportMap", {}), module_identity(item.get("Module"), root, sdk, modules), sorted(selected),
        ))
    declarations = []
    for name in ("go.mod", "go.sum", "go.work", "go.work.sum", "vendor/modules.txt"):
        path = root / name
        if path.is_file():
            declarations.append((name, hashlib.sha256(bounded_file(path, MAX_SOURCE)).hexdigest()))
    identity = fingerprint({"format": FORMAT, "toolchain": platform_view, "go": scale.digest(go), "tags": tags,
                            "declarations": declarations, "graph": sorted(package_rows)})
    return identity, approved


def position(source, offset):
    prev = source[:offset]
    line = prev.count(b"\n")
    character = len(prev.rsplit(b"\n", 1)[-1].decode("utf-8").encode("utf-16-le")) // 2
    return line, character


def reconstruct(payload, source, path):
    result = []
    for entry in payload:
        name, offset = entry["name"], entry["offset"]
        if not isinstance(name, str) or type(offset) is not int or not 0 <= offset < len(source):
            raise ValueError("bad name or location")
        if not source[offset:].startswith(name.encode()):
            raise ValueError("cached offset does not name this symbol")
        line, character = position(source, offset)
        result.append([name, path.as_uri(), line, character])
    return sorted(result)


def artifact(args, env, root, path, cache, tags=(), overlay=None):
    traced = tracemalloc.get_traced_memory()[0]
    tracemalloc.reset_peak()
    start = time.monotonic_ns()
    try:
        context, approved = context_key(args.go, env, root, tags, overlay)
        source = bounded_file(path, MAX_SOURCE)
        source_digest = hashlib.sha256(source).hexdigest()
        if approved.get(path.resolve()) != source_digest:
            raise Unverifiable("source is unselected or changed after the context scan")
    except (Unverifiable, subprocess.SubprocessError, OSError) as exc:
        return {"state": "fallback", "reason": str(exc).splitlines()[0][:100], "wallMs": (time.monotonic_ns() - start) / 1e6}
    proof_ms = (time.monotonic_ns() - start) / 1e6
    key = fingerprint([FORMAT, args.producer_hash, context, source_digest])
    record = cache / f"{key}.json"
    state = "miss"
    try:
        data = json.loads(bounded_file(record, MAX_SOURCE))
        if data["format"] != FORMAT or data["key"] != key or fingerprint(data["payload"]) != data["checksum"]:
            raise ValueError("invalid record identity or checksum")
        payload = data["payload"]
        symbols = reconstruct(payload, source, path)
        state = "hit"
    except (ValueError, OSError, KeyError, UnicodeError, TypeError):
        raw = subprocess.check_output([args.producer], input=source, env=env, timeout=15, stderr=subprocess.DEVNULL)
        payload = json.loads(raw)
        symbols = reconstruct(payload, source, path)
        scale.dump(record, {"format": FORMAT, "key": key, "payload": payload, "checksum": fingerprint(payload)})
    return {
        "state": state, "symbols": symbols, "proofMs": proof_ms, "wallMs": (time.monotonic_ns() - start) / 1e6,
        "pythonPeakBytes": max(0, tracemalloc.get_traced_memory()[1] - traced), "artifactBytes": record.stat().st_size,
    }


def native(args, env, root, path, cache, tags=(), overlay=None):
    start = time.monotonic_ns()
    launch = dict(env, GOPLSCACHE=str(cache), GOFLAGS=" ".join(tags))
    with scale.lsp(SimpleNamespace(backend=args.backend, timeout=30), launch, root, "independent", root, None) as peer:
        peer.initialize(root, scale.profile(root))
        peer.send(method="textDocument/didOpen", params={"textDocument": {
            "uri": path.as_uri(), "languageId": "go", "version": 1, "text": overlay or path.read_text(),
        }})
        raw = peer.call("textDocument/documentSymbol", {"textDocument": {"uri": path.as_uri()}})
    result = []
    for item in raw or []:
        name = item["name"]
        if name[:1].isupper() and "selectionRange" in item:
            start_position = item["selectionRange"]["start"]
            result.append([name, path.as_uri(), start_position["line"], start_position["character"]])
    return sorted(result), (time.monotonic_ns() - start) / 1e6


def normalize(symbols, root):
    return [[name, uri.replace(root.as_uri() + "/", "fixture:///", 1), line, character]
            for name, uri, line, character in symbols]


def evaluate(args):
    args.producer_hash = scale.digest(args.producer)
    env = scale.environment(args.directory.resolve(), args.go, offline=True)
    generator = random.Random(args.seed)
    report = {"format": FORMAT, "seed": args.seed, "host": scale.host_info(), "producerSHA256": args.producer_hash,
              "backendSHA256": scale.digest(args.backend), "goVersion": scale.run(args.go, "version", env=env), "operations": []}
    for trial in range(args.trials):
        order = list(CASES)
        generator.shuffle(order)
        for case in order:
            with tempfile.TemporaryDirectory(prefix="gdartifact-") as directory:
                base = Path(directory).resolve()
                names = generator.sample(range(10000, 99999), 2)
                left, right = [base / str(value) for value in names]
                cache = base / "artifact"
                cache.mkdir()
                fixture_case = case if case in scale_warm.CASES else "same_root"
                scale_warm.fixture(left, fixture_case)
                if case == "identical":
                    # Each clone is queried in randomized absolute path order.
                    shutil.copytree(left, right)
                elif case == "symlink":
                    right.symlink_to(left, target_is_directory=True)
                else:
                    shutil.copytree(left, right)
                probe = left / "probe.go"
                first = artifact(args, env, left, probe, cache)
                path, overlay, tags = right / "probe.go", None, []
                if case in ("same_size_old_mtime", "module_replace", "workspace_replace", "build_tags", "generated", "overlay"):
                    _, _, overlay, tags = scale_warm.change(right, fixture_case, cache)
                if case == "divergent":
                    path.write_text("package probe\n\ntype BranchOnly string\n", encoding="utf-8")
                if case == "unsupported":
                    path.write_text('package probe\nimport "C"\nfunc CGOOnly() {}\n', encoding="utf-8")
                if case in ("corruption", "older_schema"):
                    record = next(cache.glob("*.json"))
                    data = json.loads(record.read_text())
                    data["format" if case == "older_schema" else "checksum"] = "invalid"
                    scale.dump(record, data)
                current = right.resolve()
                hit = artifact(args, env, current, path.resolve(), cache, tags, overlay)
                oracle, native_ms = native(args, env, current, path.resolve(), base / "native", tags, overlay)
                expected = "hit" if case in ("identical", "symlink") else ("fallback" if case in ("unsupported", "overlay") else "miss")
                valid = hit["state"] == expected and bool(oracle)
                if expected != "fallback":
                    valid = valid and hit.get("symbols") == oracle
                first["symbols"] = normalize(first.get("symbols", []), left)
                if "symbols" in hit:
                    hit["symbols"] = normalize(hit["symbols"], current)
                report["operations"].append({"case": case, "trial": trial, "prime": first, "artifact": hit,
                    "native": normalize(oracle, current), "nativeCycleMs": native_ms, "expected": expected,
                    "state": "complete" if valid else "mismatch"})
                scale.dump(args.output, report)
    if any(row["state"] != "complete" for row in report["operations"]):
        raise SystemExit("Differential experiment retained mismatches")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--go", type=scale.absolute_program, default=scale.absolute_program("go"))
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--producer", type=scale.absolute_program, required=True)
    parser.add_argument("--seed", type=int, default=8675309)
    parser.add_argument("--trials", type=int, default=2)
    args = parser.parse_args()
    if args.output.exists() or not 1 <= args.trials <= 20:
        parser.error("select a new output file and 1–20 trials")
    args.go = scale.resolve_go(args.go)
    tracemalloc.start()
    evaluate(args)


if __name__ == "__main__":
    main()
