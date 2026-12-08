"""Run pinned, bounded acceptance controls through the campaign driver."""

import argparse
import json
from pathlib import Path
import subprocess
import tempfile
import time

import acceptance_guard
import oracle_test_scope
import scale
import shared_index_oracle as oracle


SMOKE = {
    "ptah-current": ("internal/devclean/postgresreplay", "postgres-dependency-scan"),
    "tailscale": ("atomicfile", "atomic-platform-rename"),
}


def assert_scope(corpus, target, result):
    _, query = SMOKE[corpus]
    paths = [tuple(location[:2]) for location in result["answers"][query]["definition"]]
    if corpus == "ptah-current":
        released = "ptah.run/sqlsyntax@v0.2.0/pgsyntax/"
        if not paths or any(root != "modcache" or not path.startswith(released) for root, path in paths):
            raise ValueError("Ptah definition did not resolve to the pinned released SQL parser")
    else:
        platform = "windows" if target.startswith("windows/") else "notwindows"
        if paths != [("checkout", f"atomicfile/atomicfile_{platform}.go")]:
            raise ValueError("Tailscale definition did not resolve to the selected platform source")


def local_dependency_scope(go, root, env, package, timeout):
    """Close the package selection under local dependencies and filter prefixes."""
    directories = {Path(package)}
    deadline = time.monotonic() + timeout
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("smoke package-scope preparation timed out")
        patterns = [f"./{directory.as_posix()}/..." for directory in sorted(directories)]
        command = ["list", "-deps", "-test", "-pgo=off", "-json=Dir", *patterns]
        closure = set(directories)
        for item in oracle_test_scope.go_json(go, command, root, env, remaining, "smoke dependency graph"):
            if not item.get("Dir"):
                continue
            directory = Path(item["Dir"]).resolve(strict=True)
            if directory.is_relative_to(root):
                closure.add(directory.relative_to(root))
        # A filter includes package directories below it. List those patterns
        # in the next pass as well, so additional packages retain their imports.
        reduced = {directory for directory in closure if not any(parent in closure for parent in directory.parents)}
        if reduced == directories:
            return patterns, sorted(directory.as_posix() for directory in directories)
        directories = reduced


def run_corpus(args, go, corpus, scratch):
    package, query = SMOKE[corpus]
    scratch.mkdir()
    prepared = scratch / "source"
    prepare = ["prepare-source", corpus, "--prepared", str(prepared), "--go", str(go)]
    if args.sources:
        prepare += ["--source", str(args.sources / corpus)]
    oracle.main(prepare)
    root = prepared / "repository"
    setup = scale.environment(scratch, go, offline=False)
    Path(setup["HOME"]).mkdir()
    Path(setup["GOMODCACHE"]).mkdir()
    goos, goarch = args.target.split("/")
    setup.update(GOOS=goos, GOARCH=goarch, GOWORK="off", GOFLAGS="-mod=readonly")
    with acceptance_guard.read_only_checkout(root):
        patterns, directories = local_dependency_scope(go, root, setup, package, args.timeout)
    scope_file, native_file, product_file = (scratch / name for name in ("scope.json", "oracle.json", "product.json"))
    scale.dump(scope_file, {"target": args.target, "moduleMode": "readonly", "tags": [], "cgo": False, "indexTests": True,
                            "moduleCache": setup["GOMODCACHE"], "directoryFilters": ["-", *("+" + item for item in directories)],
                            "original": {"roots": {"checkout": str(root)}, "patterns": patterns, "workspace": "off"}})
    common = ["--prepared", str(prepared), "--scope", str(scope_file), "--go", str(go), "--timeout", str(args.timeout),
              "--backend", str(args.backend), "--backend-manifest", str(args.backend_manifest)]
    oracle_status = oracle.main(["campaign-oracle", *common, "--query", query, "--output", str(native_file)])
    native = json.loads(native_file.read_text(encoding="utf-8"))
    if oracle_status:
        return {"status": "BLOCKED", "stage": "oracle", "reason": native["reason"]}
    try:
        assert_scope(corpus, args.target, native)
    except ValueError as error:
        return {"status": "BLOCKED", "stage": "oracle", "reason": str(error)}
    status = oracle.main(["campaign-replay", *common, "--frontend", "indexed", "--oracle", str(native_file),
                          "--broker", str(args.broker), "--output", str(product_file)])
    candidate = json.loads(product_file.read_text(encoding="utf-8"))
    if status:
        return {"status": candidate["status"], "stage": "indexed", "candidate": candidate}
    return {"status": "PASS", "selectedDirectories": directories, "oracle": native, "candidate": candidate}


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--corpus", choices=SMOKE, action="append")
    parser.add_argument("--go", default="go")
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", type=Path, required=True)
    parser.add_argument("--sources", type=Path, help="directory of local Git sources keyed by corpus id")
    parser.add_argument("--target", choices=oracle.ANALYSIS_TARGETS, default="linux/amd64")
    parser.add_argument("--timeout", type=int, default=180, help="deadline for each preparation or protocol operation")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or args.corpus and len(args.corpus) != len(set(args.corpus)):
        parser.error("--timeout must be positive and each corpus must be unique")
    go = scale.resolve_go(scale.absolute_program(args.go))
    args.backend_manifest = args.backend_manifest.resolve(strict=True)
    results = {}
    with tempfile.TemporaryDirectory(prefix="si-smoke-") as temporary:
        for corpus in args.corpus or SMOKE:
            try:
                results[corpus] = run_corpus(args, go, corpus, Path(temporary).resolve() / corpus)
            except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                results[corpus] = {"status": "BLOCKED", "stage": "preparation", "reason": str(error)}
    statuses = {row["status"] for row in results.values()}
    status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
    scale.dump(args.output, {"status": status, "analysisTarget": args.target, "cells": results})
    return 0 if status == "PASS" else 1
