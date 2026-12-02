"""Check syntax-only point results against the project's independent frozen LSP oracle."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))
import shared_index_oracle as oracle


def check_directory(args, checkout, profile, env, points, rows):
    directory_run = subprocess.run([args.binary.resolve(), "-directories"], input=json.dumps(points * args.rounds),
                                   capture_output=True, check=True, text=True, timeout=90, env=env)
    for row in rows:
        row["importDirNs"] = []
    for i, item in zip(range(args.rounds * len(points)), json.loads(directory_run.stdout), strict=True):
        if not item["Selected"]:
            raise ValueError("in-process directory selection refused the target")
        rows[i % len(points)]["importDirNs"].append(item["Nanoseconds"])


def check_cli(args, checkout, profile, env, points, rows):
    for row in rows:
        row["goListFindNs"] = []
    for _ in range(args.rounds):
        for row, point in zip(rows, points, strict=True):
            path = Path(point["File"])
            target = "./" + path.parent.relative_to(checkout).as_posix()
            start = time.monotonic_ns()
            listing = subprocess.run([args.go, "list", "-find", "-json=Dir,GoFiles", "-tags=" + ",".join(profile["tags"]), target],
                                     cwd=checkout, env=env, capture_output=True, check=True, timeout=30)
            package = json.loads(listing.stdout)
            if Path(package["Dir"]) != path.parent or path.name not in package["GoFiles"]:
                raise ValueError("cmd/go did not select the target in this checkout")
            row["goListFindNs"].append(time.monotonic_ns() - start)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("prepared", type=Path)
    parser.add_argument("oracle", type=Path)
    parser.add_argument("--variant", default="identical")
    parser.add_argument("--manifest", type=Path, default=oracle.MANIFEST)
    parser.add_argument("--go", required=True, type=Path)
    parser.add_argument("--backend", required=True, type=Path)
    parser.add_argument("--allow-smoke-oracle", action="store_true")
    parser.add_argument("--cli-first", action="store_true")
    parser.add_argument("--rounds", default=12, type=int)
    args = parser.parse_args()
    control = json.loads(args.oracle.read_text())
    manifest = args.manifest.read_bytes()
    if hashlib.sha256(manifest).hexdigest() != control["manifestSHA256"] or control.get("layoutProbeSHA256"):
        raise ValueError("the query manifest must match the frozen oracle and use its ordinary probe set")
    fixture = json.loads(manifest)["corpora"][control["corpus"]]
    if control["smoke"] and not args.allow_smoke_oracle:
        raise ValueError("use --allow-smoke-oracle to replay an explicitly labeled smoke oracle")
    for binary, key in [(args.go, "goExecutableSHA256"), (args.backend, "backendExecutableSHA256")]:
        if oracle.scale.digest(binary) != control["tools"][key]:
            raise ValueError("Go or backend binary differs from oracle")
    oracle.MANIFEST = args.manifest.resolve()
    prepared = args.prepared.resolve()
    oracle.verify_prepared(prepared, control["corpus"])
    if args.variant not in fixture["variants"]:
        raise ValueError("the supplied variant is outside the verified fixture")
    checkout = prepared / args.variant
    reference = control["variants"][args.variant]
    points = []
    for query in fixture["queries"]:
        if not query["includeDeclaration"]:
            raise ValueError("the point probe requires includeDeclaration=true")
        if query["file"] not in reference["selected"]:
            raise ValueError("the oracle did not select the queried file")
        offset, _ = oracle.query_point(checkout, query)
        points.append({"File": str(checkout / query["file"]), "Offset": offset})
    rows = [{"accepted": 0, "refused": 0, "componentNs": []} for _ in points]
    if args.rounds < 1:
        raise ValueError("at least one round is required")
    response = subprocess.run([args.binary.resolve(), "-points"], input=json.dumps(points * args.rounds),
                              capture_output=True, check=True, text=True, timeout=90)
    for i, item in zip(range(args.rounds * len(points)), json.loads(response.stdout), strict=True):
        index = i % len(points)
        row = rows[index]
        row["componentNs"].append(item["Nanoseconds"])
        if item["Definition"] is None:
            if item["References"] is not None:
                raise ValueError("unexpected partial result")
            row["refused"] += 1
            continue
        file = fixture["queries"][index]["file"]
        locations = [[file, *span] for span in item["References"]]
        expected = reference["answers"][index]
        if [[file, *item["Definition"]]] != expected["definition"] or sorted(locations) != sorted(expected["references"]):
            raise ValueError("syntax result differs from the independent gopls oracle")
        row["accepted"] += 1
    # A separate measurement of verifying package selection with cmd/go. An
    # already healthy checkout and a read-only benchmark input are prerequisites.
    profile = json.loads(manifest)["profile"]
    env = os.environ.copy()
    env.update(profile["environment"], PATH=str(args.go.resolve().parent) + os.pathsep + os.defpath,
               GOMODCACHE=str(prepared / "modcache"), GOCACHE=str(prepared / "gocache"), GOTELEMETRY="off")
    if profile["tags"] or env.get("CGO_ENABLED") != "0":
        raise ValueError("the directory probe covers cgo disabled with no additional build tags")
    stages = (check_cli, check_directory) if args.cli_first else (check_directory, check_cli)
    for check in stages:
        check(args, checkout, profile, env, points, rows)
    print(json.dumps({"smokeOracle": control["smoke"], "cliFirst": args.cli_first, "points": rows}, indent=2))


if __name__ == "__main__":
    main()
