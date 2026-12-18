"""Run pinned, bounded acceptance controls through the campaign driver."""

import argparse
import json
from pathlib import Path
import re
import subprocess
import tempfile

import acceptance_guard
import acceptance_profiles
import scale
import shared_index_oracle as oracle


SMOKE = {
    "ptah-current": ("internal/devclean/postgresreplay", "postgres-dependency-scan"),
    "tailscale": ("atomicfile", "atomic-platform-rename"),
    "x-tools-current": ("go/analysis", "analysis-ast-dependency"),
}
PR_CORPORA = ("ptah-current", "tailscale")


def assert_scope(corpus, target, result):
    _, query = SMOKE[corpus]
    paths = [tuple(location[:2]) for location in result["answers"][query]["definition"]]
    if corpus == "ptah-current":
        released = "ptah.run/sqlsyntax@v0.2.0/pgsyntax/"
        if not paths or any(root != "modcache" or not path.startswith(released) for root, path in paths):
            raise ValueError("Ptah definition did not resolve to the pinned released SQL parser")
    elif corpus == "tailscale":
        platform = "windows" if target.startswith("windows/") else "notwindows"
        if paths != [("checkout", f"atomicfile/atomicfile_{platform}.go")]:
            raise ValueError("Tailscale definition did not resolve to the selected platform source")
    elif paths != [("sdk", "src/go/ast/ast.go")]:
        raise ValueError("x/tools definition did not resolve to the selected SDK's AST")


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
        patterns, directories = acceptance_profiles.local_dependency_scope(go, root, setup, [package], args.timeout)
    if directories == ["."]:
        raise ValueError("the short smoke dependency scope expanded to the whole main module")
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
    parser.add_argument("--archive-sha256", help="digest of the release archive that supplied the executables")
    parser.add_argument("--timeout", type=int, default=180, help="deadline for each preparation or protocol operation")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or args.corpus and len(args.corpus) != len(set(args.corpus)):
        parser.error("--timeout must be positive and each corpus must be unique")
    if args.archive_sha256 is not None and not re.fullmatch(r"[a-f0-9]{64}", args.archive_sha256):
        parser.error("--archive-sha256 must be a SHA-256 digest")
    go = scale.resolve_go(scale.absolute_program(args.go))
    args.backend_manifest = args.backend_manifest.resolve(strict=True)
    results = {}
    with tempfile.TemporaryDirectory(prefix="si-smoke-") as temporary:
        for corpus in args.corpus or PR_CORPORA:
            try:
                results[corpus] = run_corpus(args, go, corpus, Path(temporary).resolve() / corpus)
            except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                results[corpus] = {"status": "BLOCKED", "stage": "preparation", "reason": scale.error_text(error)}
    statuses = {row["status"] for row in results.values()}
    status = "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS"
    report = {"status": status, "analysisTarget": args.target, "cells": results}
    if args.archive_sha256 is not None:
        report["archiveSHA256"] = args.archive_sha256
    scale.dump(args.output, report)
    return 0 if status == "PASS" else 1
