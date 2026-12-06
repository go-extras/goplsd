#!/usr/bin/env python3
"""Check legacy database recency and recomputation after pruning."""

import argparse
import copy
from contextlib import closing
import json
import os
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
        result[path.stem] = {"schema": schema, "sha256": scale.digest(path), "payloads": payloads}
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
    parser.add_argument("--newer", type=scale.absolute_program, nargs=3, required=True)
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
        first, second, third = args.newer
        results = []
        previous = {}
        namespaces = {}
        old_lock = None
        old_mtime = None
        for label, binary, restore in (
            ("legacy-fill", args.older, False),
            ("first-upgrade", first, False),
            ("second-upgrade", second, False),
            ("legacy-rollback", args.older, True),
            ("third-upgrade", third, False),
            ("legacy-recompute", args.older, False),
        ):
            selected_args = copy.copy(args)
            selected_args.broker = binary
            row = lifetime(selected_args, runtime, env, root, probe, register=not results)
            current = snapshot(args.artifact_store)
            added = current.keys() - previous.keys()
            removed = previous.keys() - current.keys()
            work = row["work"]
            require(work["storeErrors"] == 0, f"unexpected store error in {label}")
            if restore:
                require(work["storeHits"] > 0 and work["typeChecks"] == work["storeMisses"] == row["saved"] == 0,
                        "legacy rollback did not use its retained cache")
                require(current == previous, "legacy rollback mutated a database")
                require(old_lock.stat().st_mtime_ns == old_mtime, "legacy reopen unexpectedly refreshed lock recency")
            else:
                require(work["storeHits"] == 0 and work["typeChecks"] > 0 and row["saved"] > 0,
                        f"expected a cold first use in {label}")
                require(len(added) == 1, f"expected a new database in {label}")
                name, = added
                namespaces[label] = name
                schema = "1" if binary == args.older else "2"
                require(current[name]["schema"] == schema, f"unexpected schema in {label}")
                if label == "legacy-fill":
                    # Represent an existing cache from an earlier deployment.
                    old_lock = args.artifact_store / (name + ".lock")
                    stat = old_lock.stat()
                    os.utime(old_lock, ns=(stat.st_atime_ns, stat.st_mtime_ns - 86_400_000_000_000))
                    old_mtime = old_lock.stat().st_mtime_ns
                if label == "legacy-recompute":
                    require(name == namespaces["legacy-fill"], "legacy rebuild used another namespace")
            expected_removed = {namespaces["legacy-fill"]} if label == "third-upgrade" else set()
            require(removed == expected_removed, f"unexpected pruning in {label}")
            for name in current.keys() & previous.keys():
                require(current[name] == previous[name], f"another namespace changed in {label}")
            results.append({"phase": label, **row, "added": len(added), "removed": len(removed),
                            "databases": len(current)})
            previous = current
            print(json.dumps(results[-1]), flush=True)
        print(json.dumps({"platform": platform.system() + " " + platform.machine(), "results": results,
                          "legacyRollbackRefreshedTimestamp": False,
                          "buildSHA256": [scale.digest(binary) for binary in (args.older, first, second, third)]}))


if __name__ == "__main__":
    main()
