#!/usr/bin/env python3
"""Exercise a real schema 1 -> schema 2 -> schema 1 service round trip."""

import argparse
import copy
from contextlib import closing
import json
from pathlib import Path
import platform
import sqlite3
import tempfile
import time

import scale
import scale_indexed_mcp as mcp
import scale_request_path as wire
from scale_shared_index import Probe
import shared_index_oracle as oracle


def require(condition, message):
    if not condition:
        raise ValueError(message)


def snapshot(store):
    result = {}
    for path in sorted(store.glob("artifacts-*.db")):
        with closing(sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True)) as db:
            schema, = db.execute("SELECT value FROM meta WHERE name = 'schema'").fetchone()
            payloads, = db.execute("SELECT count(*) FROM artifacts").fetchone()
            require(db.execute("PRAGMA quick_check").fetchone() == ("ok",), "invalid database after shutdown")
        require(schema not in result, "duplicate database schema in the fixture")
        result[schema] = {"sha256": scale.digest(path), "payloads": payloads}
    return result


def lifetime(args, runtime, env, root, probe, register):
    with tempfile.TemporaryFile() as log, wire.serve(args, runtime, env, log) as daemon:
        if register:
            config = runtime / "project.json"
            scale.dump(config, {"root": str(root), "discovery": "none", "profiles": {"default": {
                "goos": "linux", "goarch": args.goarch, "cgo": "0", "gowork": "off",
            }}})
            wire.control(args, runtime, env, "project", "add", "--config", config)
        with mcp.agent(args, env, runtime, mcp.INDEXED, root, None) as client:
            client.initialize()
            answer = probe.verify(client.query(probe))
            deadline = time.monotonic() + 10
            while True:
                status = mcp.service_state(args, runtime, env)
                writes = status["artifactStore"]
                if writes["pending"] == 0:
                    require(writes["failed"] == writes["dropped"] == 0, "background write failed")
                    break
                require(time.monotonic() < deadline, "background write did not finish")
                time.sleep(.025)
    require(daemon.returncode == 0, "service did not shut down cleanly")
    counters = {field: status[field] for field in ("typeChecks", "storeHits", "storeMisses", "storeErrors")}
    return {"work": counters, "saved": writes["saved"], "answer": answer}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--older", type=scale.absolute_program, required=True)
    parser.add_argument("--newer", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--go", default="go")
    args = parser.parse_args()
    args.go = scale.resolve_go(args.go)
    args.goarch = {"x86_64": "amd64", "aarch64": "arm64"}[platform.machine()]
    args.manifest = Path(str(args.backend) + ".manifest.json")
    args.timeout = 90
    args.extended = args.index_tests = False
    args.mode = "roundtrip"
    with tempfile.TemporaryDirectory(prefix="rt-") as temp:
        base = Path(temp).resolve()
        root, runtime, args.artifact_store = (base / name for name in ("fixture", "r", "artifacts"))
        for path in (root, runtime, args.artifact_store):
            path.mkdir(mode=0o700)
        (root / "go.mod").write_text("module example.test/roundtrip\n\ngo 1.26.11\n")
        (root / "probe.go").write_text("package fixture\nfunc Lookup() int { return 1 }\nfunc Use() int { return Lookup() }\n")
        env = scale.environment(runtime, args.go, offline=True)
        Path(env["HOME"]).mkdir()
        query = {"file": "probe.go", "anchor": "return Lookup()", "token": "Lookup", "includeDeclaration": True}
        offset, point = oracle.query_point(root, query)
        selected = {"probe.go"}
        with oracle.oracle(args, env, root, ()) as native:
            expected = oracle.comparable(root, selected, native.query(query, point))
        require(len(expected["definition"]) == 1 and len(expected["references"]) == 2, "incomplete oracle")
        probe = Probe(root, query, selected, expected, offset, point)
        results = []
        snapshots = []
        for label, binary in (("schema1-fill", args.older), ("schema2-upgrade", args.newer),
                              ("schema1-rollback", args.older), ("schema2-return", args.newer)):
            selected_args = copy.copy(args)
            selected_args.broker = binary
            row = lifetime(selected_args, runtime, env, root, probe, register=not results)
            results.append({"phase": label, **row})
            snapshots.append(snapshot(args.artifact_store))
            print(json.dumps(results[-1]), flush=True)
        for row in results[:2]:
            require(row["work"]["typeChecks"] > 0 and row["work"]["storeHits"] == 0 and row["saved"] > 0,
                    f"expected a cold first use: {row['phase']}")
        for row in results[2:]:
            require(row["work"]["typeChecks"] == row["work"]["storeMisses"] == row["saved"] == 0
                    and row["work"]["storeHits"] > 0, f"expected a complete restore: {row['phase']}")
        require(all(row["work"]["storeErrors"] == 0 for row in results), "store read error")
        require(set(snapshots[0]) == {"1"} and all(set(value) == {"1", "2"} for value in snapshots[1:]),
                "the two schemas did not retain separate databases")
        require(snapshots[0]["1"] == snapshots[1]["1"] and snapshots[1]["2"] == snapshots[2]["2"],
                "one build changed the other build's database")
        print(json.dumps({"platform": platform.system() + " " + platform.machine(), "results": results,
                          "schemas": snapshots, "olderSHA256": scale.digest(args.older),
                          "newerSHA256": scale.digest(args.newer), "backendSHA256": scale.digest(args.backend)}))


if __name__ == "__main__":
    main()
