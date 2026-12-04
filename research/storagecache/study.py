#!/usr/bin/env python3
"""Prepare the pinned public corpus and run the isolated storage study."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import time


REVISION = "1f9922d1dcc5836d5c5bcb552c8fed230f885372"
REPOSITORY = "https://github.com/golang/tools.git"
ENGINES = (
    "sqlite-inline",
    "sqlite-cas",
    "duckdb-structured",
    "duckdb-artifact",
    "pebble",
    "bbolt",
    "badger",
    "filesystem",
)


def run(*command, cwd=None, env=None, capture=False, expected=0, timeout=3600):
    result = subprocess.run(
        command,
        cwd=cwd,
        env=env,
        check=False,
        text=True,
        stdout=subprocess.PIPE if capture else None,
        stderr=subprocess.PIPE if capture else None,
        timeout=timeout,
    )
    if result.returncode != expected:
        raise RuntimeError(
            f"command {command[0]} returned {result.returncode}, expected {expected}: "
            f"{result.stderr[-4000:] if result.stderr else ''}"
        )
    return result.stdout


def replace_once(path, old, new):
    content = path.read_text(encoding="utf-8")
    if content.count(old) != 1:
        raise ValueError(f"mutation anchor does not occur once in {path.name}")
    path.write_text(content.replace(old, new), encoding="utf-8")


def prepare(work, go_executable, exporter):
    repository = work / "repository"
    run("git", "init", "--quiet", str(repository))
    run("git", "-C", str(repository), "fetch", "--quiet", "--depth=1", REPOSITORY, REVISION)
    run("git", "-C", str(repository), "checkout", "--quiet", "--detach", "FETCH_HEAD")
    actual = run("git", "-C", str(repository), "rev-parse", "HEAD", capture=True).strip()
    if actual != REVISION:
        raise ValueError("fetched corpus revision differs from the frozen revision")

    body, api = work / "body", work / "api"
    for path in (body, api):
        run("git", "-C", str(repository), "worktree", "add", "--detach", "--quiet", str(path), REVISION)
    body_file = body / "go/packages/visit.go"
    replace_once(body_file, "fmt.Fprintln(os.Stderr, err)\n\t\t\tn++", "fmt.Fprintln(os.Stderr, err)\n\t\t\tn += 1")
    api_file = api / "go/packages/visit.go"
    replace_once(api_file, "func PrintErrors(pkgs []*Package) int {", "func PrintErrors(pkgs []*Package) int64 {")
    replace_once(api_file, "\treturn n\n}", "\treturn int64(n)\n}")

    environment = dict(os.environ)
    environment.update(
        HOME=str(work / "home"),
        GOMODCACHE=str(work / "modcache"),
        GOCACHE=str(work / "gocache"),
        GOFLAGS="-mod=readonly",
        GOWORK="off",
        GOTOOLCHAIN="local",
        CGO_ENABLED="0",
    )
    Path(environment["HOME"]).mkdir(parents=True)
    run(str(go_executable), "mod", "download", cwd=repository, env=environment)
    environment.update(GOPROXY="off", GOSUMDB="off")

    corpus = work / "corpus.jsonl"
    spec = work / "corpus-spec.json"
    spec.write_text(
        json.dumps(
            {
                "output": str(corpus),
                "go": str(go_executable),
                "buildKey": "storage-study/go1.27.4/"
                + platform.system().lower()
                + "/"
                + platform.machine().lower()
                + "/cgo0/"
                + REVISION,
                "corpus": "golang-tools",
                "revision": REVISION,
                "maxBytes": 8 << 30,
                "maxFiles": 500_000,
                "extraEnv": [
                    f"HOME={environment['HOME']}",
                    f"GOMODCACHE={environment['GOMODCACHE']}",
                    f"GOCACHE={environment['GOCACHE']}",
                    "GOFLAGS=-mod=readonly",
                    "GOWORK=off",
                    "GOTOOLCHAIN=local",
                    "GOPROXY=off",
                    "GOSUMDB=off",
                    "CGO_ENABLED=0",
                ],
                "variants": [
                    {"name": "base", "checkout": str(repository), "root": str(repository)},
                    {"name": "body", "checkout": str(body), "root": str(body)},
                    {"name": "api", "checkout": str(api), "root": str(api)},
                ],
            },
            indent=2,
        )
        + "\n",
        encoding="utf-8",
    )
    export_env = dict(environment, GOPLSD_STORAGE_CORPUS_SPEC=str(spec))
    run(str(exporter), "-test.run", "TestExportStorageResearchCorpus", "-test.v", env=export_env)
    return corpus


def call_bench(benchmark, command, engine, store, plan, *, corpus=None, cold=False, expected=0):
    arguments = [
        str(benchmark),
        "--command", command,
        "--engine", engine,
        "--store", str(store),
        "--plan", str(plan),
    ]
    if corpus is not None:
        arguments.extend(("--corpus", str(corpus)))
    if cold:
        arguments.append("--cold")
    output = run(*arguments, capture=True, expected=expected)
    if expected:
        return {"command": command, "engine": engine, "exitCode": expected}
    return json.loads(output)


def benchmark(work, corpus, rounds, benchmark_executable):
    results = []
    stores = work / "stores"
    stores.mkdir()
    for repeat in range(1, rounds + 1):
        order = ENGINES if repeat % 2 else tuple(reversed(ENGINES))
        for engine in order:
            root = stores / f"{engine}-r{repeat}"
            plan = work / f"plan-{engine}-r{repeat}.json"
            results.append({"repeat": repeat, **call_bench(benchmark_executable, "load", engine, root, plan, corpus=corpus)})
            results.append({"repeat": repeat, "cache": "warm", **call_bench(benchmark_executable, "bench", engine, root, plan)})
            results.append({"repeat": repeat, "cache": "scoped-eviction", **call_bench(benchmark_executable, "bench", engine, root, plan, cold=True)})
            call_bench(benchmark_executable, "crash", engine, root, plan, expected=91)
            results.append({"repeat": repeat, **call_bench(benchmark_executable, "recover", engine, root, plan)})

            # Corruption is the terminal operation for this disposable store.
            # Mutating it in place preserves the same assertion without copying
            # every immutable artifact solely to delete both trees afterward.
            results.append({"repeat": repeat, **call_bench(benchmark_executable, "corrupt", engine, root, plan)})
            shutil.rmtree(root)
            plan.unlink()
    return results


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--work", type=Path, default=Path("/work"))
    parser.add_argument("--rounds", type=int, default=5)
    parser.add_argument("--go", type=Path, default=Path("/usr/local/go/bin/go"))
    parser.add_argument("--exporter", type=Path, default=Path("/usr/local/bin/storage-corpus"))
    parser.add_argument("--benchmark", type=Path, default=Path("/usr/local/bin/storagebench"))
    args = parser.parse_args()
    work = args.work.resolve()
    if args.rounds < 1 or args.rounds > 10:
        raise ValueError("rounds must be between 1 and 10")
    work.mkdir(parents=True, exist_ok=True)
    if any(work.iterdir()):
        raise ValueError("work directory must be empty")
    started = time.monotonic()
    for executable in (args.go, args.exporter, args.benchmark):
        if not executable.is_absolute() or not executable.is_file():
            raise ValueError(f"missing absolute executable: {executable}")
    corpus = prepare(work, args.go, args.exporter)
    observations = benchmark(work, corpus, args.rounds, args.benchmark)
    payload = {
        "format": "goplsd-storage-study-v1",
        "protocolRevision": REVISION,
        "environment": {
            "os": platform.system().lower(),
            "architecture": platform.machine(),
            "cpuCount": os.cpu_count(),
            "python": platform.python_version(),
        },
        "corpus": {
            "bytes": corpus.stat().st_size,
            "sha256": hashlib.sha256(corpus.read_bytes()).hexdigest(),
        },
        "rounds": args.rounds,
        "elapsedSeconds": time.monotonic() - started,
        "observations": observations,
    }
    results = work / "results"
    results.mkdir()
    target = "storage-study-" + platform.system().lower() + "-" + platform.machine().lower() + ".json"
    (results / target).write_text(
        json.dumps(payload, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )


if __name__ == "__main__":
    main()
