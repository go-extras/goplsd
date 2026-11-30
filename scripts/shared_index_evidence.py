"""Verify saved semantic observations against the pinned oracle payloads."""

import gzip
from hashlib import sha256
import json

import scale
import shared_index_oracle as oracle


def read_bytes(path):
    return gzip.decompress(path.read_bytes()) if path.suffix == ".gz" else path.read_bytes()


def read_json(path):
    return json.loads(read_bytes(path))


def query_coordinates(prepared, fixture):
    if oracle.verify_prepared(prepared, fixture["corpus"]) != fixture:
        raise ValueError("prepared query paths do not match the measured fixture")
    workload = oracle.query_fixture(fixture["corpus"], layout_study=True)
    scopes = {}
    for scenario in workload["variants"]:
        requests = []
        for query in workload["queries"]:
            start, position = oracle.query_point(prepared / scenario, query)
            requests.append({"file": query["file"], "utf8ByteOffset": start, "lspUTF16Position": position,
                             "operations": query["operations"], "includeDeclaration": query["includeDeclaration"]})
        scopes[scenario] = requests
    return {"revision": fixture["revision"], "manifestSHA256": fixture["manifestSHA256"],
            "layoutProbeSHA256": scale.digest(oracle.LAYOUT_PROBE), "scenarios": scopes}


def verify(raw, oracle_path, comparison, probe_count):
    payload = read_bytes(oracle_path)
    if raw["oracleSHA256"] != sha256(payload).hexdigest():
        raise ValueError("oracle file does not match the measured input digest")
    answers = json.loads(payload)
    for key in ("manifestSHA256", "tools", "smoke"):
        if answers[key] != raw[key]:
            raise ValueError(f"oracle differs from measured {key}")
    if answers["corpus"] != raw["fixture"]["corpus"]:
        raise ValueError("oracle corpus differs from the measured fixture")

    expected = {scenario: [scale.semantic_digest(answer) for answer in case["answers"]]
                for scenario, case in answers["variants"].items()}
    if any(len(queries) != probe_count for queries in expected.values()):
        raise ValueError("oracle probe count differs from the fixed workload")
    stable = expected["identical"]
    count = comparison["initialWorktrees"]
    rounds = comparison["warmRoundsPerWorktree"]
    warm = [stable[i % len(stable)] for i in range(rounds)]
    checked_pairs = 0
    for row in raw["observations"]:
        if not row["complete"]:
            continue
        cell = f"{row['repeat']} {row['arm']} {row['scenario']}"

        def match(records, digests, stage):
            nonlocal checked_pairs
            if [item["answerSHA256"] for item in records] != digests:
                raise ValueError(f"{cell}: {stage} differs from the oracle")
            checked_pairs += len(digests)

        checkouts = [f"w{i:02}" for i in range(1, count + 1)]
        if [item["checkout"] for item in row["initial"]] != checkouts or len(row["warm"]) != count:
            raise ValueError(f"{cell}: unexpected admitted or warm worktree count")
        for client in row["initial"]:
            match(client["firstQueries"], stable, "first read of an initial worktree")
        for client in row["warm"]:
            match(client, warm, "warm queries")
        boundary = row["boundary"]
        match(boundary["background"], [stable[0]] * count, "background queries")
        if row["scenario"] == "ten-only":
            if "added" in boundary:
                raise ValueError(f"{cell}: the ten-only control admitted an extra worktree")
        else:
            added = boundary["added"]
            if added["checkout"] != f"w{count + 1:02}":
                raise ValueError(f"{cell}: the incremental worktree has the wrong identity")
            match(added["firstQueries"], expected[row["scenario"]], "first read of the added worktree")
    return checked_pairs
