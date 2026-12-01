"""Check which changes invalidate a direct-importer reference result with native gopls."""
import argparse
import json
from pathlib import Path
import tempfile

import shared_index_oracle as oracle


def write(root, file, text):
    path = root / file
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def span(root, file, anchor):
    _, point = oracle.query_point(root, {"file": file, "anchor": anchor, "token": "Serve"})
    return [file, point["line"], point["character"], point["line"], point["character"] + len("Serve")]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--backend", type=Path, required=True)
    parser.add_argument("--go", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=60)
    args = parser.parse_args()
    args.backend, args.go = args.backend.resolve(strict=True), args.go.resolve(strict=True)
    with tempfile.TemporaryDirectory() as scratch:
        run = Path(scratch).resolve()
        root = run / "module"
        env = oracle.scale.environment(run, args.go, offline=True)
        env.update(GOMAXPROCS="2", GOFLAGS="-p=2")
        write(root, "go.mod", "module example.test/probe\n\ngo 1.24\n")
        write(root, "api/api.go", "package api\nfunc Serve() {}\ntype Holder struct{}\nfunc (Holder) Serve() {}\n")
        initial = 'package app\nimport api "example.test/probe/api"\nfunc Use() { api.Serve() }\n'
        write(root, "app/app.go", initial)
        write(root, "newpkg/base.go", "package newpkg\n")
        query = {"file": "app/app.go", "anchor": "api.Serve()", "token": "Serve", "includeDeclaration": True}
        added = 'package newpkg\nimport . "example.test/probe/api"\nfunc Use() { Serve() }\n'
        states = []
        for label in ("initial", "new-dot-importer", "qualifier-shadowed", "build-excludes-importer"):
            if label == "new-dot-importer":
                write(root, "newpkg/new.go", added)
            if label == "qualifier-shadowed":
                write(root, "app/app.go", initial.replace("api.Serve()", "api := api.Holder{}; api.Serve()"))
            if label == "build-excludes-importer":
                write(root, "app/app.go", initial)
                write(root, "newpkg/new.go", "//go:build excluded\n\n" + added)
            method = label == "qualifier-shadowed"
            declaration = span(root, "api/api.go", "func (Holder) Serve" if method else "func Serve")
            wanted = [declaration, span(root, "app/app.go", query["anchor"])]
            if label == "new-dot-importer":
                wanted.append(span(root, "newpkg/new.go", "{ Serve() }"))
            _, (seen,) = oracle.oracle_answers(args, env, root, [query], [])
            expected = {"definition": [declaration], "references": sorted(wanted)}
            if seen != expected:
                raise ValueError(f"{label}: expected {expected}, observed {seen}")
            states.append({"state": label, "nativeAnswer": seen})
        print(json.dumps(states, indent=2))


if __name__ == "__main__":
    main()
